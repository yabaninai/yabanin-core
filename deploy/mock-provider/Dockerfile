FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
WORKDIR /app
COPY go.mod go.sum ./
# Keep the Go module and compiler caches across mock source changes.
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download 2>/dev/null || true
COPY *.go ./
COPY cmd/ ./cmd/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o mock-provider ./cmd/mock-provider

# alpine:3.21 digest-pinned 2026-10-25 via `docker buildx imagetools inspect`
FROM alpine:3.21.10@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
RUN apk --no-cache add wget ca-certificates
COPY --from=builder /app/mock-provider /usr/local/bin/
COPY legal/ /usr/share/licenses/yabanin/
EXPOSE 8081
ENTRYPOINT ["mock-provider"]

# NEXT-16: run as non-root
USER nobody
