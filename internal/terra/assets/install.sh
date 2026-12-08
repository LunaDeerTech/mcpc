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
installer_lock=""
binary_backup=""
had_old_binary=0
binary_installed=0
service_descriptor=""
service_descriptor_backup=""
had_old_descriptor=0
install_succeeded=0
stop_failed=0
runtime_version=""
service_mode=""
restore_mode=""
config=""
binary=""
service_dir=""
plist=""
unit=""
verify_attempt_limit=100
verify_interval=0.1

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
	if [ "$install_succeeded" -ne 1 ]; then
		if [ -n "$service_mode" ] || [ "$binary_installed" -eq 1 ]; then
			case "$service_mode" in
				systemd) systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true ;;
				launchd) [ -z "$plist" ] || launchctl bootout "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true ;;
				background) [ -z "$binary" ] || "$binary" stop --config "$config" >/dev/null 2>&1 || true ;;
			esac
			if [ -n "$config" ]; then
				# The CLI stop command only knows about instances that have acquired the
				# new lock. Re-enumerate legacy instances as a final cleanup guard.
				pids=$(matching_pids)
				if [ -n "$pids" ]; then
					for pid in $pids; do
						if pid_matches "$pid"; then
							kill -TERM "$pid" >/dev/null 2>&1 || true
						fi
					done
					sleep 1
					pids=$(matching_pids)
					if [ -n "$pids" ]; then
						for pid in $pids; do
							if pid_matches "$pid"; then
								kill -KILL "$pid" >/dev/null 2>&1 || true
							fi
						done
					fi
				fi
			fi
			if [ "$had_old_binary" -eq 1 ] && [ -f "$binary_backup" ]; then
				cp "$binary_backup" "$binary" >/dev/null 2>&1 || true
				if [ "$had_old_descriptor" -eq 1 ] && [ -f "$service_descriptor_backup" ]; then
					cp "$service_descriptor_backup" "$service_descriptor" >/dev/null 2>&1 || true
				elif [ "$had_old_descriptor" -eq 0 ] && [ -n "$service_descriptor" ]; then
					rm -f "$service_descriptor" >/dev/null 2>&1 || true
				fi
				if [ "$stop_failed" -eq 0 ]; then
					case "$restore_mode" in
						systemd)
							systemctl --user daemon-reload >/dev/null 2>&1 || true
							systemctl --user restart mcpc-luna.service >/dev/null 2>&1 || true
							;;
						launchd)
							launchctl bootstrap "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true
							;;
						background)
							restore_background_service || true
							;;
					esac
				fi
			elif [ "$binary_installed" -eq 1 ]; then
				rm -f "$binary" >/dev/null 2>&1 || true
				if [ "$had_old_descriptor" -eq 0 ] && [ -n "$service_descriptor" ]; then
					rm -f "$service_descriptor" >/dev/null 2>&1 || true
				fi
			fi
			[ -z "$service_descriptor_backup" ] || rm -f "$service_descriptor_backup" >/dev/null 2>&1 || true
			[ -z "$binary_backup" ] || rm -f "$binary_backup" >/dev/null 2>&1 || true
		fi
	fi
	if [ -n "$installer_lock" ]; then
		rmdir "$installer_lock" >/dev/null 2>&1 || true
	fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

