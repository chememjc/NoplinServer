# Noplin Server build targets.
#
# A local Go toolchain lives in .toolchain/go (see README). If it exists it is
# used; otherwise the system `go` must satisfy go.mod (>= 1.26).

LOCAL_GO := $(CURDIR)/.toolchain/go/bin/go
GO := $(if $(wildcard $(LOCAL_GO)),$(LOCAL_GO),go)

.PHONY: build test race lint integration release clean test-pg test-mysql test-e2ee test-rsa test-jopitem test-export-js test-render docker-release docker-pin editor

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

# test-e2ee runs the browser E2EE crypto (internal/web/static/vendor/e2ee) under
# Node against real Joplin ciphertext (testdata/e2ee), asserting exact plaintext
# recovery and a full encrypt->decrypt round-trip. No-op (exit 0) without node.
test-e2ee:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping test-e2ee"; \
		exit 0; \
	fi
	node testdata/e2ee/conformance.mjs

# test-rsa runs the browser RSA/PPK crypto (internal/web/static/vendor/rsa plus
# the share-key additions in vendor/e2ee) under Node against node-rsa and
# @joplin/lib as oracles (testdata/rsa). Requires node + integration
# node_modules; no-op (exit 0) without node.
test-rsa:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping test-rsa"; \
		exit 0; \
	fi
	node testdata/rsa/conformance.mjs

# test-jopitem runs the jopItem builder oracle: it boots the real Joplin 3.6.2
# client (@joplin/lib) against in-memory SQLite and prints what
# BaseItem.unserialize returns for every testdata/serialized fixture. The Go
# test (internal/serial TestBuildJopItemOracleNode) consumes this and also runs
# as part of `make test`; this target invokes the harness directly for
# inspection. Prints "SKIP: ..." (exit 0) when @joplin/lib isn't installed.
test-jopitem:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping test-jopitem"; \
		exit 0; \
	fi
	node testdata/jopitem/oracle.mjs | head -c 2000; echo

# test-export-js runs the browser decrypted-JEX-export stack (the USTAR writer
# and DOM-free core in internal/web/static/vendor/tar, decrypting with
# vendor/e2ee) under Node: it builds an in-memory account fixture, packs a JEX
# archive with the same core the browser uses, and asserts it extracts with the
# system tar with byte-exact decrypted contents (testdata/export). Requires
# node + a system tar; no-op (exit 0) without node.
test-export-js:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping test-export-js"; \
		exit 0; \
	fi
	node testdata/export/conformance.mjs

# test-render runs the client markdown pipeline (static/render.js: marked +
# math placeholder extensions) under Node against the vendored marked build,
# asserting tokenizing/escaping/fence behavior. No-op (exit 0) without node.
test-render:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping test-render"; \
		exit 0; \
	fi
	node testdata/render/conformance.mjs

# editor rebuilds the vendored CodeMirror live-preview bundle from
# tools/noplin-editor (see internal/web/static/vendor/noplin-editor/BUILD.md).
# The committed bundle is authoritative; this target only matters when
# changing the editor source. No-op (exit 0) without node.
editor:
	@if ! command -v node >/dev/null 2>&1; then \
		echo "node not found; skipping editor build"; \
		exit 0; \
	fi
	cd tools/noplin-editor && npm ci --no-audit --no-fund && npm run build

release:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w" -o dist/noplin ./cmd/noplin

# Build docker images (distroless + alpine, amd64 + arm64) and save
# docker-load tarballs to docker/dist/. See DOCKER.md.
docker-release:
	./docker/build.sh

