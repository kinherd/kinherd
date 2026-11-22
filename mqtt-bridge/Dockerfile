# syntax=docker/dockerfile:1
# SPDX-License-Identifier: Apache-2.0
# Static, non-root image: the bridge binary on distroless/static. No volume: the bridge keeps no state on disk.
#   docker build --build-arg VERSION=$(git describe --always) -t kinherd-mqtt-bridge:local mqtt-bridge/
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
# The target platform comes from the builder (BuildKit sets TARGETOS and TARGETARCH from --platform, the local
# engine's by default). A default value here would override it and build an amd64 binary into an arm64 image.
# The legacy builder leaves both empty, and Go then builds for the build container's own platform.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" -o /out/kinherd-mqtt-bridge ./cmd/kinherd-mqtt-bridge

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/kinherd-mqtt-bridge /kinherd-mqtt-bridge
ENV AIGW_BRIDGE_CONFIG=/config/bridge.yaml
USER 65532:65532
# No shell or curl in distroless: the binary checks itself (GET 127.0.0.1:9101/healthz, health.listen in the
# config): healthy while connected to the broker and subscribed.
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 CMD ["/kinherd-mqtt-bridge", "healthcheck"]
ENTRYPOINT ["/kinherd-mqtt-bridge"]
