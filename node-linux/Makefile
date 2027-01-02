# SPDX-License-Identifier: Apache-2.0
VERSION ?= 0.1.0
LDFLAGS := -s -w -X main.Version=$(VERSION)
GO      ?= go

.PHONY: all test vet amd64 arm64 darwin-amd64 darwin-arm64 static clean

all: amd64 arm64

# CGO-free builds; the TFLite C library is loaded at run time (dlopen via purego), so the binary needs glibc's
# dynamic loader but no other shared library.
amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-linux-amd64 ./cmd/kinherd-node
arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-linux-arm64 ./cmd/kinherd-node

# the Mac: chat models through llama-server, no TFLite. Go signs the arm64 file ad hoc when it links it, as macOS asks.
darwin-amd64:
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-darwin-amd64 ./cmd/kinherd-node
darwin-arm64:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-darwin-arm64 ./cmd/kinherd-node

# fully static, probe/pairing only (no inference runtime), e.g. for musl systems
static:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -tags nolitert -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-linux-amd64-static ./cmd/kinherd-node
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -tags nolitert -trimpath -ldflags '$(LDFLAGS)' -o dist/kinherd-node-linux-arm64-static ./cmd/kinherd-node

test:
	$(GO) test ./...
vet:
	$(GO) vet ./... && GOOS=linux CGO_ENABLED=0 $(GO) vet ./...

clean:
	rm -f dist/kinherd-node-linux-* dist/kinherd-node-darwin-*