matching_pids() {
	# `command=` is available on both Linux procps and macOS ps. Match the
	# complete run/config pair so another user's or another Luna identity's
	# process is never terminated. Numeric UID avoids username-column truncation
	# on systems whose login names exceed ps's default width.
	current_uid=$(id -u)
	if command -v ps >/dev/null 2>&1; then
		ps -ww -axo uid=,pid=,command= 2>/dev/null
	elif [ -d /proc/self ]; then
		# procps is optional on minimal Linux. Restrict reads to the account
		# that is installing Luna, just as the ps path does below.
		find /proc -maxdepth 1 -type d -name '[0-9]*' -uid "$current_uid" -print 2>/dev/null |
			while IFS= read -r proc; do
				line=$(tr '\000' ' ' 2>/dev/null <"$proc/cmdline") || continue
				printf '%s %s %s\n' "$current_uid" "${proc##*/}" "$line"
			done
	fi | awk -v self="$$" -v uid="$current_uid" -v config="$config" '
		{
			pair = "--config " config
			equal = "--config=" config
			pair_pos = index($0, pair)
			equal_pos = index($0, equal)
			pair_ok = pair_pos > 0 && (substr($0, pair_pos + length(pair), 1) == "" || substr($0, pair_pos + length(pair), 1) == " ")
			equal_ok = equal_pos > 0 && (substr($0, equal_pos + length(equal), 1) == "" || substr($0, equal_pos + length(equal), 1) == " ")
		}
		$1 == uid && $2 != self && $2 ~ /^[0-9]+$/ && index($0, "mcpc-luna") > 0 && (index($0, " run ") > 0 || index($0, "mcpc-luna --config") > 0) && (pair_ok || equal_ok) { print $2 }
	' || true
}

pid_matches() {
	target=$1
	matching_pids | awk -v target="$target" '$1 == target {found=1} END {exit found ? 0 : 1}'
}

stop_matching_instances() {
	pids=$(matching_pids)
	[ -z "$pids" ] && return 0
	info "Stopping existing Luna instances: $pids"
	for pid in $pids; do
		if pid_matches "$pid"; then
			kill -TERM "$pid" >/dev/null 2>&1 || true
		fi
	done
	iteration=0
	while [ "$iteration" -lt 100 ]; do
		pids=$(matching_pids)
		[ -z "$pids" ] && return 0
		sleep 0.1
		iteration=$((iteration + 1))
	done
	# Re-enumerate immediately before escalation. A PID that was reused by a
	# different command is excluded by matching_pids and will not be killed.
	pids=$(matching_pids)
	if [ -n "$pids" ]; then
		for pid in $pids; do
			if pid_matches "$pid"; then
				kill -KILL "$pid" >/dev/null 2>&1 || true
			fi
		done
	fi
	iteration=0
	while [ "$iteration" -lt 20 ]; do
		pids=$(matching_pids)
		[ -z "$pids" ] && return 0
		sleep 0.1
		iteration=$((iteration + 1))
	done
	stop_failed=1
	fail "Unable to stop all existing Luna instances." "Processes still matching $config: $pids"
}

systemd_user_available() {
	[ "$os" = "linux" ] || return 1
	command -v systemctl >/dev/null 2>&1 || return 1
	# show-environment talks to the user manager without requiring a unit to
	# exist. This distinguishes a real manager from a missing D-Bus session.
	systemctl --user show-environment >/dev/null 2>&1
}

# Linger applies to the user's systemd manager, not just one service.
# Ask logind as the installing user; never solicit an administrator password.
report_linux_boot_mode() {
	if [ "$service_mode" != systemd ]; then
		info "Boot startup: not configured. Without a systemd user manager this background process must be started again after a reboot."
		info "For unattended startup, run the installer with a systemd user manager or configure the host's supervisor to run Luna."
		return
	fi
	uid=$(id -u)
	if command -v loginctl >/dev/null 2>&1; then
		if [ "$(loginctl show-user "$uid" -p Linger --value 2>/dev/null)" != yes ]; then
			loginctl --no-ask-password enable-linger "$uid" >/dev/null 2>&1 || :
		fi
		if [ "$(loginctl show-user "$uid" -p Linger --value 2>/dev/null)" = yes ]; then
			info "Boot startup: enabled before login (systemd user lingering)."
			return
		fi
	fi
	info "Boot startup: enabled at user login. Pre-login startup could not be confirmed."
	info "An administrator can enable it with: loginctl enable-linger $uid"
}

# Unit files use their own quoting and percent specifiers. The colon prefix
# on ExecStart disables dollar expansion, preserving literal dollar signs.
systemd_path() {
	printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/%/%%/g'
}

stop_service() {
	case "$service_mode" in
		systemd) systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true ;;
		launchd) [ -z "$plist" ] || launchctl bootout "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true ;;
		background) : ;;
	esac
}

