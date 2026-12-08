package luna

import (
	"errors"
	"fmt"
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

// Windows has no process-wide SIGTERM for detached GUI or console processes.
// Pin the kernel object across verification, termination and waiting. A panel
// updater is a separate process that must survive its parent Luna.
func stopRunningInstance(status InstanceStatus) error {
	if !status.Running {
		// An inaccessible live owner must not be mistaken for an idle config.
		file, err := os.OpenFile(status.LockPath, os.O_RDWR, 0)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer file.Close()
		if err := tryLock(file); err != nil {
			return fmt.Errorf("cannot confirm the configuration is idle: %w", err)
		}
		return unlock(file)
	}
	const inspect = windows.SYNCHRONIZE | windows.PROCESS_QUERY_LIMITED_INFORMATION
	handle, err := windows.OpenProcess(inspect|windows.PROCESS_TERMINATE, false, uint32(status.PID))
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Termination can race with normal exit. Only consider the process
		// stopped if Windows confirms that it has exited.
		readHandle, readErr := windows.OpenProcess(inspect, false, uint32(status.PID))
		if errors.Is(readErr, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		if readErr == nil {
			defer windows.CloseHandle(readHandle)
			if exited, _ := waitWindowsProcess(readHandle, 500); exited {
				return nil
			}
		}
	}
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open Luna process %d for termination under the current account: %w", status.PID, err)
	}
	defer windows.CloseHandle(handle)
	if !windowsProcessMatches(handle, status.ConfigPath, true) || !windowsProcessOwnedByCaller(handle) {
		if exited, _ := waitWindowsProcess(handle, 0); exited {
			return nil
		}
		return fmt.Errorf("Luna process %d identity (executable, account or configuration) could not be confirmed", status.PID)
	}
	if err := terminateWindowsProcess(handle); err != nil {
		return fmt.Errorf("stop Luna process %d: %w", status.PID, err)
	}
	return nil
}

func waitWindowsProcess(handle windows.Handle, timeout uint32) (bool, error) {
	result, err := windows.WaitForSingleObject(handle, timeout)
	if err != nil {
		return false, err
	}
	switch result {
	case windows.WAIT_OBJECT_0:
		return true, nil
	case uint32(windows.WAIT_TIMEOUT):
		return false, nil
	default:
		return false, fmt.Errorf("unexpected process wait result %d", result)
	}
}

func terminateWindowsProcess(handle windows.Handle) error {
	if err := windows.TerminateProcess(handle, 1); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			if exited, waitErr := waitWindowsProcess(handle, 500); waitErr == nil && exited {
				return nil
			}
		}
		return err
	}
	exited, err := waitWindowsProcess(handle, 10_000)
	if err != nil {
		return err
	}
	if !exited {
		return errors.New("process is still running after termination")
	}
	return nil
}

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

func processCommandLine(handle windows.Handle) string {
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

func lunaCommandMatches(line, configPath string, requireAbsolute bool) bool {
	args, err := windows.DecomposeCommandLine(line)
	if err != nil || len(args) < 2 {
		return false
	}
	if !windowsLunaExecutable(args[0]) {
		return false
	}
	index := 1
	if args[index] == "run" {
		index++
	} else if !strings.HasPrefix(args[index], "-") {
		return false
	}
	matched := false
	for ; index < len(args); index++ {
		flag, value, inline := strings.Cut(args[index], "=")
		if flag != "--config" && flag != "-config" {
			continue
		}
		if !inline {
			index++
			if index >= len(args) {
				return false
			}
			value = args[index]
		}
		// Foreground runs historically report status from their launch
		// directory. Never use that working-directory assumption to stop.
		if matched || strings.TrimSpace(value) == "" || (requireAbsolute && !filepath.IsAbs(value)) {
			return false
		}
		normalized, err := normalizeConfigPath(value)
		if err != nil || !strings.EqualFold(normalized, configPath) {
			return false
		}
		matched = true
	}
	return matched
}

func windowsLunaExecutable(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	return name == "mcpc-luna.exe" || strings.HasPrefix(name, "mcpc-luna-") && strings.HasSuffix(name, ".exe")
}

func windowsProcessMatches(handle windows.Handle, configPath string, requireAbsolute bool) bool {
	executable := make([]uint16, 32768)
	size := uint32(len(executable))
	if err := windows.QueryFullProcessImageName(handle, 0, &executable[0], &size); err != nil || !windowsLunaExecutable(windows.UTF16ToString(executable[:size])) {
		return false
	}
	return lunaCommandMatches(processCommandLine(handle), configPath, requireAbsolute)
}

// Read-only status can inspect another account when Windows grants query
// access. Stopping a process additionally requires the same account.
func windowsProcessOwnedByCaller(handle windows.Handle) bool {
	var token windows.Token
	if err := windows.OpenProcessToken(handle, windows.TOKEN_QUERY, &token); err != nil {
		return false
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && owner.User.Sid.Equals(current.User.Sid)
}

func processMatches(pid int, configPath string) bool {
	if pid == os.Getpid() {
		return true
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	return windowsProcessMatches(handle, configPath, false)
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
