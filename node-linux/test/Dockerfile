# SPDX-License-Identifier: Apache-2.0
# Test image for the Linux node: Debian trixie with Debian's TensorFlow Lite 2.14 (from sid; it exports the
# TFLite C API with XNNPACK built in) and an unprivileged user. The node binary is mounted, not built here:
#   docker build -t kinherd-node-test node-linux/test
#   docker run --rm -v "$PWD/dist:/opt/aigw:ro" kinherd-node-test /opt/aigw/kinherd-node-linux-arm64 probe
FROM debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2
RUN echo 'deb http://deb.debian.org/debian sid main' > /etc/apt/sources.list.d/sid.list \
 && printf 'Package: *\nPin: release a=unstable\nPin-Priority: 100\n' > /etc/apt/preferences.d/sid \
 && apt-get update \
 && apt-get install -y --no-install-recommends -t unstable libtensorflow-lite2.14.1 \
 && apt-get install -y --no-install-recommends ca-certificates pciutils \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1000 node
USER node
WORKDIR /home/node