backup_service_descriptor() {
	service_descriptor=$1
	service_descriptor_backup="$config_dir/mcpc-luna.service.backup.$$"
	if [ -f "$service_descriptor" ]; then
		had_old_descriptor=1
		if ! cp "$service_descriptor" "$service_descriptor_backup"; then
			fail "Unable to preserve the existing Luna service definition." "Service definition: $service_descriptor"
		fi
	fi
}

restore_background_service() {
	# New Luna binaries expose `start`; older binaries only know `run`. Keep
	# rollback compatible with an installation made before lifecycle commands.
	if "$binary" start --config "$config" >/dev/null 2>&1; then
		return 0
	fi
	if command -v setsid >/dev/null 2>&1; then
		setsid "$binary" run --config "$config" >>"$config_dir/luna.log" 2>>"$config_dir/luna.err" </dev/null &
	else
		nohup "$binary" run --config "$config" >>"$config_dir/luna.log" 2>>"$config_dir/luna.err" </dev/null &
	fi
}

start_background_service() {
	info "Starting managed background Luna..."
	if ! "$binary" start --config "$config"; then
		fail "Unable to start the Luna background process." "Unable to restart the Luna service." "The systemd user manager is not available." "The previous Luna installation was restored when possible." "Binary: $binary" "Error log: $config_dir/luna.err"
	fi
	verify_running_instance
	info "Managed background Luna is running"
	service_status="mcpc-luna background (running)"
}

verify_running_instance() {
	attempt=0
	status_json=""
	reported_version=""
	reported_pid=""
	pids=""
	instance_count=0
	failure_kind="not_ready"
	last_detail="Status command returned no output."
	while [ "$attempt" -lt "$verify_attempt_limit" ]; do
		status_json=$("$binary" status --config "$config" --json 2>/dev/null || true)
		if ! printf '%s' "$status_json" | grep -Eq '"running"[[:space:]]*:[[:space:]]*true'; then
			failure_kind="not_ready"
			last_detail="Last status: ${status_json:-unavailable}"
		else
			reported_version=$(printf '%s' "$status_json" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
			reported_pid=$(printf '%s' "$status_json" | sed -n 's/.*"pid"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')
			if [ "$reported_version" != "$runtime_version" ]; then
				failure_kind="version"
				last_detail="Expected: $runtime_version; reported: ${reported_version:-unknown}"
			elif [ -z "$reported_pid" ]; then
				failure_kind="pid"
				last_detail="Status did not report a PID."
			else
				# A real status command validates the PID and command line itself. When
				# process enumeration is available, also require exactly one matching
				# process and ensure it is the process reported by status.
				pids=$(matching_pids)
				if [ -n "$pids" ]; then
					instance_count=$(printf '%s\n' "$pids" | awk 'NF {count++} END {print count + 0}')
					if [ "$instance_count" -ne 1 ]; then
						failure_kind="multiple"
						last_detail="Processes: $pids"
					else
						case " $pids " in
							*" $reported_pid "*) return 0 ;;
							*)
								failure_kind="pid"
								last_detail="Status PID: $reported_pid; processes: $pids"
								;;
						esac
					fi
				else
					return 0
				fi
			fi
		fi
		attempt=$((attempt + 1))
		if [ "$attempt" -lt "$verify_attempt_limit" ]; then
			sleep "$verify_interval"
		fi
	done

	case "$failure_kind" in
		version)
			fail "Luna started with an unexpected version." "$last_detail" "Last status: ${status_json:-unavailable}" "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err" "Inspect systemd with: journalctl --user -u mcpc-luna.service" ;;
		pid)
			fail "Luna status did not report the expected process." "$last_detail" "Last status: ${status_json:-unavailable}" "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err" "Inspect systemd with: journalctl --user -u mcpc-luna.service" ;;
		multiple)
			fail "Multiple Luna instances are running for this configuration." "$last_detail" "Config: $config" "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err" ;;
		*)
			fail "Luna instance did not become ready." "$last_detail" "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err" "Inspect systemd with: journalctl --user -u mcpc-luna.service" ;;
	esac
}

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

