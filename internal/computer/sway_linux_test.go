//go:build linux

package computer

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSwayNativePixels(t *testing.T) {
	const layouts = `[
		{"name":"left","active":true,"transform":"normal","rect":{"x":-1280,"y":0,"width":1280,"height":800},"current_mode":{"width":1280,"height":800}},
		{"name":"portrait","active":true,"transform":"90","rect":{"x":0,"y":0,"width":540,"height":960},"current_mode":{"width":1920,"height":1080}}
	]`
	var outputs []swayOutput
	if err := json.Unmarshal([]byte(layouts), &outputs); err != nil {
		t.Fatal(err)
	}
	d, err := swayOutputGeometry(outputs, "portrait")
	if err != nil || d.width != 1080 || d.height != 1920 || d.scale != 2 || d.cursor(0, 0) != "set 1280.250000 0.250000" || d.cursor(1079, 1919) != "set 1819.750000 959.750000" {
		t.Fatalf("unexpected display %+v: %v", d, err)
	}
	if _, err := swayOutputGeometry(outputs, "missing"); err == nil {
		t.Fatal("unconfigured output accepted")
	}
	outputs[0].Rect.X++
	if _, err := swayOutputGeometry(outputs, "portrait"); err == nil {
		t.Fatal("overlapping layout accepted")
	}
	outputs[0].Rect.X--
	outputs[1].Rect.Width++
	if _, err := swayOutputGeometry(outputs, "portrait"); err == nil {
		t.Fatal("inexact map accepted")
	}
}

func TestSwayChordUsesXKBNamesAndReleasesInReverse(t *testing.T) {
	tool, got := swayChord([]string{"meta", "shift", "pageup", "enter"})
	want := []string{"-s", "100", "-M", "logo", "-M", "shift", "-P", "Prior", "-P", "Return", "-p", "Return", "-p", "Prior", "-m", "shift", "-m", "logo", "-p", "VoidSymbol"}
	if tool != "wtype" || !reflect.DeepEqual(got, want) {
		t.Fatalf("chord args: %v", got)
	}
	tool, got = swayChord([]string{"ctrl", "shift", "a"})
	if tool != "wlrctl" || !reflect.DeepEqual(got, []string{"keyboard", "type", "a", "modifiers", "CTRL,SHIFT"}) {
		t.Fatalf("accelerator: %s %v", tool, got)
	}
}

func TestSwayStopsBeforeCaptureOrInputIfSessionLocked(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "w")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("MCPC_SWAY_OUTPUT", "test")
	t.Setenv("WAYLAND_DISPLAY", sock)
	t.Setenv("SWAYSOCK", sock)
	t.Setenv("XDG_SESSION_ID", "example")
	t.Setenv("WAYLAND_SOCKET", "")
	if err := os.WriteFile(filepath.Join(dir, "loginctl"), []byte("#!/bin/sh\necho Active=yes\necho LockedHint=yes\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx := context.Background()
	s, err := (swayBackend{}).Status(ctx)
	if err != nil || s.CaptureAvailable || s.InputAvailable || !strings.Contains(s.Reason, "locked") {
		t.Fatalf("status %+v / %v", s, err)
	}
}
