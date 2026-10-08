package protocol

import "testing"

func TestRemoteMountPaths(t *testing.T) {
	for _, value := range []string{"/home/user/project", `C:\Users\Me\My Project`, "D:/Projects/test", `\\server\share\project`} {
		if !IsAbsoluteMountPath(value) {
			t.Fatalf("rejected absolute path %q", value)
		}
		if CleanMountPath(value) != value {
			t.Fatalf("changed remote path %q", value)
		}
	}
	for _, value := range []string{"", "relative/path", `C:relative`, `\relative`, `\\server`, "C:\\bad\x00path"} {
		if IsAbsoluteMountPath(value) {
			t.Fatalf("accepted non-absolute path %q", value)
		}
	}
	if value := MountBaseName(`C:\Users\Me\Project\`); value != "Project" {
		t.Fatalf("Windows alias: %q", value)
	}
}
