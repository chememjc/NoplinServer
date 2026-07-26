# syntax=docker/dockerfile:1
#
# Noplin Server container image. Two final stages, selected with --target:
#
#   distroless  (default tags noplin:<ver>, noplin:latest)
#               gcr.io/distroless/static — no shell, smallest attack surface.
#   alpine      (tags noplin:<ver>-alpine, noplin:latest-alpine)
#               busybox shell available for `docker exec ... sh` debugging.
#
# Built by docker/build.sh (or `make docker-release`); see DOCKER.md at the
# repo root.
# Cross-compiles via Go (CGO is disabled and both final stages contain no RUN
# instructions), so arm64 images build on amd64 without QEMU.

# Base images are pinned by digest, not tag. A floating tag means the shipped
# binary can change without any commit here — a retagged or compromised
# upstream silently becomes part of the release, and builds are not
# reproducible. Refresh deliberately with `make docker-pin` (see DOCKER.md).
ARG GOLANG_IMAGE=golang:1.26-alpine@sha256:0178a641fbb4858c5f1b48e34bdaabe0350a330a1b1149aabd498d0699ff5fb2
ARG DISTROLESS_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:f5b485ea962d9bd1186b2f6b3a061191539b905b82ec395de78cbfae51f20e35
ARG ALPINE_IMAGE=alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce

FROM --platform=$BUILDPLATFORM ${GOLANG_IMAGE} AS build

# tzdata here only as the zoneinfo source COPY'd into the alpine stage
# (distroless/static already ships zoneinfo and CA certificates).
RUN apk add --no-cache tzdata

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

ARG TARGETOS TARGETARCH VERSION=0.1.0-dev

# Mirrors `make release` (-trimpath -s -w) plus the version stamp.
# noplin-healthcheck is the shell-less HEALTHCHECK probe (docker/healthcheck).
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
      go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
      -o /out/noplin ./cmd/noplin && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
      go build -trimpath -ldflags "-s -w" \
      -o /out/noplin-healthcheck ./docker/healthcheck


FROM ${DISTROLESS_IMAGE} AS distroless

COPY --from=build /out/ /usr/local/bin/

# The image must listen beyond loopback for the port mapping to work; TLS is
# the reverse proxy's job on the host. /data is the compose volume mount.
ENV NOPLIN_LISTEN=0.0.0.0:22300 \
    NOPLIN_DATA_DIR=/data

EXPOSE 22300

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/noplin-healthcheck"]

ENTRYPOINT ["/usr/local/bin/noplin"]
CMD ["serve"]


FROM ${ALPINE_IMAGE} AS alpine

COPY --from=build /out/ /usr/local/bin/
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo

# Same uid:gid as distroless's "nonroot"; numeric so runtimes can verify
# non-root without a passwd lookup.
USER 65532:65532

ENV NOPLIN_LISTEN=0.0.0.0:22300 \
    NOPLIN_DATA_DIR=/data

EXPOSE 22300

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/noplin-healthcheck"]

ENTRYPOINT ["/usr/local/bin/noplin"]
CMD ["serve"]
