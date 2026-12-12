# The Docker edition's one image (docs/specs/2026-12-12-docker-edition.md,
# section 3): standalone, the runner, and Hatchyard's own one-shot
# containers (volume-prepare, netguard) all run it, each with its own
# command. compose.yaml pins it by digest.
#
#   docker build -f deploy/docker/Dockerfile -t hatchyard-docker .
#
# It holds two programs:
#   /usr/local/bin/hatchyard   the hatchyard binary
#   /usr/local/bin/hy-probe    the static health check and request program;
#                              the runner copies it into the read-only probe
#                              volume every app container mounts (3.8)
# and iptables, for `hatchyard netguard` on the host's network (4.5).
#
# BUILDPLATFORM has a default so the classic builder (no BuildKit) can build
# this file too; BuildKit sets it to the machine doing the build.
ARG BUILDPLATFORM=linux/amd64
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Both static (CGO off): hy-probe runs inside any app's image, whatever its
# C library.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/hy-probe ./cmd/hy-probe
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w -X github.com/hatch-work/hatchyard/internal/cli.Version=${VERSION}" -o /out/hatchyard ./cmd/hatchyard

FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
RUN apk add --no-cache ca-certificates su-exec iptables && adduser -D -u 10001 hatchyard
COPY --from=build /out/hatchyard /usr/local/bin/hatchyard
COPY --from=build /out/hy-probe /usr/local/bin/hy-probe
ENTRYPOINT ["/usr/local/bin/hatchyard"]
