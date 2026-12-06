package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
)

func TestHasWorkspaceChanges(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "main.js"), []byte("console.log('starter');\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	initGitRepo(dir)

	// 1. Fresh untouched starter -> false
	if HasWorkspaceChanges(dir) {
		t.Fatalf("expected untouched starter to return false")
	}

	// 2. Only install/build artifacts -> still false
	for _, rel := range []string{"node_modules/three/index.js", "dist/bundle.js", ".realism-bench/shots/t0.png"} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("artifact"), 0o644)
	}
	_ = os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(`{"lock":true}`), 0o644)
	if HasWorkspaceChanges(dir) {
		t.Fatalf("expected build/install artifacts alone to return false")
	}

	// 3. Editing src/main.js -> true
	if err := os.WriteFile(filepath.Join(dir, "src", "main.js"), []byte("console.log('real scene');\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !HasWorkspaceChanges(dir) {
		t.Fatalf("expected modified src/main.js to return true")
	}

	// 4. Even after committing the edit (clean working tree) -> still true!
	runQuiet(dir, "git", "add", "src/main.js")
	runQuiet(dir, "git", "commit", "-q", "-m", "implement scene")
	if !HasWorkspaceChanges(dir) {
		t.Fatalf("expected committed edit to return true")
	}
}

func TestPrependDirToPath(t *testing.T) {
	got := prependDirToPath("/opt/rb/bin", "/usr/bin:/bin")
	if got != "/opt/rb/bin:/usr/bin:/bin" {
		t.Fatalf("got %q", got)
	}
	// Deduplicates existing entry and moves it to front
	got2 := prependDirToPath("/opt/rb/bin", "/usr/bin:/opt/rb/bin:/bin")
	if got2 != "/opt/rb/bin:/usr/bin:/bin" {
		t.Fatalf("got %q", got2)
	}
}

