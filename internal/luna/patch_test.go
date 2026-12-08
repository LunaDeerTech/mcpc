package luna

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestRuntimePatchPreservesText(t *testing.T) {
	cases := []struct {
		name, original, body, want string
	}{
		{"multiline replacement", "before\nold\nafter\n", "@@\n-old\n+first\n+second", "before\nfirst\nsecond\nafter\n"},
		{"context indentation and blank lines", "class Demo {\n\told();\n}\n", "@@\n class Demo {\n-\told();\n+\tfirst();  \n+\n+\tsecond();\n }", "class Demo {\n\tfirst();  \n\n\tsecond();\n}\n"},
		{"insert at start", "one\ntwo\n", "@@\n+zero\n one", "zero\none\ntwo\n"},
		{"insert at end", "one\n", "@@\n one\n+two\n+three", "one\ntwo\nthree\n"},
		{"delete lines", "before\none\ntwo\nafter\n", "@@\n-one\n-two", "before\nafter\n"},
		{"delete all", "one\ntwo\n", "@@\n-one\n-two", ""},
		{"multiple hunks", "one\ngap\ntwo\n", "@@\n-one\n+first\n+extra\n@@\n-two\n+second", "first\nextra\ngap\nsecond\n"},
		{"repeated context in order", "same\nsame\n", "@@\n-same\n+same\n@@\n-same\n+second", "same\nsecond\n"},
		{"CRLF file", "before\r\nold\r\nafter\r\n", "@@\n before\n-old\n+first\n+second\n after", "before\r\nfirst\r\nsecond\r\nafter\r\n"},
		{"mixed line endings", "first\r\nkeep\nold\r\nlast\n", "@@\n keep\n-old\n+new\n last", "first\r\nkeep\nnew\r\nlast\n"},
		{"mixed LF first", "first\nkeep\r\nold\nlast\r\n", "@@\n keep\n-old\n+new\n last", "first\nkeep\r\nnew\nlast\r\n"},
		{"no final newline", "old", "@@\n-old\n+first\n+second", "first\nsecond"},
		{"append without final newline", "one", "@@\n one\n+two", "one\ntwo"},
		{"delete unterminated last line", "one\r\ntwo", "@@\n-two", "one"},
		{"CRLF without final newline", "one\r\nold", "@@\n-old\n+first\n+second", "one\r\nfirst\r\nsecond"},
		{"empty file", "", "@@\n+first\n+\n+second", "first\n\nsecond\n"},
		{"blank file", "\n", "@@\n-\n+first\n+", "first\n\n"},
		{"unicode and literal escapes", "旧内容\n", "@@\n-旧内容\n+新内容\\n保留转义\n+下一行", "新内容\\n保留转义\n下一行\n"},
		{"anchor", "first\nsame\nsecond\nsame\n", "@@ second\n-same\n+changed", "first\nsame\nsecond\nchanged\n"},
		{"anchor insertion", "first\nlast\n", "@@ first\n+middle", "first\nmiddle\nlast\n"},
		{"anchor included in context", "first\nlast\n", "@@ first\n first\n+middle", "first\nmiddle\nlast\n"},
		{"end of file context", "same\ngap\nsame\n", "@@\n-same\n+last\n*** End of File", "same\ngap\nlast\n"},
		{"end of file insertion", "one", "@@\n+two\n*** End of File", "one\ntwo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "sample.txt")
			if err := os.WriteFile(target, []byte(tc.original), 0o644); err != nil {
				t.Fatal(err)
			}
			r := NewRuntime()
			defer r.Close()
			patch := "*** Begin Patch\n*** Update File: sample.txt\n" + tc.body + "\n*** End Patch\n"
			response := r.Handle(context.Background(), "apply_patch", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.PatchRequest{Patch: patch, ExpectedSHA256: sha256String([]byte(tc.original))})})
			if !response.OK {
				t.Fatalf("patch failed: %#v", response)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != tc.want {
				t.Fatalf("got %q, want %q (read error: %v)", got, tc.want, err)
			}
			var result struct{ Path, SHA256 string }
			if err := json.Unmarshal(response.Payload, &result); err != nil || result.Path != "sample.txt" || result.SHA256 != sha256String(got) {
				t.Fatalf("incorrect result: %s (error: %v)", response.Payload, err)
			}
		})
	}
}

