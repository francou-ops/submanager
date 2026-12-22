FROM golang:1.23-alpine AS builder
WORKDIR /src
COPY go.mod ./
RUN go mod download || true
COPY . .
RUN go mod tidy && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/submanager .

FROM alpine:3.21
RUN apk add --no-cache ffmpeg util-linux ca-certificates tzdata
COPY --from=builder /out/submanager /usr/local/bin/submanager
ENV DATA_DIR=/app/data \
    MEDIA_ROOT=/data \
    TARGET_LANG=es-MX
EXPOSE 9877
HEALTHCHECK --interval=60s --timeout=5s --retries=3 --start-period=15s \
  CMD wget -qO- http://127.0.0.1:9877/health >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/submanager"]
