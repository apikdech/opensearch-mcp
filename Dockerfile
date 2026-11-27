# syntax=docker/dockerfile:1
# Build from the repo root: docker build -t opensearch-mcp:dev .
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/opensearch-mcp ./cmd/opensearch-mcp

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/opensearch-mcp /opensearch-mcp
ENTRYPOINT ["/opensearch-mcp"]
CMD ["--config", "/etc/opensearch-mcp/config.yaml"]
