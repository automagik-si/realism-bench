package eval

import (
	"errors"
	"os/exec"

	"golang.org/x/sys/unix"
)

// waitExit waits until cmd has exited but does not collect it, so its process and group ID stay reserved.
func waitExit(cmd *exec.Cmd) error {
	for {
		err := unix.Waitid(unix.P_PID, cmd.Process.Pid, nil, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
