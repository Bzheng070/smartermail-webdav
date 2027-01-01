# syntax=docker/dockerfile:1

FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/smartermail-webdav ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 appuser && \
    mkdir -p /data /tmp/smwebdav/s3parts && chown -R appuser:appuser /data /tmp/smwebdav

COPY --from=builder /out/smartermail-webdav /usr/local/bin/smartermail-webdav

USER appuser
ENV LISTEN_ADDR=:8080 \
    S3_LISTEN_ADDR=:9000 \
    CONFIG_FILE=/data/config.json \
    TEMP_DIR=/tmp/smwebdav \
    S3_TEMP_DIR=/tmp/smwebdav/s3parts

VOLUME ["/data"]
EXPOSE 8080 9000

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/smartermail-webdav"]
