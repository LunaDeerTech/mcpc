#!/bin/sh
set -eu

version="${MCPC_VERSION:-0.4.5}"
out="${MCPC_RELEASE_DIR:-dist/$version}"
mkdir -p "$out/luna"
# Terra embeds the compiled Vue console. Build it as part of the release
# pipeline so a clean checkout never packages the checked-in placeholder.
if [ "${MCPC_SKIP_WEB_BUILD:-0}" != "1" ]; then
	command -v npm >/dev/null 2>&1 || { echo "npm is required to build the Terra web console" >&2; exit 1; }
	(cd web && npm ci && npm run build)
fi
go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$out/mcpc-terra" ./cmd/mcpc-terra
for target in darwin-amd64 darwin-arm64 linux-amd64 linux-arm64 windows-amd64 windows-arm64; do
	os=${target%-*}
	arch=${target#*-}
	suffix=""
	[ "$os" != "windows" ] || suffix=".exe"
	GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$out/luna/mcpc-luna-$os-$arch$suffix" ./cmd/mcpc-luna
done
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$out/luna" && sha256sum mcpc-luna-*) > "$out/luna/SHA256SUMS"
else
	(cd "$out/luna" && shasum -a 256 mcpc-luna-*) > "$out/luna/SHA256SUMS"
fi
echo "release written to $out"
