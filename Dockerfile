FROM golang:1.27 AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd ./cmd
COPY views ./views
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/web ./cmd/web


# static: CA certificates and tzdata, no shell, runs as nonroot
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/web /web

EXPOSE 8080

ENTRYPOINT ["/web"]
