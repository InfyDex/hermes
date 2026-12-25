FROM golang:1.22-alpine AS builder

RUN apk add --no-cache gcc musl-dev sqlite-dev

WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 go build -ldflags="-s -w" -o hermes ./cmd/server

# --- Runtime ---
FROM alpine:3.19

RUN apk add --no-cache bash bzip2 ca-certificates sqlite docker-cli tzdata curl smartmontools

# restic for the backup feature (internal/backup), pinned per arch from the
# release SHA256SUMS:
# https://github.com/restic/restic/releases/download/v0.20.0/SHA256SUMS
# TARGETARCH is set by docker buildx (linux/amd64, linux/arm64); any other
# or empty value fails the build.
ARG RESTIC_VERSION=0.20.0
ARG TARGETARCH
ARG RESTIC_SHA256_AMD64=0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7
ARG RESTIC_SHA256_ARM64=1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef

RUN set -eux; \
  case "${TARGETARCH}" in \
    amd64) restic_sha="${RESTIC_SHA256_AMD64}" ;; \
    arm64) restic_sha="${RESTIC_SHA256_ARM64}" ;; \
    *) echo "unsupported TARGETARCH: '${TARGETARCH}'" >&2; exit 1 ;; \
  esac; \
  asset="restic_${RESTIC_VERSION}_linux_${TARGETARCH}.bz2"; \
  curl -fsSL --retry 3 -o "/tmp/${asset}" \
    "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/${asset}"; \
  echo "${restic_sha}  /tmp/${asset}" > /tmp/restic.sha256; \
  sha256sum -c /tmp/restic.sha256; \
  bunzip2 -c "/tmp/${asset}" > /usr/local/bin/restic; \
  chmod +x /usr/local/bin/restic; \
  rm -f "/tmp/${asset}" /tmp/restic.sha256; \
  restic version

# rest-server for the Fleet receive side of backups, pinned per arch from the
# release SHA256SUMS:
# https://github.com/restic/rest-server/releases/download/v0.15.0/SHA256SUMS
ARG RESTSERVER_VERSION=0.15.0
ARG RESTSERVER_SHA256_AMD64=822e3d7211077305ec358a8c6548ef46307ae53f71bc6a4a6da72ac53e35e007
ARG RESTSERVER_SHA256_ARM64=1ed250ee1cc6229ca0d22085616292233d9714d4820bf5e4c37e1b29fc4de8ea

RUN set -eux; \
  case "${TARGETARCH}" in \
    amd64) rs_sha="${RESTSERVER_SHA256_AMD64}" ;; \
    arm64) rs_sha="${RESTSERVER_SHA256_ARM64}" ;; \
    *) echo "unsupported TARGETARCH: '${TARGETARCH}'" >&2; exit 1 ;; \
  esac; \
  dir="rest-server_${RESTSERVER_VERSION}_linux_${TARGETARCH}"; \
  curl -fsSL --retry 3 -o "/tmp/${dir}.tar.gz" \
    "https://github.com/restic/rest-server/releases/download/v${RESTSERVER_VERSION}/${dir}.tar.gz"; \
  echo "${rs_sha}  /tmp/${dir}.tar.gz" > /tmp/rest-server.sha256; \
  sha256sum -c /tmp/rest-server.sha256; \
  tar -xzOf "/tmp/${dir}.tar.gz" "${dir}/rest-server" > /usr/local/bin/rest-server; \
  chmod +x /usr/local/bin/rest-server; \
  rm -f "/tmp/${dir}.tar.gz" /tmp/rest-server.sha256; \
  rest-server --version

WORKDIR /app
COPY --from=builder /build/hermes /app/hermes

COPY scripts /app/scripts
RUN chmod +x /app/scripts/*.sh

RUN mkdir -p /data/logs

EXPOSE 4376
# Backups received from Fleet peers; unused unless receiving is enabled.
EXPOSE 8000
VOLUME ["/data"]

ENTRYPOINT ["/app/hermes"]
