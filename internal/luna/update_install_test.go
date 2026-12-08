package luna

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPanelUpdateDownload(t *testing.T) {
	payload := []byte("fake build")
	var followed bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/build":
			_, _ = w.Write(payload)
		case "/redirect":
			http.Redirect(w, r, "/unexpected", http.StatusFound)
		case "/big":
			w.Header().Set("Content-Length", fmt.Sprint(maxLunaUpdateBytes+1))
		case "/unexpected":
			followed = true
		}
	}))
	defer s.Close()
	source, err := updateArtifactURL(s.URL + "/terra/")
	if err != nil || !strings.HasSuffix(source, "/terra/downloads/luna/"+runtime.GOOS+"/"+runtime.GOARCH) {
		t.Fatalf("source %q: %v", source, err)
	}
	for _, bad := range []string{"http://terra.test", "file:///tmp/a", "https://user:pass@example.com", "https://example.com/?token=example"} {
		if _, err := updateArtifactURL(bad); err == nil {
			t.Errorf("accepted update source %q", bad)
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(payload))
	for _, tc := range []struct {
		path, digest string
		ok           bool
	}{{"build", hash, true}, {"build", strings.Repeat("0", 64), false}, {"redirect", hash, false}, {"big", hash, false}} {
		dst := filepath.Join(t.TempDir(), "candidate")
		err := fetchLunaUpdate(context.Background(), s.URL+"/"+tc.path, dst, tc.digest)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.path, err)
		}
		if tc.ok {
			data, err := os.ReadFile(dst)
			if err != nil || string(data) != string(payload) {
				t.Fatal("incorrect staged bytes", err)
			}
		}
	}
	if followed {
		t.Fatal("followed redirect")
	}
}
