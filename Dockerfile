# file: Dockerfile
# guid: audiobook-organizer-dockerfile-production

# Multi-stage production Dockerfile for audiobook-organizer
# Builds React frontend, embeds it into a statically-linked Go binary with
# CGO enabled (for SQLite FTS5 support), produces a minimal container.

# Stage 1: Build frontend
# SHA pinned 2026-06-23 (node:26-alpine manifest-list). Refresh with:
#   docker buildx imagetools inspect node:26-alpine --format '{{.Manifest.Digest}}'
FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS frontend-deps

WORKDIR /build/web

# The one web-dependency entry point (platform-core 07 §7.3.2). The script finds
# its repo root two levels above itself, so it sits at /build/scripts/ci/ and this
# stage's WORKDIR is /build/web. prefer-offline is the old flag, now through npm's
# own environment so the script needs no flag plumbing.
#
# The four steps of 07 §7.3.2 "Docker frontend stage, in order", with the first
# three run by the entry point in one RUN: core/web (manifests and sources, since
# web/'s file: dependency points at the dist/ the ordered build writes; .dockerignore
# keeps the host's node_modules and dist/ out) and web/'s manifests are copied, then
# `build_web.sh deps` runs npm ci in core/web, builds @mediacore/api-client, ui-kit and shell, and runs
# npm ci in web/. A change under web/src never reaches this layer.
COPY scripts/ci/build_web.sh scripts/ci/ensure_core_web.sh ../scripts/ci/
COPY core/web/ ../core/web/
COPY web/package*.json ./
RUN npm_config_prefer_offline=true sh ../scripts/ci/build_web.sh deps

FROM frontend-deps AS frontend-builder
# Step 4. The optional UI build ID (07 §7.6.3): the context has no .git to derive
# one from, so a release passes --build-arg BUILD_ID=...; empty or unset falls
# through to the timestamp rule of the mediacore vite preset. Only this stage declares it.
ARG BUILD_ID=
COPY web/ ./
RUN npm run build

# Stage 2: Build Go application with embedded frontend
# Uses native platform (no cross-compile) so CGO works without cross-toolchain.
# SHA pinned 2026-12-16 (golang:1.27.5-alpine manifest-list). Keep in step with
# the Makefile's GOTOOLCHAIN pin.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go-toolchain

WORKDIR /build

RUN apk add --no-cache git gcc g++ musl-dev sqlite-dev ca-certificates tzdata \
    cmake make curl zlib-dev zlib-static

# Build TagLib static libraries for native CGO bindings
RUN set -ex \
    && mkdir -p /tmp/taglib-build/install/lib /tmp/taglib-build/install/include \
    && cd /tmp/taglib-build \
    # utfcpp (header-only taglib dependency)
    && curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors -o utfcpp.tar.gz https://github.com/nemtrif/utfcpp/archive/refs/tags/v4.0.6.tar.gz && echo "6920a6a5d6a04b9a89b2a89af7132f8acefd46e0c2a7b190350539e9213816c0  utfcpp.tar.gz" | sha256sum -c - && tar xzf utfcpp.tar.gz \
    # taglib (uses system zlib from apk)
    && curl -fsSL --retry 5 --retry-delay 2 --retry-all-errors -o taglib.tar.gz https://github.com/taglib/taglib/releases/download/v2.0.2/taglib-2.0.2.tar.gz && echo "0de288d7fe34ba133199fd8512f19cc1100196826eafcb67a33b224ec3a59737  taglib.tar.gz" | sha256sum -c - && tar xzf taglib.tar.gz \
    && mkdir -p build && cd build \
    && cmake ../taglib-2.0.2 \
         -DCMAKE_INSTALL_PREFIX=/tmp/taglib-build/install \
         -DBUILD_SHARED_LIBS=OFF -DBUILD_EXAMPLES=OFF -DBUILD_TESTING=OFF \
         -DWITH_ZLIB=ON \
         -Dutf8cpp_INCLUDE_DIR=/tmp/taglib-build/utfcpp-4.0.6/source \
         -DCMAKE_C_FLAGS="-fPIC" -DCMAKE_CXX_FLAGS="-fPIC" \
         >/dev/null 2>&1 \
    && make -j$(nproc) >/dev/null 2>&1 \
    && make install >/dev/null 2>&1 \
    && rm -f /tmp/taglib-build/utfcpp.tar.gz /tmp/taglib-build/taglib.tar.gz

FROM go-toolchain AS go-builder
COPY go.mod go.sum ./
COPY core/go.mod core/go.sum ./core/
COPY third_party/go-immutable-radix/go.mod third_party/go-immutable-radix/go.sum ./third_party/go-immutable-radix/
COPY third_party/dhowden-tag/go.mod ./third_party/dhowden-tag/
RUN for i in 1 2 3 4; do go mod download && break; [ "$i" = 4 ] && { echo "go mod download failed after 4 attempts" >&2; exit 1; }; sleep $((i*5)); done && go mod verify

COPY . .

# Install TagLib static libs into vendored location
RUN mkdir -p third_party/taglib/lib third_party/taglib/include \
    && cp /tmp/taglib-build/install/lib/libtag.a third_party/taglib/lib/ \
    && cp /tmp/taglib-build/install/lib/libtag_c.a third_party/taglib/lib/ \
    && cp /usr/lib/libz.a third_party/taglib/lib/ \
    && cp /tmp/taglib-build/install/include/taglib/*.h third_party/taglib/include/ \
    && rm -rf /tmp/taglib-build

# Copy built frontend into web/dist so go:embed picks it up
COPY --from=frontend-builder /build/web/dist ./web/dist

# Accept version from build arg (since .git is excluded via .dockerignore)
ARG APP_VERSION=dev
ARG APP_COMMIT=unknown

# Build statically-linked binary with CGO (for FTS5 + native TagLib) and embedded frontend.
# The cache mount shares compiled packages with Dockerfile.build-cgo's build on the same
# builder and keeps them out of the image's layers.
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=1 go build \
    -tags "embed_frontend fts5 native_taglib" \
    -ldflags="-s -w -linkmode external -extldflags '-static' -X main.version=${APP_VERSION} -X github.com/falkcorp/audiobook-organizer/cmd.releaseCommit=${APP_COMMIT} -X github.com/falkcorp/audiobook-organizer/cmd.buildDate=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -o audiobook-organizer \
    .

# Stage 3: Minimal runtime image (scratch-compatible since binary is static)
# SHA pinned 2026-06-23 (alpine:3.24 manifest-list).
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS runtime-base

RUN apk add --no-cache ca-certificates tzdata ffmpeg \
    && addgroup -g 1000 audiobook \
    && adduser -D -u 1000 -G audiobook audiobook

# CI builds this stage alone and exports its layers to the Actions cache
# (docker-image.yml). It names every stage whose result rarely changes. The stages
# that copy the source tree stay out: their layers change with every commit, so
# caching them never helps and pushes the Go test caches out of the 10 GB.
FROM scratch AS ci-cache
COPY --from=frontend-deps /build/web/package.json /frontend
COPY --from=go-toolchain /etc/alpine-release /toolchain
COPY --from=runtime-base /etc/alpine-release /runtime

FROM runtime-base

WORKDIR /app

COPY --from=go-builder --chown=audiobook:audiobook /build/audiobook-organizer /app/

# Default data directory
RUN mkdir -p /data && chown audiobook:audiobook /data
VOLUME /data

USER audiobook

EXPOSE 8484

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:8484/health || exit 1

ENTRYPOINT ["/app/audiobook-organizer"]
CMD ["serve", "--host", "0.0.0.0", "--db", "/data/audiobooks.pebble"]
