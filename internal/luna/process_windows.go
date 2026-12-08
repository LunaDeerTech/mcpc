package luna

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Use cmd.exe's raw command line: Go's normal argument quoting follows the
// Microsoft C runtime rules, which cmd.exe does not use for /C commands.
func commandShell() string {
	shell := os.Getenv("COMSPEC")
	if shell == "" {
		shell = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	return shell
}

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	shell := commandShell()
	cmd := exec.CommandContext(ctx, shell)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_SUSPENDED, CmdLine: syscall.EscapeArg(shell) + ` /D /S /C "` + command + `"`}
	return cmd
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if job, ok := commandJobs.Load(cmd); ok {
		state := job.(*commandJob)
		state.mu.Lock()
		if !state.closed {
			_ = windows.TerminateJobObject(state.handle, 1)
		}
		state.mu.Unlock()
	}
}

func killWindowsTree(process *os.Process) {
	// taskkill /T includes descendants, unlike os.Process.Kill.
	killer := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "taskkill.exe"), "/PID", strconv.Itoa(process.Pid), "/T", "/F")
	killer.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = killer.Run()
	_ = process.Kill()
}

var commandJobs sync.Map

type commandJob struct {
	mu     sync.Mutex
	handle windows.Handle
	closed bool
}

// Start suspended so the shell cannot spawn children before job assignment.
// Closing Luna or the job handle kills every descendant, even if the shell
// itself has already exited.
func startShellCommand(cmd *exec.Cmd) (func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	state := &commandJob{handle: job}
	cleanup := func() {
		commandJobs.Delete(cmd)
		state.mu.Lock()
		defer state.mu.Unlock()
		if !state.closed {
			state.closed = true
			_ = windows.CloseHandle(job)
		}
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		windows.CloseHandle(process)
	}
	if err == nil {
		commandJobs.Store(cmd, state)
		err = resumeShellThread(uint32(cmd.Process.Pid))
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cleanup()
		return nil, err
	}
	return cleanup, nil
}

func resumeShellThread(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		_, err = windows.ResumeThread(thread)
		windows.CloseHandle(thread)
		return err
	}
	return errors.New("suspended command thread was not found")
}
