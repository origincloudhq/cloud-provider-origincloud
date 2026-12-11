# syntax=docker/dockerfile:1
#
# The Origin cloud controller manager's image: the static binary on a
# Debian slim base, which adds only the CA certificates for the TLS calls to
# the Origin Cloud APIs.
#
# Build for one platform:   docker build --build-arg VERSION=v0.1.0 .
# Build for both:           docker buildx build --platform linux/amd64,linux/arm64 .

# The Go build runs on the builder's own platform and cross-compiles, so a
# multi-arch build emulates only the package install below.
FROM --platform=$BUILDPLATFORM golang:1.26-trixie AS build

ARG TARGETOS
ARG TARGETARCH
# The version the binary logs and sends in its User-Agent.
ARG VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/origincloud-cloud-controller-manager ./cmd/origincloud-cloud-controller-manager

FROM debian:trixie-slim

# ca-certificates: the trust store for the TLS calls to the Origin Cloud APIs.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/origincloud-cloud-controller-manager /usr/local/bin/origincloud-cloud-controller-manager

LABEL org.opencontainers.image.source="https://github.com/origincloudhq/cloud-provider-origincloud" \
      org.opencontainers.image.description="The Origin Cloud cloud controller manager for Kubernetes" \
      org.opencontainers.image.licenses="Apache-2.0"

# The cloud controller manager needs no privileges of its own.
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/origincloud-cloud-controller-manager"]
