package luna

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestSearchNavigation(t *testing.T) {
	root := t.TempDir()
	r := NewRuntime()
	defer r.Close()
	write := func(path, text string) {
		t.Helper()
		p := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("docs/a/one.md", "café\nCAFÉ\n")
	write("docs/a.md", "Café")
	write("docs/deep/two.md", "unrelated")
	write("docs/a.bin", "cafÉ\x00")
	write("docs/large.txt", strings.Repeat("z", searchFileLimit+1))
	query := protocol.SearchRequest{Path: "docs", Glob: "*.md", Query: "café", MaxResults: 2}
	first, err := r.searchFiles(t.Context(), root, query)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Truncated || first.LimitReason != "max_results" || first.NextCursor == "" || len(first.Matches) != 2 {
		t.Fatalf("first page: %+v", first)
	}
	if first.Matches[0].Path != "docs/a/one.md" || first.Matches[1].Line != 2 {
		t.Fatalf("unexpected match order: %+v", first.Matches)
	}
	query.Cursor = first.NextCursor
	second, err := r.searchFiles(t.Context(), root, query)
	if err != nil || second.Truncated || len(second.Matches) != 1 || second.Matches[0].Path != "docs/a.md" {
		t.Fatalf("second page: %+v, %v", second, err)
	}
	query.Query = "different"
	if _, err := r.searchFiles(t.Context(), root, query); err == nil {
		t.Fatal("accepted cursor belonging to another query")
	}
	query = protocol.SearchRequest{Path: "docs", Query: "café", Glob: "**/*.md", MaxResults: 3}
	all, err := r.searchFiles(t.Context(), root, query)
	if err != nil || all.Truncated || len(all.Matches) != 3 {
		t.Fatalf("exact page or ** glob incorrect: %+v, %v", all, err)
	}
	query = protocol.SearchRequest{Path: "docs", Query: "NO_MATCH", MaxResults: 1}
	empty, err := r.searchFiles(t.Context(), root, query)
	if err != nil || empty.Matches == nil || len(empty.Matches) != 0 || empty.Skipped.Binary != 1 || empty.Skipped.TooLarge != 1 {
		t.Fatalf("skip counts %+v, %v", empty, err)
	}
	query.Path = "absent"
	data, _ := json.Marshal(query)
	resp := r.Handle(t.Context(), "search_files", protocol.Request{MountPath: root, Permissions: map[string]bool{"read": true}, Payload: data})
	if resp.Code != "NOT_FOUND" {
		t.Fatalf("missing root: %+v", resp)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.searchFiles(ctx, root, protocol.SearchRequest{}); err != context.Canceled {
		t.Fatalf("canceled: %v", err)
	}
}

func TestSearchBounds(t *testing.T) {
	dir := t.TempDir()
	line := strings.Repeat("界", 2100) + "needle" + strings.Repeat("字", 900)
	file := filepath.Join(dir, "long.txt")
	if err := os.WriteFile(file, []byte(strings.Repeat(line+"\n", 180)), 0600); err != nil {
		t.Fatal(err)
	}
	req := protocol.SearchRequest{Query: "needle", MaxResults: 500}
	r := NewRuntime()
	defer r.Close()
	first, err := r.searchFiles(t.Context(), dir, req)
	if err != nil || first.LimitReason != "response_bytes" || len(first.Matches) == 0 {
		t.Fatalf("response budget not enforced, err=%v", err)
	}
	for _, m := range first.Matches {
		if !m.TextTruncated || !utf8.ValidString(m.Text) || len(m.Text) > searchSnippetLimit || !strings.Contains(m.Text, "needle") {
			t.Fatal("incorrect abbreviated match")
		}
	}
	req.Cursor = first.NextCursor
	second, err := r.searchFiles(t.Context(), dir, req)
	if err != nil || second.Truncated || len(first.Matches)+len(second.Matches) != 180 || second.Matches[0].Line != first.Matches[len(first.Matches)-1].Line+1 {
		t.Fatalf("continuation duplicated/lost matches: %v", err)
	}
}

func TestDirectoryPagesAndValidation(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 173; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("item-%03d", i)), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRuntime()
	defer r.Close()
	req := protocol.DirectoryRequest{}
	call := func(ctx context.Context, req protocol.DirectoryRequest) protocol.Response {
		p, _ := json.Marshal(req)
		return r.Handle(ctx, "list_directory", protocol.Request{MountPath: dir, Permissions: map[string]bool{"read": true}, Payload: p})
	}
	var names []string
	for {
		res := call(t.Context(), req)
		var page struct {
			Entries []struct {
				Name string
				Size int64
			}
			Next string `json:"next_cursor"`
		}
		if !res.OK || json.Unmarshal(res.Payload, &page) != nil {
			t.Fatalf("bad page: %+v", res)
		}
		if len(page.Entries) > 100 || len(page.Entries) == 0 {
			t.Fatalf("page length %d", len(page.Entries))
		}
		for _, item := range page.Entries {
			if item.Size != 3 {
				t.Fatalf("size missing for %s", item.Name)
			}
			names = append(names, item.Name)
		}
		if page.Next == "" {
			break
		}
		req.Cursor = page.Next
	}
	expected := make([]string, 173)
	for i := range expected {
		expected[i] = fmt.Sprintf("item-%03d", i)
	}
	if !reflect.DeepEqual(names, expected) {
		t.Fatal("directory page skipped, duplicated, or reordered entries")
	}
	validated := call(t.Context(), protocol.DirectoryRequest{ValidateOnly: true})
	if !validated.OK || strings.Contains(string(validated.Payload), "entries") || !strings.Contains(string(validated.Payload), "canonical_mount_path") {
		t.Fatalf("validation enumerated directory: %+v", validated)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := call(ctx, protocol.DirectoryRequest{}); got.Code != "CANCELED" {
		t.Fatalf("list ignored cancellation: %+v", got)
	}
}

// An empty match list can still have a continuation when a read budget is
// reached. Resuming must move directly to the next unexamined file.
func TestSearchContinuesAfterReadBudget(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < searchReadBudget/searchFileLimit; i++ {
		name := filepath.Join(dir, fmt.Sprintf("%02d.bin", i))
		f, err := os.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Truncate(searchFileLimit)
		if closeErr := f.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "last.txt"), []byte("found"), 0600); err != nil {
		t.Fatal(err)
	}
	r := NewRuntime()
	defer r.Close()
	req := protocol.SearchRequest{Query: "found"}
	first, err := r.searchFiles(t.Context(), dir, req)
	if err != nil || first.LimitReason != "scan_budget" || first.NextCursor == "" || len(first.Matches) != 0 || first.Skipped.Binary != searchReadBudget/searchFileLimit {
		t.Fatalf("read budget: %+v %v", first, err)
	}
	req.Cursor = first.NextCursor
	next, err := r.searchFiles(t.Context(), dir, req)
	if err != nil || next.Truncated || len(next.Matches) != 1 || next.Matches[0].Path != "last.txt" || next.Skipped.Binary != 0 {
		t.Fatalf("continuation: %+v %v", next, err)
	}
}
