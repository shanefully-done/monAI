# syntax=docker/dockerfile:1

# ---- build ----
FROM golang:1.26-alpine AS build
WORKDIR /src
# BuildKit is not required; this works with the legacy builder too.

# Cache module downloads separately from source.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build \
    -trimpath -ldflags="-s -w" \
    -o /out/monAI ./cmd/monAI

# ---- runtime ----
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata wget && \
    addgroup -g 10001 -S monAI && \
    adduser -u 10001 -S -G monAI -h /app monAI && \
    mkdir -p /data && chown monAI:monAI /data

COPY --from=build /out/monAI /usr/local/bin/monAI

USER 10001:10001
WORKDIR /app

ENV DATABASE_PATH=/data/monai.db \
    API_HOST=0.0.0.0 \
    API_PORT=8080

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${API_PORT}/api/v1/health" || exit 1

ENTRYPOINT ["/usr/local/bin/monAI"]
