REGISTRY ?= localhost:5001
IMAGE ?= $(REGISTRY)/kagent-freehand
TAG ?= dev
PLATFORMS ?= linux/amd64,linux/arm64
FREEHAND_BIN ?= $(shell command -v freehand)

.PHONY: test image push

# Runner tests need a FreeHand executable; without one they skip.
test:
	FREEHAND_BIN=$(FREEHAND_BIN) go test ./... -count=1

image:
	docker build -t $(IMAGE):$(TAG) .

# kagent admits only digest-pinned Harness images, so print the pushed digest reference.
push:
	mkdir -p .smoke && docker buildx build --platform $(PLATFORMS) -t $(IMAGE):$(TAG) --push --metadata-file .smoke/build.json .
	@echo "$(IMAGE)@$$(jq -r '."containerimage.digest"' .smoke/build.json)"
