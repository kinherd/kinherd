#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Builds the TensorFlow Lite C library (libtensorflowlite_c.so, XNNPACK on) for linux/amd64 or linux/arm64, natively
# or cross-compiled, so the node installer can download a prebuilt runtime (node-linux/README.md, "Install").
#
#   build-tflite.sh ARCH OUT_DIR            ARCH: amd64 | arm64; writes OUT_DIR/libtensorflowlite_c-linux-ARCH.so
#
# Env: TFLITE_VERSION (2.18.0), TFLITE_SRC (a tensorflow checkout; cloned into $WORK/tensorflow otherwise),
#      WORK (build directory, default ./tflite-work), JOBS (nproc), APT=1 installs the build tools (root, Ubuntu).
# The release workflow runs it in ubuntu:22.04 (glibc 2.35), so the library loads on Ubuntu 22.04+, Debian 12+ and
# Raspberry Pi OS bookworm. Locally:
#   docker run --rm -e APT=1 -v "$PWD:/src" -w /src ubuntu:22.04 node-linux/release/build-tflite.sh arm64 dist
set -eu

ARCH=${1:?usage: build-tflite.sh amd64|arm64 OUT_DIR}
OUT=${2:?usage: build-tflite.sh amd64|arm64 OUT_DIR}
TFLITE_VERSION=${TFLITE_VERSION:-2.18.0}
WORK=${WORK:-$PWD/tflite-work}
JOBS=${JOBS:-$(nproc)}

case $ARCH in
  amd64) target=x86_64 ;;
  arm64) target=aarch64 ;;
  *) echo "build-tflite: unknown arch $ARCH (amd64, arm64)" >&2; exit 2 ;;
esac
host=$(uname -m)
cross=no
[ "$host" = "$target" ] || cross=yes
triplet=$target-linux-gnu  # compiler prefix; Ubuntu package names use dashes (g++-x86-64-linux-gnu)

if [ "${APT:-}" = 1 ]; then
  export DEBIAN_FRONTEND=noninteractive
  pkgs="ca-certificates git cmake make g++ python3"
  [ $cross = yes ] && pkgs="$pkgs g++-$(echo "$triplet" | tr _ -)"
  apt-get update -qq
  # shellcheck disable=SC2086 # word splitting is the point
  apt-get install -y -qq --no-install-recommends $pkgs >/dev/null
fi

mkdir -p "$WORK" "$OUT"
SRC=${TFLITE_SRC:-$WORK/tensorflow}
if [ ! -d "$SRC/tensorflow/lite/c" ]; then
  git clone -q --depth 1 -b "v$TFLITE_VERSION" https://github.com/tensorflow/tensorflow "$SRC"
fi

# KleidiAI (optional Arm micro-kernels) is fetched from gitlab.arm.com, which is unreliable from CI; XNNPACK works
# without it.
set -- -DCMAKE_BUILD_TYPE=Release -DTFLITE_ENABLE_XNNPACK=ON -DXNNPACK_ENABLE_KLEIDIAI=OFF
if [ $cross = yes ]; then
  # flatc must run on the build machine: build it natively first (TensorFlow's documented cross-compile path)
  if [ ! -x "$WORK/host-tools/flatbuffers-flatc/bin/flatc" ]; then
    cmake -S "$SRC/tensorflow/lite/tools/cmake/native_tools/flatbuffers" -B "$WORK/flatc-host" >/dev/null
    cmake --build "$WORK/flatc-host" -j"$JOBS" >/dev/null
    cmake --install "$WORK/flatc-host" --prefix "$WORK/host-tools/flatbuffers-flatc" >/dev/null
  fi
  set -- "$@" -DCMAKE_SYSTEM_NAME=Linux -DCMAKE_SYSTEM_PROCESSOR="$target" \
    -DCMAKE_C_COMPILER="$triplet-gcc" -DCMAKE_CXX_COMPILER="$triplet-g++" \
    -DTFLITE_HOST_TOOLS_DIR="$WORK/host-tools/flatbuffers-flatc/bin"
fi

build=$WORK/build-$ARCH
echo "build-tflite: TFLite $TFLITE_VERSION for linux/$ARCH (host $host, cross $cross), $JOBS jobs"
cmake -S "$SRC/tensorflow/lite/c" -B "$build" "$@" >/dev/null
cmake --build "$build" -j"$JOBS" --target tensorflowlite_c
lib=$OUT/libtensorflowlite_c-linux-$ARCH.so
cp "$build/libtensorflowlite_c.so" "$lib"
strip_tool="strip"
[ $cross = yes ] && strip_tool=$triplet-strip
"$strip_tool" --strip-unneeded "$lib" 2>/dev/null || true
echo "build-tflite: $lib ($(wc -c < "$lib") bytes)"
