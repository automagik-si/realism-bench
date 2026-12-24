package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const webCopyDir = "web" // the directory of runstore.WebCopyFile

var (
	errNotRealDir    = errors.New("not a real directory")
	errSourceChanged = errors.New("the source changed")
)

// openRealDir opens the directory name inside root and refuses a symlink, even one that stays
// inside root: os.Root alone would follow that.
func openRealDir(root *os.Root, name string) (*os.Root, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, errNotRealDir
	}
	sub, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if after, err := sub.Stat("."); err != nil || !os.SameFile(before, after) {
		_ = sub.Close()
		return nil, errNotRealDir
	}
	return sub, nil
}

// smallCopy is a small MP4 made from another film of the same run. Copies are optional, and every
// path of one is opened inside the run directory without following symlinks.
type smallCopy struct {
	what      string // for messages
	dir, name string
	source    string            // the film it was made from, relative to the run directory
	limit     func(int64) int64 // the largest size, given the size of the source
	limitText string            // that rule in words
	exact     int64             // the only size allowed, 0 for any
}

func webCopy() smallCopy {
	return smallCopy{
		what: "web copy", dir: webCopyDir, name: path.Base(runstore.WebCopyFile), source: "showcase.mp4",
		limit:     func(master int64) int64 { return min(master-1, runstore.WebCopyMaxBytes) },
		limitText: fmt.Sprintf("a web copy must be smaller than its master and at most %d bytes", runstore.WebCopyMaxBytes),
	}
}

func tileFilm() smallCopy {
	return smallCopy{
		what: "tile film", dir: webCopyDir, name: path.Base(runstore.TileFilmFile), source: "showcase.mp4",
		limit:     func(int64) int64 { return runstore.TileFilmMaxBytes },
		limitText: fmt.Sprintf("a tile film must have at most %d bytes", runstore.TileFilmMaxBytes),
	}
}

// tileFilmURL is the address of the run's tile film, or "" if it has none. The home page needs to
// know before it asks: browsers would remember a 404 for hours.
func (s *Server) tileFilmURL(b runstore.RunBundle, pubRunID string) string {
	if pubRunID == "" {
		return ""
	}
	f, _, st, err := s.openRunMedia(b, runstore.TileFilmFile)
	if err != nil {
		return ""
	}
	_ = f.Close()
	if st.Size() == 0 {
		return ""
	}
	return "/media/" + escapePath(pubRunID+"/"+runstore.TileFilmFile)
}

// lightClip describes the light clip of segments/<name> of a run of this scene. Its size is fixed,
// also when that is more than the segment has: the size of a blind clip must not name its run.
func lightClip(task, name string) (smallCopy, bool) {
	t, err := tasks.Load(task)
	if err != nil {
		return smallCopy{}, false
	}
	seconds, ok := t.ArenaSegmentSeconds(name)
	if !ok {
		return smallCopy{}, false
	}
	size := runstore.LightClipBytes(seconds)
	return smallCopy{
		what: "light clip", dir: runstore.LightDir, name: name, source: "segments/" + name,
		limit:     func(int64) int64 { return size },
		limitText: fmt.Sprintf("the light clip of this segment must have exactly %d bytes", size),
		exact:     size,
	}, true
}

// removeSmallCopy deletes the copy, if the run has it. No handler serves a copy behind a symlink or
// a path that is not a regular file, so those need no removal.
func (s *Server) removeSmallCopy(dir string, c smallCopy) error {
	s.patchMu.Lock()
	defer s.patchMu.Unlock()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	sub, err := openRealDir(root, c.dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNotRealDir) {
		return nil
	}
	if err != nil {
		return err
	}
	defer sub.Close()
	st, err := sub.Lstat(c.name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && st.IsDir()) {
		return nil
	}
	if err != nil {
		return err
	}
	return sub.Remove(c.name)
}

// statSource looks at the film that a copy was made from. Only a real file in a real directory counts.
func statSource(root *os.Root, rel string) (os.FileInfo, error) {
	if sub := path.Dir(rel); sub != "." {
		dir, err := openRealDir(root, sub)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		root = dir
	}
	st, err := root.Lstat(path.Base(rel))
	if err == nil && !st.Mode().IsRegular() {
		err = os.ErrNotExist
	}
	return st, err
}

