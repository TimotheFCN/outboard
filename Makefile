# A client needs both programs side by side: its own, and the Mac's, which it
# uploads on first contact. Two different builds never share a version, because
# the Mac keeps one program per version (scripts/version.sh).
VERSION ?= $(shell scripts/version.sh)
GO      ?= go
BUILD    = CGO_ENABLED=0 $(GO) build -trimpath -ldflags '-s -w -X outboard/internal/proto.Version=$(VERSION)'
ARCH    ?= $(shell $(GO) env GOARCH)
DIR     ?= $(HOME)/.local/share/outboard

.PHONY: build install test

build:
	GOOS=linux GOARCH=$(ARCH) $(BUILD) -o dist/outboard ./cmd/outboard
	GOOS=darwin GOARCH=arm64 $(BUILD) -o dist/outboard-darwin-arm64 ./cmd/outboard

# On Linux, then `outboard setup` to bring the Mac to the same version.
install: build
	install -D -t $(DIR) dist/outboard dist/outboard-darwin-arm64
	mkdir -p $(HOME)/.local/bin && ln -sf $(DIR)/outboard $(HOME)/.local/bin/outboard

test:
	$(GO) vet ./... && GOOS=darwin GOARCH=arm64 $(GO) vet ./...
	$(GO) test ./...
