package luna

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/google/uuid"
)

// Stage every regular file before modifying the destination. Directory copies
// merge into the target, preserving entries which are absent from the source.
func (r *Runtime) copyPath(ctx context.Context, rootPath string, req protocol.MoveCopyRequest) (any, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	source, err := cleanRelative(req.Source)
	if err != nil {
		return nil, err
	}
	target, err := cleanRelative(req.Target)
	if err != nil || target == "." {
		return nil, errors.New("invalid target path")
	}
	info, err := root.Lstat(source)
	if err != nil {
		return nil, err
	}
	if source == target || (info.IsDir() && pathIsDescendant(target, source)) {
		return nil, errors.New("copy source and target overlap")
	}

	parent := filepath.Dir(target)
	var missingParents []string
	for {
		parentInfo, statErr := root.Stat(parent)
		if statErr == nil {
			if !parentInfo.IsDir() {
				return nil, fmt.Errorf("copy target parent is not a directory: %s", parent)
			}
			break
		}
		if !info.IsDir() || !errors.Is(statErr, fs.ErrNotExist) {
			return nil, statErr
		}
		missingParents = append(missingParents, parent)
		parent = filepath.Dir(parent)
	}
	stage := filepath.Join(parent, ".mcpc-copy-"+uuid.NewString())
	if err := root.Mkdir(stage, 0700); err != nil {
		return nil, err
	}
	cleanStage := true
	defer func() {
		if cleanStage {
			_ = root.RemoveAll(stage)
		}
	}()
	stageInfo, err := root.Stat(stage)
	if err != nil {
		return nil, err
	}

	var plan []copyEntry
	for i := len(missingParents) - 1; i >= 0; i-- {
		plan = append(plan, copyEntry{dest: missingParents[i], dir: true, mode: 0755})
	}
	err = fs.WalkDir(root.FS(), filepath.ToSlash(source), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		path = filepath.FromSlash(path)
		src, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if os.SameFile(src, stageInfo) {
			return errors.New("target is inside source directory")
		}
		if src.Mode()&os.ModeSymlink != 0 {
			return errors.New("symbolic-link copy is not supported")
		}
		if !src.IsDir() && !src.Mode().IsRegular() {
			return errors.New("only regular files and directories can be copied")
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		item := copyEntry{dest: filepath.Join(target, rel), dir: src.IsDir(), mode: src.Mode().Perm()}
		old, err := root.Lstat(item.dest)
		switch {
		case err == nil:
			if os.SameFile(src, old) {
				return fmt.Errorf("source and target refer to the same file: %s", item.dest)
			}
			if (!old.IsDir() && !old.Mode().IsRegular()) || old.IsDir() != src.IsDir() {
				return fmt.Errorf("incompatible existing copy target: %s", item.dest)
			}
			if old.IsDir() {
				return nil
			}
			item.old = old
			item.mode = old.Mode().Perm()
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if !item.dir {
			item.prepared = filepath.Join(stage, fmt.Sprintf("new-%d", len(plan)))
			if err := stageRegular(ctx, root, path, item.prepared, item.mode, item.old != nil); err != nil {
				return err
			}
		}
		plan = append(plan, item)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Publishing one file only needs the atomic rename. For a merge, keep
	// overwritten files so a later failure can undo earlier publications.
	for i := range plan {
		item := &plan[i]
		err = ctx.Err()
		if err == nil {
			err = item.publish(root, stage, i, len(plan) > 1)
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		for i := len(plan) - 1; i >= 0; i-- {
			item := &plan[i]
			if item.dir {
				if err = root.Chmod(item.dest, item.mode); err != nil {
					break
				}
			}
		}
	}
	if err != nil {
		if rollbackErr := undoCopy(root, plan); rollbackErr != nil {
			cleanStage = false
			return nil, fmt.Errorf("%w; rollback incomplete (recovery files at %s): %v", err, stage, rollbackErr)
		}
		return nil, err
	}
	result := map[string]any{"source": req.Source, "target": req.Target}
	if info.IsDir() {
		result["directory"] = true
	} else {
		result["size"] = info.Size()
	}
	return result, nil
}

type copyEntry struct {
	dest, prepared, backup string
	mode                   os.FileMode
	old                    fs.FileInfo
	dir, changed           bool
}

func (e *copyEntry) publish(root *os.Root, stage string, index int, keepBackup bool) error {
	// Do not overwrite a replacement that appeared while staging. Luna's
	// own mutations share the lock; this also catches external file renames.
	current, err := root.Lstat(e.dest)
	switch {
	case e.old == nil && err == nil:
		return fmt.Errorf("conflict: copy destination appeared: %s", e.dest)
	case errors.Is(err, fs.ErrNotExist) && e.old != nil:
		return fmt.Errorf("conflict: copy destination disappeared: %s", e.dest)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case current != nil && (!os.SameFile(e.old, current) || e.old.Size() != current.Size() || !e.old.ModTime().Equal(current.ModTime())):
		return fmt.Errorf("conflict: copy destination changed: %s", e.dest)
	}
	if e.dir {
		if err := root.Mkdir(e.dest, e.mode|0700); err != nil {
			return err
		}
		e.changed = true
		created, err := root.Stat(e.dest)
		if err != nil {
			return err
		}
		// Keep the caller's umask for newly created directories.
		e.mode &= created.Mode().Perm()
	} else {
		if e.old != nil && keepBackup {
			backup := filepath.Join(stage, fmt.Sprintf("old-%d", index))
			if err := root.Rename(e.dest, backup); err != nil {
				return err
			}
			e.changed, e.backup = true, backup
		}
		if err := root.Rename(e.prepared, e.dest); err != nil {
			return err
		}
	}
	e.changed = true
	return nil
}

func undoCopy(root *os.Root, plan []copyEntry) error {
	var failures []error
	// Undo final directory permissions before removing their contents.
	for _, e := range plan {
		if e.dir && e.changed {
			if err := root.Chmod(e.dest, 0700); err != nil {
				failures = append(failures, err)
			}
		}
	}
	for i := len(plan) - 1; i >= 0; i-- {
		e := &plan[i]
		if !e.changed {
			continue
		}
		var err error
		if e.backup != "" {
			err = root.Rename(e.backup, e.dest)
		} else {
			err = root.Remove(e.dest)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

type fileContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r fileContextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(b)
}

func stageRegular(ctx context.Context, root *os.Root, source, prepared string, mode fs.FileMode, replacing bool) error {
	src, err := root.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	before, err := src.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("source is no longer a regular file")
	}
	dst, err := root.OpenFile(prepared, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err = io.Copy(dst, fileContextReader{ctx, src}); err == nil && replacing {
		err = dst.Chmod(mode)
	}
	if err == nil {
		err = dst.Sync()
	}
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	after, err := src.Stat()
	if err != nil {
		return err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return fmt.Errorf("conflict: source changed during copy: %s", source)
	}
	return nil
}
