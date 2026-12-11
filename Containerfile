# Build a small static image with podman:
#   podman build -t localhost/shop-sim:0.1.0 .
#   podman run --rm localhost/shop-sim:0.1.0 plan --window 45m
#
# For a k3s node whose architecture differs from the build host, either pass
# --platform, or build one manifest list for both (see `make image-multi`):
#   podman build --platform linux/arm64 -t localhost/shop-sim:0.1.0 .
#
# The build stage runs on the native builder platform and $TARGETARCH selects the
# output architecture, so `go test` is not executed under qemu during a cross
# build.
#
# The runtime image carries the binary and nothing else: no shell, no package
# manager, no CA bundle beyond distroless' own.

FROM --platform=$BUILDPLATFORM golang:1.24 AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
# Modules first, so the dependency layer is cached across source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=0.1.0-dev
ENV CGO_ENABLED=0
# GOARCH falls back to the builder arch when no --platform was given, which keeps
# the plain `podman build` path native.
RUN GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-$(go env GOHOSTARCH)} \
    go build -trimpath -ldflags "-s -w -X github.com/rudisstein/shop-sim/internal/cli.Version=${VERSION}" \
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
