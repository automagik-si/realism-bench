// Package scenefile reads files that a scene controls. Such a path can be a link to a device without an end or a
// pipe that nobody writes to, and the file can have any size.
package scenefile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// MaxBytes is the limit for one file. The largest script of any scene so far has 1.3 MB.
const MaxBytes = 64 << 20

// ErrRefused is behind every error for a file that exists but must not be read.
var ErrRefused = errors.New("refused")

type refusal string

func (r refusal) Error() string        { return string(r) }
func (r refusal) Is(target error) bool { return target == ErrRefused }

const notRegular refusal = "it is not a regular file"

// Open follows links. It never waits for a pipe, and it looks at the open file, so nobody can swap it in between.
func Open(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if info, serr := os.Stat(path); serr == nil && !info.Mode().IsRegular() && !info.IsDir() {
			return nil, nil, notRegular // a socket cannot even be opened
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	switch {
	case err != nil:
	case info.IsDir():
		err = &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	case !info.Mode().IsRegular():
		err = notRegular
	default:
		return f, info, nil
	}
	_ = f.Close()
	return nil, nil, err
}

// Read reads a file of at most limit bytes.
func Read(path string, limit int64) ([]byte, error) {
	f, info, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tooLarge := refusal(fmt.Sprintf("it is larger than %d MB", limit>>20))
	if info.Size() > limit {
		return nil, tooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1)) // it can grow, and some files in /proc claim to be empty
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, tooLarge
	}
	return raw, nil
}
