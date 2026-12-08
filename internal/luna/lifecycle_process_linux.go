//go:build linux

package luna

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// /proc keeps the original argv boundaries; unlike ps output it works on
// minimal Linux installations and disambiguates paths containing spaces.
func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	args := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	return lunaArgsMatch(pid, args, configPath)
}

func processWorkingDirectory(pid int) (string, error) {
	return os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
}

func processZombie(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	// The parenthesized process name may itself contain parentheses.
	end := bytes.LastIndexByte(data, ')')
	return err == nil && end > 0 && bytes.HasPrefix(data[end+1:], []byte(" Z "))
}

func legacyProcessIDs(configPath string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			continue
		}
		if processMatches(pid, configPath) {
			pids = append(pids, pid)
		}
	}
	return pids
}
