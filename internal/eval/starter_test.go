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
		if !isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected true for untouched starter")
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
		if !isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected true for CRLF-normalized starter src/main.js")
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
		if !isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected true when only index.html title changed")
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
		if isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected false when src/main.js is modified")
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
		if isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected false when index.html points to ./src/app.js")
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
		if isStarterSceneUnmodified(dir, task) {
			t.Fatal("expected false when index.html adds a non-empty inline <script>")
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
