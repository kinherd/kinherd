# syntax=docker/dockerfile:1
# SPDX-License-Identifier: Apache-2.0
# Static, non-root image: the Go binary (pure-Go SQLite, CGO_ENABLED=0) on distroless/static. The stripped linux/arm64 binary alone is 19.8 MB.
#   docker build --build-arg COMMIT=$(git rev-parse --short=12 HEAD) -t kinherd-hub:local server/
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build
# The target platform comes from the builder (BuildKit sets TARGETOS and TARGETARCH from --platform, the local
# engine's by default). A default value here would override it and build an amd64 binary into an arm64 image.
# The legacy builder leaves both empty, and Go then builds for the build container's own platform.
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/server ./cmd/server \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/server /server
# The volume mount point must exist and belong to the nonroot user (65532) so named volumes inherit it.
COPY --from=build --chown=65532:65532 /out/data /data
ENV AIGW_DATA_DIR=/data AIGW_LISTEN=:8080
USER 65532:65532
VOLUME ["/data"]
EXPOSE 8080 8443 9102
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/server", "-healthcheck"]
ENTRYPOINT ["/server"]
