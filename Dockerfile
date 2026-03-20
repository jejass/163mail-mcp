ARG GO_VERSION=1.26

FROM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/163mail-mcp .

FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    chromium \
    fonts-liberation \
    tzdata \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /app

RUN useradd -m -u 10001 appuser \
 && mkdir -p /data/browser-profile /attachments \
 && chown -R appuser:appuser /app /data /attachments

COPY --from=builder /out/163mail-mcp /app/163mail-mcp

USER appuser

EXPOSE 16161

VOLUME ["/data", "/attachments"]

ENTRYPOINT ["/app/163mail-mcp"]
CMD ["-addr", ":16161", "-headless=true", "-browser-bin=/usr/bin/chromium", "-user-data-dir=/data/browser-profile"]
