//go:build unix && !linux

package eval

import (
	"errors"
	"os/exec"

	"golang.org/x/sys/unix"
)

// waitExit waits until cmd has exited but does not collect it, so its process and group ID stay reserved.
func waitExit(cmd *exec.Cmd) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)
	var watch unix.Kevent_t
	unix.SetKevent(&watch, cmd.Process.Pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	watch.Fflags = unix.NOTE_EXIT
	changes, events := []unix.Kevent_t{watch}, make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, changes, events, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			changes = nil // already registered
		case errors.Is(err, unix.ESRCH): // it has exited already
			return nil
		case err != nil:
			return err
		case n > 0 && events[0].Flags&unix.EV_ERROR != 0 && unix.Errno(events[0].Data) != unix.ESRCH:
			return unix.Errno(events[0].Data)
		case n > 0:
			return nil
		}
	}
}
