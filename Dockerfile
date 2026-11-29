# syntax=docker/dockerfile:1

# ------------------------------------------------------------------------------
# Build Stage
# ------------------------------------------------------------------------------
# The tag floats inside the 1.27 series on purpose: go.mod asks for 1.27.4, and
# when the image happens to carry an older patch the default GOTOOLCHAIN=auto
# fetches the one the module names rather than refusing to build it.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /src

# ca-certificates is for the module fetch; git is what the module proxy needs for
# any dependency it cannot serve as a zip.
RUN apk add --no-cache git ca-certificates

# Copied first and on their own so the module download is cached against these two
# files rather than against every source edit. The cache mount persists the module
# download between builds, so a source-only change re-uses it instead of refetching.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

# CGO_ENABLED=0 is what makes the result runnable on a distroless or scratch base
# and on a VPS with no matching libc. -trimpath and -buildvcs=false keep the build
# path and the VCS stamp out of the binary, so two people building the same commit
# get the same bytes.
#
# TARGETOS/TARGETARCH are what buildx fills in per --platform: under a multi-arch
# build they let the Go compile cross natively (amd64 runner building arm64) with
# CGO off, instead of emulating the whole compiler through QEMU. The defaults keep
# a plain `docker build` working on the host's own architecture. The build cache
# mount keeps compiled packages between runs, which is where most of the time goes.
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-$(go env GOARCH)} go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/digitdns ./cmd/digitdns

# ------------------------------------------------------------------------------
# Final Runtime Stage
# ------------------------------------------------------------------------------
FROM alpine:3.24

WORKDIR /app

# The in-app updater swaps a binary for systemd installs. That is not how a
# container is deployed: the image is the artefact, and the next recreate would
# discard the swap. Mark the runtime so the updater refuses apply and tells the
# operator to pull/recreate instead.
ENV DIGITDNS_CONTAINER=1

# ca-certificates: the ACME client and the outbound public-IP probe both need a
# trust store. tzdata: expiry timestamps and quota cycles are rendered in the
# operator's zone, and without this every container is UTC whatever TZ says.
#
# The data/certs directories are created in the same layer, as well as declared as
# volumes below, so a run with no bind mount still has somewhere to put the key:
# the master key is written before anything else, and a missing directory there is
# a fatal start rather than a warning. One RUN, one layer, one apk index fetch.
RUN apk add --no-cache ca-certificates tzdata \
 && mkdir -p /app/data /app/certs

COPY --from=builder /out/digitdns /app/digitdns

# DNS (53), SNI proxy (80/443), DoT (853), DoQ (853/udp), dashboard (8080),
# HTTPS/DoH (8443), DoH3 (8443/udp) and DNSCrypt (5443/udp+tcp).
# Decorative under `network_mode: host`, which is what docker-compose.yml uses.
# 27586 is the port the documentation's docker run/compose examples pass to
# -web-port; 8080 stays exposed for installs that never set one.
EXPOSE 53/udp 53/tcp 80/tcp 443/tcp 443/udp 853/tcp 853/udp 8080/tcp 27586/tcp 8443/tcp 8443/udp 5443/tcp 5443/udp

VOLUME ["/app/data", "/app/certs"]

# No in-image HEALTHCHECK. On some kernels Docker's healthcheck exec leaks one
# cgroup pids slot per probe into this container, regardless of the command:
# v5.8.18's TCP probe leaked exactly as the HTTPS wget probe before it, and a
# throwaway container running the same probe leaked nothing. At the default
# 1066-task limit the container reached the cap in about nine hours; from then
# on every runc exec, including the probe, failed with "procReady not received"
# and a perfectly healthy resolver was reported unhealthy forever. Docker never
# restarts a container just because it is unhealthy, so the status was only
# misleading.
#
# The panel's public /healthz endpoint is the supported liveness signal. Probe
# it from outside the container — a systemd timer, an uptime service or an
# orchestrator — and restart the container if it keeps failing. The release
# notes carry a ready-made timer. If you must keep an exec healthcheck, set a
# high pids_limit (for example 1048576) and a long interval; otherwise the leak
# will eventually wedge the container on an affected kernel.

# -daemon is not optional here, for the same reason scripts/digitdns.service passes
# it: a container must never be left guessing whether it is a server. `docker run -d`
# and `docker compose up -d` both hand the process /dev/null on stdin, and /dev/null
# is a character device, so the old "is stdin a terminal?" heuristic answered yes,
# started the interactive menu, read EOF and exited. The container came up, printed
# the menu, and died inside a second. The heuristic is fixed too — but a deployment
# entry point has no business depending on a heuristic at all.
#
# -db and -key are passed explicitly, and this is not a style choice. Without them
# the daemon resolves both relative to the working directory — /opt/digitdns does
# not exist in this image, so it falls back to ./data.db and ./master.key — which
# puts them in /app, inside the container's writable layer and outside the volume
# declared right above. `docker compose up --build`, or anything else that
# recreates the container, would then start against an empty database *and* a
# freshly generated master key: every subscriber, the admin password and the API
# key gone, and the previous data.db no longer decryptable even if a copy of it
# survived. All three persistent artefacts belong under /app/data.
ENTRYPOINT ["/app/digitdns", "-daemon", \
    "-config", "/app/data/config.json", \
    "-db", "/app/data/data.db", \
    "-key", "/app/data/master.key"]
