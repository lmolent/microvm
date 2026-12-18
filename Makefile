# microvm — lokálny build workflow
#
#   make            zbuilduje binárku ./microvm
#   make kernel     zbuilduje guest kernel   (VERSION=latest|6.12.60|... FRAGMENT=path)
#   make image      zbuilduje guest image    (TEMPLATE=debian|ubuntu|alpine VPN=none USER=guest)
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
VPN      ?= none
USER     ?= guest

.PHONY: all build install kernel image e2e test vet clean

all: build

## build: zbuilduje microvm binárku
build:
	$(GO) build -o $(BINARY) ./cmd/microvm

## install: build + install do ~/.local/bin
install: build
	@mkdir -p $(HOME)/.local/bin
	install -m 755 $(BINARY) $(HOME)/.local/bin/$(BINARY)
	@echo "installed $(HOME)/.local/bin/$(BINARY)"

## kernel: zbuilduje guest kernel do cache (VERSION=latest|6.12.60|... FRAGMENT=extra.cfg)
kernel:
	./scripts/build-kernel.sh $(VERSION) $(FRAGMENT)

## image: zbuilduje guest image do cache (TEMPLATE= VPN= USER=)
image:
	./scripts/build-image.sh $(TEMPLATE) $(VPN) $(USER) $(shell id -u) $(shell id -g)

## e2e: spustí end-to-end smoke test
e2e: build
	bash scripts/e2e.sh ./$(BINARY)

## test: go vet + go test
test: vet

vet:
	$(GO) vet ./...
	$(GO) test ./...

## clean: zmaze binárku
clean:
	rm -f $(BINARY)
