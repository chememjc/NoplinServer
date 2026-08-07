#!/usr/bin/env bash
# Build Noplin container images (distroless + alpine variants, amd64 + arm64)
# and save each as a gzipped docker-load tarball under docker/dist/.
#
# Usage (from anywhere):
#   ./docker/build.sh                 # full matrix
#   VARIANTS=distroless ARCHES=amd64 ./docker/build.sh   # subset
#   VERSION=1.2.3 ./docker/build.sh   # override the git-derived version
#
# Cross-arch builds need no QEMU: the compile stage runs on the build host's
# architecture (Go cross-compiles) and the final stages have no RUN steps.
# Each arch is built with --load and then `docker save`d; the native arch is
# built LAST so the tags left in the local daemon are runnable here and
# `docker compose up` works immediately.
#
# IMPORTANT: every arch's tarball carries the SAME tags (noplin:<ver>,
# noplin:latest, ...-alpine). On the target machine load ONLY the tarball
# matching its architecture — loading a second arch would overwrite the tags
# with images the machine cannot run (exec format error).

set -euo pipefail
cd "$(dirname "$0")/.."

# Version stamp: prefer explicit VERSION=; otherwise read the default from
# cmd/noplin/main.go (same value a plain `go build` embeds — the release
# source of truth). Fall back to git describe only if that parse fails, then
# to v0.0.0. Relying on git tags alone is wrong when a release commit bumps
# main.version before (or without) a matching tag.
if [ -z "${VERSION:-}" ]; then
    VERSION="$(sed -n 's/^var version = "\([^"]*\)"/\1/p' cmd/noplin/main.go | head -n1)"
    if [ -z "$VERSION" ]; then
        raw="$(git describe --tags --always --dirty 2>/dev/null || true)"
        if [ -n "$raw" ]; then
            case "$raw" in
                *.*) VERSION="$raw" ;;
                *)   VERSION="v0.0.0-g${raw}" ;;
            esac
        else
            VERSION="v0.0.0"
        fi
    fi
fi

# Refuse to stamp a release from a dirty working tree. A "-dirty" tarball
# cannot be traced back to a commit, so nobody can tell later what is actually
# running in production or reproduce it. Override deliberately for local
# experiments with ALLOW_DIRTY=1.
if [ "${ALLOW_DIRTY:-0}" != "1" ] && [ -n "$(git status --porcelain 2>/dev/null)" ]; then
    echo "error: working tree is dirty; refusing to build a release image." >&2
    echo "       commit your changes, or set ALLOW_DIRTY=1 for a throwaway build." >&2
    git status --short >&2
    exit 1
fi

VARIANTS="${VARIANTS:-distroless alpine}"
ARCHES="${ARCHES:-amd64 arm64}"
NATIVE_ARCH="$(docker version --format '{{.Server.Arch}}')"

# Reorder so the native arch (if selected) is built last.
ordered=""
for arch in $ARCHES; do
    [ "$arch" = "$NATIVE_ARCH" ] || ordered="$ordered $arch"
done
for arch in $ARCHES; do
    [ "$arch" = "$NATIVE_ARCH" ] && ordered="$ordered $arch"
done
ARCHES="$ordered"

mkdir -p docker/dist

echo "==> building noplin ${VERSION} (variants: ${VARIANTS}; arches:${ARCHES})"

for variant in $VARIANTS; do
    case "$variant" in
        distroless) tags=("noplin:${VERSION}" noplin:latest) ;;
        alpine)     tags=("noplin:${VERSION}-alpine" noplin:latest-alpine) ;;
        *) echo "unknown variant: $variant" >&2; exit 1 ;;
    esac
    for arch in $ARCHES; do
        out="docker/dist/noplin-${VERSION}-${variant}-${arch}.tar"
        echo "==> ${variant}/${arch} -> ${out}.gz"
        docker buildx build \
            --platform "linux/${arch}" \
            --target "$variant" \
            --build-arg VERSION="$VERSION" \
            -f docker/Dockerfile \
            "${tags[@]/#/--tag=}" \
            --load \
            .
        docker save -o "$out" "${tags[@]}"
        gzip -f "$out"
    done
done

echo
echo "==> tarballs in docker/dist/:"
ls -lh docker/dist/noplin-"${VERSION}"-*.tar.gz
echo
echo "==> local daemon now holds the ${NATIVE_ARCH} images:"
docker images --format '    {{.Repository}}:{{.Tag}}  {{.Size}}' noplin
echo "==> to install on a server: scp one tarball over, then:"
echo "        docker load -i noplin-${VERSION}-<variant>-<arch>.tar.gz"
echo "    (load only the arch matching the server — see DOCKER.md)"