# The running Luna has verified this candidate, acquired install.lock and
# launched this local installer outside its own service. Keep the descriptor,
# service mode, configuration and credentials of this exact instance.
if [ "${1:-}" = "--apply-staged-update" ]; then
	trap - EXIT HUP INT TERM
	[ "$#" -eq 7 ] || exit 2
	binary=$2; config=$3; update_id=$4; runtime_version=$5; service_mode=$6; old_pid=$7
	config_dir=$(dirname "$config")
	stage=$(dirname "$0")
	candidate="$stage/mcpc-luna"
	backup="$stage/previous"
	installer_lock="$config_dir/install.lock"
	plist="$HOME/Library/LaunchAgents/com.lunadeertech.mcpc-luna.plist"
	case "$0" in /*/install.sh) ;; *) exit 2 ;; esac
	case "$update_id" in ""|*[!0-9a-f-]*) exit 2 ;; esac
	[ "$stage" = "$(dirname "$binary")/.mcpc-update-$update_id" ] &&
		[ ! -L "$stage" ] && [ "$(cat "$installer_lock/owner")" = "$update_id" ] || exit 2
	case "$service_mode" in systemd|launchd|background) ;; *) exit 2 ;; esac
	restart_existing() {
		case "$service_mode" in
			systemd) systemctl --user start mcpc-luna.service ;;
			launchd) launchctl bootstrap "gui/$(id -u)" "$plist" ;;
			background) "$binary" start --config "$config" ;;
		esac
	}
	stop_existing() {
		case "$service_mode" in
			systemd) systemctl --user stop mcpc-luna.service ;;
			launchd) launchctl bootout "gui/$(id -u)/com.lunadeertech.mcpc-luna" ;;
			background) "${1:-$binary}" stop --config "$config" ;;
		esac
	}
	stopped=0
	installed=0
	panel_cleanup() {
		rc=$?
		trap - EXIT HUP INT TERM
		set +e
		if [ "$rc" -ne 0 ]; then
			message="Update failed before replacement. See luna-update.log."
			if [ "$stopped" -eq 1 ]; then
				message="Update failed; previous Luna could not be restarted. See luna-update.log."
				restored=1
				if [ "$installed" -eq 1 ]; then
					stop_existing "$backup" || :
					mv -f "$backup" "$binary" || restored=0
				fi
				if [ "$restored" -eq 1 ] && restart_existing && (runtime_version=$old_runtime_version; verify_running_instance); then
					message="Update failed; the previous Luna was restored. See luna-update.log."
				fi
			fi
			printf '%s\n%s\n' "$update_id" "$message" >"$config.update-failure.tmp.$$" &&
				mv -f "$config.update-failure.tmp.$$" "$config.update-failure"
		fi
		# Keep a recovery copy if swapping it back failed.
		if [ "$rc" -eq 0 ] || [ "$installed" -eq 0 ] || [ ! -e "$backup" ]; then
			rm -f "$candidate" "$backup" "$0"
			rmdir "$stage" || :
		fi
		rm -f "$installer_lock/owner"
		rmdir "$installer_lock" || :
		if [ "$service_mode" = launchd ]; then launchctl remove "tech.lunadeer.mcpc.update.$update_id" || :; fi
		exit "$rc"
	}
	trap panel_cleanup EXIT
	trap 'exit 1' HUP INT TERM
	exec >>"$config_dir/luna-update.log" 2>&1
	state=$("$binary" status --config "$config" --json)
	old_runtime_version=$(printf '%s' "$state" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
	[ -n "$old_runtime_version" ] || exit 1
	printf '%s' "$state" | grep -Eq '"running"[[:space:]]*:[[:space:]]*true' || exit 1
	running_pid=$(printf '%s' "$state" | sed -n 's/.*"pid"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')
	[ "$running_pid" = "$old_pid" ] || exit 1
	[ "$service_mode" != launchd ] || [ -f "$plist" ] || exit 1
	ln "$binary" "$backup" || cp -p "$binary" "$backup"
	stop_existing
	stopped=1
	mv -f "$candidate" "$binary"
	installed=1
	restart_existing
	verify_running_instance
	exit 0
fi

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
if [ "$os" = darwin ] && [ -e "/Library/LaunchDaemons/com.lunadeertech.mcpc-luna.boot.$(id -u).plist" ]; then
	fail "Headless boot startup is enabled for this account." "Disable it with scripts/macos-luna-boot.sh before running the login installer; you can enable it again after the update."
fi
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
if ! config_dir=$(CDPATH= cd -P "$config_dir" && pwd); then
	fail "Unable to resolve the Luna configuration directory." "Config directory: $config_dir"
fi
if ! install_dir=$(CDPATH= cd -P "$install_dir" && pwd); then
	fail "Unable to resolve the Luna installation directory."
fi
if [ "$os" = linux ]; then
	case "$install_dir$config_dir" in
		*[[:cntrl:]]*) fail "Linux service paths cannot contain control characters." ;;
	esac
fi
binary="$install_dir/mcpc-luna"
tmp="$binary.tmp.$$"
url="${terra_url%/}/downloads/luna/$os/$arch"
manifest_tmp="$config_dir/SHA256SUMS.tmp.$$"
manifest_url="${terra_url%/}/downloads/luna/manifest"
config="$config_dir/config.json"
iteration=0
while ! mkdir "$config_dir/install.lock" >/dev/null 2>&1; do
	iteration=$((iteration + 1))
	if [ "$iteration" -ge 30 ]; then
		fail "Another Luna installation is already in progress." "Lock: $config_dir/install.lock"
	fi
	sleep 1
done
installer_lock="$config_dir/install.lock"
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
step 4 "Configuring Luna"
if [ -n "$token" ]; then
	:
elif [ -f "$config" ]; then
	info "Existing configuration found"
	info "Keeping existing Luna identity"
else
	fail "No existing Luna configuration was found." "Pass --token for first enrollment."
fi

if [ "$os" = "darwin" ]; then
	service_mode=launchd
	service_dir="$HOME/Library/LaunchAgents"
	plist="$service_dir/com.lunadeertech.mcpc-luna.plist"
elif systemd_user_available; then
	service_mode=systemd
	service_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
	unit="$service_dir/mcpc-luna.service"
else
	service_mode=background
fi
restore_mode=$service_mode
info "Service mode: $service_mode"
if [ -x "$binary" ]; then
	binary_backup="$config_dir/mcpc-luna.binary.backup.$$"
	if ! cp "$binary" "$binary_backup"; then
		fail "Unable to preserve the existing Luna binary." "Binary: $binary"
	fi
	had_old_binary=1
fi
stop_service
stop_matching_instances

if ! mv "$tmp" "$binary"; then
	fail "Unable to install the verified Luna binary." "Destination: $binary"
fi
tmp=""
binary_installed=1
installed_version=$downloaded_version
runtime_version=$(printf '%s' "$installed_version" | sed 's/^mcpc-luna[[:space:]]*//')
info "Binary installed at $binary"

