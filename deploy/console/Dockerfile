# The hosted console: `hatchyard console` with its SQLite file and master key
# on one persistent volume mounted at /data. See docs/console.md.
#
#   docker build -f deploy/console/Dockerfile -t hatchyard-console .
#   docker run -p 8080:8080 -v hatchyard-console:/data \
#     -e HATCHYARD_CONSOLE_PUBLIC_URL=https://console.example.com \
#     -e HATCHYARD_CONSOLE_ADMIN_EMAIL=you@example.com hatchyard-console
#
# BUILDPLATFORM has a default so the classic builder (no BuildKit) can build
# this file too; BuildKit sets it to the machine doing the build.
ARG BUILDPLATFORM=linux/amd64
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w -X github.com/hatch-work/hatchyard/internal/cli.Version=${VERSION}" -o /out/hatchyard ./cmd/hatchyard

FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
RUN apk add --no-cache ca-certificates su-exec && adduser -D -u 10001 hatchyard && mkdir -p /data && chown hatchyard:hatchyard /data && chmod 0700 /data
COPY --from=build /out/hatchyard /usr/local/bin/hatchyard
COPY deploy/console/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh
ENV HATCHYARD_CONSOLE_DB=/data/console.db \
    HATCHYARD_CONSOLE_MASTER_KEY_FILE=/data/console-master.key \
    HATCHYARD_CONSOLE_LISTEN=:8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["console"]
