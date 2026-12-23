package eval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// results is the folder that holds the pictures and films of one evaluation until there is a verdict. It
// lies next to the run, so that they can be moved, and its name starts with a dot, so that no list of runs
// shows it. Until save, the folder of the run keeps what it had.
type results struct {
	run, dir string
	// interrupted are the folders of earlier evaluations that were killed while they moved their results.
	interrupted []string
}

const (
	resultsPrefix = ".eval-"
	oldResults    = "old" // what save took out of the folder of the run
)

var (
	mediaDirs = []string{"screenshots", "offrail", "segments"}
	// runMedia is everything in the folder of a run that belongs to one verdict. The last two are small
	// copies of the film and of the segments.
	runMedia = append(slices.Clone(mediaDirs), runstore.MasterFilmFile, filepath.Dir(runstore.WebCopyFile), runstore.LightDir)
)

var rename = os.Rename // a test replaces it

func newResults(runDir string) (*results, error) {
	parent, prefix := filepath.Dir(runDir), resultsPrefix+filepath.Base(runDir)+"-"
	r := &results{run: runDir}
	// A program that was killed leaves its folder behind. One of today may still be in use.
	siblings, _ := os.ReadDir(parent)
	for _, e := range siblings {
		number, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || number == "" || strings.Trim(number, "0123456789") != "" { // the rest of the name of another run
			continue
		}
		left := filepath.Join(parent, e.Name())
		if movedPart(left) {
			r.interrupted = append(r.interrupted, left)
		} else if st, err := e.Info(); err == nil && time.Since(st.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(left)
		}
	}
	var err error
	if r.dir, err = os.MkdirTemp(parent, prefix+"*"); err != nil {
		return nil, err
	}
	if err := r.clearPictures(); err != nil {
		r.discard()
		return nil, err
	}
	return r, nil
}

// clearPictures starts again with empty folders, because the checks of one Chrome belong together.
func (r *results) clearPictures() error {
	for _, sub := range mediaDirs {
		dir := filepath.Join(r.dir, sub)
		if err := errors.Join(os.RemoveAll(dir), os.Mkdir(dir, 0o755)); err != nil {
			return err
		}
	}
	return nil
}

// movedPart reports whether save began to move and did not finish. Then dir may hold the only copy of an
// old film. The new eval.json moves last.
func movedPart(dir string) bool {
	old, _ := os.ReadDir(filepath.Join(dir, oldResults))
	_, err := os.Lstat(filepath.Join(dir, "eval.json"))
	return len(old) > 0 && !errors.Is(err, fs.ErrNotExist)
}

func (r *results) discard() {
	if r.dir != "" {
		_ = os.RemoveAll(r.dir)
	}
}

// save replaces the verdict of the run and everything that belongs to it, also what the new evaluation did
// not make. It moves whole entries of the folder of the run, so it follows no symlink. First the old
// entries move aside, eval.json before the others. Then the new ones move in, eval.json last.
//
// After an error the run has its old results again. A program that is killed in between leaves a run without
// eval.json, which counts as not evaluated, and next to it this folder with everything that is not in the
// folder of the run.
func (r *results) save(store *runstore.Store, rep runstore.EvalReport) (err error) {
	if err := store.SaveEval(r.dir, rep); err != nil {
		return err
	}
	old := filepath.Join(r.dir, oldResults)
	if err := os.Mkdir(old, 0o755); err != nil {
		return err
	}
	type move struct{ from, to string }
	var done []move
	defer func() {
		if err == nil {
			return
		}
		err = fmt.Errorf("save the results: %w", err)
		for _, m := range slices.Backward(done) {
			if back := rename(m.to, m.from); back != nil {
				err = fmt.Errorf("%w; the old results could not be put back either (%w), so some are in %s", err, back, r.dir)
				r.dir = "" // keep them
				return
			}
		}
	}()
	moveAll := func(from, to string, names ...string) error {
		for _, name := range names {
			m := move{filepath.Join(from, name), filepath.Join(to, name)}
			if _, err := os.Lstat(m.from); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := rename(m.from, m.to); err != nil {
				return err
			}
			done = append(done, m)
		}
		return nil
	}
	if err := moveAll(r.run, old, append([]string{"eval.json"}, runMedia...)...); err != nil {
		return err
	}
	return moveAll(r.dir, r.run, append(slices.Clone(runMedia), "eval.json")...)
}
