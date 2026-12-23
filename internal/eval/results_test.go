//go:build unix

package eval

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func writeFiles(t *testing.T, dir, text string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text+" "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

var oldMedia = []string{
	"screenshots/cp_0.png", "screenshots/cp_9.png", "offrail/cp_0_left.png", "segments/seg_0.mp4", "showcase.mp4",
	"web/showcase.mp4", "light/seg_0.mp4",
}

// evaluatedRun is a run with a verdict, its media, and the workspace of a submission with a bad config.
func evaluatedRun(t *testing.T) (st *runstore.Store, id, dir string) {
	t.Helper()
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if id, dir, err = st.NewRunDir("r-rain-window", "starter", "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: id, Task: "r-rain-window", SuiteVersion: "2.0", Harness: "starter", Model: "baseline"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{RunID: id, Passed: true}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "old", oldMedia...)
	writeFiles(t, dir, "{", "workspace/realism.json")
	return st, id, dir
}

func newMedia(t *testing.T, dir string) *results {
	t.Helper()
	res, err := newResults(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, res.dir, "new", "screenshots/cp_0.png", "showcase.mp4")
	return res
}

func besides(t *testing.T, dir string) (names []string) {
	t.Helper()
	all, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.Name() != filepath.Base(dir) {
			names = append(names, e.Name())
		}
	}
	return names
}

// The run holds only what belongs to the new verdict, also if the evaluation ended early.
func TestSaveReplacesAllMedia(t *testing.T) {
	st, id, dir := evaluatedRun(t)
	res := newMedia(t, dir)
	if err := res.save(st, runstore.EvalReport{RunID: id}); err != nil {
		t.Fatal(err)
	}
	res.discard()
	want := []string{".", "eval.json", "meta.json", "offrail", "screenshots", "screenshots/cp_0.png", "segments", "showcase.mp4"}
	if got := slices.Sorted(maps.Keys(folderState(t, dir))); !slices.Equal(got, want) {
		t.Errorf("the run has %q, want %q", got, want)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "showcase.mp4")); err != nil || string(raw) != "new showcase.mp4" {
		t.Errorf("the film is %q, %v", raw, err)
	}
	if left := besides(t, dir); left != nil {
		t.Errorf("left next to the run: %q", left)
	}

	st, id, dir = evaluatedRun(t)
	rep, err := Run(context.Background(), st, id, Options{})
	if err != nil || rep.Passed || !strings.Contains(rep.FailureReason, "invalid realism.json") {
		t.Fatalf("passed=%v reason=%q err=%v", rep.Passed, rep.FailureReason, err)
	}
	for _, name := range oldMedia {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s of the earlier evaluation is still there: %v", name, err)
		}
	}
	if left := besides(t, dir); left != nil {
		t.Errorf("left next to the run: %q", left)
	}
}

func TestSaveFollowsNoSymlink(t *testing.T) {
	st, id, dir := evaluatedRun(t)
	outside := t.TempDir()
	writeFiles(t, outside, "mine", "cp_0.png", "film.mp4", "eval.json")
	before := folderState(t, outside)
	for name, target := range map[string]string{
		"screenshots": outside, "offrail": filepath.Join(outside, "missing"),
		"showcase.mp4": filepath.Join(outside, "film.mp4"), "eval.json": filepath.Join(outside, "eval.json"),
	} {
		if err := errors.Join(os.RemoveAll(filepath.Join(dir, name)), os.Symlink(target, filepath.Join(dir, name))); err != nil {
			t.Fatal(err)
		}
	}
	res := newMedia(t, dir)
	if err := res.save(st, runstore.EvalReport{RunID: id}); err != nil {
		t.Fatal(err)
	}
	res.discard()
	if after := folderState(t, outside); !maps.Equal(before, after) {
		t.Errorf("the folder behind the symlinks changed from %v to %v", before, after)
	}
	for _, name := range []string{"screenshots", "offrail", "showcase.mp4", "eval.json"} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || info.Mode()&fs.ModeSymlink != 0 {
			t.Errorf("%s is no real entry: %v, %v", name, info, err)
		}
	}
}

