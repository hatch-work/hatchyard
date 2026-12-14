# The private network connector, for a machine inside an office network:
# `hatchyard connector`, which joins the team's private network with the
# code Hatchyard shows and keeps its join and key in /data.
#
#   docker build -f deploy/connector/Dockerfile -t hatchyard-connector .
#   docker run -d --name hatchyard-connector --restart unless-stopped \
#     --network host -v hatchyard-connector:/data \
#     -e HATCHYARD_ENDPOINT=connect.<team>.example.com -e HATCHYARD_JOIN=<code> \
#     hatchyard-connector
#
# That is the line the console gives (gateway.ConnectorDockerRun). It needs
# the host's network: the connector finds the office address it reports
# from the machine's own default route, and office people reach it on that
# address's ports 443 and 80.
#
# The image holds only the static hatchyard binary, the CA certificates
# (joining is an HTTPS request with full certificate checks) and an empty
# /data owned by the user it runs as. It runs as a user that is not root;
# the binary carries the one file capability cap_net_bind_service, so it
# can listen on 443 and 80 and nothing more. Docker's default capability
# set includes it, so the run line needs no --cap-add. The capcheck stage
# fails the build when the capability did not survive the copy.
#
# Two Docker settings stop it: no-new-privileges (on the run line or in
# daemon.json) makes the kernel ignore the file capability, and rootless
# Docker's host network is not the machine's, so the connector would
# report an address nobody in the office can reach. Neither is supported.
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
RUN apk add --no-cache libcap && setcap cap_net_bind_service=+ep /out/hatchyard && mkdir -p /out/data

# Only for the CA certificates: the image itself starts from scratch.
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab AS certs
RUN apk add --no-cache ca-certificates

FROM scratch AS connector
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/hatchyard /usr/local/bin/hatchyard
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV HATCHYARD_DATA=/data
VOLUME ["/data"]
EXPOSE 443/tcp 80/tcp
ENTRYPOINT ["/usr/local/bin/hatchyard", "connector"]

# Build with --target capcheck to check that the binary in the image still
# has cap_net_bind_service: without it the connector, not being root, could
# not listen on 443 and 80.
FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab AS capcheck
RUN apk add --no-cache libcap
COPY --from=connector /usr/local/bin/hatchyard /check/hatchyard
RUN getcap /check/hatchyard | grep -q 'cap_net_bind_service=ep' || { echo "the connector binary lost cap_net_bind_service"; exit 1; }

# The default target is the connector image itself.
FROM connector