if [ -n "$token" ]; then
	info "Registering Luna with Terra..."
	if enroll_output=$("$binary" enroll --terra "$terra_url" --token "$token" --config "$config" 2>&1); then
		printf '%s\n' "$enroll_output" | indent
	else
		printf '%s\n' "$enroll_output" | sed 's/^/       /' >&2
		fail "Unable to register Luna with Terra."
	fi
fi

step 5 "Installing service"
if [ "$service_mode" = launchd ]; then
	if ! command -v launchctl >/dev/null 2>&1; then
		fail "Unable to install the Luna service." "launchctl was not found." "The previous Luna installation was restored when possible."
	fi
	if ! mkdir -p "$service_dir"; then
		fail "Unable to create the LaunchAgents directory." "Directory: $service_dir"
	fi
	backup_service_descriptor "$plist"
	xml_text() {
		printf '%s' "$1" | sed -e 's/\&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'
	}
	plist_binary=$(xml_text "$binary")
	plist_config=$(xml_text "$config")
	plist_log_dir=$(xml_text "$config_dir")
	cat > "$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>com.lunadeertech.mcpc-luna</string>
<key>ProgramArguments</key><array><string>$plist_binary</string><string>run</string><string>--config</string><string>$plist_config</string></array>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>$plist_log_dir/luna.log</string>
<key>StandardErrorPath</key><string>$plist_log_dir/luna.err</string>
</dict></plist>
EOF
	info "Reloading launchd service..."
	launchctl bootout "gui/$(id -u)" "$plist" >/dev/null 2>&1 || true
	if ! launchctl enable "gui/$(id -u)/com.lunadeertech.mcpc-luna"; then
		fail "Unable to enable the Luna login service." "Install from an active desktop session for this user."
	fi
	if ! launchctl bootstrap "gui/$(id -u)" "$plist" >/dev/null 2>&1; then
		fail "Unable to start the Luna service." "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err"
	fi
	if ! launchctl print "gui/$(id -u)/com.lunadeertech.mcpc-luna" >/dev/null 2>&1; then
		fail "Luna service was installed but could not be confirmed in launchd." "The previous Luna installation was restored when possible." "Error log: $config_dir/luna.err"
	fi
	verify_running_instance
	info "Luna launchd service is loaded"
	service_status="com.lunadeertech.mcpc-luna (loaded)"

