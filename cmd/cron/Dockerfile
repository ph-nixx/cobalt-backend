# Builds the gas-prices Cloud Run job. Build from the repo root:
#   docker build -f cmd/cron/Dockerfile .
FROM golang:1.27 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd/cron ./cmd/cron
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/cron ./cmd/cron


# static: CA certificates and tzdata, no shell, runs as nonroot
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/cron /cron

ENTRYPOINT ["/cron"]
