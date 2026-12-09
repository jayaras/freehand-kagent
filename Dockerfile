# kagent BYO Harness image for Microsoft FreeHand (https://github.com/microsoft/FreeHand).
ARG GO_VERSION=1.27.4
ARG UV_VERSION=0.12.3

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS adapter
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -o /kagent-freehand ./cmd/kagent-freehand

FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv

# bookworm's glibc and a uv-managed CPython match kagent's own Python runtime image.
# Substrate's gVisor checkpoint/restore crashes processes linked against newer glibc.
FROM debian:bookworm-slim AS freehand
ARG FREEHAND_COMMIT=ca0f28cb7691ce4b66a9777f1a4c14bb0c9e1d72
ARG PYTHON_VERSION=3.13
ENV UV_PYTHON_INSTALL_DIR=/python UV_PYTHON_PREFERENCE=only-managed UV_NO_PROGRESS=1
COPY --from=uv /uv /usr/local/bin/uv
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/*
COPY patches/ /patches/
RUN uv venv --python "${PYTHON_VERSION}" /opt/freehand \
    && VIRTUAL_ENV=/opt/freehand uv pip install --no-cache \
        "freehand-ai @ git+https://github.com/microsoft/FreeHand@${FREEHAND_COMMIT}" \
    && /opt/freehand/bin/python -I /patches/acp_backpressure.py \
        "$(/opt/freehand/bin/python -I -c 'import freehand.acp as m; print(m.__file__)')" \
    && /opt/freehand/bin/freehand --version \
    # uv installed the venv, so the interpreter's own pip is unused, and its vendored copies of
    # certifi, msgpack, setuptools and urllib3 only add vulnerabilities to the image.
    && rm -rf /python/*/lib/python*/site-packages/pip* /python/*/lib/python*/ensurepip

FROM debian:bookworm-slim
ARG VERSION=dev
# FreeHand's only tool is bash; give the model the usual command-line basics.
RUN apt-get update && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends bash ca-certificates curl git jq less procps ripgrep \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 65532 kagent \
    && useradd -u 65532 -g 65532 -d /data -s /bin/bash -M kagent \
    && mkdir -p /data && chown 65532:65532 /data
COPY --from=freehand /python /python
COPY --from=freehand /opt/freehand /opt/freehand
# FreeHand runs commands with `bash -lc`, and /etc/profile resets PATH for non-root users. The model
# reaches MCP servers by running `freehand mcp ...`, so the command must be on the default PATH.
RUN ln -s /opt/freehand/bin/freehand /usr/local/bin/freehand
COPY --from=adapter /kagent-freehand /usr/local/bin/kagent-freehand
ENV LANG=C.UTF-8 LC_ALL=C.UTF-8 PYTHONUNBUFFERED=1 HOME=/data \
    FREEHAND_BIN=/opt/freehand/bin/freehand PATH=/opt/freehand/bin:$PATH
USER 65532:65532
WORKDIR /data
EXPOSE 80 8081
LABEL org.opencontainers.image.description="FreeHand agent harness for kagent BYO Harnesses" \
      org.opencontainers.image.version="$VERSION"
ENTRYPOINT ["/usr/local/bin/kagent-freehand"]
