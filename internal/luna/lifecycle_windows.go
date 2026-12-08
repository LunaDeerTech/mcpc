package luna

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errLockBusy = errors.New("Luna instance lock is busy")

func tryLock(file *os.File) error {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errLockBusy
	}
	return err
}
func unlock(file *os.File) error {
	if file == nil {
		return nil
	}
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &windows.Overlapped{})
}

func signalTerminate(process *os.Process) error { killWindowsTree(process); return nil }
func signalKill(process *os.Process) error      { return process.Kill() }

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(handle)
	result, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && result == uint32(windows.WAIT_TIMEOUT)
}

func processCommandLine(pid int) string {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(handle)
	// ProcessCommandLineInformation returns a local UNICODE_STRING followed by
	// its UTF-16 data. This avoids shell parsing and works across architectures.
	var size uint32
	_ = windows.NtQueryInformationProcess(handle, windows.ProcessCommandLineInformation, nil, 0, &size)
	if size < uint32(unsafe.Sizeof(windows.NTUnicodeString{})) || size > 1<<20 {
		return ""
	}
	buffer := make([]byte, size)
	if err := windows.NtQueryInformationProcess(handle, windows.ProcessCommandLineInformation, unsafe.Pointer(&buffer[0]), size, &size); err != nil {
		return ""
	}
	value := (*windows.NTUnicodeString)(unsafe.Pointer(&buffer[0]))
	if value.Buffer == nil || value.Length%2 != 0 {
		return ""
	}
	start := uintptr(unsafe.Pointer(value.Buffer))
	base := uintptr(unsafe.Pointer(&buffer[0]))
	if start < base || start+uintptr(value.Length) > base+uintptr(len(buffer)) {
		return ""
	}
	return windows.UTF16ToString(unsafe.Slice(value.Buffer, int(value.Length)/2))
}

func lunaCommandMatches(line, configPath string) bool {
	args, err := windows.DecomposeCommandLine(line)
	if err != nil || len(args) < 2 {
		return false
	}
	name := strings.ToLower(filepath.Base(args[0]))
	if name != "mcpc-luna.exe" && !strings.HasPrefix(name, "mcpc-luna-") {
		return false
	}
	index := 1
	if args[index] == "run" {
		index++
	} else if !strings.HasPrefix(args[index], "-") {
		return false
	}
	for ; index < len(args); index++ {
		value := ""
		if args[index] == "--config" || args[index] == "-config" {
			index++
			if index >= len(args) {
				return false
			}
			value = args[index]
		} else if strings.HasPrefix(args[index], "--config=") {
			value = strings.TrimPrefix(args[index], "--config=")
		} else if strings.HasPrefix(args[index], "-config=") {
			value = strings.TrimPrefix(args[index], "-config=")
		}
		if value != "" {
			normalized, err := normalizeConfigPath(value)
			return err == nil && strings.EqualFold(normalized, configPath)
		}
	}
	return false
}

func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	return lunaCommandMatches(processCommandLine(pid), configPath)
}

func legacyProcessIDs(configPath string) []int {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	var pids []int
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		pid := int(entry.ProcessID)
		if pid != os.Getpid() && strings.HasPrefix(name, "mcpc-luna") && processMatches(pid, configPath) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func detachedRunCommand(executable, configPath string) (*exec.Cmd, logCloser, error) {
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return nil, nil, err
	}
	stdout, err := os.OpenFile(filepath.Join(filepath.Dir(configPath), "luna.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	stderr, err := os.OpenFile(stateLogPath(configPath), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	cmd := exec.Command(executable, "run", "--config", configPath)
	cmd.Env = append(os.Environ(), "MCPC_LUNA_BACKGROUND_CONFIG="+configPath)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
	return cmd, &multiCloser{files: []*os.File{stdout, stderr}}, nil
}
