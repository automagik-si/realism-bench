package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// maxRunBytes is the limit for all files of one run together, however they arrive. The largest run so far has 1.5 GB.
var maxRunBytes int64 = 4 << 30 // smaller in a test

const (
	// minFileBytes is what a file counts at least, so that a run cannot have any number of empty ones.
	minFileBytes = 4 << 10
	// maxJSONBytes is the limit for one JSON file of a run, which is read as a whole for every list. The largest
	// so far has 434 KB.
	maxJSONBytes = 16 << 20
	// maxReportBytes is the limit for the meta and the eval field of a submission. Formatted, a report can have
	// 57 times the size.
	maxReportBytes = 2 << 20
)

var (
	errRunFull      = errors.New("the run has too many files")
	errJSONTooLarge = fmt.Errorf("a JSON file of a run can have at most %d MB", maxJSONBytes>>20)
)

func runFullText() string {
	return fmt.Sprintf("the files of a run can have at most %d MB together", maxRunBytes>>20)
}

// saveError gives the answer for a change of a run that was not stored.
func saveError(r *http.Request, what string, err error) (int, string) {
	switch {
	case errors.Is(err, errRunFull):
		return http.StatusRequestEntityTooLarge, runFullText()
	case errors.Is(err, errJSONTooLarge):
		return http.StatusRequestEntityTooLarge, errJSONTooLarge.Error()
	}
	logStoreError(r, err)
	return http.StatusInternalServerError, what
}

func writeSaveErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	code, text := saveError(r, what, err)
	writeErr(w, code, text)
}

// runUploads knows the unfinished uploads of one run. Whoever writes into the folder of the run for a request holds
// mu, so that the check of the limit and the change are one step: see room and saveJSON. It is always taken
// before patchMu.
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
	if s.uploads == nil {
		s.uploads = map[string]*runUploads{}
	}
	if s.uploads[u.dir] == nil {
		s.uploads[u.dir] = &runUploads{open: map[string]int64{}}
	}
	u.run = s.uploads[u.dir]
	u.run.users++
	s.uploadsMu.Unlock() // the run can be locked for long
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

// room checks that the run stays within the limit if n bytes go into target at the offset. Offset 0 replaces the
// file. The files in gone do not count, because they go with this change. It gives the size of target now, or -1
// if there is none. The caller holds run.mu.
func (u *upload) room(target string, offset, n int64, gone ...string) (int64, error) {
	var used, old int64 = 0, -1
	err := filepath.WalkDir(u.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || slices.Contains(gone, p) {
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
		return 0, err
	}
	if n > maxRunBytes || offset > maxRunBytes {
		return 0, errRunFull
	}
	size := n
	if offset > 0 {
		size = max(old, 0)
		if n > 0 {
			size = max(size, offset+n)
		}
	}
	if used+max(size, minFileBytes) > maxRunBytes {
		return 0, errRunFull
	}
	return old, nil
}

// saveJSON replaces a JSON file of the run. The caller holds run.mu.
func (u *upload) saveJSON(name string, v any) error {
	return u.s.opts.Store.SaveJSON(u.dir, name, v, func(size int64) error {
		if size > maxJSONBytes {
			return errJSONTooLarge
		}
		_, err := u.room(filepath.Join(u.dir, name), 0, size)
		return err
	})
}

// lockRun loads a run, and nobody else can change it until unlock.
func (s *Server) lockRun(runID string) (b runstore.RunBundle, u *upload, unlock func(), err error) {
	if b, err = s.loadRun(runID); err != nil {
		return b, nil, nil, err
	}
	u = s.beginUpload(b.Dir)
	u.run.mu.Lock()
	s.patchMu.Lock()
	unlock = func() {
		s.patchMu.Unlock()
		u.run.mu.Unlock()
		u.end()
	}
	if b, err = s.loadRun(runID); err == nil && filepath.Clean(b.Dir) != u.dir {
		err = fmt.Errorf("run %q not found", runID)
	}
	if err != nil {
		unlock()
	}
	return b, u, unlock, err
}

// skipGone ignores a file that another request removed during the walk.
func skipGone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// saveFile stores the body of a request as target, or as the part of it that begins at the offset. length is -1 if
// nobody knows it. The small copies in stale go with the old content.
func (s *Server) saveFile(dir, target string, offset, length int64, body io.Reader, stale ...smallCopy) (_ int64, err error) {
	u := s.beginUpload(dir)
	defer u.end()
	var gone []string
	for _, c := range stale {
		gone = append(gone, filepath.Join(u.dir, c.dir, c.name))
	}
	if length < 0 {
		length = 1 // at least
	}
	u.run.mu.Lock()
	_, err = u.room(target, offset, length, gone...) // before anything is written
	u.run.mu.Unlock()
	if err != nil {
		return 0, err
	}
	folder := filepath.Dir(target)
	switch mkErr := os.Mkdir(folder, 0o755); {
	case mkErr == nil:
		defer func() {
			if err != nil {
				_ = os.Remove(folder)
			}
		}()
	case !errors.Is(mkErr, fs.ErrExist):
		return 0, mkErr
	}
	name := filepath.Join(folder, u.tmp)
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

	u.run.mu.Lock()
	defer u.run.mu.Unlock()
	old, err := u.room(target, offset, n, gone...)
	if err != nil {
		return 0, err
	}
	// The copies go right before the write, and again after it, for one that was uploaded in between.
	for _, c := range stale {
		if err := s.removeSmallCopy(dir, c); err != nil {
			return 0, fmt.Errorf("remove the old small copy: %w", err)
		}
		defer func() { _ = s.removeSmallCopy(dir, c) }()
	}
	if offset > 0 {
		return n, writePart(tmp, target, offset, old)
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(name, target)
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
