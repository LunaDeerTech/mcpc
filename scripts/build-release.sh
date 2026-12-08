#!/bin/sh
set -eu

version="${MCPC_VERSION:-0.6.1}"
out="${MCPC_RELEASE_DIR:-dist/$version}"
mkdir -p "$out/luna"
# Terra embeds the compiled Vue console. Build it as part of the release
# pipeline from source instead of keeping generated assets in Git.
if [ "${MCPC_SKIP_WEB_BUILD:-0}" != "1" ]; then
	command -v npm >/dev/null 2>&1 || { echo "npm is required to build the Terra web console" >&2; exit 1; }
	(cd web && npm ci && npm run build)
fi
if [ ! -s cmd/mcpc-terra/webdist/index.html ]; then
	echo "Terra web console is missing; run make web before using MCPC_SKIP_WEB_BUILD=1" >&2
	exit 1
fi
go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$out/mcpc-terra" ./cmd/mcpc-terra
MCPC_VERSION="$version" MCPC_LUNA_DIR="$out/luna" sh scripts/build-luna.sh
echo "release written to $out"
