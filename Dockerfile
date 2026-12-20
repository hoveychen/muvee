# Dockerfile — downloads the pre-built muvee binary from GitHub Releases.
# Requires internet access during build. For air-gapped / offline builds use Dockerfile.local.
#
# Build args:
#   VERSION   — release tag to download, e.g. v0.1.0  (default: latest)
#   TARGETOS  — linux | darwin                         (default: linux)
#   TARGETARCH — amd64 | arm64                         (default: amd64)

ARG VERSION=latest
ARG TARGETOS=linux
ARG TARGETARCH=amd64

FROM alpine:3.21 AS downloader
ARG VERSION
ARG TARGETOS
ARG TARGETARCH

RUN apk add --no-cache ca-certificates curl

RUN set -eux; \
    if [ "$VERSION" = "latest" ]; then \
      URL="https://github.com/hoveychen/muvee/releases/latest/download/muvee_${TARGETOS}_${TARGETARCH}"; \
    else \
      URL="https://github.com/hoveychen/muvee/releases/download/${VERSION}/muvee_${TARGETOS}_${TARGETARCH}"; \
    fi; \
    echo "Downloading $URL"; \
    curl -fsSL "$URL" -o /muvee; \
    chmod +x /muvee

# ── Runtime image ──────────────────────────────────────────────────────────────
# agent role needs rsync + git + docker CLI; server/authservice only need ca-certs.
# Install all tools so one image covers all roles.
FROM alpine:3.21
RUN apk add --no-cache ca-certificates rsync git docker-cli docker-cli-buildx docker-cli-compose tini

COPY --from=downloader /muvee /usr/local/bin/muvee

EXPOSE 8080 4181

# tini runs as PID 1 and reaps orphaned children. muvee shells out to git
# (auto-deploy `git ls-remote`, builder clones); when a remote is unreachable
# `git ls-remote` exits without waiting for its `git remote-https` helper,
# which is re-parented to PID 1. Without an init those exit as zombies that
# muvee never reaps; on a 1/min failing poll they filled the container's
# pids limit (~9k) after a few days, every fork failed, the healthcheck went
# unhealthy and Traefik dropped the console route (insnap.wiki 404,
# BUG-20261220-001). tini also forwards SIGTERM to muvee for graceful stop.
ENTRYPOINT ["/sbin/tini", "--", "muvee"]
# Override CMD at runtime:
#   docker run ... muvee server
#   docker run ... muvee agent
#   docker run ... muvee authservice
