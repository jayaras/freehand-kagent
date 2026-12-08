REGISTRY ?= localhost:5001
IMAGE ?= $(REGISTRY)/kagent-freehand
TAG ?= dev
PLATFORMS ?= linux/amd64,linux/arm64
FREEHAND_BIN ?= $(shell command -v freehand)

.PHONY: test lint image push

# Runner tests need a FreeHand executable; without one they skip.
test:
	FREEHAND_BIN=$(FREEHAND_BIN) go test ./... -race -count=1

# The same checks as CI's test job, apart from the tests.
lint:
	go mod tidy && git diff --exit-code go.mod go.sum
	go vet ./...
	go fix -diff ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 fmt --diff ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...
	@out=$$(go run golang.org/x/tools/cmd/deadcode@v0.51.0 -test ./...); if [ -n "$$out" ]; then echo "$$out"; exit 1; fi
	hack/govulncheck.sh

image:
	docker build -t $(IMAGE):$(TAG) .

# kagent admits only digest-pinned Harness images, so print the pushed digest reference.
push:
	mkdir -p .smoke && docker buildx build --platform $(PLATFORMS) -t $(IMAGE):$(TAG) --push --metadata-file .smoke/build.json .
	@echo "$(IMAGE)@$$(jq -r '."containerimage.digest"' .smoke/build.json)"
