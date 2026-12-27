.PHONY: build build-linux test vet docker-build docker-build-local load-lima e2e-lima clean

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

e2e-lima: docker-build-local load-lima
	@set -e; \
	for f in examples/ci.yml examples/full.yml examples/artifacts_and_outputs.yml examples/phase1_verify.yml examples/phase2_verify.yml examples/phase3_verify.yml examples/toolkit_verify.yml; do \
	  echo "=== lint $$f ==="; \
	  buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=$$f --opt requestid=frontend.lint --local context=. --local dockerfile=. --progress=quiet; \
	done; \
	echo "=== run examples/ci.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/ci.yml --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/ci.yml (trigger skip) ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/ci.yml --opt build-arg:DRAXEL_BRANCH=feature/skip-me --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/full.yml ==="; \
	API_TOKEN=e2e-token-123 buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/full.yml --secret id=API_TOKEN,env=API_TOKEN --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/artifacts_and_outputs.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/artifacts_and_outputs.yml --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/phase1_verify.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/phase1_verify.yml --opt platform=linux/arm64 --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/phase2_verify.yml ==="; \
	CALL_SECRET=e2e-call-secret buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/phase2_verify.yml --secret id=CALL_SECRET,env=CALL_SECRET --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/phase3_verify.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/phase3_verify.yml --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/external_verify.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/external_verify.yml --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/external_reusable_verify.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/external_reusable_verify.yml --local context=. --local dockerfile=. --progress=plain; \
	echo "=== run examples/toolkit_verify.yml ==="; \
	buildctl build --frontend=gateway.v0 --opt source=$(IMAGE) --opt filename=examples/toolkit_verify.yml --local context=. --local dockerfile=. --progress=plain

clean:
	rm -rf bin
