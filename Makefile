# microvm — lokálny build workflow
#
#   make            zbuilduje binárku ./microvm
#   make kernel     zbuilduje guest kernel   (VERSION=latest|6.12.60|... FRAGMENT=path)
#   make image      zbuilduje guest image    (TEMPLATE=debian|ubuntu|alpine USER=guest)
#   make e2e        end-to-end smoke test
#   make test       go vet + go test
#   make install    build + install do ~/.local/bin
#   make clean      zmaze binárku
#
# Build kernelu/image robia scripts/*.sh (mimo Go binárky). microvm ich
# nevolá — binárka len nájde/prevzie hotové artefakty z cache (alebo ich
# stiahne z URL v configu). Vlastný LTS kernel:  make kernel VERSION=6.12.60
#
# Artefakty MIMO microvm: viz README (build) a `microvm --help`.

BINARY   := microvm
GO       ?= go
VERSION  ?= latest
FRAGMENT ?=
TEMPLATE ?= debian
# GUEST_USER (not USER): the environment's USER would leak in and `?=` would
# not override it, building the image under the host user instead of "guest".
GUEST_USER ?= guest

.PHONY: all build microvm-gateway-proxy install uninstall kernel kernel-gui image image-gui e2e test vet clean

all: build

## build: zbuilduje microvm binárku (reproducible: no build path or VCS
## stamps; same source + toolchain => same binary). The version is
## injected from the newest git tag (release builds get their tag
## version; untagged trees fall back to 0.1.0).
BIN_VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --abbrev=0 2>/dev/null | sed 's/^v//')
build: microvm-gateway-proxy
	$(GO) build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$(BIN_VERSION)" -o $(BINARY) ./cmd/microvm

## microvm-gateway-proxy: small static binary staged into gateway guests
## (stdlib only; CGO off so it runs on glibc and musl bases alike).
microvm-gateway-proxy:
	CGO_ENABLED=0 $(GO) build -trimpath -buildvcs=false -ldflags "-s -w" -o microvm-gateway-proxy ./cmd/microvm-gateway-proxy

## install: build + install do ~/.local/bin (microvm-gateway-proxy too:
## gateway VMs stage it from next to the microvm binary at start)
install: build
	@mkdir -p $(HOME)/.local/bin
	install -m 755 $(BINARY) $(HOME)/.local/bin/$(BINARY)
	install -m 755 microvm-gateway-proxy $(HOME)/.local/bin/microvm-gateway-proxy
	@echo "installed $(HOME)/.local/bin/$(BINARY) and microvm-gateway-proxy"

## uninstall: odstráni inštalované binárky z ~/.local/bin
uninstall:
	rm -f $(HOME)/.local/bin/$(BINARY) $(HOME)/.local/bin/microvm-gateway-proxy
	@echo "uninstalled $(HOME)/.local/bin/$(BINARY) and microvm-gateway-proxy"

## kernel: zbuilduje guest kernel do cache (VERSION=latest|6.12.60|... FRAGMENT=extra.cfg)
kernel:
	./scripts/build-kernel.sh $(VERSION) $(FRAGMENT)

## kernel-gui: zbuilduje GUI guest kernel (virtio-gpu + HDA sound) do cache
kernel-gui:
	./scripts/build-kernel.sh $(VERSION) internal/kernel/kernel-gui.fragment

## image: zbuilduje guest image do cache (TEMPLATE= GUEST_USER=; VPN je vrstva)
image:
	./scripts/build-image.sh $(TEMPLATE) $(GUEST_USER) $(shell id -u) $(shell id -g)

## image-gui: zbuilduje GUI image variantu (GUI balíky, väčší disk) do cache
image-gui:
	GUI=1 ./scripts/build-image.sh $(TEMPLATE) $(GUEST_USER) $(shell id -u) $(shell id -g)

## e2e: spustí end-to-end smoke test
e2e: build
	bash scripts/e2e.sh ./$(BINARY)

## test: go vet + go test
test: vet

vet:
	$(GO) vet ./...
	$(GO) test ./...

## clean: zmaze binárky
clean:
	rm -f $(BINARY) microvm-gateway-proxy
