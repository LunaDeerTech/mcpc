package luna

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestHTTPFetchQueryHeadersAndBodyLimit(t *testing.T) {
	const target = "/sale%25?discount=20%25&item=a%26b&item=c"
	const text = "a🌙b"
	binary := []byte{0, 0xf0, 0x9f, 0x8c, 0x99, 0xff}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Link", "<first>")
		w.Header().Add("Link", "<second>")
		switch r.URL.Path {
		case "/binary":
			_, _ = w.Write(binary)
		case "/sale%":
			if r.RequestURI != target {
				t.Errorf("request URI %q, want %q", r.RequestURI, target)
			}
			_, _ = w.Write([]byte(text))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	rt := &Runtime{processes: map[string]*managedProcess{
		"test": {info: protocol.ProcessInfo{ProjectID: "project", MountID: "mount", Running: true, Port: server.Listener.Addr().(*net.TCPAddr).Port}},
	}}
	fetch := func(path string, maxBytes *int) (*protocol.HTTPResult, error) {
		t.Helper()
		return rt.httpFetch(context.Background(), "project", "mount", protocol.HTTPFetchRequest{ProcessID: "test", Path: path, MaxBytes: maxBytes})
	}
	for budget := 1; budget <= len(text); budget++ {
		got, err := fetch(target, &budget)
		if err != nil {
			t.Fatal(err)
		}
		want := string(bytes.ToValidUTF8([]byte(text[:budget]), nil))
		if got.Encoding != "utf8" || got.Content != want || got.ReturnedBytes != len(want) || got.Truncated != (budget < len(text)) {
			t.Fatalf("budget %d: got %+v, want %q", budget, got, want)
		}
		if got.Headers["Link"] != "<first>" || !slices.Equal(got.HeaderValues["Link"], []string{"<first>", "<second>"}) {
			t.Fatalf("lost Link values: %+v", got)
		}
	}
	budget := 3
	got, err := fetch("/binary", &budget)
	if err != nil || got.Content != base64.StdEncoding.EncodeToString(binary[:budget]) || got.ReturnedBytes != budget || got.Encoding != "base64" || !got.Truncated {
		t.Fatalf("binary prefix: %+v, %v", got, err)
	}
	for _, budget := range []int{0, -1, MaxHTTPBytes + 1} {
		if _, err := fetch(target, &budget); err == nil || !strings.Contains(err.Error(), "max_bytes") {
			t.Errorf("invalid max_bytes %d: %v", budget, err)
		}
	}
	for _, path := range []string{"not-a-path", "/a/../b?x=1", "/a/%252E%252E/b?x=1"} {
		if _, err := fetch(path, nil); err == nil {
			t.Errorf("invalid local path accepted: %q", path)
		}
	}
}
