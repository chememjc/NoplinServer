# Noplin Server build targets.
#
# A local Go toolchain lives in .toolchain/go (see README). If it exists it is
# used; otherwise the system `go` must satisfy go.mod (>= 1.26).

LOCAL_GO := $(CURDIR)/.toolchain/go/bin/go
GO := $(if $(wildcard $(LOCAL_GO)),$(LOCAL_GO),go)

.PHONY: build test race lint integration release clean

build:
	CGO_ENABLED=0 $(GO) build -o noplin ./cmd/noplin

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

lint:
	$(GO) vet ./...
	gofmt -l cmd internal integration | tee /dev/stderr | test -z "$$(cat)"

# Integration tests drive the official joplin CLI (npm-installed under
# integration/) against a throwaway Noplin instance. Requires node/npm.
integration:
	cd integration && npm install --no-audit --no-fund
	$(GO) test -tags integration -count=1 -timeout 20m ./integration/...

release:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w" -o dist/noplin ./cmd/noplin

clean:
	rm -f noplin
	rm -rf dist
