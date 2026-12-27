.PHONY: build test docker-build clean

BIN := bin/draxel
IMAGE ?= draxel:local

build:
	go build -o $(BIN) ./cmd/draxel

test:
	go test ./...

docker-build:
	docker build -t $(IMAGE) .

clean:
	rm -rf bin
