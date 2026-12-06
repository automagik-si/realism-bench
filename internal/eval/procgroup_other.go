//go:build !unix

package eval

import (
	"os/exec"
	"time"
)

func setProcessGroup(cmd *exec.Cmd) {}

func stopProcessGroupWithGrace(cmd *exec.Cmd, _ time.Duration) {
	if cmd == nil {
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
}
