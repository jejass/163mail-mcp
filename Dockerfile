ARG GO_VERSION=1.26
ARG DEBIAN_MIRROR=http://mirrors.tuna.tsinghua.edu.cn/debian
ARG DEBIAN_SECURITY_MIRROR=http://mirrors.tuna.tsinghua.edu.cn/debian-security

FROM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/163mail-mcp .

FROM debian:bookworm-slim

ARG DEBIAN_MIRROR
ARG DEBIAN_SECURITY_MIRROR

ENV DEBIAN_FRONTEND=noninteractive

RUN set -eux; \
    sed -i \
      -e "s|http://deb.debian.org/debian|${DEBIAN_MIRROR}|g" \
      -e "s|http://deb.debian.org/debian-security|${DEBIAN_SECURITY_MIRROR}|g" \
      /etc/apt/sources.list.d/debian.sources; \
    echo "Using Debian mirror configuration:"; \
    cat /etc/apt/sources.list.d/debian.sources; \
    apt-get \
      -o Acquire::Retries=5 \
      -o Acquire::http::Timeout=30 \
      update; \
    apt-get install -y --fix-missing --no-install-recommends \
      -o Acquire::Retries=5 \
      -o Acquire::http::Timeout=30 \
      ca-certificates \
      fonts-liberation \
      tzdata; \
    success=0; \
    for attempt in 1 2 3 4 5; do \
      if apt-get install -y --fix-missing --no-install-recommends \
        -o Acquire::Retries=5 \
        -o Acquire::http::Timeout=30 \
        chromium; then \
        success=1; \
        break; \
      fi; \
      echo "chromium install failed on attempt ${attempt}, retrying in 10s"; \
      apt-get clean; \
      rm -rf /var/lib/apt/lists/*; \
      apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 update; \
      sleep 10; \
    done; \
    test "$success" = 1; \
    rm -rf /var/lib/apt/lists/*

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
