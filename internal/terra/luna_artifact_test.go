package terra

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLunaArtifactNames(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			want := "mcpc-luna-" + goos + "-" + arch
			if goos == "windows" {
				want += ".exe"
			}
			if got, ok := lunaArtifactName(goos, arch); got != want || !ok {
				t.Errorf("%s/%s: got %q, %v", goos, arch, got, ok)
			}
		}
	}
	for _, target := range [][2]string{{"linux", "../amd64"}, {"linux", "386"}, {"../", "amd64"}, {"freebsd", "amd64"}} {
		if _, ok := lunaArtifactName(target[0], target[1]); ok {
			t.Errorf("unexpectedly accepted %q", target)
		}
	}
}

func TestLunaArtifactPin(t *testing.T) {
	dir := t.TempDir()
	server := &Server{cfg: Config{LunaArtifactsDir: dir}}
	name := "mcpc-luna-linux-arm64"
	binary := []byte("release fixture")
	digest := fmt.Sprintf("%x", sha256.Sum256(binary))
	write := func(name string, content []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(name, binary)
	entry := strings.ToUpper(digest) + " *" + name + "\r\n"
	write("SHA256SUMS", []byte(digest+"  mcpc-luna-linux-amd64\n"+entry))
	for _, verify := range []bool{false, true} {
		if got, err := server.lunaArtifact("linux", "arm64", verify); err != nil || got != digest {
			t.Fatalf("verify=%v, digest=%s, err=%v", verify, got, err)
		}
	}
	write(name, []byte("replaced"))
	if _, err := server.lunaArtifact("linux", "arm64", true); err == nil {
		t.Fatal("dispatched artifact with a stale manifest")
	}
	write(name, binary)
	for _, bad := range []string{entry + entry, "not-sha256  " + name, digest + "  " + name + ".other", "", entry + strings.Repeat(" ", 1<<17)} {
		write("SHA256SUMS", []byte(bad))
		if _, err := server.lunaArtifact("linux", "arm64", false); err == nil {
			t.Error("accepted invalid manifest")
		}
	}
	write("SHA256SUMS", []byte(entry))
	write(name, nil)
	if _, err := server.lunaArtifact("linux", "arm64", false); err == nil {
		t.Fatal("empty artifact available for dispatch")
	}
}
