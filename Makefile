BINARY = numacheck
GOOS   = linux
GOARCH = amd64
IMAGE   ?= ghcr.io/ronaknnathani/numacheck
VERSION ?= $(shell git describe --tags --always --dirty)

.PHONY: build lint test test-cover clean image

build:
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o $(BINARY) .

lint:
	GOOS=$(GOOS) GOARCH=$(GOARCH) go vet ./...

test:
	go test ./...

test-cover:
	go test -cover ./...

clean:
	rm -f $(BINARY)

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE):$(VERSION) .
