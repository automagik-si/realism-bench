package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"automagik.si/lmark/internal/runstore"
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
