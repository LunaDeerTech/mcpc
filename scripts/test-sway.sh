#!/bin/sh
# Run a Wayland compositor with an interactive pointer/keyboard seat on a private
# virtual X server. No caller display, seat, session bus or credentials are used.
set -eu
cd "$(dirname "$0")/.."
xvfb-run -a -s "-screen 0 1280x900x24 -nolisten tcp" dbus-run-session -- sh -eu <<'TEST'
export XDG_RUNTIME_DIR="$(mktemp -d)"
export XDG_SESSION_TYPE=wayland XDG_CURRENT_DESKTOP=sway
export WLR_BACKENDS=x11 WLR_RENDERER=pixman WLR_X11_OUTPUTS=1
export SWAYSOCK="$XDG_RUNTIME_DIR/sway.sock" MCPC_SWAY_OUTPUT=X11-1
unset WAYLAND_DISPLAY WAYLAND_SOCKET XDG_SESSION_ID
printf 'xwayland disable\noutput X11-1 mode 960x600\nseat seat0 fallback true\n' >"$XDG_RUNTIME_DIR/config"
sway -c "$XDG_RUNTIME_DIR/config" >"$XDG_RUNTIME_DIR/sway.log" 2>&1 &
sway_pid=$!
cleanup() {
    if [ -n "${app_pid:-}" ]; then kill "$app_pid" 2>/dev/null || :; fi
    kill "$sway_pid" 2>/dev/null || :
    wait || :
    rm -rf "$XDG_RUNTIME_DIR"
}
trap cleanup EXIT
for i in $(seq 1 100); do
    for socket in "$XDG_RUNTIME_DIR"/wayland-*; do
        if [ -S "$socket" ]; then WAYLAND_DISPLAY="${socket##*/}"; export WAYLAND_DISPLAY; fi
    done
    if [ -n "${WAYLAND_DISPLAY:-}" ] && swaymsg -t get_outputs >/dev/null 2>&1; then break; fi
    sleep 0.05
done
if [ -z "${WAYLAND_DISPLAY:-}" ] || ! swaymsg -t get_outputs >/dev/null; then
    cat "$XDG_RUNTIME_DIR/sway.log" >&2
    exit 1
fi
export MCPC_TEST_SWAY_EVENTS="$XDG_RUNTIME_DIR/events"
GDK_BACKEND=wayland GTK_IM_MODULE=simple /usr/bin/python3 internal/terra/testdata/sway_window.py >"$MCPC_TEST_SWAY_EVENTS" &
app_pid=$!
for i in $(seq 1 100); do
    if grep -qx ready "$MCPC_TEST_SWAY_EVENTS" 2>/dev/null; then break; fi
    sleep 0.05
done
grep -qx ready "$MCPC_TEST_SWAY_EVENTS"
go test -race -count=1 -v ./internal/terra -run '^TestComputerMCPRealLunaSway$'
TEST
