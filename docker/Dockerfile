# Pin the engine image once, before any stage uses it as a named source.
ARG M4B_MERGE_IMAGE=ghcr.io/djdembeck/m4b-merge:v2.6.0@sha256:f43e2fbbde23cc4687ee12e4380178b0998e01161943c752bcb5105d0d576cec

# Stage 0: Build SvelteKit frontend
FROM oven/bun:1@sha256:01967713f1169462f5d7a800801b3371a1061262bb44b9425a9049cee5d8eed8 AS frontend
WORKDIR /app/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bun run build

# Stage 1: Build Go backend with embedded frontend
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
RUN apk add --no-cache git
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /app/web/build webfs/build/
ARG VERSION=dev
RUN VERSION="${VERSION#v}" && CGO_ENABLED=0 go build -tags webui -ldflags="-s -w -X github.com/bragibooks/bragibooks/internal/version.Version=${VERSION}" -o bragibooks ./cmd/bragibooks


FROM ${M4B_MERGE_IMAGE} AS engine

# Stage 2: Runtime
FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p /config /input /output /usr/local/share/bragibooks/licenses
WORKDIR /app
COPY --from=builder /build/bragibooks /usr/local/bin/
# The engine image owns the schema/resolver contract and the pinned static
# FFmpeg/FFprobe binaries. The release process publishes this immutable tag
# before building the application image.
COPY --from=engine /usr/local/bin/m4b-merge /usr/local/bin/m4b-merge
COPY --from=engine /usr/local/bin/ffmpeg /usr/local/bin/ffmpeg
COPY --from=engine /usr/local/bin/ffprobe /usr/local/bin/ffprobe
COPY --from=engine /usr/local/share/bragibooks/LICENSE /usr/local/share/bragibooks/LICENSE
COPY --from=engine /usr/local/share/bragibooks/licenses/ /usr/local/share/bragibooks/licenses/
RUN /usr/local/bin/ffmpeg -hide_banner -encoders 2>/dev/null | grep -q libfdk_xhe_aac && \
    /usr/local/bin/m4b-merge --capabilities >/dev/null
COPY docker/entrypoint.sh /usr/local/bin/bragibooks-entrypoint
RUN chmod 0755 /usr/local/bin/bragibooks-entrypoint
# The image runs as root by default (matching the legacy image); the
# entrypoint chowns the runtime directories and drops to UID/GID (legacy
# variable names, defaults 99/100; PUID/PGID accepted as aliases) so
# host-mounted volumes keep working on upgrade. The built-in default
# database path is relative to WORKDIR and would fatal at startup, so
# pin it to the /config volume. Compose files and operator env vars
# keep overriding these.
ENV DATABASE_PATH=/config/bragibooks.db
EXPOSE 8000
VOLUME ["/config", "/input", "/output"]
ARG VERSION=dev
ARG GIT_COMMIT=unknown
LABEL org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${GIT_COMMIT}"
ENTRYPOINT ["/usr/local/bin/bragibooks-entrypoint"]