func TestRuntimePatchRejectsWithoutWriting(t *testing.T) {
	valid := "*** Update File: sample.txt\n@@\n-old\n+new"
	cases := []struct{ name, patch, hash, code string }{
		{"multiple files", valid + "\n*** Update File: other.txt\n@@\n-old\n+second", "", "OPERATION_FAILED"},
		{"repeated file", valid + "\n" + valid, "", "OPERATION_FAILED"},
		{"add file", valid + "\n*** Add File: other.txt\n+content", "", "OPERATION_FAILED"},
		{"delete file", valid + "\n*** Delete File: other.txt", "", "OPERATION_FAILED"},
		{"move file", valid + "\n*** Move to: other.txt", "", "OPERATION_FAILED"},
		{"missing end", "*** Begin Patch\n" + valid, "", "OPERATION_FAILED"},
		{"unexpected end", valid + "\n*** End Patch", "", "OPERATION_FAILED"},
		{"trailing data", "*** Begin Patch\n" + valid + "\n*** End Patch\n+extra", "", "OPERATION_FAILED"},
		{"unknown control", valid + "\n*** Unknown", "", "OPERATION_FAILED"},
		{"unprefixed line", valid + "\ninvalid", "", "OPERATION_FAILED"},
		{"unprefixed blank", valid + "\n\n+extra", "", "OPERATION_FAILED"},
		{"empty hunk", valid + "\n@@", "", "OPERATION_FAILED"},
		{"empty anchor", "*** Update File: sample.txt\n@@ \n-old\n+new", "", "OPERATION_FAILED"},
		{"unified diff header", "*** Update File: sample.txt\n@@ -1,2 +1,2 @@\n-old\n+new", "", "OPERATION_FAILED"},
		{"context only", "*** Update File: sample.txt\n@@\n old", "", "OPERATION_FAILED"},
		{"body before hunk", "*** Update File: sample.txt\n-old\n+new", "", "OPERATION_FAILED"},
		{"missing file", "@@\n-old\n+new", "", "OPERATION_FAILED"},
		{"empty path", "*** Update File: \n@@\n-old\n+new", "", "OPERATION_FAILED"},
		{"root path", "*** Update File: .\n@@\n-old\n+new", "", "OPERATION_FAILED"},
		{"path traversal", "*** Update File: ../sample.txt\n@@\n-old\n+new", "", "PATH_OUTSIDE_MOUNT"},
		{"after EOF", valid + "\n*** End of File\n+extra", "", "OPERATION_FAILED"},
		{"second hunk after EOF", valid + "\n*** End of File\n@@\n-old\n+extra", "", "OPERATION_FAILED"},
		{"NUL text", valid + "\n+\x00", "", "OPERATION_FAILED"},
		{"invalid UTF8", valid + "\n+\xff", "", "OPERATION_FAILED"},
		{"second hunk conflict", valid + "\n@@\n-missing\n+extra", "", "CONFLICT"},
		{"whitespace mismatch", "*** Update File: sample.txt\n@@\n- old\n+new", "", "CONFLICT"},
		{"anchor conflict", "*** Update File: sample.txt\n@@ missing\n-old\n+new", "", "CONFLICT"},
		{"EOF conflict", "*** Update File: sample.txt\n@@\n-old\n+new\n*** End of File", "", "CONFLICT"},
		{"unanchored insertion", "*** Update File: sample.txt\n@@\n+new", "", "CONFLICT"},
		{"stale hash", valid, sha256String([]byte("stale")), "CONFLICT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			const original = "old\ntail\n"
			for _, name := range []string{"sample.txt", "other.txt"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(original), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r := NewRuntime()
			defer r.Close()
			// Call the parser directly for invalid UTF-8: JSON marshaling replaces it.
			if tc.name == "invalid UTF8" {
				if _, _, err := parsePatch(tc.patch); err == nil {
					t.Fatal("invalid UTF-8 patch accepted")
				}
			} else {
				response := r.Handle(context.Background(), "apply_patch", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.PatchRequest{Patch: tc.patch, ExpectedSHA256: tc.hash})})
				if response.OK || response.Code != tc.code {
					t.Fatalf("expected %s, got %#v", tc.code, response)
				}
			}
			for _, name := range []string{"sample.txt", "other.txt"} {
				got, err := os.ReadFile(filepath.Join(root, name))
				if err != nil || string(got) != original {
					t.Fatalf("%s changed after rejection: %q (error: %v)", name, got, err)
				}
			}
		})
	}
}

func TestRuntimePatchAcceptsCRLFAndBarePatch(t *testing.T) {
	for _, separator := range []string{"\n", "\r\n"} {
		for _, wrapped := range []bool{false, true} {
			root := t.TempDir()
			target := filepath.Join(root, "sample.txt")
			if err := os.WriteFile(target, []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			patch := "*** Update File: sample.txt\n@@\n-old\n+new"
			if wrapped {
				patch = "*** Begin Patch\n" + patch + "\n*** End Patch"
			}
			patch = strings.ReplaceAll(patch+"\n", "\n", separator)
			r := NewRuntime()
			_, err := r.applyPatch(t.Context(), root, protocol.PatchRequest{Patch: patch})
			r.Close()
			if err != nil {
				t.Fatalf("separator=%q wrapped=%v: %v", separator, wrapped, err)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != "new\n" {
				t.Fatalf("patch transport changed file line endings: %q (%v)", got, err)
			}
		}
	}
}

func TestRuntimeConcurrentPatchesUseExpectedHash(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "sample.txt")
	const original = "old\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	var wg sync.WaitGroup
	responses := make(chan protocol.Response, 2)
	start := make(chan struct{})
	for _, text := range []string{"first", "second"} {
		wg.Go(func() {
			<-start
			responses <- r.Handle(context.Background(), "apply_patch", protocol.Request{MountPath: root, Permissions: map[string]bool{"write": true}, Payload: mustPayload(protocol.PatchRequest{Patch: "*** Update File: sample.txt\n@@\n-old\n+" + text, ExpectedSHA256: sha256String([]byte(original))})})
		})
	}
	close(start)
	wg.Wait()
	close(responses)
	successes := 0
	for response := range responses {
		if response.OK {
			successes++
		} else if response.Code != "CONFLICT" {
			t.Fatalf("unexpected error: %#v", response)
		}
	}
	got, err := os.ReadFile(target)
	if successes != 1 || err != nil || (string(got) != "first\n" && string(got) != "second\n") {
		t.Fatalf("successes=%d final=%q error=%v", successes, got, err)
	}
}