// limitRenames lets n renames happen. Then one fails, or all do as after a kill.
func limitRenames(t *testing.T, n int, all bool) *int {
	calls := 0
	rename = func(from, to string) error {
		if calls++; calls == n+1 || all && calls > n {
			return errors.New("no more renames")
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { rename = os.Rename })
	return &calls
}

// texts are the contents of all files in the folders, with the verdicts as "old" and "new".
func texts(t *testing.T, dirs ...string) (all []string) {
	t.Helper()
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() == "meta.json" || d.Name() == "realism.json" {
				return err
			}
			raw, err := os.ReadFile(path)
			switch {
			case d.Name() != "eval.json":
				all = append(all, string(raw))
			case strings.Contains(string(raw), `"passed": true`):
				all = append(all, "old verdict")
			default:
				all = append(all, "new verdict")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(all)
	return all
}

func TestSaveThatFailsOrIsKilled(t *testing.T) {
	want := []string{"new screenshots/cp_0.png", "new showcase.mp4", "new verdict", "old verdict"}
	for _, name := range oldMedia {
		want = append(want, "old "+name)
	}
	slices.Sort(want)
	const renames = 12 // 7 old entries, 5 new ones
	for n := range renames + 1 {
		// One rename fails: the run is as before, and nothing else is left.
		st, id, dir := evaluatedRun(t)
		before := folderState(t, dir)
		res := newMedia(t, dir)
		calls := limitRenames(t, n, false)
		err := res.save(st, runstore.EvalReport{RunID: id})
		res.discard()
		if n == renames {
			if err != nil || *calls != renames {
				t.Fatalf("%d renames, %v, want %d and no error", *calls, err, renames)
			}
			break
		}
		if after := folderState(t, dir); err == nil || !maps.Equal(before, after) {
			t.Errorf("rename %d fails: err=%v, the run changed from %v to %v", n+1, err, before, after)
		}
		if left := besides(t, dir); left != nil {
			t.Errorf("rename %d fails: left next to the run: %q", n+1, left)
		}

		// The program is killed: every file is still in one place or the other.
		st, id, dir = evaluatedRun(t)
		res = newMedia(t, dir)
		kept := res.dir
		limitRenames(t, n, true)
		err = res.save(st, runstore.EvalReport{RunID: id})
		if n > 0 && (err == nil || !strings.Contains(err.Error(), kept)) {
			t.Errorf("killed after %d renames: want an error that names %s, got %v", n, kept, err)
		}
		if got := texts(t, dir, kept); !slices.Equal(got, want) {
			t.Errorf("killed after %d renames: files %q, want %q", n, got, want)
		}
		runs, err := st.List("")
		if err != nil || len(runs) != 1 || (runs[0].Eval != nil) != (n == 0) {
			t.Errorf("killed after %d renames: want one run without a verdict, got %+v, %v", n, runs, err)
		}
		// Later evaluations say where the files are, and keep them.
		rename = os.Rename
		if _, err := newResults(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("killed after %d renames: a folder of today is gone: %v", n, err)
		}
		age(t, kept)
		next, err := newResults(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(kept); (err == nil) != (n > 0) || slices.Contains(next.interrupted, kept) != (n > 0) {
			t.Errorf("killed after %d renames: interrupted=%q, %v", n, next.interrupted, err)
		}
	}
}

func age(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestLeftoversOfKilledEvaluations(t *testing.T) {
	_, _, dir := evaluatedRun(t)
	name := resultsPrefix + filepath.Base(dir)
	for _, left := range []string{name + "-1", name + "-2", name + "-2-3", name + "-x"} { // the last two are of other runs
		path := filepath.Join(filepath.Dir(dir), left)
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if left != name+"-2" { // it may still be in use
			age(t, path)
		}
	}
	res, err := newResults(dir)
	if err != nil {
		t.Fatal(err)
	}
	res.discard()
	if got, want := besides(t, dir), []string{name + "-2", name + "-2-3", name + "-x"}; !slices.Equal(got, want) {
		t.Errorf("left: %q, want %q", got, want)
	}
}