# Refresh the digest pins for the container base images in docker/Dockerfile.
# Base images are pinned by digest so a retagged upstream cannot silently
# change a release; this is the deliberate way to move those pins.
.PHONY: docker-pin
docker-pin:
	@set -e; \
	for pair in "GOLANG_IMAGE golang:1.26-alpine" \
	            "DISTROLESS_IMAGE gcr.io/distroless/static-debian12:nonroot" \
	            "ALPINE_IMAGE alpine:3.22"; do \
		arg=$${pair%% *}; ref=$${pair#* }; \
		digest=$$(docker buildx imagetools inspect "$$ref" --format '{{.Manifest.Digest}}'); \
		echo "$$arg -> $$ref@$$digest"; \
		sed -i "s|^ARG $$arg=.*|ARG $$arg=$$ref@$$digest|" docker/Dockerfile; \
	done; \
	grep '^ARG .*_IMAGE=' docker/Dockerfile

clean:
	rm -f noplin
	rm -rf dist

# test-pg / test-mysql run the store conformance suite (internal/store/...)
# against a throwaway docker container, then tear it down. Both are no-ops
# (exit 0) if docker isn't available, so `make test` style CI that doesn't
# have docker can still call these safely.
test-pg:
	@if ! command -v docker >/dev/null 2>&1; then \
		echo "docker not found; skipping test-pg"; \
		exit 0; \
	fi
	@set -e; \
	name="noplin-test-pg-$$$$"; \
	port=$$(( (RANDOM % 5000) + 15432 )); \
	echo "starting postgres:16 as $$name on port $$port..."; \
	docker run --rm -d --name "$$name" \
		-e POSTGRES_USER=noplin -e POSTGRES_PASSWORD=noplin -e POSTGRES_DB=noplin_test \
		-p "$$port:5432" postgres:16 >/dev/null; \
	trap "echo stopping $$name...; docker stop $$name >/dev/null 2>&1 || true" EXIT; \
	echo "waiting for postgres to accept connections..."; \
	ready=0; \
	for i in $$(seq 1 60); do \
		if docker exec "$$name" pg_isready -U noplin >/dev/null 2>&1; then ready=1; break; fi; \
		sleep 1; \
	done; \
	if [ "$$ready" != "1" ]; then echo "postgres did not become ready in time"; exit 1; fi; \
	NOPLIN_TEST_POSTGRES_DSN="postgres://noplin:noplin@127.0.0.1:$$port/noplin_test?sslmode=disable" \
		$(GO) test ./internal/store/... -run Conformance -count=1 -v; \
	NOPLIN_TEST_POSTGRES_DSN="postgres://noplin:noplin@127.0.0.1:$$port/noplin_test?sslmode=disable" \
		$(GO) test ./internal/db/ -run Copy -count=1 -v

test-mysql:
	@if ! command -v docker >/dev/null 2>&1; then \
		echo "docker not found; skipping test-mysql"; \
		exit 0; \
	fi
	@set -e; \
	name="noplin-test-mysql-$$$$"; \
	port=$$(( (RANDOM % 5000) + 13306 )); \
	echo "starting mariadb:11 as $$name on port $$port..."; \
	docker run --rm -d --name "$$name" \
		-e MYSQL_ROOT_PASSWORD=rootpw -e MYSQL_USER=noplin -e MYSQL_PASSWORD=noplin -e MYSQL_DATABASE=noplin_test \
		-p "$$port:3306" mariadb:11 >/dev/null; \
	trap "echo stopping $$name...; docker stop $$name >/dev/null 2>&1 || true" EXIT; \
	echo "waiting for mysql to accept connections..."; \
	ready=0; \
	for i in $$(seq 1 60); do \
		if docker exec "$$name" healthcheck.sh --connect >/dev/null 2>&1; then ready=1; break; fi; \
		sleep 1; \
	done; \
	if [ "$$ready" != "1" ]; then echo "mysql did not become ready in time"; exit 1; fi; \
	NOPLIN_TEST_MYSQL_DSN="noplin:noplin@tcp(127.0.0.1:$$port)/noplin_test?parseTime=false&collation=utf8mb4_bin" \
		$(GO) test ./internal/store/... -run Conformance -count=1 -v; \
	NOPLIN_TEST_MYSQL_DSN="noplin:noplin@tcp(127.0.0.1:$$port)/noplin_test?parseTime=false&collation=utf8mb4_bin" \
		$(GO) test ./internal/db/ -run Copy -count=1 -v
