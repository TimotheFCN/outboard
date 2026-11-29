# Dirty trees get a hash of the Go sources: the Mac keeps one binary per
# version, so two different dirty builds must never share a version string.
VERSION ?= $(shell scripts/version.sh)
LDFLAGS := -s -w -X outboard/internal/proto.Version=$(VERSION)
GO      ?= go
export CGO_ENABLED=0

.PHONY: build dist test e2e clean-dist

build:
	$(GO) build -ldflags '$(LDFLAGS)' -o bin/outboard ./cmd/outboard

# A Linux release directory holds both binaries: the client auto-installs
# outboard-darwin-arm64 on the Mac under bin/$(VERSION)/ on first contact.
dist:
	GOOS=linux  GOARCH=amd64 $(GO) build -ldflags '$(LDFLAGS)' -o dist/linux-amd64/outboard ./cmd/outboard
	GOOS=linux  GOARCH=arm64 $(GO) build -ldflags '$(LDFLAGS)' -o dist/linux-arm64/outboard ./cmd/outboard
	GOOS=darwin GOARCH=arm64 $(GO) build -ldflags '$(LDFLAGS)' -o dist/darwin-arm64/outboard ./cmd/outboard
	cp dist/darwin-arm64/outboard dist/linux-amd64/outboard-darwin-arm64
	cp dist/darwin-arm64/outboard dist/linux-arm64/outboard-darwin-arm64

test:
	$(GO) vet ./...
	$(GO) test ./...

# Real Mac side through the local transport, isolated OUTBOARD_HOME (macOS only).
e2e:
	scripts/e2e-local.sh
