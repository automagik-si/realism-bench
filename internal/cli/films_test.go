package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

func TestFilmsURLFromEnv(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == filmsURLEnv {
				return v
			}
			return ""
		}
	}
	for _, none := range []string{"", "  "} {
		if u, err := filmsURLFromEnv(env(none)); u != nil || err != nil {
			t.Errorf("%q: got %v, %v, want no setting", none, u, err)
		}
	}
	if u, err := filmsURLFromEnv(env(" https://films.example.org/ ")); err != nil || u.String() != "https://films.example.org" {
		t.Errorf("good address: %v, %v", u, err)
	}
	if _, err := filmsURLFromEnv(env("http://films.example.org")); err == nil || !strings.Contains(err.Error(), filmsURLEnv) {
		t.Errorf("a bad address must stop the server and name the setting: %v", err)
	}
}

// filmsHome is a store with one public run, and an rclone that only writes down its calls and
// gives back what it got.
func filmsHome(t *testing.T) (st *runstore.Store, calls string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("REALISM_BENCH_HOME", home)
	t.Chdir(t.TempDir())
	st, err := runstore.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(st.RunsDir(), "r-wet-lot", "20260101-000000_omp_qwen4")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{ID: "r-wet-lot/20260101-000000_omp_qwen4", Task: "r-wet-lot", Harness: "omp", Model: "qwen4"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEval(dir, runstore.EvalReport{Passed: true, VideoFile: "showcase.mp4"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "showcase.mp4"), []byte("film"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls = filepath.Join(bin, "calls")
	script := "#!/bin/bash\necho \"$*\" >> '" + calls + "'\ncase \"$3\" in copyto) cp \"${@: -2:1}\" '" + bin + "/object' ;; cat) cat '" + bin + "/object' ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "rclone"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return st, calls
}

func TestFilmsCommand(t *testing.T) {
	st, calls := filmsHome(t)
	quiet(t)
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	for _, args := range [][]string{
		{"--apply"},
		{"--remote", "", "--apply"},
		{"--remote", "my-bucket", "--apply"}, // rclone would take this as a local folder
		{"--remote", "my-bucket"},
		{"--remote", "/srv/films", "--apply"},
		{"--remote", "./films:my-bucket", "--apply"},
		{"--remote", ":my-bucket", "--apply"},
		{"--remote", ":local:my-bucket", "--apply"},
		{"--remote", "c:my-bucket", "--apply"},
		{"--remote", "films:", "--apply"},
		{"--remote", "films:/srv/films", "--apply"},
		{"--remote", "films:my-bucket/folder", "--apply"},
		{"--remote", " films:my-bucket", "--apply"},
		{"--remote", "films:my-bucket\n", "--apply"},
		{"--remote", "--apply"},
		{"--remote=--config:my-bucket", "--apply"},
		{"films:my-bucket", "--apply"},
		{"--remote", "films:my-bucket", "--apply", "extra"},
	} {
		if err := cmdFilms(context.Background(), args); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
	for _, args := range [][]string{nil, {"--remote", "films:my-bucket"}} {
		if err := cmdFilms(context.Background(), args); err != nil {
			t.Errorf("dry run %q: %v", args, err)
		}
	}
	if exists(calls) || exists(st.FilmListPath()) {
		t.Fatal("a refused command or a dry run called rclone or wrote a list")
	}

	if err := cmdFilms(context.Background(), []string{"--remote", "films:my-bucket", "--apply"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(calls)
	if films, err := st.LoadFilmList(); err != nil || len(films) != 1 || !strings.Contains(string(got), " films:my-bucket/") {
		t.Errorf("after the sync: %d films listed, %v, calls:\n%s", len(films), err, got)
	}

	t.Setenv("PATH", t.TempDir())
	if err := cmdFilms(context.Background(), []string{"--remote", "films:my-bucket", "--apply"}); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("without rclone: %v", err)
	}
}

// A bad address stops serve before it listens. The local view does not read the setting. The port
// is invalid, so neither command can really start.
func TestServeReadsTheFilmsAddress(t *testing.T) {
	filmsHome(t)
	quiet(t)
	t.Setenv(filmsURLEnv, "http://films.example.org")
	args := []string{"--addr", "127.0.0.1:99999"}
	if err := cmdServe(context.Background(), "rb", args, false); err == nil || !strings.Contains(err.Error(), filmsURLEnv) {
		t.Errorf("serve: %v", err)
	}
	if err := cmdServe(context.Background(), "rb", args, true); err == nil || strings.Contains(err.Error(), filmsURLEnv) {
		t.Errorf("view: %v", err)
	}
}

// quiet drops what the commands print.
func quiet(t *testing.T) {
	t.Helper()
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = null
	t.Cleanup(func() { os.Stdout = old; _ = null.Close() })
}
