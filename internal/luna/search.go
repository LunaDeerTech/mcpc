package luna

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

const (
	searchFileLimit    = 4 << 20
	searchReadBudget   = 64 << 20
	searchEntryBudget  = 8192
	searchOutputBudget = 512 << 10
	searchSnippetLimit = 4096
)

type searchMatch struct {
	Path          string `json:"path"`
	Line          int    `json:"line"`
	Text          string `json:"text"`
	TextTruncated bool   `json:"text_truncated,omitempty"`
}

type searchPage struct {
	Matches     []searchMatch `json:"matches"`
	Truncated   bool          `json:"truncated"`
	NextCursor  string        `json:"next_cursor,omitempty"`
	LimitReason string        `json:"limit_reason,omitempty"`
	Skipped     struct {
		TooLarge   int `json:"too_large"`
		Binary     int `json:"binary"`
		Unreadable int `json:"unreadable"`
		NonRegular int `json:"non_regular"`
	} `json:"skipped"`
}

type searchCursor struct {
	Key  string `json:"key"`
	Path string `json:"path"`
	Line int    `json:"line"`
}

// Traverse sorted names in bounded batches. When continuing, each ancestor
// starts at the cursor's child instead of rereading preceding subtrees.
func walkSearchTree(ctx context.Context, root *os.Root, base, resume string, visit fs.WalkDirFunc) error {
	info, err := root.Stat(base)
	if err != nil {
		return err
	}
	var walk func(string, fs.DirEntry) error
	walk = func(full string, entry fs.DirEntry) error {
		if err := visit(full, entry, nil); err != nil {
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		prefix := full + "/"
		if full == "." {
			prefix = ""
		}
		after, inclusive := "", false
		if resume != full && strings.HasPrefix(resume, prefix) {
			after, _, _ = strings.Cut(strings.TrimPrefix(resume, prefix), "/")
			inclusive = after != ""
		}
		const batchSize = 512
		for {
			dir, err := root.Open(full)
			if err != nil {
				return visit(full, entry, err)
			}
			batch, err := directoryPage(ctx, dir, after, inclusive, batchSize, func(s string) string { return s })
			_ = dir.Close()
			if err != nil {
				return visit(full, entry, err)
			}
			for _, candidate := range batch[:min(batchSize, len(batch))] {
				child := candidate.entry
				if err := walk(path.Join(full, child.Name()), child); err != nil {
					return err
				}
			}
			if len(batch) <= batchSize {
				return nil
			}
			after = batch[batchSize-1].entry.Name()
			inclusive = false
		}
	}
	err = walk(base, fs.FileInfoToDirEntry(info))
	if err == fs.SkipAll {
		return nil
	}
	return err
}

// A bare name pattern applies to every basename. Patterns with slashes are
// relative to the search root. Each ** component can span zero or more folders.
func compileSearchGlob(glob string) (func(string, string) bool, error) {
	if glob == "" {
		return func(string, string) bool { return true }, nil
	}
	parts := strings.Split(glob, "/")
	for _, part := range parts {
		if _, err := path.Match(part, ""); err != nil {
			return nil, err
		}
	}
	if len(parts) == 1 {
		return func(_ string, full string) bool { ok, _ := path.Match(glob, path.Base(full)); return ok }, nil
	}
	match := func(name string) bool {
		if !strings.Contains(glob, "**") {
			ok, _ := path.Match(glob, name)
			return ok
		}
		names := strings.Split(name, "/")
		reachable := make([]bool, len(names)+1)
		reachable[0] = true
		for _, part := range parts {
			if part == "**" {
				for j := 1; j < len(reachable); j++ {
					reachable[j] = reachable[j] || reachable[j-1]
				}
				continue
			}
			for j := len(names); j > 0; j-- {
				ok, _ := path.Match(part, names[j-1])
				reachable[j] = reachable[j-1] && ok
			}
			reachable[0] = false
		}
		return reachable[len(names)]
	}
	return func(relative, full string) bool {
		// Also accept older callers' mount-relative path patterns.
		return match(relative) || (relative != full && match(full))
	}, nil
}

// Cap each read so cancellation is observed during a long file as well as
// between files. The buffer is reused for all eligible files on this page.
type searchReader struct {
	ctx context.Context
	r   io.Reader
}

func (r searchReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p[:min(len(p), 32<<10)])
}

