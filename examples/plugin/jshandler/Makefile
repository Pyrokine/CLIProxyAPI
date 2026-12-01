PLUGIN_NAME ?= jshandler
BUILD_DIR ?= .
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)
CGO_CFLAGS ?= $(shell go env CGO_CFLAGS)

ifeq ($(GOARCH),amd64)
GOAMD64 ?= v1
PLUGIN_GO_VARIANT = GOAMD64=$(GOAMD64)
PLUGIN_ARCH_CFLAGS ?= -march=x86-64
else ifeq ($(GOARCH),arm64)
GOARM64 ?= v8.0
PLUGIN_GO_VARIANT = GOARM64=$(GOARM64)
PLUGIN_ARCH_CFLAGS ?= -march=armv8-a
endif

EXT_linux = so
EXT_freebsd = so
EXT_darwin = dylib
EXT_windows = dll
PLUGIN_EXT = $(or $(EXT_$(GOOS)),so)
PLUGIN_OUTPUT ?= $(BUILD_DIR)/$(PLUGIN_NAME).$(PLUGIN_EXT)
PLUGIN_HEADER = $(basename $(PLUGIN_OUTPUT)).h

.PHONY: build clean

build:
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) $(PLUGIN_GO_VARIANT) \
		CGO_CFLAGS="$(strip $(PLUGIN_ARCH_CFLAGS) $(CGO_CFLAGS))" \
		go build -buildmode=c-shared -o "$(PLUGIN_OUTPUT)" .

clean:
	rm -f $(BUILD_DIR)/$(PLUGIN_NAME).so
	rm -f $(BUILD_DIR)/$(PLUGIN_NAME).dylib
	rm -f $(BUILD_DIR)/$(PLUGIN_NAME).dll
	rm -f $(PLUGIN_HEADER)
