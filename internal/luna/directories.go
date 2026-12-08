package luna

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

type directoryCandidate struct {
	entry   fs.DirEntry
	sortKey string
}

func (r *Runtime) listDirectory(ctx context.Context, rootPath string, req protocol.DirectoryRequest) (any, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(req.Path)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if req.ValidateOnly {
		info, err := dir.Stat()
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("mount must be a directory")
		}
		return map[string]string{"canonical_mount_path": canonicalPath(rootPath)}, nil
	}
	limit := req.Limit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 500 {
		return nil, errors.New("directory limit must be between 1 and 500")
	}
	if len(req.Cursor) > 2048 {
		return nil, errors.New("invalid directory cursor")
	}
	cursor, err := base64.RawURLEncoding.DecodeString(req.Cursor)
	if err != nil || strings.ContainsAny(string(cursor), "/\x00") {
		return nil, errors.New("invalid directory cursor")
	}
	candidates, err := directoryPage(ctx, dir, string(cursor), false, limit, strings.ToLower)
	if err != nil {
		return nil, err
	}
	type item struct {
		Name string `json:"name"`
		Dir  bool   `json:"directory"`
		Size int64  `json:"size,omitempty"`
	}
	items := make([]item, 0, min(len(candidates), limit))
	result := map[string]any{"path": req.Path, "canonical_mount_path": canonicalPath(rootPath)}
	if len(candidates) > limit {
		candidates = candidates[:limit]
		last := candidates[limit-1].entry.Name()
		result["next_cursor"] = base64.RawURLEncoding.EncodeToString([]byte(last))
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := c.entry.Name()
		item := item{Name: name, Dir: c.entry.IsDir()}
		if !item.Dir {
			if info, err := c.entry.Info(); err == nil {
				item.Size = info.Size()
			}
		}
		items = append(items, item)
	}
	result["entries"] = items
	return result, nil
}

func directoryPage(ctx context.Context, dir *os.File, after string, inclusive bool, limit int, keyFor func(string) string) ([]directoryCandidate, error) {
	afterKey := keyFor(after)
	// Keep just the first page after the cursor. Directory order from the OS is
	// not stable, and retrieving metadata for every entry is costly on network mounts.
	candidates := make([]directoryCandidate, 0, limit+129)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := dir.ReadDir(128)
		if err != nil && err != io.EOF {
			return nil, err
		}
		for _, entry := range batch {
			name := entry.Name()
			key := keyFor(name)
			if key > afterKey || key == afterKey && (name > after || inclusive && name == after) {
				candidates = append(candidates, directoryCandidate{entry, key})
			}
		}
		if len(candidates) > limit+1 || err == io.EOF {
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].sortKey == candidates[j].sortKey {
					return candidates[i].entry.Name() < candidates[j].entry.Name()
				}
				return candidates[i].sortKey < candidates[j].sortKey
			})
			if len(candidates) > limit+1 {
				candidates = candidates[:limit+1]
			}
		}
		if err == io.EOF {
			break
		}
	}
	return candidates, nil
}
