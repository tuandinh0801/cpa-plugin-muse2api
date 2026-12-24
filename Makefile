UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
	EXT := dylib
else
	EXT := so
endif

PLUGIN_NAME := muse2api
DIST_DIR := dist
NATIVE_LIB := $(DIST_DIR)/$(PLUGIN_NAME).$(EXT)
LINUX_LIB := $(DIST_DIR)/$(PLUGIN_NAME)-linux-amd64.so

.PHONY: all test vet build build-linux-amd64 smoke clean

all: test build

vet:
	go vet ./...

test:
	go test -race -v ./...

build:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=1 go build -buildmode=c-shared -o $(NATIVE_LIB) .

build-linux-amd64:
	@mkdir -p $(DIST_DIR)
	docker run --rm --platform linux/amd64 \
		-v "$(CURDIR):/src" -w /src \
		-e CGO_ENABLED=1 -e GOOS=linux -e GOARCH=amd64 \
		golang:1.26-bookworm \
		go build -buildmode=c-shared -o $(LINUX_LIB) .

smoke: build
	python3 test/abi_smoke.py $(NATIVE_LIB)

clean:
	rm -rf $(DIST_DIR)
