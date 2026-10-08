//go:build darwin

package computer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// The native helper is signed at build time and embedded in release binaries.
// Keeping it at a stable, private path lets macOS remember its TCC permissions.
type darwinBackend struct{}

func newBackend() Backend { return &darwinBackend{} }

type nativeRequest struct {
	Operation string                          `json:"operation"`
	Action    *protocol.ComputerActionRequest `json:"action,omitempty"`
}
type nativeResponse struct {
	Status *protocol.ComputerStatus `json:"status,omitempty"`
	PNG    []byte                   `json:"png,omitempty"`
	Error  string                   `json:"error,omitempty"`
}

func (b *darwinBackend) Status(ctx context.Context) (protocol.ComputerStatus, error) {
	result := protocol.ComputerStatus{Platform: "darwin", Backend: "CoreGraphics/ScreenCaptureKit"}
	if len(macOSHelper) == 0 {
		result.Reason = "This development build does not embed the macOS computer helper. On macOS run make build, or install an official Luna release."
		return result, nil
	}
	response, err := b.call(ctx, nativeRequest{Operation: "status"})
	if err != nil {
		return result, err
	}
	if response.Status == nil {
		return result, errors.New("macOS computer helper returned no status")
	}
	return *response.Status, nil
}
func (b *darwinBackend) Screenshot(ctx context.Context) (image.Image, error) {
	response, err := b.call(ctx, nativeRequest{Operation: "screenshot"})
	if err != nil {
		return nil, err
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(response.PNG))
	if err != nil {
		return nil, fmt.Errorf("decode macOS screenshot header: %w", err)
	}
	if config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 64<<20 {
		return nil, errors.New("macOS screenshot exceeds the supported display size")
	}
	img, _, err := image.Decode(bytes.NewReader(response.PNG))
	if err != nil {
		return nil, fmt.Errorf("decode macOS screenshot: %w", err)
	}
	return img, nil
}
func (b *darwinBackend) Action(ctx context.Context, action protocol.ComputerActionRequest) error {
	_, err := b.call(ctx, nativeRequest{Operation: "action", Action: &action})
	return err
}

func helperPath() (string, error) {
	if len(macOSHelper) == 0 {
		return "", errors.New("macOS computer helper is not embedded; run make build on macOS or install an official Luna release")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate macOS helper cache: %w", err)
	}
	return extractHelper(cache, macOSHelper)
}

func extractHelper(cache string, helper []byte) (string, error) {
	digest := sha256.Sum256(helper)
	dir := filepath.Join(cache, "mcpc", "computer", hex.EncodeToString(digest[:]))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "luna-computer-helper")
	// Verify before executing even when a prior Luna process populated the cache.
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0700 && info.Size() == int64(len(helper)) {
		if data, err := os.ReadFile(path); err == nil && bytes.Equal(data, helper) {
			return path, nil
		}
	}
	file, err := os.CreateTemp(dir, ".helper-*")
	if err != nil {
		return "", err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if _, err := file.Write(helper); err != nil {
		file.Close()
		return "", err
	}
	if err := file.Chmod(0700); err != nil {
		file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}

// A helper can return a large PNG before Luna encodes its size-bounded MCP result.
// Bound both streams independently to prevent an OS error from filling memory.
type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("macOS helper output exceeded limit")
	}
	return b.Buffer.Write(p)
}
func (b *darwinBackend) call(ctx context.Context, request nativeRequest) (nativeResponse, error) {
	var response nativeResponse
	path, err := helperPath()
	if err != nil {
		return response, err
	}
	input, err := json.Marshal(request)
	if err != nil {
		return response, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, path)
	command.Stdin = bytes.NewReader(input)
	stdout := &cappedBuffer{limit: 96 << 20}
	stderr := &cappedBuffer{limit: 8 << 10}
	command.Stdout, command.Stderr = stdout, stderr
	// The native helper handles TERM by releasing held inputs before it exits.
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 2 * time.Second
	err = command.Run()
	if ctx.Err() != nil {
		return response, ctx.Err()
	}
	if err != nil {
		return response, fmt.Errorf("macOS computer helper: %w (%s)", err, stderr.String())
	}
	decoder := json.NewDecoder(&stdout.Buffer)
	if err := decoder.Decode(&response); err != nil {
		return response, fmt.Errorf("decode macOS helper response: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return response, errors.New("macOS helper returned trailing output")
	}
	if response.Error != "" {
		return response, errors.New(response.Error)
	}
	return response, nil
}
