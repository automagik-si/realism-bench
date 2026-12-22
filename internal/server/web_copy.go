package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

const webCopyDir = "web" // the directory of runstore.WebCopyFile

var errNotRealDir = errors.New("not a real directory")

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

// removeWebCopy deletes the run's web copy, if it has one. The media handler never serves a
// copy behind a symlink or a path that is not a regular file, so those need no removal.
func (s *Server) removeWebCopy(dir string) error {
	s.patchMu.Lock()
	defer s.patchMu.Unlock()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	web, err := openRealDir(root, webCopyDir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNotRealDir) {
		return nil
	}
	if err != nil {
		return err
	}
	defer web.Close()
	name := path.Base(runstore.WebCopyFile)
	st, err := web.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && st.IsDir()) {
		return nil
	}
	if err != nil {
		return err
	}
	return web.Remove(name)
}

// saveWebCopy stores the small copy of showcase.mp4 that the run page plays. The whole file
// comes in one request and replaces the old copy only once complete, so a broken upload never
// hides the master behind half a video. Every path is opened inside the run directory without
// following symlinks.
func (s *Server) saveWebCopy(w http.ResponseWriter, r *http.Request, dir string) {
	if r.URL.Query().Has("offset") {
		writeErr(w, http.StatusBadRequest, "a web copy must be sent in one request")
		return
	}
	failed := func() { writeErr(w, http.StatusInternalServerError, "failed to store the web copy") }
	root, err := os.OpenRoot(dir)
	if err != nil {
		failed()
		return
	}
	defer root.Close()
	master, err := root.Lstat("showcase.mp4")
	if err != nil || !master.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "showcase.mp4 not uploaded yet")
		return
	}
	limit := max(min(master.Size()-1, runstore.WebCopyMaxBytes), 0)
	tooLarge := func() {
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a web copy must be smaller than its master and at most %d bytes", runstore.WebCopyMaxBytes))
	}
	// Refuse what the headers already rule out before anything touches the disk.
	if r.ContentLength > limit {
		tooLarge()
		return
	}
	if r.ContentLength == 0 {
		writeErr(w, http.StatusBadRequest, "empty web copy")
		return
	}

	if err := root.Mkdir(webCopyDir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		failed()
		return
	}
	web, err := openRealDir(root, webCopyDir)
	if err != nil {
		writeErr(w, http.StatusConflict, "the run's web directory is not a real directory")
		return
	}
	defer root.Remove(webCopyDir) // only succeeds while empty, after a refused first upload
	defer web.Close()

	// The media handler refuses dot-prefixed names, so the partial file is never served. The
	// name is unique per request and O_EXCL never opens a planted file or link.
	tmpName := ".upload-" + randomHex(8)
	tmp, err := web.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		failed()
		return
	}
	defer web.Remove(tmpName) // no-op after the rename
	n, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, limit))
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
		failed()
		return
	case !complete:
		writeErr(w, http.StatusBadRequest, "the web copy is not a complete MP4 file")
		return
	}

	s.patchMu.Lock()
	defer s.patchMu.Unlock()
	now, err := root.Lstat("showcase.mp4")
	if err != nil || !os.SameFile(master, now) || now.Size() != master.Size() || !now.ModTime().Equal(master.ModTime()) {
		writeErr(w, http.StatusConflict, "showcase.mp4 changed during the upload")
		return
	}
	if err := web.Rename(tmpName, path.Base(runstore.WebCopyFile)); err != nil {
		failed()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "written": n})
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
