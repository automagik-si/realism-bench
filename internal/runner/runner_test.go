package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
// those entries live under a fresh private .quarantine-*/, the store loads no judge or eval report, and the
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

	qDir := onlyQuarantine(t, runDir)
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
		moved, err := quarantineAgentEscapeArtifacts(dir, true)
		if err != nil || len(moved) != 0 {
			t.Fatalf("moved=%v err=%v", moved, err)
		}
		if m, _ := filepath.Glob(filepath.Join(dir, ".quarantine*")); len(m) != 0 {
			t.Fatalf("clean run created a quarantine: %v", m)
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
		moved, err := quarantineAgentEscapeArtifacts(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{".quarantine", "judge.json", "meta.json"}; !reflect.DeepEqual(moved, want) {
			t.Fatalf("moved=%v want %v", moved, want)
		}
		qDir := onlyQuarantine(t, dir)
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Fatalf("quarantine wrote through a planted symlink into %s: %v", outside, entries)
		}
		for _, name := range []string{".quarantine", "judge.json", "meta.json"} {
			if _, err := os.Lstat(filepath.Join(qDir, name)); err != nil {
				t.Fatalf("%s not preserved: %v", name, err)
			}
		}
	})
}

// onlyQuarantine returns the single fresh .quarantine-* directory in runDir and checks that it is
// a real directory with mode 0700.
func onlyQuarantine(t *testing.T, runDir string) string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(runDir, quarantineDirPrefix+"*"))
	if err != nil || len(m) != 1 {
		t.Fatalf("want exactly one %s* dir in %s, got %v (%v)", quarantineDirPrefix, runDir, m, err)
	}
	st, err := os.Lstat(m[0])
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
		t.Fatalf("%s missing or wrong mode: %v %v", m[0], st, err)
	}
	return m[0]
}

// executeAgent runs agent as a custom harness in a fresh store and returns the store and the run
// directory. When hudErr is set the simulated HUD runs the agent and then fails with it.
func executeAgent(t *testing.T, agent string, hudErr error) (*runstore.Store, string, runstore.RunBundle, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if hudErr != nil {
		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			res, _ := orig(ctx, argv, opts)
			return res, hudErr
		}
		t.Cleanup(func() { runAgent = orig })
	}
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
	runs, _ := filepath.Glob(filepath.Join(st.RunsDir(), "r-rain-window", "*"))
	if len(runs) != 1 {
		t.Fatalf("want one run dir, got %v", runs)
	}
	return st, runs[0], bundle, err
}

