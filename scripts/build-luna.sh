#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
version="${MCPC_VERSION:-0.5.2}"
out="${MCPC_LUNA_DIR:-artifacts/luna}"
targets="${MCPC_LUNA_TARGETS:-darwin-amd64 darwin-arm64 linux-amd64 linux-arm64 windows-amd64 windows-arm64}"
# A release must never silently ship a Darwin binary without computer use.
for target in $targets; do
	case "$target" in
		darwin-*)
			if [ ! -s "internal/computer/native/bin/helper-$target" ]; then
				if [ "$(uname -s)" = "Darwin" ]; then
					MCPC_HELPER_ARCHES="${target#*-}" sh scripts/build-computer-helper.sh
				else
					echo "Missing internal/computer/native/bin/helper-$target. Build helpers on macOS using scripts/build-computer-helper.sh and copy the resulting files here before cross-compiling a release." >&2
					exit 1
				fi
			fi
			;;
	esac
done
mkdir -p "$out"
for target in $targets; do
	os=${target%-*}
	arch=${target#*-}
	suffix=""
	tags=""
	case "$os" in
		darwin) tags=computer_helper ;;
		linux) ;;
		windows) suffix=.exe ;;
		*) echo "Unsupported Luna target: $target" >&2; exit 1 ;;
	esac
	GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -tags "$tags" -trimpath -ldflags="-s -w -X main.version=$version" -o "$out/mcpc-luna-$target$suffix" ./cmd/mcpc-luna
done
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$out" && sha256sum mcpc-luna-*) > "$out/SHA256SUMS"
else
	(cd "$out" && shasum -a 256 mcpc-luna-*) > "$out/SHA256SUMS"
fi
