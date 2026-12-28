LUMET_DIR := ../../lumet-rs
LUMET_BUILDKIT_DIR := $(abspath $(LUMET_DIR)/vendor/github.com/moby/buildkit)
CABI_DIR := $(abspath $(LUMET_DIR)/target/cabi)

.PHONY: cabi check test test-lumet smoke-lima

cabi:
	cd $(LUMET_DIR) && LUMET_BUILDKIT_DIR="$(LUMET_BUILDKIT_DIR)" scripts/build-cabi.sh

check:
	cargo check --workspace --all-targets

test:
	cargo test --workspace --all-targets

test-lumet:
	LUMET_CABI_DIR="$(CABI_DIR)" \
	DYLD_LIBRARY_PATH="$(CABI_DIR)$${DYLD_LIBRARY_PATH:+:$$DYLD_LIBRARY_PATH}" \
	LD_LIBRARY_PATH="$(CABI_DIR)$${LD_LIBRARY_PATH:+:$$LD_LIBRARY_PATH}" \
	cargo test -p toolkit-buildkit --features lumet-cabi --all-targets

smoke-lima:
	limactl shell buildkit -- buildctl debug workers
	limactl shell buildkit -- nerdctl images | grep draxel
