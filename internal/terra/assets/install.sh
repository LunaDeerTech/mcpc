#!/bin/sh
set -eu

# MCPC Luna user-level installer. It never uses sudo/root and is safe to rerun
# without a token for upgrades because the existing device identity is kept.
umask 077

terra_url="${MCPC_TERRA_URL:-}"
# The terra endpoint replaces this placeholder when serving /install.sh, so
# the generated `curl .../install.sh | sh -s -- --token ...` command can work
# without requiring the caller to repeat the server URL.
if [ -z "$terra_url" ]; then
	terra_url=__MCPC_PUBLIC_URL__
fi
token=""
config_dir="${MCPC_LUNA_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/mcpc-luna}"
install_dir="${MCPC_LUNA_INSTALL_DIR:-$HOME/.local/bin}"

while [ "$#" -gt 0 ]; do
	case "$1" in
		--token) [ "$#" -ge 2 ] || { echo "--token requires a value" >&2; exit 2; }; token=$2; shift 2 ;;
		--terra) [ "$#" -ge 2 ] || { echo "--terra requires a value" >&2; exit 2; }; terra_url=$2; shift 2 ;;
		*) echo "unknown option: $1" >&2; exit 2 ;;
	esac
done

if [ -z "$terra_url" ] || [ "$terra_url" = "__MCPC_PUBLIC_URL__" ]; then
	echo "MCPC_TERRA_URL or --terra is required" >&2
	exit 2
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
	darwin) os=darwin ;;
	linux) os=linux ;;
	*) echo "MCPC Luna supports macOS and Linux only" >&2; exit 1 ;;
esac
arch=$(uname -m)
case "$arch" in
	x86_64|amd64) arch=amd64 ;;
	aarch64|arm64) arch=arm64 ;;
	*) echo "unsupported architecture: $arch" >&2; exit 1 ;;
esac

mkdir -p "$install_dir" "$config_dir"
binary="$install_dir/mcpc-luna"
tmp="$binary.tmp.$$"
url="${terra_url%/}/downloads/luna/$os/$arch"
manifest_tmp="$config_dir/SHA256SUMS.tmp.$$"
manifest_url="${terra_url%/}/downloads/luna/manifest"
if command -v curl >/dev/null 2>&1; then
	curl -fsSL "$url" -o "$tmp"
	curl -fsSL "$manifest_url" -o "$manifest_tmp"
elif command -v wget >/dev/null 2>&1; then
	wget -qO "$tmp" "$url"
	wget -qO "$manifest_tmp" "$manifest_url"
else
	echo "curl or wget is required" >&2
	exit 1
fi
expected=$(awk -v name="mcpc-luna-$os-$arch" '$2 == name || $3 == name {print $1; exit}' "$manifest_tmp")
rm -f "$manifest_tmp"
if [ -z "$expected" ]; then
	echo "download manifest does not contain this Luna artifact" >&2
	rm -f "$tmp"
	exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
	actual=$(sha256sum "$tmp" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
	actual=$(shasum -a 256 "$tmp" | awk '{print $1}')
else
	echo "sha256sum or shasum is required" >&2
	rm -f "$tmp"
	exit 1
fi
if [ "$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')" ]; then
	echo "Luna artifact checksum mismatch" >&2
	rm -f "$tmp"
	exit 1
fi
chmod 755 "$tmp"
mv "$tmp" "$binary"
installed_version=$("$binary" version)

config="$config_dir/config.json"
if [ -n "$token" ]; then
	"$binary" enroll --terra "$terra_url" --token "$token" --config "$config"
elif [ ! -f "$config" ]; then
	echo "no existing Luna configuration; pass --token for first enrollment" >&2
	exit 1
fi

if [ "$os" = darwin ]; then
	service_dir="$HOME/Library/LaunchAgents"
	mkdir -p "$service_dir"
	plist="$service_dir/com.lunadeertech.mcpc-luna.plist"
	cat > "$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>com.lunadeertech.mcpc-luna</string>
<key>ProgramArguments</key><array><string>$binary</string><string>run</string><string>--config</string><string>$config</string></array>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>$config_dir/luna.log</string>
<key>StandardErrorPath</key><string>$config_dir/luna.err</string>
</dict></plist>
EOF
	launchctl bootout "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true
	launchctl bootstrap "gui/$(id -u)" "$plist"
else
	service_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
	mkdir -p "$service_dir"
	unit="$service_dir/mcpc-luna.service"
	cat > "$unit" <<EOF
[Unit]
Description=MCPC Luna reverse agent
After=network-online.target

[Service]
ExecStart=$binary run --config $config
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
EOF
	if ! systemctl --user daemon-reload; then
		echo "Luna binary was updated at $binary, but the systemd user manager is unavailable; the running service was not restarted" >&2
		exit 1
	fi
	systemctl --user enable mcpc-luna.service
	systemctl --user restart mcpc-luna.service
fi

echo "$installed_version installed at $binary"
