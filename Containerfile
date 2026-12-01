# Build a small static image with podman:
#   podman build -t localhost/shop-sim:0.1.0 .
#   podman run --rm localhost/shop-sim:0.1.0 plan --window 45m
#
# The runtime image carries the binary and nothing else: no shell, no package
# manager, no CA bundle beyond distroless' own.

FROM golang:1.24 AS build

WORKDIR /src
# Modules first, so the dependency layer is cached across source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=0.1.0-dev
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags "-s -w -X github.com/rudisstein/shop-sim/internal/cli.Version=${VERSION}" \
    -o /out/shop-sim ./cmd/shop-sim && \
    go vet ./... && \
    go test ./...

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/shop-sim /shop-sim

# The distroless :nonroot tag already runs as 65532; the explicit USER keeps the
# intent visible in `podman inspect`.
USER 65532:65532
ENTRYPOINT ["/shop-sim"]
CMD ["plan"]
