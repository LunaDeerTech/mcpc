package protocol

import (
	"path"
	"strings"
)

// IsAbsoluteMountPath accepts paths on the remote Luna, independently of
// Terra's host OS. Luna performs the authoritative filesystem validation.
func IsAbsoluteMountPath(value string) bool {
	if value == "" || strings.ContainsRune(value, 0) {
		return false
	}
	if strings.HasPrefix(value, "/") {
		return true
	}
	if len(value) >= 3 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':' && (value[2] == '\\' || value[2] == '/') {
		return true
	}
	if strings.HasPrefix(value, `\\`) {
		parts := strings.Split(strings.ReplaceAll(value[2:], `\`, "/"), "/")
		return len(parts) >= 2 && parts[0] != "" && parts[1] != ""
	}
	return false
}

// CleanMountPath leaves Windows paths for Luna to canonicalize. Applying
// filepath.Clean on Terra would interpret them using the server's OS.
func CleanMountPath(value string) string {
	if strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") {
		return path.Clean(value)
	}
	return value
}

func MountBaseName(value string) string {
	value = strings.TrimRight(strings.ReplaceAll(value, `\`, "/"), "/")
	return path.Base(value)
}
