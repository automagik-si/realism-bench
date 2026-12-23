package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// maxRunBytes is the limit for all files of one run together, however they arrive. The largest run so far has 1.5 GB.
var maxRunBytes int64 = 4 << 30 // smaller in a test

// minFileBytes is what a file counts at least, so that a run cannot have any number of empty ones.
const minFileBytes = 4 << 10

var errRunFull = errors.New("the run has too many files")

func writeRunFull(w http.ResponseWriter) {
	writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the files of a run can have at most %d MB together", maxRunBytes>>20))
}

// runUploads knows the unfinished uploads of one run. mu also makes the check of the limit and the change one step.
// It is always taken before patchMu.
type runUploads struct {
	mu    sync.Mutex
	users int              // guarded by Server.uploadsMu
	open  map[string]int64 // the bytes so far, by the name of the temporary file
}

// upload is one request that adds a file to a run. Its body goes to a temporary file first, so that a broken or
// refused upload changes nothing. The media handler never serves the name of that file.
type upload struct {
	s   *Server
	dir string // of the run
	run *runUploads
	tmp string
}

func (s *Server) beginUpload(dir string) *upload {
	u := &upload{s: s, dir: filepath.Clean(dir), tmp: ".upload-" + randomHex(8)}
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	if s.uploads == nil {
		s.uploads = map[string]*runUploads{}
	}
	if s.uploads[u.dir] == nil {
		s.uploads[u.dir] = &runUploads{open: map[string]int64{}}
	}
	u.run = s.uploads[u.dir]
	u.run.users++
	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	u.run.open[u.tmp] = 0
	return u
}

// end forgets the upload. Call it when its temporary file is gone.
func (u *upload) end() {
	u.run.mu.Lock()
	delete(u.run.open, u.tmp)
	u.run.mu.Unlock()
	u.s.uploadsMu.Lock()
	defer u.s.uploadsMu.Unlock()
	if u.run.users--; u.run.users == 0 {
		delete(u.s.uploads, u.dir)
	}
}

// Write counts what is about to be written to the temporary file. All unfinished uploads of a run together have
// the same limit as its files.
func (u *upload) Write(p []byte) (int, error) {
	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	sum := int64(len(p))
	for _, n := range u.run.open {
		sum += n
	}
	if sum > maxRunBytes {
		return 0, errRunFull
	}
	u.run.open[u.tmp] += int64(len(p))
	return len(p), nil
}

// receive reads the body into the temporary file.
func (u *upload) receive(tmp io.Writer, body io.Reader) (int64, error) {
	return io.Copy(io.MultiWriter(u, tmp), body)
}

// store checks that the run stays within the limit if n bytes go into target at the offset, and then calls put
// with the size of target, or -1 if there is none. Offset 0 replaces the file. Without put it only checks.
func (u *upload) store(target string, offset, n int64, put func(old int64) error) error {
	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	var used, old int64 = 0, -1
	err := filepath.WalkDir(u.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return skipGone(err)
		}
		if _, unfinished := u.run.open[d.Name()]; unfinished {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return skipGone(err)
		}
		if p == target {
			old = info.Size()
			return nil
		}
		used += max(info.Size(), minFileBytes)
		return nil
	})
	if err != nil {
		return err
	}
	if n > maxRunBytes || offset > maxRunBytes {
		return errRunFull
	}
	size := n
	if offset > 0 {
		size = max(old, 0)
		if n > 0 {
			size = max(size, offset+n)
		}
	}
	if used+max(size, minFileBytes) > maxRunBytes {
		return errRunFull
	}
	if put == nil {
		return nil
	}
	return put(old)
}

// skipGone ignores a file that another request removed during the walk.
func skipGone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// saveFile stores the body of a request as target, or as the part of it that begins at the offset. replaced is
// called right before the change and right after it.
func (s *Server) saveFile(dir, target string, offset, length int64, body io.Reader, replaced func() error) (int64, error) {
	u := s.beginUpload(dir)
	defer u.end()
	if err := u.store(target, offset, max(length, 0), nil); err != nil { // before anything is written
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	name := filepath.Join(filepath.Dir(target), u.tmp)
	tmp, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return 0, err
	}
	defer os.Remove(name) // nothing is left of it after a rename
	defer tmp.Close()
	n, err := u.receive(tmp, body)
	if err != nil {
		return 0, err
	}
	return n, u.store(target, offset, n, func(old int64) error {
		if err := replaced(); err != nil {
			return err
		}
		defer func() { _ = replaced() }()
		if offset == 0 {
			if err := tmp.Close(); err != nil {
				return err
			}
			return os.Rename(name, target)
		}
		return writePart(tmp, target, offset, old)
	})
}

// writePart copies a part into a file, or leaves the file as long as it was.
func writePart(part *os.File, target string, offset, old int64) error {
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = part.Seek(0, io.SeekStart)
	if err == nil {
		_, err = io.Copy(io.NewOffsetWriter(dst, offset), part)
	}
	if err != nil {
		if old < 0 {
			_ = os.Remove(target)
		} else {
			_ = dst.Truncate(old)
		}
	}
	return errors.Join(err, dst.Close())
}
