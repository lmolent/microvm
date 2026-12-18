# microvm — lokálny build workflow
#
#   make            zbuilduje binárku ./microvm
#   make kernel     zbuilduje guest kernel   (VERSION=latest|6.12.60|...)
#   make image      zbuilduje guest image    (TEMPLATE=debian|ubuntu|alpine)
#   make e2e        end-to-end smoke test
#   make test       go vet + go test
#   make install    build + install do ~/.local/bin
#   make clean      zmaze binárku
#
# Vlastný LTS kernel:  make kernel VERSION=6.12.60

BINARY   := microvm
GO       ?= go
VERSION  ?= latest
TEMPLATE ?= debian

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

## kernel: zbuilduje guest kernel (VERSION=latest|6.12.60|...)
kernel: build
	./$(BINARY) kernel build --version $(VERSION)

## image: zbuilduje guest image (TEMPLATE=debian|ubuntu|alpine)
image: build
	./$(BINARY) image build --template $(TEMPLATE)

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