// saveSmallCopy stores a copy. The whole file comes in one request and replaces the old copy only
// once complete, so a broken upload never hides the source behind half a video.
func (s *Server) saveSmallCopy(w http.ResponseWriter, r *http.Request, dir string, c smallCopy) {
	if r.URL.Query().Has("offset") {
		writeErr(w, http.StatusBadRequest, "a "+c.what+" must be sent in one request")
		return
	}
	failed := func() { writeErr(w, http.StatusInternalServerError, "failed to store the "+c.what) }
	root, err := os.OpenRoot(dir)
	if err != nil {
		failed()
		return
	}
	defer root.Close()
	source, err := statSource(root, c.source)
	if err != nil {
		writeErr(w, http.StatusNotFound, c.source+" not uploaded yet")
		return
	}
	limit := max(c.limit(source.Size()), 0)
	tooLarge := func() { writeErr(w, http.StatusRequestEntityTooLarge, c.limitText) }
	// Refuse what the headers already rule out before anything touches the disk.
	if r.ContentLength > limit {
		tooLarge()
		return
	}
	if r.ContentLength == 0 {
		writeErr(w, http.StatusBadRequest, "empty "+c.what)
		return
	}
	u := s.beginUpload(dir)
	defer u.end()
	target := filepath.Join(u.dir, c.dir, c.name)
	refused := func(err error) {
		if errors.Is(err, errRunFull) {
			writeErr(w, http.StatusRequestEntityTooLarge, runFullText())
			return
		}
		failed()
	}
	length := r.ContentLength
	if length < 0 {
		length = max(c.exact, 1)
	}
	u.run.mu.Lock()
	_, err = u.room(target, 0, length)
	u.run.mu.Unlock()
	if err != nil {
		refused(err)
		return
	}

	if err := root.Mkdir(c.dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		failed()
		return
	}
	sub, err := openRealDir(root, c.dir)
	if err != nil {
		writeErr(w, http.StatusConflict, "the run's "+c.dir+" directory is not a real directory")
		return
	}
	defer root.Remove(c.dir) // only succeeds while empty, after a refused first upload
	defer sub.Close()

	// The media handler refuses dot-prefixed names, so the partial file is never served. The
	// name is unique per request and O_EXCL never opens a planted file or link.
	tmp, err := sub.OpenFile(u.tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		failed()
		return
	}
	defer sub.Remove(u.tmp) // no-op after the rename
	n, err := u.receive(tmp, http.MaxBytesReader(w, r.Body, limit))
	complete := err == nil && isCompleteMP4(tmp, n)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		tooLarge()
		return
	case err != nil:
		refused(err)
		return
	case !complete:
		writeErr(w, http.StatusBadRequest, "the "+c.what+" is not a complete MP4 file")
		return
	case c.exact != 0 && n != c.exact:
		writeErr(w, http.StatusBadRequest, c.limitText)
		return
	}

	err = func() error {
		u.run.mu.Lock()
		defer u.run.mu.Unlock()
		if _, err := u.room(target, 0, n); err != nil {
			return err
		}
		s.patchMu.Lock()
		defer s.patchMu.Unlock()
		now, err := statSource(root, c.source)
		if err != nil || !os.SameFile(source, now) || now.Size() != source.Size() || !now.ModTime().Equal(source.ModTime()) {
			return errSourceChanged
		}
		return sub.Rename(u.tmp, c.name)
	}()
	switch {
	case errors.Is(err, errSourceChanged):
		writeErr(w, http.StatusConflict, c.source+" changed during the upload")
	case err != nil:
		refused(err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "written": n})
	}
}

// isCompleteMP4 walks the top-level boxes of an MP4: it must start with ftyp, contain moov and
// mdat, and end exactly where its last box ends. This catches other formats and cut-off files,
// not damage inside a box.
func isCompleteMP4(f io.ReaderAt, size int64) bool {
	var moov, mdat bool
	var off int64
	for off < size {
		var hdr [16]byte
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return false
		}
		boxLen, headLen := int64(binary.BigEndian.Uint32(hdr[:4])), int64(8)
		switch boxLen {
		case 0: // the last box, up to the end of the file
			boxLen = size - off
		case 1: // a 64-bit length follows the type
			if _, err := f.ReadAt(hdr[8:], off+8); err != nil {
				return false
			}
			boxLen, headLen = int64(binary.BigEndian.Uint64(hdr[8:])), 16
		}
		if boxLen < headLen || boxLen > size-off {
			return false
		}
		kind := string(hdr[4:8])
		if off == 0 && kind != "ftyp" {
			return false
		}
		moov = moov || kind == "moov"
		mdat = mdat || kind == "mdat"
		off += boxLen
	}
	return moov && mdat
}
