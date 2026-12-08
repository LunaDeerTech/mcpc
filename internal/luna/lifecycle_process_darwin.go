//go:build darwin

package luna

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func processZombie(pid int) bool {
	state, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "state=").Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

// kern.procargs2 stores argc, the executable path with padding, and NUL-terminated
// argv. Read only argc arguments; the data following argv can contain environment.
func darwinProcessArgs(data []byte) []string {
	if len(data) < 4 {
		return nil
	}
	count := uint64(binary.NativeEndian.Uint32(data))
	_, tail, found := bytes.Cut(data[4:], []byte{0})
	tail = bytes.TrimLeft(tail, "\x00")
	if !found || count == 0 || count > uint64(len(tail)) {
		return nil
	}
	var args []string
	for uint64(len(args)) < count {
		value, remaining, ok := bytes.Cut(tail, []byte{0})
		if !ok {
			return nil
		}
		args = append(args, string(value))
		tail = remaining
	}
	return args
}

func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return false
	}
	return lunaArgsMatch(pid, darwinProcessArgs(data), configPath)
}

func processWorkingDirectory(pid int) (string, error) {
	out, err := exec.Command("/usr/sbin/lsof", "-nP", "-a", "-d", "cwd", "-p", strconv.Itoa(pid), "-Fn").Output()
	if err != nil {
		return "", err
	}
	_, cwd, ok := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\nn")
	if !ok || !filepath.IsAbs(cwd) {
		return "", errors.New("process working directory unavailable")
	}
	return cwd, nil
}

func legacyProcessIDs(configPath string) []int {
	normalized, err := normalizeConfigPath(configPath)
	if err != nil {
		return nil
	}
	output, err := exec.Command("ps", "-ww", "-axo", "pid=,uid=,command=").Output()
	if err != nil {
		return nil
	}
	uid := strconv.Itoa(os.Getuid())
	var pids []int
	for _, raw := range strings.Split(string(output), "\n") {
		fields := strings.Fields(raw)
		if len(fields) < 3 || fields[1] != uid || !strings.Contains(raw, "mcpc-luna") {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		if processMatches(pid, normalized) {
			pids = append(pids, pid)
		}
	}
	return pids
}
