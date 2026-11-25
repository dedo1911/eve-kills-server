# syntax=docker/dockerfile:1

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
# CGO off: Pebble then compresses with the pure Go zstd of klauspost/compress.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/eve-kills-server ./cmd/eve-kills-server

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/eve-kills-server /eve-kills-server
# The database lives on a volume mounted here, writable by uid 65532.
VOLUME /data
EXPOSE 8080 9090
ENTRYPOINT ["/eve-kills-server"]
