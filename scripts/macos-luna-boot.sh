#!/bin/sh
# Switch an existing macOS installation between graphical login and headless
# boot. Only this service registration runs as administrator. Luna always runs
# as the named existing account. Do not invoke this script from an untrusted copy.
set -eu
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH
usage() {
	echo "Usage: sudo sh $0 enable|disable account [absolute-binary absolute-config]" >&2
	exit 2
}
[ "$(uname -s)" = Darwin ] || { echo 'macOS is required' >&2; exit 1; }
[ "$(id -u)" = 0 ] || { echo 'Service registration needs an administrator shell' >&2; exit 1; }
[ "$#" = 2 ] || [ "$#" = 4 ] || usage
case "$1" in enable|disable) mode=$1 ;; *) usage ;; esac
account=$2
case "$account" in ''|-*|*[!a-zA-Z0-9._-]*) usage ;; esac
uid=$(id -u "$account")
[ "$uid" -gt 0 ] || { echo 'Choose an unprivileged account for the Luna process' >&2; exit 1; }
home_dir=$(dscl . -read "/Users/$account" NFSHomeDirectory | sed 's/^NFSHomeDirectory: //')
case "$home_dir" in /*) ;; *) echo 'Missing absolute user home' >&2; exit 1 ;; esac
binary=${3:-"$home_dir/.local/bin/mcpc-luna"}
config=${4:-"$home_dir/.config/mcpc-luna/config.json"}
case "$binary:$config" in /*:/*) ;; *) usage ;; esac
label=com.lunadeertech.mcpc-luna.boot.$uid
plist="/Library/LaunchDaemons/$label.plist"
gui="$home_dir/Library/LaunchAgents/com.lunadeertech.mcpc-luna.plist"
saved="$gui.before-boot"
user_exec() { /usr/bin/sudo -H -u "$account" -- "$@"; }
restore_gui() {
	if user_exec test -f "$saved"; then
		user_exec mv -f "$saved" "$gui"
		if launchctl print "gui/$uid" >/dev/null 2>&1; then
			launchctl bootstrap "gui/$uid" "$gui"
		fi
	fi
}
if [ "$mode" = disable ]; then
	if launchctl print "system/$label" >/dev/null 2>&1; then launchctl bootout "system/$label"; fi
	rm -f "$plist"
	restore_gui
	echo 'Desktop login startup restored.'
	exit 0
fi
if launchctl print "system/$label" >/dev/null 2>&1; then
	echo "Luna is already registered as system/$label."
	exit 0
fi
user_exec test -x "$binary" && user_exec test -f "$config" || {
	echo 'Install and enroll Luna for this account before enabling boot startup.' >&2; exit 1;
}
xml() { printf '%s' "$1" | sed 's/\&/\&amp;/g;s/</\&lt;/g;s/>/\&gt;/g'; }
tmp=$(mktemp "/Library/LaunchDaemons/.mcpc-luna.XXXXXX")
trap 'rm -f "$tmp"' EXIT
cat >"$tmp" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$label</string>
<key>UserName</key><string>$(xml "$account")</string>
<key>ProgramArguments</key><array><string>$(xml "$binary")</string><string>run</string><string>--config</string><string>$(xml "$config")</string></array>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
</dict></plist>
EOF
plutil -lint "$tmp" >/dev/null
chown root:wheel "$tmp"
chmod 644 "$tmp"
if user_exec test -f "$gui"; then
	old_binary=$(user_exec /usr/libexec/PlistBuddy -c 'Print :ProgramArguments:0' "$gui")
	old_config=$(user_exec /usr/libexec/PlistBuddy -c 'Print :ProgramArguments:3' "$gui")
	[ "$binary" = "$old_binary" ] && [ "$config" = "$old_config" ] || {
		echo 'Selected paths must match the installed Luna LaunchAgent.' >&2; exit 1;
	}
	if user_exec test -e "$saved"; then echo "Existing saved LaunchAgent at $saved; resolve it first." >&2; exit 1; fi
	user_exec mv "$gui" "$saved"
fi
if launchctl print "gui/$uid/com.lunadeertech.mcpc-luna" >/dev/null 2>&1; then
	if ! launchctl bootout "gui/$uid/com.lunadeertech.mcpc-luna"; then
		if user_exec test -f "$saved"; then user_exec mv "$saved" "$gui"; fi
		exit 1
	fi
fi
if ! mv "$tmp" "$plist" || ! launchctl bootstrap system "$plist"; then
	rm -f "$plist"
	restore_gui
	exit 1
fi
# A separate foreground copy could still report healthy. Confirm that the
# instance owning this config is the exact process supervised by launchd.
attempt=0
while [ "$attempt" -lt 40 ]; do
	job_pid=$(launchctl print "system/$label" | awk '$1 == "pid" && $2 == "=" { print $3; exit }')
	state=$(user_exec "$binary" status --config "$config" --json || true)
	luna_pid=$(printf '%s' "$state" | sed -n 's/.*"pid"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')
	if [ -n "$job_pid" ] && [ "$job_pid" = "$luna_pid" ] && printf '%s' "$state" | grep -Eq '"running"[[:space:]]*:[[:space:]]*true'; then break; fi
	sleep 0.25
	attempt=$((attempt+1))
done
if [ "$attempt" -eq 40 ]; then
	launchctl bootout "system/$label"
	rm -f "$plist"
	restore_gui
	echo 'Boot service failed to start; previous login configuration restored.' >&2
	exit 1
fi
echo "Headless Luna is running as $account. LaunchDaemon: $plist"
