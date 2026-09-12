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
step_total=6
tmp=""
manifest_tmp=""

step() {
	printf '\n[%s/%s] %s\n' "$1" "$step_total" "$2"
}

info() {
	printf '      %s\n' "$1"
}

indent() {
	sed 's/^/      /'
}

fail() {
	printf '\nERROR: %s\n' "$1" >&2
	shift
	for detail in "$@"; do
		printf '       %s\n' "$detail" >&2
	done
	exit 1
}

cleanup() {
	[ -z "$tmp" ] || rm -f "$tmp"
	[ -z "$manifest_tmp" ] || rm -f "$manifest_tmp"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

download_file() {
	source_url=$1
	destination=$2
	show_progress=$3
	if command -v curl >/dev/null 2>&1; then
		if [ "$show_progress" = "1" ] && [ -t 2 ]; then
			curl -fL --progress-bar "$source_url" -o "$destination"
		else
			curl -fsSL "$source_url" -o "$destination"
		fi
	elif command -v wget >/dev/null 2>&1; then
		if [ "$show_progress" = "1" ] && [ -t 2 ]; then
			wget -O "$destination" "$source_url"
		else
			wget -qO "$destination" "$source_url"
		fi
	else
		return 127
	fi
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--token) [ "$#" -ge 2 ] || { echo "--token requires a value" >&2; exit 2; }; token=$2; shift 2 ;;
		--terra) [ "$#" -ge 2 ] || { echo "--terra requires a value" >&2; exit 2; }; terra_url=$2; shift 2 ;;
		*) echo "unknown option: $1" >&2; exit 2 ;;
	esac
done

if [ -z "$terra_url" ] || [ "$terra_url" = "__MCPC_PUBLIC_URL__" ]; then
	fail "Terra URL is required." "Set MCPC_TERRA_URL or pass --terra."
fi

printf 'MCPC Luna Installer\n'
step 1 "Checking system"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in
	darwin) os=darwin ;;
	linux) os=linux ;;
	*) fail "MCPC Luna supports macOS and Linux only." "Detected operating system: $os" ;;
esac
arch=$(uname -m)
case "$arch" in
	x86_64|amd64) arch=amd64 ;;
	aarch64|arm64) arch=arm64 ;;
	*) fail "Unsupported architecture." "Detected architecture: $arch" ;;
esac

info "Platform: $os/$arch"
info "Terra:    $terra_url"

if ! mkdir -p "$install_dir" "$config_dir"; then
	fail "Unable to create Luna installation directories." "Install directory: $install_dir" "Config directory: $config_dir"
fi
binary="$install_dir/mcpc-luna"
tmp="$binary.tmp.$$"
url="${terra_url%/}/downloads/luna/$os/$arch"
manifest_tmp="$config_dir/SHA256SUMS.tmp.$$"
manifest_url="${terra_url%/}/downloads/luna/manifest"
old_version=""
if [ -x "$binary" ]; then
	old_version=$("$binary" version 2>/dev/null || true)
fi

step 2 "Downloading Luna"
info "Downloading Luna binary..."
if ! download_file "$url" "$tmp" 1; then
	if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
		fail "Unable to download Luna." "curl or wget is required."
	fi
	fail "Unable to download Luna binary." "Source: $url"
fi
info "Downloading checksum manifest..."
if ! download_file "$manifest_url" "$manifest_tmp" 0; then
	fail "Unable to download Luna checksum manifest." "Source: $manifest_url"
fi
info "Download complete"

step 3 "Verifying download"
expected=$(awk -v name="mcpc-luna-$os-$arch" '$2 == name || $3 == name {print $1; exit}' "$manifest_tmp")
if [ -z "$expected" ]; then
	fail "Download manifest does not contain this Luna artifact." "Artifact: mcpc-luna-$os-$arch"
