package luna

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestRuntimePathAndOptimisticWrite(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	bad := r.Handle(context.Background(), "read_file", protocol.Request{MountPath: root, Permissions: map[string]bool{"read": true}, Payload: mustPayload(protocol.FileReadRequest{Path: "../hello.txt"})})
	if bad.OK || bad.Code != "PATH_OUTSIDE_MOUNT" {
		t.Fatalf("expected path rejection, got %#v", bad)
	}
	read := r.Handle(context.Background(), "read_file", protocol.Request{MountPath: root, Permissions: map[string]bool{"read": true}, Payload: mustPayload(protocol.FileReadRequest{Path: "hello.txt"})})
	if !read.OK {
		t.Fatalf("read failed: %#v", read)
	}
	var result protocol.FileResult
	if err := json.Unmarshal(read.Payload, &result); err != nil {
		t.Fatal(err)
	}
	if result.SHA256 != sha256String([]byte("hello\nworld\n")) {
		t.Fatalf("hash should cover complete file, got %s", result.SHA256)
	}
	write := r.Handle(context.Background(), "write_file", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.FileWriteRequest{Path: "hello.txt", Content: "updated", ExpectedSHA256: result.SHA256})})
	if !write.OK {
		t.Fatalf("write failed: %#v", write)
	}
	conflict := r.Handle(context.Background(), "write_file", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.FileWriteRequest{Path: "hello.txt", Content: "stale", ExpectedSHA256: result.SHA256})})
	if conflict.OK || conflict.Code != "CONFLICT" {
		t.Fatalf("expected optimistic-lock conflict, got %#v", conflict)
	}
	patch := r.Handle(context.Background(), "apply_patch", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.PatchRequest{Patch: "*** Begin Patch\n*** Update File: hello.txt\n@@\n-updated\n+patched\n*** End Patch"})})
	if !patch.OK {
		t.Fatalf("patch failed: %#v", patch)
	}
	data, err := os.ReadFile(filepath.Join(root, "hello.txt"))
	if err != nil || string(data) != "patched" {
		t.Fatalf("unexpected patched file %q: %v", data, err)
	}
}

func TestRuntimeCopyDirectoryAndRejectSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "source", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "source", "nested", "hello.txt"), []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	copyResult := r.Handle(context.Background(), "copy_path", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.MoveCopyRequest{Source: "source", Target: "copied"})})
	if !copyResult.OK {
		t.Fatalf("directory copy failed: %#v", copyResult)
	}
	data, err := os.ReadFile(filepath.Join(root, "copied", "nested", "hello.txt"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("unexpected copied file %q: %v", data, err)
	}

	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	symlinkResult := r.Handle(context.Background(), "copy_path", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.MoveCopyRequest{Source: "link", Target: "link-copy"})})
	if symlinkResult.OK {
		t.Fatal("expected symbolic-link copy to be rejected")
	}
}

func TestRuntimeEnforcesPermissionSnapshot(t *testing.T) {
	root := t.TempDir()
	r := NewRuntime()
	defer r.Close()
	result := r.Handle(context.Background(), "write_file", protocol.Request{
		MountPath:   root,
		Permissions: map[string]bool{"read": true},
		Payload:     mustPayload(protocol.FileWriteRequest{Path: "blocked.txt", Content: "nope"}),
	})
	if result.OK || result.Code != "PERMISSION_DENIED" {
		t.Fatalf("expected write permission rejection, got %#v", result)
	}
}

func TestRuntimeRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	result := r.Handle(context.Background(), "read_file", protocol.Request{MountPath: root, Permissions: map[string]bool{"read": true}, Payload: mustPayload(protocol.FileReadRequest{Path: "link/secret.txt"})})
	if result.OK || result.Code != "PATH_OUTSIDE_MOUNT" {
		t.Fatalf("expected symlink escape rejection, got %#v", result)
	}
}

func TestRuntimeCommandTimeoutKillsProcessGroup(t *testing.T) {
	r := NewRuntime()
	defer r.Close()
	started := time.Now()
	command := "sleep 10 & wait"
	if runtime.GOOS == "windows" {
		command = "ping -n 11 127.0.0.1 >NUL"
	}
	result := r.Handle(context.Background(), "run_command", protocol.Request{
		MountPath:   t.TempDir(),
		Permissions: map[string]bool{"execute": true},
		Payload: mustPayload(protocol.RunCommandRequest{
			Command: command,
			Timeout: 1,
		}),
	})
	if result.OK || result.Code != "TIMEOUT" {
		t.Fatalf("expected command timeout, got %#v", result)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("process group was not terminated promptly: %s", elapsed)
	}
}

func mustPayload(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}
