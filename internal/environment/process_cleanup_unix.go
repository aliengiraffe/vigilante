//go:build unix

package environment

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureProcessGroupCleanup(cmd *exec.Cmd) func() {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// WaitDelay may expire after Git exits but before its children close the
	// pipes. Clean those children up even when context cancellation did not run.
	return func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}