func (r *Runtime) searchFiles(ctx context.Context, rootPath string, req protocol.SearchRequest) (*searchPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	base, err := cleanRelative(req.Path)
	if err != nil {
		return nil, err
	}
	base = filepath.ToSlash(base)
	if req.MaxResults == 0 {
		req.MaxResults = 100
	}
	if req.MaxResults < 1 || req.MaxResults > 500 {
		return nil, errors.New("max_results must be between 1 and 500")
	}
	glob, err := compileSearchGlob(req.Glob)
	if err != nil {
		return nil, fmt.Errorf("invalid search glob: %w", err)
	}
	pattern := req.Query
	if !req.Regex {
		pattern = regexp.QuoteMeta(pattern)
	}
	if !req.CaseSensitive {
		pattern = "(?i)" + pattern
	}
	matcher, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid search expression: %w", err)
	}
	query, _ := json.Marshal([]any{rootPath, base, req.Query, req.Glob, req.Regex, req.CaseSensitive})
	sum := sha256.Sum256(query)
	key := hex.EncodeToString(sum[:16])
	var start searchCursor
	if req.Cursor != "" {
		if len(req.Cursor) > 32<<10 {
			return nil, errors.New("invalid search cursor")
		}
		raw, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(raw, &start) != nil || start.Key != key || start.Line < 1 || !fs.ValidPath(start.Path) {
			return nil, errors.New("cursor does not match this search")
		}
	}
	out := &searchPage{Matches: []searchMatch{}}
	stopAt := func(full string, line int, reason string) error {
		cursor, _ := json.Marshal(searchCursor{key, full, line})
		out.NextCursor = base64.RawURLEncoding.EncodeToString(cursor)
		out.Truncated = true
		out.LimitReason = reason
		return fs.SkipAll
	}
	var entries, readBytes, outputBytes int
	var content bytes.Buffer
	err = walkSearchTree(ctx, root, base, start.Path, func(full string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if full == base {
				return walkErr
			}
			out.Skipped.Unreadable++
			return nil
		}
		if entries >= searchEntryBudget || readBytes >= searchReadBudget {
			return stopAt(full, 1, "scan_budget")
		}
		entries++
		if entry.IsDir() {
			return nil
		}
		relative := strings.TrimPrefix(full, base+"/")
		if full == base {
			relative = path.Base(full)
		}
		if !glob(relative, full) {
			return nil
		}
		info, err := root.Stat(full)
		if err != nil {
			if full == base {
				return err
			}
			out.Skipped.Unreadable++
			return nil
		}
		if !info.Mode().IsRegular() {
			out.Skipped.NonRegular++
			return nil
		}
		if info.Size() > searchFileLimit {
			out.Skipped.TooLarge++
			return nil
		}
		if readBytes > 0 && info.Size() > int64(searchReadBudget-readBytes) {
			return stopAt(full, 1, "scan_budget")
		}
		file, err := root.Open(full)
		if err != nil {
			if full == base {
				return err
			}
			out.Skipped.Unreadable++
			return nil
		}
		content.Reset()
		n, err := content.ReadFrom(searchReader{ctx, io.LimitReader(file, searchFileLimit+1)})
		_ = file.Close()
		readBytes += int(n)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if full == base {
				return err
			}
			out.Skipped.Unreadable++
			return nil
		}
		if n > searchFileLimit {
			out.Skipped.TooLarge++
			return nil
		}
		data := content.Bytes()
		if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
			out.Skipped.Binary++
			return nil
		}
		for line := 1; ; line++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			text, remaining, more := bytes.Cut(data, []byte{'\n'})
			if full != start.Path || line >= start.Line {
				if index := matcher.FindIndex(text); index != nil {
					if len(out.Matches) >= req.MaxResults {
						return stopAt(full, line, "max_results")
					}
					item := searchMatch{Path: full, Line: line}
					item.Text, item.TextTruncated = searchSnippet(text, index[0])
					encoded, _ := json.Marshal(item)
					if outputBytes+len(encoded)+1 > searchOutputBudget && len(out.Matches) > 0 {
						return stopAt(full, line, "response_bytes")
					}
					out.Matches = append(out.Matches, item)
					outputBytes += len(encoded) + 1
				}
			}
			if !more {
				break
			}
			data = remaining
		}
		return nil
	})
	return out, err
}

func searchSnippet(line []byte, match int) (string, bool) {
	if len(line) <= searchSnippetLimit {
		return string(line), false
	}
	start := max(0, min(match-searchSnippetLimit/4, len(line)-searchSnippetLimit))
	for start > 0 && !utf8.RuneStart(line[start]) {
		start--
	}
	end := min(start+searchSnippetLimit, len(line))
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	return string(line[start:end]), true
}