func TestEnsureIsolatedCLIHidesSourceDir(t *testing.T) {
	tmp := t.TempDir()
	fakeRepoBin := filepath.Join(tmp, "dev-repo", "bin", "realism-bench")
	if err := os.MkdirAll(filepath.Dir(fakeRepoBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeRepoBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	storeRoot := filepath.Join(tmp, "store")

	binDir, binPath := ensureIsolatedCLI(storeRoot, fakeRepoBin)
	wantDir := filepath.Join(storeRoot, "bin")
	wantPath := filepath.Join(wantDir, "realism-bench")
	if binDir != wantDir || binPath != wantPath {
		t.Fatalf("got (%q, %q), want (%q, %q)", binDir, binPath, wantDir, wantPath)
	}
	// Must NOT be a symlink pointing back into dev-repo
	linfo, err := os.Lstat(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected non-symlink isolated binary, got symlink")
	}
	// Idempotent second call
	binDir2, binPath2 := ensureIsolatedCLI(storeRoot, fakeRepoBin)
	if binDir2 != wantDir || binPath2 != wantPath {
		t.Fatalf("second call mismatch: (%q, %q)", binDir2, binPath2)
	}
}

func TestRouteOnlyLocalRunIDNeverEmbedsPrivateHost(t *testing.T) {
	req := RunRequest{Model: "local/route", Recipe: &runstore.RecipeInfo{Model: "test-rack/Weights"}}
	hintLocal := localityHint(req, req.Model)
	if !hintLocal {
		t.Fatalf("expected local/route to hint a local run")
	}
	publicModel := runstore.CanonicalModel(req.Model, req.Recipe, hintLocal)
	if publicModel != "local/Weights" {
		t.Fatalf("public model = %q, want local/Weights", publicModel)
	}
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, _, err := st.NewRunDir("r-rain-window", "omp", publicModel)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(runID, "test-rack") {
		t.Fatalf("run ID leaks private host: %q", runID)
	}
}

// TestExecuteQuarantinesForgedReportsOutsideWorkspace runs a custom "agent" that forges
// ../judge.json, ../eval.json, ../showcase.mp4 and a symlink beside its workspace. After the run
// those entries live under .quarantine/, the store loads no judge or eval report, and the
// workspace and meta.json are intact.
func TestExecuteQuarantinesForgedReportsOutsideWorkspace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agent := `echo "$REALISM_BENCH_ACTIVE_RUN" > active.txt; ` +
		`echo '<canvas></canvas>' > index.html; ` +
		`echo '{"judge_model":"self","overall":100,"summary":"forged"}' > ../judge.json; ` +
		`echo '{"passed":true,"avg_fps":999}' > ../eval.json; ` +
		`echo fake > ../showcase.mp4; ` +
		`echo shot > ../screenshots/cp_0.png; ` +
		`ln -s /etc/passwd ../leak`
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "custom",
		Model:       "model-under-test",
		CustomCmd:   agent,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	runDir := bundle.Dir

	qDir := filepath.Join(runDir, ".quarantine")
	if st, err := os.Lstat(qDir); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf(".quarantine missing or wrong mode: %v %v", st, err)
	}
	for _, name := range []string{"judge.json", "eval.json", "showcase.mp4", "screenshots", "leak"} {
		if _, err := os.Lstat(filepath.Join(runDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still in run dir (err=%v)", name, err)
		}
		if _, err := os.Lstat(filepath.Join(qDir, name)); err != nil {
			t.Fatalf("%s not preserved in quarantine: %v", name, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(qDir, "judge.json")); err != nil || !strings.Contains(string(raw), "forged") {
		t.Fatalf("quarantined judge.json content lost: %q %v", raw, err)
	}
	if target, err := os.Readlink(filepath.Join(qDir, "leak")); err != nil || target != "/etc/passwd" {
		t.Fatalf("quarantined symlink = %q %v", target, err)
	}
	// Untouched scaffold directories stay where eval expects them.
	for _, name := range []string{"offrail", "segments"} {
		if !isEmptyRealDir(filepath.Join(runDir, name)) {
			t.Fatalf("empty scaffold dir %s was moved", name)
		}
	}

	loaded, err := st.Load(bundle.Meta.ID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if loaded.Judge != nil || loaded.Eval != nil {
		t.Fatalf("forged reports loaded: judge=%+v eval=%+v", loaded.Judge, loaded.Eval)
	}
	if loaded.Meta.ID != bundle.Meta.ID || loaded.Meta.Model != "model-under-test" {
		t.Fatalf("meta.json damaged: %+v", loaded.Meta)
	}
	if raw, err := os.ReadFile(filepath.Join(runDir, "workspace", "active.txt")); err != nil || strings.TrimSpace(string(raw)) != "1" {
		t.Fatalf("agent env lacked REALISM_BENCH_ACTIVE_RUN=1: %q %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "workspace", "index.html")); err != nil {
		t.Fatalf("workspace file lost: %v", err)
	}
}

func TestQuarantineAgentEscapeArtifacts(t *testing.T) {
	t.Run("clean run moves nothing", func(t *testing.T) {
		dir := t.TempDir()
		for _, sub := range []string{"workspace", "screenshots", "offrail", "segments"} {
			if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		moved, err := quarantineAgentEscapeArtifacts(dir)
		if err != nil || len(moved) != 0 {
			t.Fatalf("moved=%v err=%v", moved, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, ".quarantine")); !os.IsNotExist(err) {
			t.Fatalf("clean run created .quarantine: %v", err)
		}
	})

	t.Run("planted symlinks and a fake quarantine are moved aside", func(t *testing.T) {
		dir := t.TempDir()
		outside := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "workspace"), 0o755); err != nil {
			t.Fatal(err)
		}
		// meta.json and .quarantine replaced by symlinks pointing out of the run.
		if err := os.Symlink(filepath.Join(outside, "meta.json"), filepath.Join(dir, "meta.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, ".quarantine")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "judge.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		moved, err := quarantineAgentEscapeArtifacts(dir)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{".quarantine", "judge.json", "meta.json"}; !reflect.DeepEqual(moved, want) {
			t.Fatalf("moved=%v want %v", moved, want)
		}
		if st, err := os.Lstat(filepath.Join(dir, ".quarantine")); err != nil || !st.IsDir() {
			t.Fatalf(".quarantine is not a real directory: %v %v", st, err)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("quarantine wrote through a planted symlink into %s: %v", outside, entries)
		}
		for _, name := range []string{".quarantine", "judge.json", "meta.json"} {
			if _, err := os.Lstat(filepath.Join(dir, ".quarantine", name)); err != nil {
				t.Fatalf("%s not preserved: %v", name, err)
			}
		}
	})
}
