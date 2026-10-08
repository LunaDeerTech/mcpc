#!/bin/sh
set -eu

# These signed executables are embedded into Luna. Linux release builders can
# consume this directory after downloading the macOS CI artifact.
cd "$(dirname "$0")/.."
if [ "$(uname -s)" != "Darwin" ]; then
	echo "Native computer helpers must be compiled on macOS; use helpers produced by the macOS CI job." >&2
	exit 1
fi
command -v xcrun >/dev/null 2>&1 || { echo "Install Xcode Command Line Tools to build the macOS computer helper." >&2; exit 1; }
out=internal/computer/native/bin
mkdir -p "$out"
for arch in ${MCPC_HELPER_ARCHES:-amd64 arm64}; do
	case "$arch" in
		amd64) native_arch=x86_64 ;;
		arm64) native_arch=arm64 ;;
		*) echo "Unsupported helper architecture: $arch" >&2; exit 1 ;;
	esac
	# macOS 12.3 includes ScreenCaptureKit and the Swift concurrency runtime; no extra dylibs or
	# language runtimes need to be installed alongside the single Luna binary.
	xcrun swiftc -swift-version 5 -O -target "$native_arch-apple-macosx12.3" \
		-framework Foundation -framework CoreGraphics -framework ApplicationServices -framework Carbon \
		-framework ScreenCaptureKit -framework ImageIO -framework UniformTypeIdentifiers \
		internal/computer/native/computer-helper.swift -o "$out/helper-darwin-$arch"
	codesign --force --sign - --identifier tech.lunadeer.mcpc.computer-helper "$out/helper-darwin-$arch"
	codesign --verify --strict "$out/helper-darwin-$arch"
done
