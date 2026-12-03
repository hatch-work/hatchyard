# The gateway alone, for running it somewhere that is not a Kubernetes cluster
# (a laptop, a container host): `hatchyard serve` with its SQLite file and
# master key on one persistent volume mounted at /data.
#
#   docker build -f deploy/gateway/Dockerfile -t hatchyard-gateway .
#   docker run -p 8080:8080 -v hatchyard-data:/data \
#     -e HATCHYARD_BOOTSTRAP_KEY_SHA256=<sha256 of your operator key> hatchyard-gateway
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/hatch-work/hatchyard/internal/cli.Version=$(git describe --tags --always 2>/dev/null || echo dev)" -o /out/hatchyard ./cmd/hatchyard

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 hatchyard && mkdir -p /data && chown hatchyard:hatchyard /data
COPY --from=build /out/hatchyard /usr/local/bin/hatchyard
COPY deploy/gateway/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh
USER hatchyard
VOLUME ["/data"]
ENV HATCHYARD_DB=/data/gateway.db \
    HATCHYARD_MASTER_KEY_FILE=/data/master-key \
    HATCHYARD_LISTEN=:8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["serve"]
