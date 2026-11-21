# syntax=docker/dockerfile:1
# SPDX-License-Identifier: Apache-2.0
# Static website: build with Node + pnpm, serve with unprivileged nginx (uid 101, port 8080). ~30 MB.
#   docker build --build-arg COMMIT=$(git rev-parse --short=12 HEAD) -t ai-website:local website/
FROM --platform=$BUILDPLATFORM node:22.23.4-alpine3.24@sha256:0e1754758c2df4cfa3e68d59e2e1b7374bb7fd9ea6328eaaacf15cc934af8202 AS build
ARG COMMIT=unknown
ARG VERSION=dev
ARG PUBLIC_HUB_URL=https://hub.example.com
ARG SITE_URL=
# Empty: the build fails while brand/domain placeholders remain (scripts/check-placeholders.mjs). 1 = preview image.
ARG SITE_ALLOW_PLACEHOLDERS=
ENV GIT_COMMIT=$COMMIT APP_VERSION=$VERSION PUBLIC_HUB_URL=$PUBLIC_HUB_URL SITE_URL=$SITE_URL \
    SITE_ALLOW_PLACEHOLDERS=$SITE_ALLOW_PLACEHOLDERS \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0 ASTRO_TELEMETRY_DISABLED=1
WORKDIR /src
RUN corepack enable
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./
RUN pnpm install --frozen-lockfile
COPY . .
# Downloads the demo model (pinned URL + SHA-256), copies the ONNX Runtime wasm, builds, writes healthz + CSP.
RUN pnpm run build

FROM nginxinc/nginx-unprivileged:1.30.6-alpine3.24@sha256:f5116ed4606f3eb015dd4a8e28cb9b351476dc0ad4bc6e9f93b19cec130cdf03
COPY --chown=root:root ops/nginx/nginx.conf /etc/nginx/nginx.conf
COPY --chown=root:root ops/nginx/site.conf /etc/nginx/conf.d/site.conf
COPY --from=build --chown=root:root /src/build/security-headers.conf /etc/nginx/snippets/security-headers.conf
COPY --from=build --chown=root:root /src/dist /usr/share/nginx/html
USER 101:101
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1