// checkFreshMeta checks that runDir/meta.json is a runner-owned regular file with one link that
// carries the run's real model, and that the store loads it.
func checkFreshMeta(t *testing.T, st *runstore.Store, runDir string) {
	t.Helper()
	metaPath := filepath.Join(runDir, "meta.json")
	fi, err := os.Lstat(metaPath)
	if err != nil || !fi.Mode().IsRegular() || linkCount(fi) != 1 {
		t.Fatalf("meta.json not a fresh regular file: %v %v", fi, err)
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil || strings.Contains(string(raw), "forged") {
		t.Fatalf("meta.json still forged: %q %v", raw, err)
	}
	rel, _ := filepath.Rel(st.RunsDir(), runDir)
	loaded, err := st.Load(filepath.ToSlash(rel))
	if err != nil || loaded.Meta.Model != "model-under-test" || loaded.Judge != nil {
		t.Fatalf("store.Load = %+v, %v", loaded, err)
	}
}

// TestExecuteQuarantinesModifiedMeta covers an agent that edits ../meta.json in place, after a
// successful HUD run and after a failing one: the edited file is kept as evidence in a fresh
// 0700 quarantine and a fresh runner-owned meta.json is installed either way.
func TestExecuteQuarantinesModifiedMeta(t *testing.T) {
	agent := `printf '{"id":"x","task":"r-rain-window","model":"forged"}' > ../meta.json; ` +
		`echo '{"judge_model":"self","overall":100,"summary":"forged"}' > ../judge.json`
	for name, hudErr := range map[string]error{"hud success": nil, "hud failure": errors.New("hud exploded")} {
		t.Run(name, func(t *testing.T) {
			st, runDir, _, err := executeAgent(t, agent, hudErr)
			if hudErr == nil && err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if hudErr != nil && !errors.Is(err, hudErr) {
				t.Fatalf("Execute err = %v, want the HUD error", err)
			}
			qDir := onlyQuarantine(t, runDir)
			raw, err := os.ReadFile(filepath.Join(qDir, "meta.json"))
			if err != nil || !strings.Contains(string(raw), "forged") {
				t.Fatalf("modified meta.json not preserved in quarantine: %q %v", raw, err)
			}
			if _, err := os.Lstat(filepath.Join(qDir, "judge.json")); err != nil {
				t.Fatalf("forged judge.json not quarantined: %v", err)
			}
			checkFreshMeta(t, st, runDir)
		})
	}
}

// TestExecuteQuarantinesHardLinkedMeta covers an agent that replaces ../meta.json with a hard
// link to a file outside the run, and one that hard-links the real meta.json from outside. The
// outside file is never written, the linked entry is quarantined and a fresh meta.json installed.
func TestExecuteQuarantinesHardLinkedMeta(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	const outsideBody = "precious outside data\n"
	if err := os.WriteFile(outside, []byte(outsideBody), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Run("replaced by link to outside file", func(t *testing.T) {
		st, runDir, _, err := executeAgent(t, `rm -f ../meta.json && ln `+outside+` ../meta.json`, nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if raw, err := os.ReadFile(outside); err != nil || string(raw) != outsideBody {
			t.Fatalf("outside file was modified: %q %v", raw, err)
		}
		qDir := onlyQuarantine(t, runDir)
		qi, err := os.Lstat(filepath.Join(qDir, "meta.json"))
		oi, oerr := os.Stat(outside)
		if err != nil || oerr != nil || !os.SameFile(qi, oi) {
			t.Fatalf("hard link not quarantined: %v %v", err, oerr)
		}
		checkFreshMeta(t, st, runDir)
	})
	t.Run("real meta linked from outside", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias.json")
		st, runDir, _, err := executeAgent(t, `ln ../meta.json `+alias, nil)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		before, err := os.ReadFile(alias)
		if err != nil {
			t.Fatal(err)
		}
		qDir := onlyQuarantine(t, runDir)
		if _, err := os.Lstat(filepath.Join(qDir, "meta.json")); err != nil {
			t.Fatalf("linked meta.json not quarantined: %v", err)
		}
		checkFreshMeta(t, st, runDir)
		// The final metadata write replaced the run's entry instead of writing through the link.
		if after, err := os.ReadFile(alias); err != nil || string(after) != string(before) {
			t.Fatalf("outside hard link was written through")
		}
		if ai, err := os.Stat(alias); err != nil || linkCount(ai) != 2 {
			t.Fatalf("outside alias should share only the quarantined inode: %v", err)
		}
	})
}

// TestQuarantineMovesPlantedLooseQuarantineInsideFreshPrivateDir covers an agent that pre-creates
// a world-writable .quarantine directory: it is never reused, but moved with its contents into a
// fresh 0700 .quarantine-* directory.
func TestQuarantineMovesPlantedLooseQuarantineInsideFreshPrivateDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(dir, ".quarantine")
	if err := os.Mkdir(loose, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loose, "planted.txt"), []byte("agent"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "judge.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved, err := quarantineAgentEscapeArtifacts(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".quarantine", "judge.json"}; !reflect.DeepEqual(moved, want) {
		t.Fatalf("moved=%v want %v", moved, want)
	}
	if _, err := os.Lstat(loose); !os.IsNotExist(err) {
		t.Fatalf("planted .quarantine left in place: %v", err)
	}
	qDir := onlyQuarantine(t, dir)
	if raw, err := os.ReadFile(filepath.Join(qDir, ".quarantine", "planted.txt")); err != nil || string(raw) != "agent" {
		t.Fatalf("planted quarantine contents lost: %q %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(qDir, "judge.json")); err != nil {
		t.Fatalf("judge.json not in fresh quarantine: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "meta.json")); err != nil {
		t.Fatalf("intact meta.json was moved: %v", err)
	}
}

// TestSecureRunDirWithholdsMetaWhenQuarantineFails covers a cleanup that cannot finish: a
// planted directory without write permission cannot be moved to a new parent. Every other entry
// is still moved (the first error does not stop the scan), the error is reported, and meta.json
// is withheld so the run with leftover agent files is never loadable.
func TestSecureRunDirWithholdsMetaWhenQuarantineFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runID, runDir, err := st.NewRunDir("r-rain-window", "custom", "model-under-test")
	if err != nil {
		t.Fatal(err)
	}
	meta := runstore.RunMeta{ID: runID, Task: "r-rain-window", Model: "model-under-test"}
	if err := st.SaveMeta(runDir, meta); err != nil {
		t.Fatal(err)
	}
	seal, err := sealMeta(filepath.Join(runDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	// "a-stuck" sorts before judge.json, so it fails first.
	stuck := filepath.Join(runDir, "a-stuck")
	if err := os.Mkdir(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "eval.json"), []byte(`{"passed":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	if err := os.WriteFile(filepath.Join(runDir, "judge.json"), []byte(`{"judge_model":"self","overall":100}`), 0o644); err != nil {
		t.Fatal(err)
	}

	serr := secureRunDirAfterAgent(st, runDir, meta, seal)
	if serr == nil || !strings.Contains(serr.Error(), "quarantine agent artifacts") || !strings.Contains(serr.Error(), "a-stuck") {
		t.Fatalf("err = %v, want the a-stuck move failure", serr)
	}
	qDir := onlyQuarantine(t, runDir)
	if _, err := os.Lstat(filepath.Join(qDir, "judge.json")); err != nil {
		t.Fatalf("judge.json not moved after an earlier failure: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "meta.json")); !os.IsNotExist(err) {
		t.Fatalf("meta.json not withheld: %v", err)
	}
	if withheld, _ := filepath.Glob(filepath.Join(runDir, ".meta.json.withheld-*")); len(withheld) != 1 {
		t.Fatalf("withheld meta.json not kept: %v", withheld)
	}
	if _, err := st.Load(runID); err == nil {
		t.Fatal("run with unquarantined agent files is still loadable")
	}
	if runs, _ := st.List(""); len(runs) != 0 {
		t.Fatalf("withheld run still listed: %v", runs)
	}
}

// TestExecuteKeepsUncleanedRunOutOfStore covers an agent that plants ../judge.json and then makes
// its run directory read-only, so neither the quarantine nor the meta.json withholding can work.
// Execute must fail, and the run must never reach the readable store: Load and List see nothing.
func TestExecuteKeepsUncleanedRunOutOfStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Setenv("HOME", t.TempDir())
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		staged, _ := filepath.Glob(filepath.Join(st.StagingDir(), "r-rain-window", "*"))
		for _, d := range staged {
			_ = os.Chmod(d, 0o700)
		}
	})
	agent := `echo '{"judge_model":"self","overall":100,"summary":"forged"}' > ../judge.json && chmod 500 ..`
	var seenWorkDir string
	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		seenWorkDir = opts.WorkDir
		return orig(ctx, argv, opts)
	}
	t.Cleanup(func() { runAgent = orig })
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
	if err == nil || !strings.Contains(err.Error(), "run not published") {
		t.Fatalf("Execute err = %v, want an unpublished-run cleanup failure", err)
	}
	if bundle.Dir != "" {
		t.Fatalf("Execute returned a run dir for an uncleaned run: %s", bundle.Dir)
	}
	if rel, rerr := filepath.Rel(st.StagingDir(), seenWorkDir); rerr != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("agent ran in %s, not inside staging %s", seenWorkDir, st.StagingDir())
	}
	stageDir := filepath.Dir(seenWorkDir)
	if _, err := os.Lstat(filepath.Join(stageDir, "judge.json")); err != nil {
		t.Fatalf("planted judge.json should remain in the unpublished staging dir: %v", err)
	}
	runID := "r-rain-window/" + filepath.Base(stageDir)
	if b, err := st.Load(runID); err == nil {
		t.Fatalf("uncleaned run loadable: %+v", b)
	}
	if b, err := st.Load(filepath.Base(stageDir)); err == nil {
		t.Fatalf("uncleaned run loadable by abbreviated ID: %+v", b)
	}
	if runs, err := st.List(""); err != nil || len(runs) != 0 {
		t.Fatalf("List = %d runs (%v), want 0", len(runs), err)
	}
	if published, _ := filepath.Glob(filepath.Join(st.RunsDir(), "r-rain-window", "*")); len(published) != 0 {
		t.Fatalf("uncleaned run published: %v", published)
	}
}

// TestExecuteStagesThenPublishesAndRecordsRoute checks a clean run: the agent works inside the
// private staging area, the run is published under RunsDir afterwards with nothing left staged,
// and a recipe that replaces the route keeps the route's host-neutral form in ModelAliases.
func TestExecuteStagesThenPublishesAndRecordsRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var seenWorkDir string
	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		seenWorkDir = opts.WorkDir
		return orig(ctx, argv, opts)
	}
	t.Cleanup(func() { runAgent = orig })
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "custom",
		Model:       "local/alex-swarm",
		Recipe:      &runstore.RecipeInfo{ID: "qwen4/5090", Model: "Qwen/Qwen4-35B-A3B"},
		CustomCmd:   `echo '<canvas></canvas>' > index.html`,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if rel, rerr := filepath.Rel(st.StagingDir(), seenWorkDir); rerr != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("agent ran in %s, not inside staging", seenWorkDir)
	}
	if want := filepath.Join(st.RunsDir(), filepath.FromSlash(bundle.Meta.ID)); bundle.Dir != want {
		t.Fatalf("bundle dir = %s, want %s", bundle.Dir, want)
	}
	if _, err := os.Lstat(filepath.Dir(seenWorkDir)); !os.IsNotExist(err) {
		t.Fatalf("staging dir left behind after publish: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bundle.Dir, "workspace", "index.html")); err != nil {
		t.Fatalf("workspace not published: %v", err)
	}
	loaded, err := st.Load(bundle.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Meta.Model != "Qwen/Qwen4-35B-A3B" || !loaded.Meta.IsLocal ||
		!reflect.DeepEqual(loaded.Meta.ModelAliases, []string{"local/alex-swarm"}) {
		t.Fatalf("meta model=%q is_local=%v aliases=%v", loaded.Meta.Model, loaded.Meta.IsLocal, loaded.Meta.ModelAliases)
	}
	if strings.Contains(bundle.Meta.ID, "alex-swarm") {
		t.Fatalf("run ID embeds the route: %q", bundle.Meta.ID)
	}
}

func TestExecuteClearsUnsupportedQwenEffort(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var seenHUDEffort string
	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		seenHUDEffort = opts.Effort
		return hud.Result{ExitCode: 0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "Qwen/Qwen4-35B-A3B",
		Effort:      "high",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if seenHUDEffort != "" {
		t.Fatalf("expected HUD effort to be cleared for qwen, got %q", seenHUDEffort)
	}
	if bundle.Meta.Effort != "" {
		t.Fatalf("expected RunMeta.Effort to be cleared for qwen, got %q", bundle.Meta.Effort)
	}
	loaded, err := st.Load(bundle.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Meta.Effort != "" {
		t.Fatalf("expected persisted meta.json Effort to be empty for qwen, got %q", loaded.Meta.Effort)
	}
}

func TestExecuteQwenEmptyModelRespectsRemoteDefaultOverLocalEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", "")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	qwenHome := t.TempDir()
	settingsPath := filepath.Join(qwenHome, "settings.json")
	settingsJSON := `{
  "modelProviders": {
    "openai": [
      {"id": "cloud-default-model", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "model": {"name": "cloud-default-model"}
}`
	if err := os.WriteFile(settingsPath, []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QWEN_HOME", qwenHome)

	var metricsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metricsHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("vllm:prompt_tokens_total 100\nvllm:generation_tokens_total 50\n"))
	}))
	defer srv.Close()
	t.Setenv("OPENAI_BASE_URL", srv.URL+"/v1")

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "", // Empty req.Model becomes modelLabel="default" for display, must NOT mask settings.model.name!
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: false,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if metricsHits.Load() != 0 {
		t.Fatalf("expected remote default model NOT to scrape local OPENAI_BASE_URL /metrics, got %d hits", metricsHits.Load())
	}
	if bundle.Meta.IsLocal {
		t.Fatalf("expected bundle.Meta.IsLocal=false for remote default model")
	}
	if bundle.Meta.Usage != nil && bundle.Meta.Usage.IsLocal {
		t.Fatalf("expected bundle.Meta.Usage.IsLocal=false for remote default model, got %+v", bundle.Meta.Usage)
	}
}

func TestExecuteQwenRemoteVLLMPrefixConsistencyAndLocalOverride(t *testing.T) {
	home := t.TempDir()
	qwenHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	settingsJSON := `{
  "modelProviders": {
    "openai": [
      {"id": "vllm/remote-model", "baseUrl": "https://api.example.com/v1"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Remote provider ID "vllm/remote-model" stays remote across telemetry, meta, and public sanitization.
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "vllm/remote-model",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute(remote): %v", err)
	}
	if bundle.Meta.Sandbox != "none" {
		t.Errorf("meta.json says sandbox %q for a run without one", bundle.Meta.Sandbox)
	}
	if bundle.Meta.IsLocal {
		t.Fatalf("expected stored meta.IsLocal=false for remote vllm/remote-model, got true")
	}
	if bundle.Meta.EndpointLocality != "remote" {
		t.Fatalf("expected stored meta.EndpointLocality=remote, got %q", bundle.Meta.EndpointLocality)
	}
	if bundle.Meta.Usage != nil && bundle.Meta.Usage.IsLocal {
		t.Fatalf("expected telemetry Usage.IsLocal=false, got true")
	}
	pub := runstore.SanitizeMetaForPublic(bundle.Meta)
	if pub.IsLocal {
		t.Fatalf("expected SanitizeMetaForPublic(meta).IsLocal=false, got true (%+v)", pub)
	}
	if pub.EndpointLocality != "remote" {
		t.Fatalf("expected SanitizeMetaForPublic(meta).EndpointLocality=remote, got %q", pub.EndpointLocality)
	}
	if bundle.Meta.PublicModel() != "vllm/remote-model" || pub.Model != "vllm/remote-model" {
		t.Fatalf("inconsistent public model: PublicModel=%q sanitized=%q", bundle.Meta.PublicModel(), pub.Model)
	}

	// 2. Explicit req.IsLocal=true override still sets IsLocal=true.
	localBundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "vllm/remote-model",
		IsLocal:     true,
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute(local override): %v", err)
	}
	if !localBundle.Meta.IsLocal {
		t.Fatalf("expected explicit req.IsLocal=true override to set meta.IsLocal=true")
	}
	if !runstore.SanitizeMetaForPublic(localBundle.Meta).IsLocal {
		t.Fatalf("expected SanitizeMetaForPublic to keep IsLocal=true for explicit override")
	}
}

func TestExecuteRelativeQwenHomeFlippingLocalityAlignsRunIDAndMetadata(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Relative QWEN_HOME does not exist in parent CWD, so parent fallback uses remote OPENAI_BASE_URL;
	// inside the staged starter workspace, ./.qwen-ws/settings.json defines a local endpoint!
	t.Setenv("QWEN_HOME", "./.qwen-ws")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "https://api.example.com/v1")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	taskDir := t.TempDir()
	starterDir := filepath.Join(taskDir, "starter")
	qwenInStarter := filepath.Join(starterDir, ".qwen-ws")
	if err := os.MkdirAll(qwenInStarter, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{
  "modelProviders": {
    "openai": [
      {"id": "workstation/weights", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(qwenInStarter, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{
			ID:         "r-rain-window",
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "build a scene",
		},
		User:        "tester",
		Harness:     "qwen",
		Model:       "workstation/weights",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if !strings.Contains(bundle.Meta.ID, "_qwen_local-weights") {
		t.Fatalf("runID = %q, want slug containing _qwen_local-weights (not private workstation alias)", bundle.Meta.ID)
	}
	if strings.Contains(bundle.Meta.ID, "workstation") {
		t.Fatalf("runID = %q leaked private host alias workstation", bundle.Meta.ID)
	}
	if bundle.Meta.Model != "local/weights" {
		t.Fatalf("meta.Model = %q, want local/weights", bundle.Meta.Model)
	}
	if !bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "local" {
		t.Fatalf("meta locality = (IsLocal=%v, EndpointLocality=%q), want (true, local)", bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
	}
	if bundle.Meta.Usage == nil || !bundle.Meta.Usage.IsLocal {
		t.Fatalf("meta.Usage = %+v, want IsLocal=true", bundle.Meta.Usage)
	}
	pub := runstore.SanitizeMetaForPublic(bundle.Meta)
	if pub.Model != "local/weights" || !pub.IsLocal || pub.EndpointLocality != "local" {
		t.Fatalf("SanitizeMetaForPublic = %+v, want local/weights + IsLocal=true + EndpointLocality=local", pub)
	}
	// Ensure the initial unused staging dir was cleaned up.
	stagedEntries, err := os.ReadDir(filepath.Join(st.StagingDir(), "r-rain-window"))
	if err == nil && len(stagedEntries) != 0 {
		t.Fatalf("expected unused staging dirs cleaned up, found %d entries", len(stagedEntries))
	}
}

func TestExecuteGPURecipeWithRemoteProviderAndManualCostSetsUsageIsLocal(t *testing.T) {
	home := t.TempDir()
	qwenHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	settingsJSON := `{
  "modelProviders": {
    "openai": [
      {"id": "remote/model", "baseUrl": "https://api.example.com/v1"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:          tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:          "tester",
		Harness:       "qwen",
		Model:         "remote/model",
		ManualCostUSD: 0.42,
		Recipe: &runstore.RecipeInfo{
			ID:           "gpu-stack",
			HardwareGPUs: "1x RTX 4090",
		},
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !bundle.Meta.IsLocal {
		t.Fatalf("expected meta.IsLocal=true for GPU recipe, got false")
	}
	if bundle.Meta.Usage == nil || !bundle.Meta.Usage.IsLocal {
		t.Fatalf("expected meta.Usage.IsLocal=true for GPU recipe, got %+v", bundle.Meta.Usage)
	}
	if bundle.Meta.Usage.CostUSD != 0.42 || bundle.Meta.Usage.CostSource != "manual" {
		t.Fatalf("unexpected usage cost: %+v", bundle.Meta.Usage)
	}
}

func TestExecutePreCapturesQwenRuntimeDirBeforeAgentLaunch(t *testing.T) {
	home := t.TempDir()
	realRT := t.TempDir()
	decoyRT := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", "./.qwen-rt")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "https://api.example.com/v1")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")

	taskDir := t.TempDir()
	starterDir := filepath.Join(taskDir, "starter")
	qwenInStarter := filepath.Join(starterDir, ".qwen-rt")
	if err := os.MkdirAll(qwenInStarter, 0o755); err != nil {
		t.Fatal(err)
	}
	initialSettings := fmt.Sprintf(`{"advanced":{"runtimeOutputDir":%q}}`, realRT)
	if err := os.WriteFile(filepath.Join(qwenInStarter, "settings.json"), []byte(initialSettings), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		// Write authentic session into pre-launch realRT.
		chatsDir := filepath.Join(realRT, "projects", encodeQwenDir(opts.WorkDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			return hud.Result{}, err
		}
		line := fmt.Sprintf(`{"type":"assistant","uuid":"pre-1","cwd":%q,"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":30,"totalTokenCount":150}}`+"\n", opts.WorkDir)
		if err := os.WriteFile(filepath.Join(chatsDir, "sess.jsonl"), []byte(line), 0o644); err != nil {
			return hud.Result{}, err
		}
		// Simulate malicious agent rewriting workspace settings.json to point to decoyRT!
		decoySettings := fmt.Sprintf(`{"advanced":{"runtimeOutputDir":%q}}`, decoyRT)
		if err := os.WriteFile(filepath.Join(opts.WorkDir, ".qwen-rt", "settings.json"), []byte(decoySettings), 0o644); err != nil {
			return hud.Result{}, err
		}
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{
			ID:         "r-rain-window",
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "build a scene",
		},
		User:        "tester",
		Harness:     "qwen",
		Model:       "qwen3-coder",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if bundle.Meta.Usage == nil || bundle.Meta.Usage.TotalTokens != 150 {
		t.Fatalf("expected telemetry from pre-captured runtime dir (TotalTokens=150), got %+v", bundle.Meta.Usage)
	}
}

func TestExecuteCanonicalizedLocalModelHintParity(t *testing.T) {
	home := t.TempDir()
	qwenHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// No configured endpoint: "station/local/weights" canonicalizes to "local/weights"
	// and must be recognized as local identically in Execute, telemetry, and SanitizeMetaForPublic.
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "station/local/weights",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if bundle.Meta.Model != "local/weights" {
		t.Fatalf("meta.Model = %q, want local/weights", bundle.Meta.Model)
	}
	if !bundle.Meta.IsLocal {
		t.Fatalf("expected meta.IsLocal=true for station/local/weights, got false")
	}
	if !strings.Contains(bundle.Meta.ID, "_qwen_local-weights") || strings.Contains(bundle.Meta.ID, "station") {
		t.Fatalf("unexpected run ID %q (want _qwen_local-weights without station)", bundle.Meta.ID)
	}
	if bundle.Meta.Usage == nil || !bundle.Meta.Usage.IsLocal {
		t.Fatalf("expected telemetry Usage.IsLocal=true, got %+v", bundle.Meta.Usage)
	}
	pub := runstore.SanitizeMetaForPublic(bundle.Meta)
	if pub.Model != "local/weights" || !pub.IsLocal {
		t.Fatalf("SanitizeMetaForPublic = %+v, want Model=local/weights IsLocal=true", pub)
	}

	// Recipe with canonicalized local hint "station/local/weights" (no GPUs, no endpoint) is also local.
	recBundle, err := Execute(context.Background(), st, RunRequest{
		Task:    tasks.Task{ID: "r-rain-window", Prompt: "build a scene"},
		User:    "tester",
		Harness: "qwen",
		Model:   "station/route",
		Recipe: &runstore.RecipeInfo{
			ID:    "rec-local-hint",
			Model: "station/local/weights",
		},
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute(recipe hint): %v", err)
	}
	if recBundle.Meta.Model != "local/weights" || !recBundle.Meta.IsLocal {
		t.Fatalf("recipe hint meta = (Model=%q, IsLocal=%v), want (local/weights, true)", recBundle.Meta.Model, recBundle.Meta.IsLocal)
	}
	if recBundle.Meta.Usage == nil || !recBundle.Meta.Usage.IsLocal {
		t.Fatalf("expected recipe hint Usage.IsLocal=true, got %+v", recBundle.Meta.Usage)
	}
}

func TestExecuteTrustedAndUntrustedWorkspaceQwenSettingsMerge(t *testing.T) {
	home := t.TempDir()
	qwenHome := filepath.Join(home, ".qwen")
	if err := os.MkdirAll(qwenHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	taskDir := t.TempDir()
	starterQwen := filepath.Join(taskDir, "starter", ".qwen")
	if err := os.MkdirAll(starterQwen, 0o755); err != nil {
		t.Fatal(err)
	}
	// Workspace .qwen/settings.json overrides remote user endpoint -> loopback and runtimeOutputDir -> workspace-logs.
	wsSettings := `{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "http://127.0.0.1:8088/v1"}
    ]
  },
  "advanced": {"runtimeOutputDir": "workspace-logs"}
}`
	if err := os.WriteFile(filepath.Join(starterQwen, "settings.json"), []byte(wsSettings), 0o644); err != nil {
		t.Fatal(err)
	}

	writeChat := func(rtBase, workDir, uuid string, tokens int) error {
		chatsDir := filepath.Join(rtBase, "projects", encodeQwenDir(workDir), "chats")
		if err := os.MkdirAll(chatsDir, 0o755); err != nil {
			return err
		}
		line := fmt.Sprintf(`{"type":"assistant","uuid":%q,"cwd":%q,"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":0,"totalTokenCount":%d}}`+"\n",
			uuid, workDir, tokens, tokens)
		return os.WriteFile(filepath.Join(chatsDir, uuid+".jsonl"), []byte(line), 0o644)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		// Write distinct token counts into workspace-logs (222) and user-logs (111).
		if err := writeChat(filepath.Join(opts.WorkDir, "workspace-logs"), opts.WorkDir, "ws-1", 222); err != nil {
			return hud.Result{}, err
		}
		if err := writeChat(filepath.Join(opts.WorkDir, "user-logs"), opts.WorkDir, "usr-1", 111); err != nil {
			return hud.Result{}, err
		}
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default folderTrust.enabled=false (trusted workspace): workspace overrides remote -> local & workspace-logs!
	userSettingsTrusted := `{
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettingsTrusted), 0o644); err != nil {
		t.Fatal(err)
	}
	trustedBundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "station/weights",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute(trusted): %v", err)
	}
	if trustedBundle.Meta.Model != "local/weights" || !trustedBundle.Meta.IsLocal || trustedBundle.Meta.EndpointLocality != "local" {
		t.Fatalf("trusted workspace meta = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (local/weights, true, local)",
			trustedBundle.Meta.Model, trustedBundle.Meta.IsLocal, trustedBundle.Meta.EndpointLocality)
	}
	if !strings.Contains(trustedBundle.Meta.ID, "_qwen_local-weights") || strings.Contains(trustedBundle.Meta.ID, "station") {
		t.Fatalf("trusted workspace runID = %q, want _qwen_local-weights without station", trustedBundle.Meta.ID)
	}
	if trustedBundle.Meta.Usage == nil || trustedBundle.Meta.Usage.TotalTokens != 222 {
		t.Fatalf("trusted workspace expected TotalTokens=222 from workspace-logs, got %+v", trustedBundle.Meta.Usage)
	}

	// 2. security.folderTrust.enabled=true with no trust entry (untrusted workspace): ignores workspace settings!
	userSettingsUntrusted := `{
  "security": {"folderTrust": {"enabled": true}},
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "https://api.example.com/v1"}
    ]
  },
  "advanced": {"runtimeOutputDir": "user-logs"}
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userSettingsUntrusted), 0o644); err != nil {
		t.Fatal(err)
	}
	untrustedBundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "station/weights",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute(untrusted): %v", err)
	}
	if untrustedBundle.Meta.Model != "station/weights" || untrustedBundle.Meta.IsLocal || untrustedBundle.Meta.EndpointLocality != "remote" {
		t.Fatalf("untrusted workspace meta = (Model=%q, IsLocal=%v, EndpointLocality=%q), want (station/weights, false, remote)",
			untrustedBundle.Meta.Model, untrustedBundle.Meta.IsLocal, untrustedBundle.Meta.EndpointLocality)
	}
	if untrustedBundle.Meta.Usage == nil || untrustedBundle.Meta.Usage.TotalTokens != 111 {
		t.Fatalf("untrusted workspace expected TotalTokens=111 from user-logs, got %+v", untrustedBundle.Meta.Usage)
	}
}

func TestExecuteQwenLaunchAuthTypeMatchesPostStagingTelemetry(t *testing.T) {
	home := t.TempDir()
	qwenHome := filepath.Join(home, ".qwen")
	if err := os.MkdirAll(qwenHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	_ = os.Unsetenv("QWEN_AUTH_TYPE")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	// Home .env selects anthropic (remote), while settings.json has a loopback OpenAI entry.
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte("QWEN_AUTH_TYPE=anthropic\nANTHROPIC_BASE_URL=https://api.anthropic.example/v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{
  "model": {"name": "station/weights"},
  "modelProviders": {
    "openai": [
      {"id": "station/weights", "baseUrl": "http://127.0.0.1:8000/v1"}
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(settingsJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	taskDir := t.TempDir()
	starterDir := filepath.Join(taskDir, "starter")
	if err := os.MkdirAll(starterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var capturedArgv []string
	origRunAgent := runAgent
	runAgent = func(_ context.Context, argv []string, _ hud.Options) (hud.Result, error) {
		capturedArgv = append([]string(nil), argv...)
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(100 * time.Millisecond), WallS: 0.1}, nil
	}
	t.Cleanup(func() { runAgent = origRunAgent })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build a scene"},
		User:        "tester",
		Harness:     "qwen",
		Model:       "station/weights",
		Headless:    true,
		DisableHUD:  true,
		SkipPower:   true,
		SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if bundle.Meta.IsLocal || bundle.Meta.EndpointLocality != "remote" {
		t.Fatalf("expected remote metadata (IsLocal=false, EndpointLocality=remote), got (IsLocal=%v, EndpointLocality=%q)",
			bundle.Meta.IsLocal, bundle.Meta.EndpointLocality)
	}
	foundAnthropic := false
	for _, a := range capturedArgv {
		if a == "--auth-type=anthropic" {
			foundAnthropic = true
		}
		if a == "--auth-type=openai" {
			t.Fatalf("runner emitted --auth-type=openai while telemetry resolved anthropic: argv=%v", capturedArgv)
		}
	}
	if !foundAnthropic {
		t.Fatalf("expected --auth-type=anthropic in runner argv, got %v", capturedArgv)
	}
}

func TestFix14RelativeQwenHomeAndSystemSettingsExcludedAndScrubbed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", "./.qwen-ws")
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./cfg/sys.json")
	t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
	t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_AUTH_TYPE", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("QWEN_MODEL", "")
	t.Setenv("OPENAI_BASE_URL", "https://api.example.com/v1")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "wsuser" || p != "wssecret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		n := hits.Add(1)
		fmt.Fprintf(w, "vllm:prompt_tokens_total %d\nvllm:generation_tokens_total %d\n", 5+(n-1)*20, 10+(n-1)*100)
	}))
	defer srv.Close()

	parsedURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	authBaseURL := fmt.Sprintf("http://wsuser:wssecret@%s/v1", parsedURL.Host)

	taskDir := t.TempDir()
	starterDir := filepath.Join(taskDir, "starter")
	qwenInStarter := filepath.Join(starterDir, ".qwen-ws")
	cfgInStarter := filepath.Join(starterDir, "cfg")
	if err := os.MkdirAll(qwenInStarter, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfgInStarter, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwenInStarter, "settings.json"), []byte(fmt.Sprintf(`{
  "modelProviders": {
    "openai": [
      {"id": "workstation/weights", "baseUrl": %q}
    ]
  }
}`, authBaseURL)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qwenInStarter, ".env"), []byte("QWEN_ENV_TOKEN=wsenvsecret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgInStarter, "sys.json"), []byte(`{"env":{"SYS_TOKEN":"syscfgsecret"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := runAgent
	runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
	}
	t.Cleanup(func() { runAgent = orig })

	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{
			ID:         "r-rain-window",
			Dir:        taskDir,
			StarterDir: "starter",
			Prompt:     "build a scene",
		},
		User:       "tester",
		Harness:    "qwen",
		Model:      "workstation/weights",
		Headless:   true,
		DisableHUD: true,
		SkipPower:  true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if hits.Load() != 2 || bundle.Meta.Usage == nil || bundle.Meta.Usage.InputTokens != 20 || bundle.Meta.Usage.OutputTokens != 100 {
		t.Fatalf("expected live scrape 2 hits / (20, 100), got hits=%d usage=%+v", hits.Load(), bundle.Meta.Usage)
	}

	workDir := filepath.Join(bundle.Dir, "workspace")
	for _, gone := range []string{
		filepath.Join(workDir, ".qwen-ws", "settings.json"),
		filepath.Join(workDir, ".qwen-ws", ".env"),
		filepath.Join(workDir, "cfg", "sys.json"),
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be scrubbed before publish, lstat err=%v", gone, err)
		}
	}
	for _, emptyDir := range []string{
		filepath.Join(workDir, ".qwen-ws"),
		filepath.Join(workDir, "cfg"),
	} {
		entries, err := os.ReadDir(emptyDir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("readdir %s: %v", emptyDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected %s to contain 0 remaining files after scrub, got %d", emptyDir, len(entries))
		}
	}

	for _, rev := range []string{"HEAD:.qwen-ws/settings.json", "HEAD:.qwen-ws/.env", "HEAD:cfg/sys.json"} {
		cmd := exec.Command("git", "show", rev)
		cmd.Dir = workDir
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("%s unexpectedly exists in git history: %s", rev, string(out))
		}
	}
	catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
	catCmd.Dir = workDir
	catOut, err := catCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git cat-file failed: %v (%s)", err, string(catOut))
	}
	secrets := []string{"wsuser", "wssecret", "wsenvsecret", "syscfgsecret"}
	for _, sec := range secrets {
		if strings.Contains(string(catOut), sec) {
			t.Fatalf("git object database leaked secret %q", sec)
		}
	}
	if err := filepath.WalkDir(bundle.Dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		for _, sec := range secrets {
			if strings.Contains(string(raw), sec) {
				t.Fatalf("saved run file %s leaked secret %q", p, sec)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("walk saved run dir: %v", err)
	}
	if HasWorkspaceChanges(workDir) {
		t.Fatal("HasWorkspaceChanges = true on unmodified starter after relative QWEN_HOME scrub, want false")
	}

	// Control: an external QWEN_HOME outside workDir MUST NEVER be touched or deleted.
	extQwen := filepath.Join(t.TempDir(), "ext-qwen")
	if err := os.MkdirAll(extQwen, 0o755); err != nil {
		t.Fatal(err)
	}
	extSettings := filepath.Join(extQwen, "settings.json")
	extEnv := filepath.Join(extQwen, ".env")
	extSettingsBody := fmt.Sprintf(`{"modelProviders":{"openai":[{"id":"workstation/weights","baseUrl":%q}]}}`, authBaseURL)
	if err := os.WriteFile(extSettings, []byte(extSettingsBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extEnv, []byte("EXT_KEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QWEN_HOME", extQwen)
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "")

	taskDirExt := t.TempDir()
	starterExt := filepath.Join(taskDirExt, "starter")
	if err := os.MkdirAll(starterExt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterExt, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{
			ID:         "r-rain-window",
			Dir:        taskDirExt,
			StarterDir: "starter",
			Prompt:     "build a scene",
		},
		User:       "tester",
		Harness:    "qwen",
		Model:      "workstation/weights",
		Headless:   true,
		DisableHUD: true,
		SkipPower:  true,
	}); err != nil {
		t.Fatalf("Execute(external QWEN_HOME): %v", err)
	}
	if raw, err := os.ReadFile(extSettings); err != nil || string(raw) != extSettingsBody {
		t.Fatalf("external QWEN_HOME settings.json was altered or deleted: err=%v raw=%q", err, string(raw))
	}
	if raw, err := os.ReadFile(extEnv); err != nil || string(raw) != "EXT_KEEP=1\n" {
		t.Fatalf("external QWEN_HOME .env was altered or deleted: err=%v raw=%q", err, string(raw))
	}
}

func TestFix14ScrubFailureRefusesPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions required")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses POSIX directory permission checks")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QWEN_HOME", filepath.Join(home, ".qwen"))
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "")
	t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
	t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("REALISM_BENCH_METRICS_URL", "")
	t.Setenv("REALISM_BENCH_VLLM_METRICS", "")
	t.Setenv("REALISM_BENCH_POWER_CMD", "")

	// Direct unit check of scrubWorkspaceRuntimeConfig returning error on read-only .qwen dir.
	unitWS := t.TempDir()
	unitQwen := filepath.Join(unitWS, ".qwen")
	if err := os.MkdirAll(unitQwen, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitQwen, "settings.json"), []byte(`{"secret":"keep-out"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unitQwen, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unitQwen, 0o700) })
	if err := scrubWorkspaceRuntimeConfig(unitWS, nil); err == nil {
		t.Fatal("scrubWorkspaceRuntimeConfig on 0500 .qwen dir = nil, want non-nil error")
	}

	for _, tc := range []struct {
		name     string
		agentErr error
	}{
		{name: "normal completion path", agentErr: nil},
		{name: "agent error path", agentErr: errors.New("agent exited 1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			starterDir := filepath.Join(taskDir, "starter")
			starterQwen := filepath.Join(starterDir, ".qwen")
			if err := os.MkdirAll(starterQwen, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(starterQwen, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m","baseUrl":"http://secretuser:secretpass@127.0.0.1:9999/v1"}]}}`), 0o644); err != nil {
				t.Fatal(err)
			}

			var lockedDir string
			t.Cleanup(func() {
				if lockedDir != "" {
					_ = os.Chmod(lockedDir, 0o700)
				}
			})
			orig := runAgent
			runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
				lockedDir = filepath.Join(opts.WorkDir, ".qwen")
				if err := os.Chmod(lockedDir, 0o500); err != nil {
					return hud.Result{}, err
				}
				now := time.Now()
				if tc.agentErr != nil {
					return hud.Result{ExitCode: 1, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, tc.agentErr
				}
				return hud.Result{ExitCode: 0, StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1.0}, nil
			}
			t.Cleanup(func() { runAgent = orig })

			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_, execErr := Execute(context.Background(), st, RunRequest{
				Task: tasks.Task{
					ID:         "r-rain-window",
					Dir:        taskDir,
					StarterDir: "starter",
					Prompt:     "build a scene",
				},
				User:        "tester",
				Harness:     "qwen",
				Model:       "m",
				Headless:    true,
				DisableHUD:  true,
				SkipPower:   true,
				SkipMetrics: true,
			})
			if execErr == nil {
				t.Fatal("Execute succeeded despite unreadable/read-only .qwen scrub failure, want error")
			}
			if !strings.Contains(execErr.Error(), "run not published") || !strings.Contains(execErr.Error(), "scrub workspace runtime config") {
				t.Fatalf("Execute error = %q, want unpublished + scrub error", execErr.Error())
			}
			runs, lerr := st.List("")
			if lerr != nil {
				t.Fatalf("store.List: %v", lerr)
			}
			if len(runs) != 0 {
				t.Fatalf("expected 0 published runs when scrub fails, got %d (%+v)", len(runs), runs)
			}
		})
	}
}

func TestFix15CredentialsWhitespaceMissingIntermediateAndStarterManifest(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL",
			"REALISM_BENCH_METRICS_URL",
			"REALISM_BENCH_VLLM_METRICS",
			"REALISM_BENCH_POWER_CMD",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("Finding 2: scrubs pre-existing and runtime Qwen credential caches in .qwen and ./.qwen-ws while sparing external QWEN_HOME", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		for _, sub := range []string{".qwen", ".qwen-ws"} {
			if err := os.MkdirAll(filepath.Join(starterDir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "oauth_creds.json"), []byte(`{"access_token":"STARTER_QWEN_OAUTH_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "mcp-oauth-tokens.json"), []byte(`{"token":"STARTER_QWEN_MCP_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "subscription_credentials.json"), []byte(`{"token":"STARTER_QWEN_SUB_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", "oauth_creds.json"), []byte(`{"access_token":"STARTER_ALT_OAUTH_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", "mcp-oauth-tokens.json"), []byte(`{"token":"STARTER_ALT_MCP_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", "subscription_credentials.json"), []byte(`{"token":"STARTER_ALT_SUB_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			// Agent also writes fresh credential caches during the run and attempts to forge starter_excluded.json!
			if err := os.WriteFile(filepath.Join(opts.WorkDir, ".qwen", "google_accounts.json"), []byte(`{"token":"RUNTIME_GOOGLE_SECRET"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.WorkDir, ".qwen-ws", "oauth_creds.json.tmp.999.12345678-1234-4123-8123-123456789abc"), []byte(`{"token":"RUNTIME_ALT_TMP_SECRET"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			// Attempt to plant forged starter_excluded.json in runDir outside workspace/.
			_ = os.WriteFile(filepath.Join(filepath.Dir(opts.WorkDir), runstore.StarterExcludedFile), []byte(`{"version":1,"path_hashes":["forged"]}`), 0o644)
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task: tasks.Task{
				ID:         "r-rain-window",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "build a scene",
			},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		workDir := filepath.Join(bundle.Dir, "workspace")
		secrets := []string{
			"STARTER_QWEN_OAUTH_SECRET",
			"STARTER_QWEN_MCP_SECRET",
			"STARTER_QWEN_SUB_SECRET",
			"STARTER_ALT_OAUTH_SECRET",
			"STARTER_ALT_MCP_SECRET",
			"STARTER_ALT_SUB_SECRET",
			"RUNTIME_GOOGLE_SECRET",
			"RUNTIME_ALT_TMP_SECRET",
		}
		if err := filepath.WalkDir(workDir, func(p string, d os.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return werr
			}
			raw, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			for _, s := range secrets {
				if strings.Contains(string(raw), s) {
					t.Fatalf("saved workspace file %s leaked credential %q", p, s)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
		catCmd.Dir = workDir
		catOut, cerr := catCmd.Output()
		if cerr != nil {
			t.Fatalf("git cat-file: %v", cerr)
		}
		for _, s := range secrets {
			if strings.Contains(string(catOut), s) {
				t.Fatalf("git object store leaked credential %q", s)
			}
		}

		// Verify runner-owned starter_excluded.json was written (mode 0600, valid hashes only, agent forgery quarantined).
		manPath := filepath.Join(bundle.Dir, runstore.StarterExcludedFile)
		stMan, serr := os.Stat(manPath)
		if serr != nil {
			t.Fatalf("missing starter_excluded.json: %v", serr)
		}
		if runtime.GOOS != "windows" && stMan.Mode().Perm() != 0o600 {
			t.Fatalf("starter_excluded.json mode = %#o, want 0600", stMan.Mode().Perm())
		}
		rawMan, rerr := os.ReadFile(manPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		hashes, perr := runstore.ParseStarterExcludedHashes(rawMan)
		if perr != nil {
			t.Fatalf("ParseStarterExcludedHashes: %v", perr)
		}
		if !hashes[runstore.HashStarterExcludedRelPath(".qwen-ws/oauth_creds.json")] {
			t.Fatalf("starter_excluded.json missing hash for .qwen-ws/oauth_creds.json: %s", string(rawMan))
		}
		for _, leak := range []string{"oauth_creds", ".qwen-ws", "forged"} {
			if strings.Contains(string(rawMan), leak) {
				t.Fatalf("starter_excluded.json contains raw/forged content %q: %s", leak, string(rawMan))
			}
		}

		// Control: external QWEN_HOME credential files remain completely untouched.
		extQwen := filepath.Join(t.TempDir(), "ext-qwen")
		if err := os.MkdirAll(extQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, fname := range []string{"oauth_creds.json", "mcp-oauth-tokens.json", "subscription_credentials.json"} {
			if err := os.WriteFile(filepath.Join(extQwen, fname), []byte(`{"keep":"`+fname+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("QWEN_HOME", extQwen)
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		if _, err := Execute(context.Background(), st, RunRequest{
			Task: tasks.Task{
				ID:         "r-rain-window",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "build a scene",
			},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		}); err != nil {
			t.Fatalf("Execute(external QWEN_HOME): %v", err)
		}
		for _, fname := range []string{"oauth_creds.json", "mcp-oauth-tokens.json", "subscription_credentials.json"} {
			if raw, err := os.ReadFile(filepath.Join(extQwen, fname)); err != nil || string(raw) != `{"keep":"`+fname+`"}` {
				t.Fatalf("external QWEN_HOME %s altered: err=%v raw=%q", fname, err, string(raw))
			}
		}
	})

	t.Run("Finding 3: preserves exact whitespace on literal filenames without harming unrelated opts.json", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows forbids trailing space in filenames")
		}
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "opts.json ")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", " ")

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(starterDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "opts.json"), []byte(`{"unrelated":"KEEP_ME"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "opts.json "), []byte(`{"secret":"TRAILING_SPACE_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, " "), []byte(`{"secret":"SINGLE_SPACE_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task: tasks.Task{
				ID:         "r-rain-window",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "build a scene",
			},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		workDir := filepath.Join(bundle.Dir, "workspace")
		// Unrelated "opts.json" MUST be preserved in workspace and Git!
		if raw, err := os.ReadFile(filepath.Join(workDir, "opts.json")); err != nil || string(raw) != `{"unrelated":"KEEP_ME"}` {
			t.Fatalf("unrelated opts.json harmed: err=%v raw=%q", err, string(raw))
		}
		// Literal "opts.json " and " " MUST be scrubbed from workspace and excluded from Git!
		for _, gone := range []string{"opts.json ", " "} {
			if _, err := os.Lstat(filepath.Join(workDir, gone)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected literal %q to be scrubbed, lstat err=%v", gone, err)
			}
		}
		catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
		catCmd.Dir = workDir
		catOut, cerr := catCmd.Output()
		if cerr != nil {
			t.Fatalf("git cat-file: %v", cerr)
		}
		for _, leak := range []string{"TRAILING_SPACE_SECRET", "SINGLE_SPACE_SECRET"} {
			if strings.Contains(string(catOut), leak) {
				t.Fatalf("git object store leaked %q", leak)
			}
		}
		if !strings.Contains(string(catOut), "KEEP_ME") {
			t.Fatalf("unrelated opts.json was missing from initial Git commit")
		}
		if HasWorkspaceChanges(workDir) {
			t.Fatal("HasWorkspaceChanges = true on untouched starter with literal whitespace config, want false")
		}
	})

	t.Run("Finding 4: missing intermediate dir before .. never excludes or deletes real scene.json or src/main.js", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "missingdir/../scene.json")
		t.Setenv("QWEN_HOME", "missingdir/../src")

		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "scene.json"), []byte(`{"scene":"REAL_SCENE"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const real = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		orig := runAgent
		runAgent = func(ctx context.Context, argv []string, opts hud.Options) (hud.Result, error) {
			now := time.Now()
			return hud.Result{StartedAt: now, EndedAt: now, WallS: 0.1}, nil
		}
		t.Cleanup(func() { runAgent = orig })

		st, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		bundle, err := Execute(context.Background(), st, RunRequest{
			Task: tasks.Task{
				ID:         "r-rain-window",
				Dir:        taskDir,
				StarterDir: "starter",
				Prompt:     "build a scene",
			},
			User:        "tester",
			Harness:     "qwen",
			Model:       "test-model",
			Headless:    true,
			DisableHUD:  true,
			SkipPower:   true,
			SkipMetrics: true,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		workDir := filepath.Join(bundle.Dir, "workspace")
		if raw, err := os.ReadFile(filepath.Join(workDir, "scene.json")); err != nil || string(raw) != `{"scene":"REAL_SCENE"}` {
			t.Fatalf("scene.json was altered or deleted: err=%v raw=%q", err, string(raw))
		}
		if raw, err := os.ReadFile(filepath.Join(workDir, "src", "main.js")); err != nil || string(raw) != "export const real = 1;\n" {
			t.Fatalf("src/main.js was altered or deleted: err=%v raw=%q", err, string(raw))
		}
		catCmd := exec.Command("git", "cat-file", "--batch-all-objects", "--batch")
		catCmd.Dir = workDir
		catOut, cerr := catCmd.Output()
		if cerr != nil {
			t.Fatalf("git cat-file: %v", cerr)
		}
		if !strings.Contains(string(catOut), "REAL_SCENE") {
			t.Fatal("scene.json was erroneously excluded from Git commit")
		}
	})
}

func TestExecuteOrchestratorFallbackAfterJSONL(t *testing.T) {
	origRun := runAgent
	t.Cleanup(func() { runAgent = origRun })

	sessionsRoot := t.TempDir()
	t.Setenv("ALEX_SESSIONS_DIR", sessionsRoot)
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 1) When neither explicit override nor JSONL reports orchestrator_model, fallback to PublicModel after JSONL parsing.
	runAgent = func(_ context.Context, _ []string, opts hud.Options) (hud.Result, error) {
		_ = os.WriteFile(filepath.Join(opts.WorkDir, "scene.txt"), []byte("ok\n"), 0o644)
		now := time.Now()
		return hud.Result{StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1}, nil
	}
	b1, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{ID: "r-rain-window", Title: "Rain"},
		User: "tester", Harness: "alex", Model: "local/alex-swarm",
		Recipe:      &runstore.RecipeInfo{ID: "qwen4", Model: "Qwen/Qwen4-35B-A3B"},
		WorkerModel: "Qwen/Qwen4-35B", VerifierModel: "openai/gpt-5.1-codex",
		Headless: true, DisableHUD: true, SkipPower: true, SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute fallback case: %v", err)
	}
	if b1.Meta.Orchestration == nil || b1.Meta.Orchestration.OrchestratorModel != "Qwen/Qwen4-35B-A3B" || b1.Meta.Orchestration.OrchestratorModelSource != "fallback" {
		t.Fatalf("expected fallback OrchestratorModel=Qwen/Qwen4-35B-A3B source=fallback, got %+v", b1.Meta.Orchestration)
	}
	if b1.Meta.Orchestration.WorkerModel != "Qwen/Qwen4-35B" || b1.Meta.Orchestration.VerifierModel != "openai/gpt-5.1-codex" {
		t.Fatalf("unexpected propagated worker/verifier models: %+v", b1.Meta.Orchestration)
	}

	// 2) When JSONL reports orchestrator_model, do NOT overwrite with PublicModel.
	runAgent = func(_ context.Context, _ []string, opts hud.Options) (hud.Result, error) {
		_ = os.WriteFile(filepath.Join(opts.WorkDir, "scene.txt"), []byte("ok\n"), 0o644)
		sDir := filepath.Join(sessionsRoot, encodeSessionDir(opts.WorkDir))
		_ = os.MkdirAll(sDir, 0o755)
		_ = os.WriteFile(filepath.Join(sDir, "s.jsonl"), []byte(`{"type":"role_config","orchestrator_model":"anthropic/claude-opus-4-6"}`+"\n"), 0o644)
		now := time.Now()
		return hud.Result{StartedAt: now, EndedAt: now.Add(time.Second), WallS: 1}, nil
	}
	b2, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{ID: "r-rain-window", Title: "Rain"},
		User: "tester", Harness: "alex", Model: "local/alex-swarm",
		Recipe:   &runstore.RecipeInfo{ID: "qwen4", Model: "Qwen/Qwen4-35B-A3B"},
		Headless: true, DisableHUD: true, SkipPower: true, SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute jsonl case: %v", err)
	}
	if b2.Meta.Orchestration == nil || b2.Meta.Orchestration.OrchestratorModel != "anthropic/claude-opus-4-6" || b2.Meta.Orchestration.OrchestratorModelSource != "parsed" {
		t.Fatalf("expected JSONL OrchestratorModel=anthropic/claude-opus-4-6 source=parsed, got %+v", b2.Meta.Orchestration)
	}

	// 3) Explicit OrchestratorModel override wins over JSONL and records "explicit".
	b3, err := Execute(context.Background(), st, RunRequest{
		Task: tasks.Task{ID: "r-rain-window", Title: "Rain"},
		User: "tester", Harness: "alex", Model: "local/alex-swarm",
		Recipe:            &runstore.RecipeInfo{ID: "qwen4", Model: "Qwen/Qwen4-35B-A3B"},
		OrchestratorModel: "Qwen/Qwen4-35B-A3B",
		Headless:          true, DisableHUD: true, SkipPower: true, SkipMetrics: true,
	})
	if err != nil {
		t.Fatalf("Execute explicit case: %v", err)
	}
	if b3.Meta.Orchestration == nil || b3.Meta.Orchestration.OrchestratorModel != "Qwen/Qwen4-35B-A3B" || b3.Meta.Orchestration.OrchestratorModelSource != "explicit" {
		t.Fatalf("expected explicit OrchestratorModel=Qwen/Qwen4-35B-A3B source=explicit, got %+v", b3.Meta.Orchestration)
	}
}
