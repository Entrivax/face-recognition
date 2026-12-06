# recogn — build helpers.
# The sandbox/environment needs the Go caches to live inside the workspace,
# so we export them for every go invocation.

export GOPATH     := $(CURDIR)/.gopath
export GOMODCACHE := $(CURDIR)/.gomodcache
export GOCACHE    := $(CURDIR)/.gocache
export GOFLAGS    := -mod=mod
export GOPROXY    := off
export CGO_ENABLED := 1

BINARY  := recogn
ORT_DIR := third_party/onnxruntime
ORT_VER := 1.23.2

# ORT comes from the NuGet CPU package (the GitHub release archives are no
# longer reachable). One nupkg covers both targets: headers under
# build/native/include, native libraries under runtimes/<os>-<arch>/native.
# Override with `make ort ORT_URL=...` if the default is unreachable.
ORT_PKG := microsoft.ml.onnxruntime.$(ORT_VER).nupkg
ORT_URL ?= https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/$(ORT_VER)/$(ORT_PKG)

# --- Windows (cross-compile) ORT --------------------------------------------
ORT_WIN_DIR := third_party/onnxruntime-win
WIN_BINARY  := recogn.exe
WIN_CC      := x86_64-w64-mingw32-gcc

# CGO include path for the ONNX Runtime C API. The shared library is NOT
# linked at build time anymore — it is embedded into the executable and
# loaded at runtime via dlopen/LoadLibrary (see internal/onnxrt/embed.go).
# -ldl covers dlopen on glibc < 2.34.
export CGO_CFLAGS  := -I$(CURDIR)/$(ORT_DIR)/include
export CGO_LDFLAGS := -ldl

.PHONY: all build build-windows test test-race vet enroll serve clean models ort ort-win ui dataset-test

all: build

# Build the web UI (Preact + TypeScript via Vite) into internal/web/dist,
# which the Go binary embeds. Needs Node >= 20; skipped when node_modules
# is already populated the same way `ort` is skipped once fetched.
ui:
	@if [ ! -d web/node_modules ]; then \
	  echo "Installing web UI dependencies..."; \
	  npm --prefix web ci; \
	fi
	npm --prefix web run build

# The CGO backend needs the ONNX Runtime C library present first.
build: ort ui
	go build -o $(BINARY) .

# Cross-compile a Windows binary (recogn.exe). Requires mingw-w64:
#   Debian/Ubuntu : sudo apt install gcc-mingw-w64-x86-64
#   Fedora        : sudo dnf install mingw64-gcc
#   macOS (brew)  : brew install mingw-w64
build-windows: ort-win ui
	GOOS=windows GOARCH=amd64 \
	CC=$(WIN_CC) \
	CGO_CFLAGS="-I$(CURDIR)/$(ORT_WIN_DIR)/include" \
	CGO_LDFLAGS="" \
	go build -o $(WIN_BINARY) .

# Fetch the Windows ONNX Runtime C library + headers (for cross-compilation).
ort-win:
	@if [ ! -f $(ORT_WIN_DIR)/lib/onnxruntime.dll ]; then \
	  echo "Downloading ONNX Runtime C $(ORT_VER) (NuGet) for Windows..."; \
	  mkdir -p $(ORT_WIN_DIR)/include $(ORT_WIN_DIR)/lib tmp/nupkg; \
	  curl -fSL -o tmp/$(ORT_PKG) $(ORT_URL); \
	  unzip -oq tmp/$(ORT_PKG) -d tmp/nupkg; \
	  cp tmp/nupkg/build/native/include/*.h $(ORT_WIN_DIR)/include/; \
	  cp tmp/nupkg/runtimes/win-x64/native/*.dll $(ORT_WIN_DIR)/lib/; \
	  rm -rf tmp; \
	  echo "Windows ORT C ready in $(ORT_WIN_DIR)"; \
	fi

test: ort
	go test ./...

# Test suite under the race detector — the concurrency gate's thread-safety
# gate (TestConcurrentRunParity) and the parallel scans only mean anything
# with the race detector on, so run this after changing anything parallel.
test-race: ort
	go test -race ./...

vet:
	go vet ./...

# Fetch the ONNX Runtime C library + headers (for the CGO backend).
ort:
	@if [ ! -f $(ORT_DIR)/lib/libonnxruntime.so ]; then \
	  echo "Downloading ONNX Runtime C $(ORT_VER) (NuGet)..."; \
	  mkdir -p $(ORT_DIR)/include $(ORT_DIR)/lib tmp/nupkg; \
	  curl -fSL -o tmp/$(ORT_PKG) $(ORT_URL); \
	  unzip -oq tmp/$(ORT_PKG) -d tmp/nupkg; \
	  cp tmp/nupkg/build/native/include/*.h $(ORT_DIR)/include/; \
	  cp tmp/nupkg/runtimes/linux-x64/native/libonnxruntime.so $(ORT_DIR)/lib/; \
	  cp tmp/nupkg/runtimes/linux-x64/native/libonnxruntime_providers_shared.so $(ORT_DIR)/lib/; \
	  rm -rf tmp; \
	  echo "ORT C ready in $(ORT_DIR)"; \
	fi

# Dataset regression gate: CGO pipeline correctness over people/.
dataset-test: ort
	./scripts/dataset-test.sh

# Build, then enroll a dataset repository into data/faces.db. Datasets are
# per-repository now, so REPO (a repo name or id) is required:
#   make enroll REPO="My people"
# Create repositories from the admin UI, or wrap the legacy flat people/
# layout into one first: ./$(BINARY) repo import --name "My people".
enroll: build
	@if [ -z "$(REPO)" ]; then \
	  echo "make enroll: REPO is required (name or id of the repository to enroll)"; \
	  echo "  usage: make enroll REPO=\"My people\""; \
	  exit 2; \
	fi
	./$(BINARY) enroll --repo "$(REPO)"

# Build, then start the API + web UI on :8080.
serve: build
	./$(BINARY) serve --addr :8080

# Download the SCRFD + ArcFace ONNX models into ./models (first run only).
models:
	@mkdir -p models tmp
	@echo "Downloading insightface buffalo_l pack (~289 MB)..."
	@curl -L -o tmp/buffalo_l.zip \
	  https://github.com/deepinsight/insightface/releases/download/v0.7/buffalo_l.zip
	@unzip -o tmp/buffalo_l.zip det_10g.onnx w600k_r50.onnx -d models
	@rm -rf tmp
	@echo "Models ready in ./models"

clean:
	rm -f $(BINARY) $(WIN_BINARY)
	rm -rf .gocache dist web/node_modules
