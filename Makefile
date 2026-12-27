.PHONY: build build-linux test vet docker-build docker-build-local load-lima clean

BIN := bin/draxel
BIN_LINUX := bin/draxel-linux-arm64
IMAGE ?= local/draxel:dev
LIMA_VM ?= buildkit
TARGETOS ?= linux
TARGETARCH ?= arm64
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
REVISION ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X github.com/draxel/draxel/version.Version=$(VERSION) -X github.com/draxel/draxel/version.Revision=$(REVISION)

build:
	go build -mod=vendor -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/draxel

build-linux:
	CGO_ENABLED=0 GOOS=$(TARGETOS) GOARCH=$(TARGETARCH) go build -mod=vendor -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_LINUX) ./cmd/draxel

test:
	go test -mod=vendor -v ./...

vet:
	go vet -mod=vendor ./...

docker-build:
	docker build -t $(IMAGE) .

docker-build-local: build-linux
	@tmpdir=$$(mktemp -d); \
	cp $(BIN_LINUX) $$tmpdir/draxel; \
	printf 'FROM scratch\nLABEL moby.buildkit.frontend.network.none="true"\nLABEL moby.buildkit.frontend.caps="moby.buildkit.frontend.inputs,moby.buildkit.frontend.subrequests,moby.buildkit.frontend.contexts"\nCOPY draxel /bin/draxel\nENTRYPOINT ["/bin/draxel"]\n' > $$tmpdir/Dockerfile; \
	docker build -t $(IMAGE) $$tmpdir; \
	rm -rf $$tmpdir

load-lima:
	docker save $(IMAGE) | limactl shell $(LIMA_VM) -- nerdctl load

clean:
	rm -rf bin