fi
if command -v sha256sum >/dev/null 2>&1; then
	actual=$(sha256sum "$tmp" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
	actual=$(shasum -a 256 "$tmp" | awk '{print $1}')
else
	fail "Unable to verify the Luna download." "sha256sum or shasum is required."
fi
if [ "$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')" ]; then
	fail "Luna artifact checksum mismatch." "The existing Luna installation was not replaced."
fi
info "SHA-256 checksum verified"
if ! chmod 755 "$tmp"; then
	fail "Unable to make the downloaded Luna binary executable." "Temporary file: $tmp"
fi
if ! downloaded_version=$("$tmp" version 2>/dev/null); then
	fail "Downloaded Luna binary could not report its version."
fi
if [ -z "$old_version" ]; then
	info "Version: $downloaded_version"
elif [ "$old_version" = "$downloaded_version" ]; then
	info "Version: $downloaded_version (already installed)"
else
	info "Upgrade: $old_version -> $downloaded_version"
fi
if ! mv "$tmp" "$binary"; then
	fail "Unable to install the verified Luna binary." "Destination: $binary"
fi
tmp=""
installed_version=$downloaded_version
info "Binary installed at $binary"

config="$config_dir/config.json"
step 4 "Configuring Luna"
if [ -n "$token" ]; then
	info "Registering Luna with Terra..."
	if enroll_output=$("$binary" enroll --terra "$terra_url" --token "$token" --config "$config" 2>&1); then
		printf '%s\n' "$enroll_output" | indent
	else
		printf '%s\n' "$enroll_output" | sed 's/^/       /' >&2
		fail "Unable to register Luna with Terra."
	fi
elif [ -f "$config" ]; then
	info "Existing configuration found"
	info "Keeping existing Luna identity"
else
	fail "No existing Luna configuration was found." "Pass --token for first enrollment."
fi

step 5 "Installing service"
if [ "$os" = darwin ]; then
	if ! command -v launchctl >/dev/null 2>&1; then
		fail "Unable to install the Luna service." "launchctl was not found." "Luna binary is installed at: $binary"
	fi
	service_dir="$HOME/Library/LaunchAgents"
	if ! mkdir -p "$service_dir"; then
		fail "Unable to create the LaunchAgents directory." "Directory: $service_dir"
	fi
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
	info "Reloading launchd service..."
	launchctl bootout "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true
	if ! launchctl bootstrap "gui/$(id -u)" "$plist" >/dev/null 2>&1; then
		fail "Unable to start the Luna service." "Luna binary is installed at: $binary" "Error log: $config_dir/luna.err"
	fi
	if ! launchctl print "gui/$(id -u)/com.lunadeertech.mcpc-luna" >/dev/null 2>&1; then
		fail "Luna service was installed but could not be confirmed in launchd." "Error log: $config_dir/luna.err"
	fi
	info "Luna launchd service is loaded"
	service_status="com.lunadeertech.mcpc-luna (loaded)"
else
	if ! command -v systemctl >/dev/null 2>&1; then
		fail "Unable to install the Luna service." "systemctl was not found." "Luna binary is installed at: $binary" "Run manually with: $binary run --config $config"
	fi
	service_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
	if ! mkdir -p "$service_dir"; then
		fail "Unable to create the systemd user directory." "Directory: $service_dir"
	fi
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
	info "Reloading systemd user service..."
	if ! systemctl --user daemon-reload >/dev/null 2>&1; then
		fail "Unable to restart the Luna service." "The systemd user manager is not available." "Luna binary has been installed successfully:" "$binary" "Run manually with: $binary run --config $config"
	fi
	info "Enabling mcpc-luna.service..."
	if ! systemctl --user enable mcpc-luna.service >/dev/null 2>&1; then
		fail "Unable to enable mcpc-luna.service." "Luna binary is installed at: $binary"
	fi
	info "Restarting mcpc-luna.service..."
	if ! systemctl --user restart mcpc-luna.service >/dev/null 2>&1; then
		fail "Unable to restart mcpc-luna.service." "Luna binary is installed at: $binary" "Inspect logs with: journalctl --user -u mcpc-luna.service"
	fi
	if ! systemctl --user is-active --quiet mcpc-luna.service; then
		fail "mcpc-luna.service did not become active after restart." "Inspect logs with: journalctl --user -u mcpc-luna.service"
	fi
	info "mcpc-luna.service is running"
	service_status="mcpc-luna.service (running)"
fi

step 6 "Installation complete"
info "Version: $installed_version"
info "Binary:  $binary"
info "Config:  $config"
info "Service: $service_status"
printf '\n'
