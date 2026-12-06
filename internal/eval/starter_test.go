package eval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"automagik.si/lmark/internal/runstore"
	"automagik.si/lmark/internal/tasks"
)

func TestIsStarterHarness(t *testing.T) {
	for _, h := range []string{"starter", "STARTER", "  Starter "} {
		if !isStarterHarness(h) {
			t.Fatalf("isStarterHarness(%q) = false, want true", h)
		}
	}
	for _, h := range []string{"qwen", "omp", "alex", "claude", ""} {
		if isStarterHarness(h) {
			t.Fatalf("isStarterHarness(%q) = true, want false", h)
		}
	}
}

func TestIsStarterSceneUnmodified(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}

	makeStarterWork := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := task.CopyStarter(dir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		return dir
	}

	t.Run("untouched starter returns true", func(t *testing.T) {
		dir := makeStarterWork(t)
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) for untouched starter, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("CRLF line endings still match starter", func(t *testing.T) {
		dir := makeStarterWork(t)
		mainPath := filepath.Join(dir, "src", "main.js")
		raw, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		crlf := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
		if err := os.WriteFile(mainPath, []byte(crlf), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) for CRLF-normalized starter src/main.js, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("index.html title-only edit still returns true", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		raw, err := os.ReadFile(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(raw), "<title>Realism-Bench Scene</title>", "<title>Rain Diner</title>", 1)
		if edited == string(raw) {
			t.Fatal("expected starter index.html to contain default title")
		}
		if err := os.WriteFile(idxPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) when only index.html title changed, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("src/main.js edited by 1 line returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		mainPath := filepath.Join(dir, "src", "main.js")
		raw, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mainPath, append(raw, []byte("\n// custom scene change\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when src/main.js is modified, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("index.html redirected to ./src/app.js returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		raw, err := os.ReadFile(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(raw), `./src/main.js`, `./src/app.js`, 1)
		if err := os.WriteFile(idxPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when index.html points to ./src/app.js, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("index.html with inline script returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		raw, err := os.ReadFile(idxPath)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(raw), "</body>", `<script type="module">window.__custom = true;</script></body>`, 1)
		if err := os.WriteFile(idxPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when index.html adds a non-empty inline <script>, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("modified src/realism/contract.js returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		contractPath := filepath.Join(dir, "src", "realism", "contract.js")
		raw, err := os.ReadFile(contractPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(contractPath, append(raw, []byte("\n// edited contract\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when src/realism/contract.js is modified, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("redirected cfg.Entry /scene.html returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		unmodified, err := checkStarterSceneUnmodified(dir, task, "/scene.html")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when entry is /scene.html, got (%v, %v)", unmodified, err)
		}
		// Default index entries still match
		for _, defEntry := range []string{"", "/", "/index.html", "index.html", "/?bench=1#top"} {
			unmod, err := checkStarterSceneUnmodified(dir, task, defEntry)
			if err != nil || !unmod {
				t.Fatalf("expected (true, nil) for default entry %q, got (%v, %v)", defEntry, unmod, err)
			}
		}
	})

	t.Run("Turkish UTF-8 title Istanbul with redirected script returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		htmlDoc := `<!doctype html><html><head><title>İstanbul</title></head><body><script type="module" src="./src/scene.js"></script></body></html>`
		if err := os.WriteFile(idxPath, []byte(htmlDoc), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) for İstanbul + redirected script, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("base href redirecting ./src/main.js returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		htmlDoc := `<!doctype html><html><head><base href="/alt/"></head><body><script type="module" src="./src/main.js"></script></body></html>`
		if err := os.WriteFile(idxPath, []byte(htmlDoc), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) for <base href=\"/alt/\"> + ./src/main.js, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("non-executable application/json script keeps unmodified true", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		htmlDoc := `<!doctype html><html><head><title>Data Block</title></head><body><script type="application/json">{"a":1}</script><script type="module" src="./src/main.js"></script></body></html>`
		if err := os.WriteFile(idxPath, []byte(htmlDoc), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) for non-executable application/json script, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("non-empty importmap script returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		idxPath := filepath.Join(dir, "index.html")
		htmlDoc := `<!doctype html><html><head><script type="importmap">{"imports":{"three":"/custom.js"}}</script></head><body><script type="module" src="./src/main.js"></script></body></html>`
		if err := os.WriteFile(idxPath, []byte(htmlDoc), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) for non-empty importmap, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("symlinked workspace src/main.js and index.html fail closed with error", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside.js")
		starterMain, err := task.ReadStarterFile("src/main.js")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, starterMain, 0o644); err != nil {
			t.Fatal(err)
		}

		// Symlinked src/main.js
		dir1 := makeStarterWork(t)
		mainPath := filepath.Join(dir1, "src", "main.js")
		if err := os.Remove(mainPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, mainPath); err != nil {
			t.Fatal(err)
		}
		unmod, err := checkStarterSceneUnmodified(dir1, task, "")
		if err == nil || unmod {
			t.Fatalf("expected (false, non-nil err) for symlinked src/main.js, got (%v, %v)", unmod, err)
		}

		// Symlinked index.html
		dir2 := makeStarterWork(t)
		idxPath := filepath.Join(dir2, "index.html")
		if err := os.Remove(idxPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, idxPath); err != nil {
			t.Fatal(err)
		}
		unmod, err = checkStarterSceneUnmodified(dir2, task, "")
		if err == nil || unmod {
			t.Fatalf("expected (false, non-nil err) for symlinked index.html, got (%v, %v)", unmod, err)
		}

		// Verify Check fails closed with starter verification error
		chkRep, chkErr := Check(context.Background(), dir2, CheckOptions{TaskID: "r-rain-window"})
		if chkErr != nil {
			t.Fatalf("Check returned unexpected error: %v", chkErr)
		}
		if chkRep.Passed || chkRep.StarterUnmodified || !strings.Contains(chkRep.FailureReason, "starter verification failed") {
			t.Fatalf("expected fail-closed starter verification error from Check, got %+v", chkRep)
		}

		// Verify eval.Run fails closed and persists eval.json on symlinked workspace src/main.js
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(task.ID, "qwen", "Qwen/Qwen4-35B-A3B")
		if err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(ws); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(ws, "src", "main.js")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(ws, "src", "main.js")); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(runDir, runstore.RunMeta{
			ID: runID, Task: task.ID, SuiteVersion: task.SuiteVersion,
			TaskVersion: task.TaskVersion, ProtocolVersion: task.ProtocolVersion,
			User: "test", Harness: "qwen", Model: "Qwen/Qwen4-35B-A3B",
			StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		evRep, evErr := Run(context.Background(), store, runID, Options{})
		if evErr != nil {
			t.Fatalf("eval.Run returned unexpected error: %v", evErr)
		}
		if evRep.Passed || evRep.StarterUnmodified || !strings.Contains(evRep.FailureReason, "starter verification failed") {
			t.Fatalf("expected fail-closed starter verification error from eval.Run, got %+v", evRep)
		}
		if _, err := os.Stat(filepath.Join(runDir, "eval.json")); err != nil {
			t.Fatalf("expected eval.json persisted on starter verification failure: %v", err)
		}
	})

	t.Run("realism.json redirected entry flows through loadSceneConfig", func(t *testing.T) {
		dir := makeStarterWork(t)
		rawCfg, err := os.ReadFile(filepath.Join(dir, "realism.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfgMap map[string]any
		if err := json.Unmarshal(rawCfg, &cfgMap); err != nil {
			t.Fatal(err)
		}
		cfgMap["entry"] = "/scene.html"
		updated, err := json.Marshal(cfgMap)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "realism.json"), updated, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadSceneConfig(dir)
		if err != nil {
			t.Fatalf("loadSceneConfig: %v", err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, cfg.Entry)
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) for realism.json entry=%q, got (%v, %v)", cfg.Entry, unmodified, err)
		}
	})
}

func TestEvalRunFailsFastOnUntouchedStarterForNonStarterHarnesses(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}
	for _, harness := range []string{"qwen", "omp", "custom"} {
		t.Run(harness, func(t *testing.T) {
			store, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runID, runDir, err := store.NewRunDir(task.ID, harness, "Qwen/Qwen4-35B-A3B")
			if err != nil {
				t.Fatal(err)
			}
			workDir := filepath.Join(runDir, "workspace")
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatalf("CopyStarter: %v", err)
			}
			// Simulate an agent creating a scratch file without editing src/main.js.
			if err := os.WriteFile(filepath.Join(workDir, "src", "unused.js"), []byte("export const scratch = 1;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveMeta(runDir, runstore.RunMeta{
				ID:              runID,
				Task:            task.ID,
				SuiteVersion:    task.SuiteVersion,
				TaskVersion:     task.TaskVersion,
				ProtocolVersion: task.ProtocolVersion,
				User:            "test",
				Harness:         harness,
				Model:           "Qwen/Qwen4-35B-A3B",
				StartedAt:       time.Now().UTC(),
				EndedAt:         time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}

			t0 := time.Now()
			rep, err := Run(context.Background(), store, runID, Options{})
			elapsed := time.Since(t0)
			if err != nil {
				t.Fatalf("eval.Run returned error: %v", err)
			}
			if !rep.StarterUnmodified {
				t.Fatalf("expected rep.StarterUnmodified=true, got false")
			}
			if rep.Passed {
				t.Fatalf("expected rep.Passed=false, got true")
			}
			if !strings.Contains(rep.FailureReason, "starter scene unmodified") {
				t.Fatalf("unexpected FailureReason: %q", rep.FailureReason)
			}
			if elapsed > 10*time.Second {
				t.Fatalf("expected fast fail without build/Chrome, took %v", elapsed)
			}

			// Verify persisted eval.json contains "starter_unmodified": true
			raw, err := os.ReadFile(filepath.Join(runDir, "eval.json"))
			if err != nil {
				t.Fatalf("read eval.json: %v", err)
			}
			var persisted map[string]any
			if err := json.Unmarshal(raw, &persisted); err != nil {
				t.Fatalf("unmarshal eval.json: %v", err)
			}
			if v, ok := persisted["starter_unmodified"].(bool); !ok || !v {
				t.Fatalf("eval.json missing starter_unmodified=true: %s", string(raw))
			}
			if v, ok := persisted["passed"].(bool); !ok || v {
				t.Fatalf("eval.json expected passed=false: %s", string(raw))
			}
		})
	}
}

func TestCheckFailsFastOnUntouchedStarter(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}
	workDir := t.TempDir()
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatalf("CopyStarter: %v", err)
	}
	rep, err := Check(context.Background(), workDir, CheckOptions{
		TaskID:       "r-rain-window",
		AllowStarter: false,
	})
	if err != nil {
		t.Fatalf("Check returned error: %v", err)
	}
	if !rep.StarterUnmodified || rep.Passed {
		t.Fatalf("expected StarterUnmodified=true and Passed=false, got %+v", rep)
	}
	if !strings.Contains(rep.FailureReason, "starter scene unmodified") {
		t.Fatalf("unexpected FailureReason: %q", rep.FailureReason)
	}
}
