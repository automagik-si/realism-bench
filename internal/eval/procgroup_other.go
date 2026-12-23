//go:build !unix

package eval

import (
	"errors"
	"os/exec"
	"time"
)

func setProcessGroup(cmd *exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) error { return cmd.Process.Kill() }

func waitProcessGroupGone(*exec.Cmd) {}

func waitExit(*exec.Cmd) error { return errors.ErrUnsupported }

func stopProcessGroupWithGrace(cmd *exec.Cmd, _ time.Duration) {
	if cmd == nil {
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
}
