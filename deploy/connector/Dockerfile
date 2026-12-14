# The private network connector, for a machine inside an office network:
# `hatchyard connector`, which joins the team's private network with the
# code Hatchyard shows and keeps its join and key in /data.
#
#   docker build -f deploy/connector/Dockerfile -t hatchyard-connector .
#   docker run -d --restart unless-stopped -p 443:8443 -p 80:8080 \
#     -v hatchyard-connector:/data \
#     -e HATCHYARD_JOIN=<code> -e HATCHYARD_ENDPOINT=connect.<team>.example.com \
#     hatchyard-connector
#
# The image holds only the static hatchyard binary, the CA certificates
# (joining is an HTTPS request with full certificate checks) and an empty
# /data owned by the user it runs as. It runs as a user that is not root,
# so it listens on 8443 and 8080; map the office's ports 443 and 80 to them.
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
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w -X github.com/hatch-work/hatchyard/internal/cli.Version=${VERSION}" -o /out/hatchyard ./cmd/hatchyard
RUN mkdir -p /out/data

# Only for the CA certificates: the image itself starts from scratch.
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab AS certs
RUN apk add --no-cache ca-certificates

FROM scratch
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/hatchyard /usr/local/bin/hatchyard
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV HATCHYARD_DATA=/data
VOLUME ["/data"]
EXPOSE 8443/tcp 8080/tcp
ENTRYPOINT ["/usr/local/bin/hatchyard", "connector", "--https-listen=:8443", "--http-listen=:8080"]
