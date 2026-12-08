//go:build darwin

package luna

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func processZombie(pid int) bool {
	state, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "state=").Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

func processCommandLine(pid int) string {
	command := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=")
	output, err := command.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	line := processCommandLine(pid)
	return lunaCommandMatches(line, configPath)
}

func lunaCommandMatches(line, configPath string) bool {
	if line == "" || !strings.Contains(line, "mcpc-luna") || !hasConfigArgument(line, configPath) {
		return false
	}
	return strings.Contains(line, " run ") || strings.Contains(line, "mcpc-luna --config")
}

func hasConfigArgument(line, configPath string) bool {
	pair := "--config " + configPath
	equal := "--config=" + configPath
	if index := strings.Index(line, pair); index >= 0 {
		next := index + len(pair)
		if next == len(line) || line[next] == ' ' {
			return true
		}
	}
	if index := strings.Index(line, equal); index >= 0 {
		next := index + len(equal)
		if next == len(line) || line[next] == ' ' {
			return true
		}
	}
	// ps may print a symlinked spelling of the path that was passed to the
	// process (for example /var versus /private/var on macOS). Compare parsed
	// argument values after applying the same normalization used by the lock.
	fields := strings.Fields(line)
	for index, field := range fields {
		candidate := ""
		switch {
		case field == "--config" && index+1 < len(fields):
			candidate = fields[index+1]
		case strings.HasPrefix(field, "--config="):
			candidate = strings.TrimPrefix(field, "--config=")
		}
		if candidate == "" {
			continue
		}
		if normalized, err := normalizeConfigPath(candidate); err == nil && normalized == configPath {
			return true
		}
	}
	return false
}

func legacyProcessIDs(configPath string) []int {
	normalized, err := normalizeConfigPath(configPath)
	if err != nil {
		return nil
	}
	output, err := exec.Command("ps", "-axo", "pid=,uid=,command=").Output()
	if err != nil {
		return nil
	}
	uid := strconv.Itoa(os.Getuid())
	var pids []int
	for _, raw := range strings.Split(string(output), "\n") {
		fields := strings.Fields(raw)
		if len(fields) < 3 || fields[1] != uid {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		line := strings.Join(fields[2:], " ")
		if lunaCommandMatches(line, normalized) {
			pids = append(pids, pid)
		}
	}
	return pids
}
