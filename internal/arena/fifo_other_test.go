//go:build !unix

package arena

import "errors"

func mkfifo(string) error { return errors.New("no FIFOs on this platform") }
