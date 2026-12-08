package luna

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestFileUpdatesKeepPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := t.TempDir()
	r := NewRuntime()
	defer r.Close()
	for _, op := range []string{"write_file", "apply_patch"} {
		path := filepath.Join(dir, op)
		if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0751); err != nil {
			t.Fatal(err)
		}
		req := protocol.Request{MountPath: dir, Permissions: map[string]bool{"write": true}}
		if op == "write_file" {
			req.Payload = mustPayload(protocol.FileWriteRequest{Path: op, Content: "new\n"})
		} else {
			req.Payload = mustPayload(protocol.PatchRequest{Patch: "*** Update File: " + op + "\n@@\n-old\n+new"})
		}
		if res := r.Handle(t.Context(), op, req); !res.OK {
			t.Fatal(res.Message)
		}
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm() != 0751 {
			t.Fatalf("%s did not preserve permissions: %v %v", op, st, err)
		}
	}
}

func TestFileReadSnapshotAndOffsets(t *testing.T) {
	r := NewRuntime()
	defer r.Close()
	dir := t.TempDir()
	data := []byte("a中b")
	file := filepath.Join(dir, "text")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		offset, limit, next int64
		omit                bool
	}{{0, 1, 1, false}, {1, 3, 4, false}, {1, 3, 4, true}, {4, 3, 0, true}, {9, 3, 0, false}} {
		got, err := r.readFile(t.Context(), dir, protocol.FileReadRequest{Path: "text", Limit: test.limit, Offset: test.offset, OmitSHA256: test.omit})
		if err != nil {
			t.Fatal(err)
		}
		wantHash := fmt.Sprintf("%x", sha256.Sum256(data))
		if test.omit {
			wantHash = ""
		}
		start := min(test.offset, int64(len(data)))
		end := min(start+test.limit, int64(len(data)))
		if got.Encoding != "utf8" || got.Content != string(data[start:end]) || got.SHA256 != wantHash || got.NextOffset != test.next || (got.Truncated != (test.next != 0)) {
			t.Fatalf("request %+v -> %+v", test, got)
		}
	}
	if runtime.GOOS == "windows" {
		return
	} // Atomic rename against an open reader is platform dependent.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	a, b := bytes.Repeat([]byte("a"), 64<<10), bytes.Repeat([]byte("b"), 64<<10)
	go func() {
		for i := 0; ctx.Err() == nil; i++ {
			content := a
			if i%2 == 0 {
				content = b
			}
			if err := os.WriteFile(file+".next", content, 0600); err != nil {
				done <- err
				return
			}
			if err := os.Rename(file+".next", file); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for range 30 {
		got, err := r.readFile(t.Context(), dir, protocol.FileReadRequest{Path: "text"})
		if err != nil {
			t.Fatal(err)
		}
		if got.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(got.Content))) || got.Size != int64(len(got.Content)) {
			t.Fatal("response mixed two versions of a file")
		}
	}
}

func TestCopyRejectsAliasesAndLeavesFailedMergeIntact(t *testing.T) {
	r := NewRuntime()
	defer r.Close()
	dir := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		d, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(d)
	}
	write("file", "saved")
	if err := os.Link(filepath.Join(dir, "file"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.copyPath(t.Context(), dir, protocol.MoveCopyRequest{Source: "file", Target: "alias"}); err == nil || read("file") != "saved" {
		t.Fatal("copy destroyed an existing file alias")
	}

	for _, path := range []string{"src", "src/z", "dst"} {
		if err := os.Mkdir(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("src/a", "new")
	write("dst/a", "old")
	write("dst/z", "file/dir conflict")
	write("dst/keep", "keep")
	req := protocol.MoveCopyRequest{Source: "src", Target: "dst"}
	if _, err := r.copyPath(t.Context(), dir, req); err == nil || read("dst/a") != "old" {
		t.Fatal("failed directory copy modified the destination")
	}
	if err := os.Remove(filepath.Join(dir, "dst/z")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.copyPath(t.Context(), dir, req); err != nil || read("dst/a") != "new" || read("dst/keep") != "keep" {
		t.Fatal("failed compatible merge", err)
	}
	if _, err := r.copyPath(t.Context(), dir, protocol.MoveCopyRequest{Source: "src", Target: "missing/parents/target"}); err != nil || read("missing/parents/target/a") != "new" {
		t.Fatal("copy did not create destination directory parents", err)
	}
	stale, err := filepath.Glob(filepath.Join(dir, ".mcpc-copy-*"))
	if err != nil || len(stale) != 0 {
		t.Fatalf("copy left staging behind: %v %v", stale, err)
	}
}

func TestFailedPublicationRestoresEarlierChanges(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("stage", 0700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"first": "a", "second": "b", "stage/ready": "new"} {
		if err := root.WriteFile(name, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := root.Stat("first")
	b, _ := root.Stat("second")
	plan := []copyEntry{{dest: "first", old: a, prepared: "stage/ready"}, {dest: "second", old: b, prepared: "stage/missing"}}
	if err := plan[0].publish(root, "stage", 0, true); err != nil {
		t.Fatal(err)
	}
	if err := plan[1].publish(root, "stage", 1, true); err == nil {
		t.Fatal("unexpected success")
	}
	if err := undoCopy(root, plan); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"first": "a", "second": "b"} {
		data, err := root.ReadFile(name)
		if err != nil || string(data) != want {
			t.Fatalf("%s was not restored: %q %v", name, data, err)
		}
	}
}
