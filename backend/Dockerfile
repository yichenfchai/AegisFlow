# Base images are pinned to a tag@sha256 digest (the multi-arch OCI image index
# digest returned by Docker Hub's registry API) so a moved tag cannot change the
# build. Refresh deliberately when the Go or Alpine line is bumped: resolve the
# new digest with `docker manifest inspect <image:tag>`, or query
# registry-1.docker.io's /v2/.../manifests/<tag> endpoint and read the
# Docker-Content-Digest header, then update the pin below.
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Release identity reported by GET /version and the -version flag. The defaults
# describe an unversioned local build (version 0.0.0-dev, unknown commit/date).
# Build an image from a released tree with:
#   docker build --build-arg VERSION="$(cat VERSION)" \
#     --build-arg COMMIT="$(git rev-parse HEAD)" \
#     --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" -t aegisflow-api:1.0.0 ./backend
# The release workflow publishes prebuilt binaries and the web bundle; the
# container image is built by the operator from the same tagged tree.
ARG VERSION=0.0.0-dev
ARG COMMIT=unknown
ARG DATE=unknown
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /out/server ./cmd/server

# Runtime image for the API (SPA static files are served by the ingress proxy).
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
# ca-certificates: outbound HTTPS (deployment targets, approval webhooks, git clone)
# git:             AEGIS_BUILD_CLONE clones credential-free https repositories
# openssh-client:  AEGIS_BUILD_CLONE uses the documented `ssh` client for project
#                  ssh_key (deploy key) credentials via GIT_SSH_COMMAND; the clone
#                  runs in this API container, not in the build sandbox container.
# docker-cli:      AEGIS_BUILD_SANDBOX=container talks to the host Docker daemon
#                  through a mounted /var/run/docker.sock; see the comments below.
# Build-artifact storage root (batch H3) and build-cache root (batch 2):
# pre-created owned by the service account so a named volume mounted here
# inherits writable ownership on first use; AEGIS_ARTIFACT_DIR /
# AEGIS_BUILD_CACHE_DIR only need to point at them.
RUN apk add --no-cache ca-certificates git openssh-client docker-cli \
    && addgroup -S aegis \
    && adduser -S -G aegis aegis \
    && mkdir -p /var/lib/aegisflow/artifacts /var/lib/aegisflow/build-cache \
    && chown aegis:aegis /var/lib/aegisflow/artifacts /var/lib/aegisflow/build-cache \
    && chmod 0700 /var/lib/aegisflow/artifacts /var/lib/aegisflow/build-cache
WORKDIR /app
COPY --from=build /out/server /app/server
# The container listens on all interfaces so the ingress proxy can reach it.
# Host exposure is controlled by the compose network and published ports, not by
# the process; plain `docker run` without `-p` still keeps it private.
# AEGIS_HTTP_ADDR is only a default: operators may pin a specific interface.
ENV AEGIS_HTTP_ADDR=0.0.0.0:8080
# BusyBox wget ships with the alpine base image; /healthz is process liveness
# only (it does not check PostgreSQL/Redis). Use /readyz for readiness.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -q -O- http://127.0.0.1:8080/healthz || exit 1
# Keep running as the unprivileged aegis account. AEGIS_BUILD_SANDBOX=container
# needs access to the host Docker socket, whose group id is host-specific and
# cannot be baked into the image. Add the socket's numeric GID at run time, e.g.:
#   docker run --group-add "$(stat -c '%g' /var/run/docker.sock)" \
#     -v /var/run/docker.sock:/var/run/docker.sock ...
# Mounting that socket is equivalent to giving the container control of the host
# Docker daemon (effectively host root); see "构建沙箱部署" in deploy/README.md.
USER aegis
EXPOSE 8080
ENTRYPOINT ["/app/server"]
