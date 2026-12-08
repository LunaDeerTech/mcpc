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
	if len(args) < 2 {
		return false
	}
	// Linux records the interpreter first for a legacy launcher script.
	switch filepath.Base(args[0]) {
	case "sh", "bash", "dash":
		if len(args) < 3 || strings.HasPrefix(args[1], "-") {
			return false
		}
		args = args[1:]
	}
	exe := filepath.Base(args[0])
	if exe != "mcpc-luna" && !strings.HasPrefix(exe, "mcpc-luna-") {
		return false
	}
	args = args[1:]
	if args[0] == "run" {
		args = args[1:]
	} else if !strings.HasPrefix(args[0], "-") {
		return false
	}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		if flag != "--config" && flag != "-config" {
			continue
		}
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		if value == "" {
			return false
		}
		if !filepath.IsAbs(value) {
			cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
			if err != nil {
				return false
			}
			value = filepath.Join(cwd, value)
		}
		normalized, err := normalizeConfigPath(value)
		return err == nil && normalized == configPath
	}
	return false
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