elif [ "$service_mode" = background ]; then
	start_background_service
else
	if ! mkdir -p "$service_dir"; then
		fail "Unable to create the systemd user directory." "Directory: $service_dir"
	fi
	backup_service_descriptor "$unit"
	cat > "$unit" <<EOF
[Unit]
Description=MCPC Luna reverse agent
After=network-online.target

[Service]
ExecStart=":$(systemd_path "$binary")" run --config "$(systemd_path "$config")"
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
EOF
	info "Reloading systemd user service..."
	if ! systemctl --user daemon-reload >/dev/null 2>&1; then
		info "The systemd user manager is unavailable; falling back to a managed background process."
		systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true
		systemctl --user disable mcpc-luna.service >/dev/null 2>&1 || true
		stop_matching_instances
		service_mode=background
		start_background_service
	else
		info "Enabling mcpc-luna.service..."
		if ! systemctl --user enable mcpc-luna.service >/dev/null 2>&1; then
			info "The systemd user manager could not enable the service; falling back to a managed background process."
			systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true
			systemctl --user disable mcpc-luna.service >/dev/null 2>&1 || true
			stop_matching_instances
			service_mode=background
			start_background_service
		else
			info "Restarting mcpc-luna.service..."
			if ! systemctl --user restart mcpc-luna.service >/dev/null 2>&1; then
				info "The systemd user manager could not start the service; falling back to a managed background process."
				systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true
				systemctl --user disable mcpc-luna.service >/dev/null 2>&1 || true
				stop_matching_instances
				service_mode=background
				start_background_service
			elif ! systemctl --user is-active --quiet mcpc-luna.service; then
				info "mcpc-luna.service did not become active; falling back to a managed background process."
				systemctl --user stop mcpc-luna.service >/dev/null 2>&1 || true
				systemctl --user disable mcpc-luna.service >/dev/null 2>&1 || true
				stop_matching_instances
				service_mode=background
				start_background_service
			else
				verify_running_instance
				info "mcpc-luna.service is running"
				service_status="mcpc-luna.service (running)"
			fi
		fi
	fi
fi

step 6 "Installation complete"
info "Version: $installed_version"
info "Binary:  $binary"
info "Config:  $config"
info "Service: $service_status"
if [ "$os" = linux ]; then
	report_linux_boot_mode
fi
install_succeeded=1
if [ -n "$binary_backup" ]; then
	rm -f "$binary_backup" || true
fi
binary_backup=""
if [ -n "$service_descriptor_backup" ]; then
	rm -f "$service_descriptor_backup" || true
fi
service_descriptor_backup=""
printf '\n'
