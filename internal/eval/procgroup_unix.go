//go:build unix

package eval

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func stopProcessGroupWithGrace(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil {
		return
	}
	if cmd.Process != nil {
		_ = signalProcessGroup(cmd, syscall.SIGTERM)
		time.Sleep(grace)
		_ = signalProcessGroup(cmd, syscall.SIGKILL)
	}
	_ = cmd.Wait()
	waitProcessGroupGone(cmd)
}

// signalProcessGroup signals the group that setProcessGroup made for cmd. Call it only while cmd has not
// been waited for: after that, the system may give the same ID to somebody else's group.
func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil || cmd.Process.Pid <= 1 { // kill(0) and kill(-1) reach other processes
		return os.ErrProcessDone
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}

func killProcessGroup(cmd *exec.Cmd) error { return signalProcessGroup(cmd, syscall.SIGKILL) }

// waitProcessGroupGone waits until no process of the killed group is left. It sends no signal. It gives up
// after a few seconds, because a dead process counts until its parent has collected it.
func waitProcessGroupGone(cmd *exec.Cmd) {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if errors.Is(signalProcessGroup(cmd, 0), syscall.ESRCH) {
			return
		}
	}
}
