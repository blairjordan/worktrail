.PHONY: build run check component test-local test-hosted

build:
	go build -mod=mod -trimpath -o bin/worktrail ./cmd/worktrail

run: build
	./bin/worktrail serve

check:
	go vet -mod=mod ./...
	go test -mod=mod -race ./...

component:
	go test -mod=mod -race ./internal/$(PACKAGE)

test-local:
	sh tests/local.sh

test-hosted:
	sh tests/hosted.sh
