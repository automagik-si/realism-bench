package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// results is the folder that holds the pictures and films of one evaluation until there is a verdict. It
// lies next to the run, so that they can be moved, and its name starts with a dot, so that no list of runs
// shows it. Until save, the folder of the run keeps what it had.
type results struct{ run, dir string }

const resultsPrefix = ".eval-"

var mediaDirs = []string{"screenshots", "offrail", "segments"}

func newResults(runDir string) (*results, error) {
	parent, prefix := filepath.Dir(runDir), resultsPrefix+filepath.Base(runDir)+"-"
	// A program that was killed leaves its folder behind. A younger one may still be in use.
	siblings, _ := os.ReadDir(parent)
	for _, e := range siblings {
		if st, err := e.Info(); err == nil && strings.HasPrefix(e.Name(), prefix) && time.Since(st.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(filepath.Join(parent, e.Name()))
		}
	}
	dir, err := os.MkdirTemp(parent, prefix+"*")
	if err != nil {
		return nil, err
	}
	r := &results{run: runDir, dir: dir}
	for _, sub := range mediaDirs {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			r.discard()
			return nil, err
		}
	}
	return r, nil
}

func (r *results) discard() {
	if r.dir != "" {
		_ = os.RemoveAll(r.dir)
	}
}

// save moves everything into the folder of the run. The old eval.json goes first and the new one comes last.
// So a program that is killed in between leaves a run without eval.json, which counts as not evaluated, and
// next to it this folder, with an eval.json and what was not moved yet. An error leaves the same.
func (r *results) save(store *runstore.Store, rep runstore.EvalReport) (err error) {
	if err := store.SaveEval(r.dir, rep); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("move the results from %s: %w", r.dir, err)
			r.dir = "" // keep them
		}
	}()
	if err := os.Remove(filepath.Join(r.run, "eval.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, sub := range mediaDirs {
		if err := moveFiles(filepath.Join(r.dir, sub), filepath.Join(r.run, sub)); err != nil {
			return err
		}
	}
	return moveFiles(r.dir, r.run, "showcase.mp4", "eval.json")
}

// moveFiles moves the named files that exist, or all files, and replaces those of the same name.
func moveFiles(from, to string, names ...string) error {
	if len(names) == 0 {
		entries, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		for _, e := range entries {
			names = append(names, e.Name())
		}
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	for _, name := range names {
		if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
