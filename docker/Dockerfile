# Stage 0: Build SvelteKit frontend
FROM oven/bun:1@sha256:3aa040e5445efa09d75bb428a64ba50db13e2b3ac9b6b0c7f145615f62b2ee18 AS frontend
WORKDIR /app/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bun run build

# Stage 1: Build Go backend with embedded frontend
FROM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS builder
RUN apk add --no-cache git
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /app/web/build webfs/build/
ARG VERSION=dev
RUN VERSION="${VERSION#v}" && CGO_ENABLED=0 go build -tags webui -ldflags="-s -w -X github.com/bragibooks/bragibooks/internal/version.Version=${VERSION}" -o bragibooks ./cmd/bragibooks


# Stage 2: Runtime
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN apt-get update && \
    apt-get install -y --no-install-recommends ffmpeg ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p /config /input /output
WORKDIR /app
COPY --from=builder /build/bragibooks /usr/local/bin/
# The authoritative processing snapshot requires engine v2.3.1: schema 1
# jobs, resolver 3, the canonical {book_id} and supplied {metadata_id} tokens
# plus the {asin} and {release_id} naming tokens in supplied mode, and plural
# people tokens (verified at startup via --capabilities, not the version
# string alone).
# Pinned to the multi-arch INDEX digest, not an architecture manifest digest.
COPY --from=ghcr.io/djdembeck/m4b-merge:v2.4.3@sha256:f4b5ac1579df9c80a131ef2e13317ca80eb3ecb8efbe3ed6765c3baac87878f8 /usr/local/bin/m4b-merge /usr/local/bin/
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