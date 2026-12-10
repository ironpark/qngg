.PHONY: build build-debug build-linux libm verify-wasm clean test lint bench-svg

# Toolchain used to build qjs.wasm: wasi-sdk 34 and binaryen 133.
WASI_SDK ?= /opt/wasi-sdk
WASM_OPT ?= wasm-opt
QJSWASM := internal/qjswasm
BUILD_DIR := $(QJSWASM)/quickjs/build
LIBM := aot/internal/libm

CMAKE_FLAGS := \
		-DQJS_BUILD_LIBC=OFF \
		-DQJS_BUILD_CLI_WITH_MIMALLOC=OFF \
		-DWASI_SDK_PREFIX=$(WASI_SDK) \
		-DCMAKE_TOOLCHAIN_FILE=$(WASI_SDK)/share/cmake/wasi-sdk-p1.cmake \
		-DCMAKE_PROJECT_INCLUDE=$(CURDIR)/$(QJSWASM)/qjswasm.cmake

# qjs.wasm has no name section, so profilers show its functions by index.
# --symbolmap writes the index and name (from wasm-ld's name section) of each
# function of the optimized module, without changing the module: the
# qjs.wasm it writes is the same with or without it. Its indices count the
# imported functions too; qjs.symbols leaves those out, and numbers the
# functions defined in the module like Wasmtime's guest profiler does in
# "<wasm function N>". ThinLTO renames the static functions it promotes to
# name.llvm.<hash>, a hash of the build directory's path, so the suffix is
# dropped: the same sources give the same qjs.symbols wherever they are built.
define build_wasm
	@echo "Configuring and building qjs..."
	rm -rf $(BUILD_DIR)
	cmake -S $(QJSWASM)/quickjs -B $(BUILD_DIR) $(CMAKE_FLAGS) $(1)
	cmake --build $(BUILD_DIR) --target qjswasm --parallel
	$(WASM_OPT) -O3 --enable-simd --strip-dwarf --strip-producers \
		--symbolmap=$(BUILD_DIR)/qjswasm.symbolmap $(BUILD_DIR)/qjswasm -o $(QJSWASM)/qjs.wasm
	imports=$$($(WASM_OPT) $(QJSWASM)/qjs.wasm --print | grep -c '^ (import .*(func') && { \
		echo "# qjs.wasm function names, written by make build: <index>:<name>, where <index> is the"; \
		echo "# index among the functions qjs.wasm defines, N in Wasmtime's guest profiler \"<wasm function N>\"."; \
		echo "# Wasmtime trap backtraces count the $$imports imported functions too: their N is <index>+$$imports."; \
		echo "# A function wasm-opt merged with identical ones has the name of one of them."; \
		awk -F: -v imports=$$imports 'NR > imports { print $$1 - imports ":" substr($$0, length($$1) + 2) }' \
			$(BUILD_DIR)/qjswasm.symbolmap | sed -E 's/\.llvm\.[0-9]+$$//'; \
	} > $(QJSWASM)/qjs.symbols
endef

build: libm
	$(call build_wasm,)

# The functions aot-compiled code imports, from the same wasi-libc as
# qjs.wasm: one page of memory, its data above an 8 KiB stack.
libm:
	$(WASI_SDK)/bin/clang --target=wasm32-wasip1 --sysroot=$(WASI_SDK)/share/wasi-sysroot \
		-O2 -nostartfiles -Wl,--no-entry -Wl,--stack-first -Wl,-z,stack-size=8192 \
		-Wl,--initial-memory=65536 -Wl,--max-memory=65536 -Wl,--strip-all \
		-o $(LIBM)/libm.wasm $(QJSWASM)/libm.c
	chmod 644 $(LIBM)/libm.wasm # the linker marks its output executable

build-debug:
	$(call build_wasm,-DQJS_DEBUG_RUNTIME_ADDRESS=ON)

# Rebuilds qjs.wasm, qjs.symbols and libm.wasm from source and fails if any
# differs from the committed file: the build is reproducible, so each must be
# exactly what the sources and toolchain produce. The committed modules are
# built with the Linux toolchain packages, which give the same bytes on amd64
# and arm64; the macOS packages of wasi-sdk ship differently built
# libraries, so on macOS use build-linux.
verify-wasm: build
	git diff --exit-code --stat -- $(QJSWASM)/qjs.wasm $(QJSWASM)/qjs.symbols $(LIBM)/libm.wasm

# Builds qjs.wasm in a Linux container, with the toolchain installed by
# scripts/install-wasm-toolchain.sh, like CI does. Run it on macOS before
# committing a change to the C sources. git config runs outside /src: in a
# git worktree, /src/.git points to a directory the container cannot see.
build-linux:
	docker run --rm -v "$(CURDIR)":/src -w /src golang:1.27 sh -c '\
		apt-get update -qq && apt-get install -y -qq cmake >/dev/null && \
		(cd / && git config --global --add safe.directory "*") && \
		scripts/install-wasm-toolchain.sh /tmp/toolchain && \
		make build WASI_SDK=/tmp/toolchain/wasi-sdk WASM_OPT=/tmp/toolchain/binaryen/bin/wasm-opt'

clean:
	rm -rf $(BUILD_DIR)

test:
	./scripts/test.sh

lint:
	golangci-lint run

# Runs the benchmark suite and regenerates docs/benchmarks.svg from the medians.
bench-svg:
	go -C benchmarks run ./cmd/gen-svg -run -out ../docs/benchmarks.svg
