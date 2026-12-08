//go:build darwin

package computer

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDarwinHelperStatus(t *testing.T) {
	status, err := newBackend().Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Platform != "darwin" || status.Backend == "" {
		t.Fatalf("invalid status: %+v", status)
	}
	if len(macOSHelper) == 0 {
		if status.CaptureAvailable || status.InputAvailable || !strings.Contains(status.Reason, "not embed") {
			t.Fatalf("missing-helper build must explain unavailable desktop: %+v", status)
		}
	} else if (!status.CaptureAvailable || !status.InputAvailable) && status.Reason == "" {
		t.Fatalf("native helper must explain missing session or permissions: %+v", status)
	}
}

func TestDarwinHelperExtractionRepairsCorruptAndSymlinkedFiles(t *testing.T) {
	cache := t.TempDir()
	helper := []byte("native helper fixture")
	path, err := extractHelper(cache, helper)
	if err != nil {
		t.Fatal(err)
	}
	for _, privatePath := range []string{path, filepath.Dir(path)} {
		info, err := os.Stat(privatePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0700 {
			t.Fatalf("helper path is not private: %s", privatePath)
		}
	}
	if err := os.WriteFile(path, []byte("corrupted"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := extractHelper(cache, helper); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, helper) {
		t.Fatalf("corrupt cache not repaired: %q, %v", data, err)
	}

	victim := filepath.Join(cache, "unrelated")
	if err := os.WriteFile(victim, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path); err != nil {
		t.Fatal(err)
	}
	got, err := extractHelper(cache, helper)
	if err != nil || got != path {
		t.Fatalf("helper path changed or failed: %s, %v", got, err)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("symlink not replaced: %v", err)
	}
	data, err = os.ReadFile(victim)
	if err != nil || string(data) != "keep" {
		t.Fatalf("helper extraction followed symlink: %q, %v", data, err)
	}
}

// A canceled MCP request must never start a native helper or inject input.
func TestDarwinCanceledHelperRequest(t *testing.T) {
	if len(macOSHelper) == 0 {
		t.Skip("requires an embedded native helper")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (&darwinBackend{}).call(ctx, nativeRequest{Operation: "status"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
}

func TestDarwinDecodeCapture(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 2, 1))
	src.SetRGBA(1, 0, color.RGBA{G: 255, A: 255})
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, src); err != nil {
		t.Fatal(err)
	}
	captured, err := decodeDarwinCapture(pngData.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if captured.Bounds() != src.Bounds() || color.RGBAModel.Convert(captured.At(1, 0)) != src.RGBAAt(1, 0) {
		t.Fatal("raw PNG pixel data did not survive the helper transport")
	}
	if _, err := decodeDarwinCapture([]byte(`{"error":"permission denied"}`)); err == nil || err.Error() != "permission denied" {
		t.Fatalf("missing helper diagnostic: %v", err)
	}
	if _, err := decodeDarwinCapture([]byte(`{}`)); err == nil {
		t.Fatal("accepted helper response without screenshot")
	}
}

func TestDarwinHelperOutputLimit(t *testing.T) {
	output := &cappedBuffer{limit: 4}
	// exec.Cmd copies from a pipe via io.Copy. This must enforce the limit
	// even on the ReaderFrom path, before accumulating an oversized response.
	pipe := struct{ io.Reader }{strings.NewReader("oversize")}
	if _, err := io.Copy(output, pipe); err == nil || output.buf.Len() > output.limit {
		t.Fatalf("helper pipe exceeded cap: err=%v size=%d", err, output.buf.Len())
	}
	if _, err := io.Copy(output, strings.NewReader("okay")); err != nil || output.buf.String() != "okay" {
		t.Fatalf("valid output: %v", err)
	}
}
