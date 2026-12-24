package eval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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

	readStarterIndex := func(t *testing.T, dir string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "index.html"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	checkWork := func(t *testing.T, dir string, entryOverride string) (bool, error) {
		t.Helper()
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		entry := cfg.Entry
		if entryOverride != "" {
			entry = entryOverride
		}
		return checkStarterSceneUnmodified(dir, task, entry, cfgFile, cfgRaw)
	}

	t.Run("untouched starter returns true", func(t *testing.T) {
		dir := makeStarterWork(t)
		unmodified, err := checkWork(t, dir, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) for untouched starter, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("CRLF line endings in src/main.js and index.html still match starter", func(t *testing.T) {
		dir := makeStarterWork(t)
		for _, rel := range []string{filepath.Join("src", "main.js"), "index.html"} {
			p := filepath.Join(dir, rel)
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			crlf := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
			if err := os.WriteFile(p, []byte(crlf), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		unmodified, err := checkWork(t, dir, "")
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) for CRLF-normalized starter files, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("any index.html edit returns false under strict SHA-256 comparison", func(t *testing.T) {
		cases := []struct {
			name string
			edit func(string) string
		}{
			{
				name: "title change",
				edit: func(s string) string {
					return strings.Replace(s, "<title>Realism-Bench Scene</title>", "<title>Rain Diner</title>", 1)
				},
			},
			{
				name: "HTML comment added",
				edit: func(s string) string {
					return strings.Replace(s, "<body>", "<body>\n  <!-- comment -->", 1)
				},
			},
			{
				name: "application/json script block",
				edit: func(s string) string {
					return strings.Replace(s, "</body>", `<script type="application/json">{"a":1}</script></body>`, 1)
				},
			},
			{
				name: "redirected script to ./src/app.js",
				edit: func(s string) string {
					return strings.Replace(s, `./src/main.js`, `./src/app.js`, 1)
				},
			},
			{
				name: "inline module script",
				edit: func(s string) string {
					return strings.Replace(s, "</body>", `<script type="module">window.__custom = true;</script></body>`, 1)
				},
			},
			{
				name: "Turkish UTF-8 title Istanbul",
				edit: func(s string) string {
					return strings.Replace(s, "<title>Realism-Bench Scene</title>", "<title>İstanbul</title>", 1)
				},
			},
			{
				name: "title onload attribute",
				edit: func(s string) string {
					return strings.Replace(s, "<title>Realism-Bench Scene</title>", `<title onload="window.__x=1">Custom</title>`, 1)
				},
			},
			{
				name: "base href",
				edit: func(s string) string {
					return strings.Replace(s, "<head>", `<head><base href="/alt/">`, 1)
				},
			},
			{
				name: "importmap script",
				edit: func(s string) string {
					return strings.Replace(s, "</head>", `<script type="importmap">{"imports":{"three":"/custom.js"}}</script></head>`, 1)
				},
			},
			{
				name: "body onload handler",
				edit: func(s string) string {
					return strings.Replace(s, "<body>", `<body onload="import('./src/scene.js')">`, 1)
				},
			},
			{
				name: "iframe element",
				edit: func(s string) string {
					return strings.Replace(s, "<body>", `<body><iframe src="./scene.html"></iframe>`, 1)
				},
			},
			{
				name: "application/x-ecmascript script",
				edit: func(s string) string {
					return strings.Replace(s, "</body>", `<script type="application/x-ecmascript" src="./src/scene.js"></script></body>`, 1)
				},
			},
			{
				name: "entity-encoded script type",
				edit: func(s string) string {
					return strings.Replace(s, "</body>", `<script type="&#x6d;odule" src="./src/scene.js"></script></body>`, 1)
				},
			},
			{
				name: "meta refresh",
				edit: func(s string) string {
					return strings.Replace(s, "<head>", `<head><meta http-equiv="&#x72;efresh" content="0;url=./alt.html">`, 1)
				},
			},
			{
				name: "link stylesheet",
				edit: func(s string) string {
					return strings.Replace(s, "</head>", `<link rel="stylesheet" href="./scene.css"></head>`, 1)
				},
			},
			{
				name: "svg element",
				edit: func(s string) string {
					return strings.Replace(s, "<body>", `<body><svg width="100" height="100"></svg>`, 1)
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := makeStarterWork(t)
				orig := readStarterIndex(t, dir)
				edited := tc.edit(orig)
				if edited == orig {
					t.Fatalf("test edit %q did not modify index.html", tc.name)
				}
				if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(edited), 0o644); err != nil {
					t.Fatal(err)
				}
				unmodified, err := checkWork(t, dir, "")
				if err != nil || unmodified {
					t.Fatalf("expected (false, nil) for %s, got (%v, %v)", tc.name, unmodified, err)
				}
			})
		}
	})

	t.Run("textarea comment edit on custom disk-backed starter returns false", func(t *testing.T) {
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		origHTML := "<!doctype html><html><body><textarea>Caption</textarea><script type=\"module\" src=\"./src/main.js\"></script></body></html>\n"
		cfgJSON := `{"install":"","build":"","serve":"node serve.mjs","port":0,"entry":"/"}`
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte(origHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const x = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		customTask := tasks.Task{
			ID:         "custom-textarea",
			Kind:       "scene",
			Dir:        taskDir,
			StarterDir: "starter",
		}
		workDir := t.TempDir()
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		// Untouched custom starter -> true
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, customTask, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("expected untouched custom starter (true, nil), got (%v, %v)", unmod, err)
		}
		// Edit <textarea> text with comment-like text -> strictly false!
		editedHTML := strings.Replace(origHTML, "<textarea>Caption</textarea>", "<textarea>Caption<!-- revised --></textarea>", 1)
		if err := os.WriteFile(filepath.Join(workDir, "index.html"), []byte(editedHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, customTask, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("expected (false, nil) for <textarea>Caption<!-- revised --></textarea>, got (%v, %v)", unmod, err)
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
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when src/main.js is modified, got (%v, %v)", unmodified, err)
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
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when src/realism/contract.js is modified, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("redirected cfg.Entry /scene.html returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		unmodified, err := checkWork(t, dir, "/scene.html")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when entry is /scene.html, got (%v, %v)", unmodified, err)
		}
		_, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, defEntry := range []string{"", "/", "/index.html", "index.html", "/?bench=1#top"} {
			unmod, err := checkStarterSceneUnmodified(dir, task, defEntry, cfgFile, cfgRaw)
			if err != nil || !unmod {
				t.Fatalf("expected (true, nil) for default entry %q, got (%v, %v)", defEntry, unmod, err)
			}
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
		unmod, err := checkWork(t, dir1, "")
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
		unmod, err = checkWork(t, dir2, "")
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

	t.Run("realism.json redirected entry flows through loadSceneConfigBounded", func(t *testing.T) {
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
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if cfgFile != "realism.json" {
			t.Fatalf("cfgFile = %q, want realism.json", cfgFile)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw)
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) for realism.json entry=%q, got (%v, %v)", cfg.Entry, unmodified, err)
		}
	})

	t.Run("modifying package.json build script returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		pkgPath := filepath.Join(dir, "package.json")
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(raw), `"vite build"`, `"node custom-build.mjs"`, 1)
		if edited == string(raw) {
			t.Fatal("expected starter package.json to contain vite build")
		}
		if err := os.WriteFile(pkgPath, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when package.json build changes, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("modifying realism.json serve command returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		cfgPath := filepath.Join(dir, "realism.json")
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var cfgMap map[string]any
		if err := json.Unmarshal(raw, &cfgMap); err != nil {
			t.Fatal(err)
		}
		cfgMap["serve"] = "node custom-serve.mjs --port {port}"
		updated, err := json.Marshal(cfgMap)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, updated, 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when realism.json serve changes, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("single-read cfgRaw snapshot is compared without reopening active config", func(t *testing.T) {
		dir := makeStarterWork(t)
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		// Remove realism.json from disk after loadSceneConfigBounded read it:
		// checkStarterSceneUnmodified must still succeed using cfgRaw without reopening realism.json.
		if err := os.Remove(filepath.Join(dir, "realism.json")); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw)
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) using pre-read cfgRaw without reopening disk, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("modifying serve.mjs returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		servePath := filepath.Join(dir, "serve.mjs")
		raw, err := os.ReadFile(servePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(servePath, append(raw, []byte("\n// custom server behavior\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when serve.mjs changes, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("modifying vite.config.js returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		vitePath := filepath.Join(dir, "vite.config.js")
		raw, err := os.ReadFile(vitePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vitePath, append(raw, []byte("\n// custom vite alias\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		unmodified, err := checkWork(t, dir, "")
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when vite.config.js changes, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("inactive stray lmark.json beside intact starter realism.json keeps unmodified true", func(t *testing.T) {
		dir := makeStarterWork(t)
		if err := os.WriteFile(filepath.Join(dir, "lmark.json"), []byte(`{"serve":"node alt.mjs"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if cfgFile != "realism.json" {
			t.Fatalf("expected realism.json to remain active config, got %q", cfgFile)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw)
		if err != nil || !unmodified {
			t.Fatalf("expected (true, nil) when inactive lmark.json sits beside intact realism.json, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("removing realism.json and supplying active lmark.json returns false", func(t *testing.T) {
		dir := makeStarterWork(t)
		if err := os.Remove(filepath.Join(dir, "realism.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "lmark.json"), []byte(`{"install":"npm install","build":"npm run build","serve":"node serve.mjs --port {port}","port":0,"entry":"/"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if cfgFile != "lmark.json" {
			t.Fatalf("expected lmark.json to be selected, got %q", cfgFile)
		}
		unmodified, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw)
		if err != nil || unmodified {
			t.Fatalf("expected (false, nil) when realism.json is replaced by lmark.json, got (%v, %v)", unmodified, err)
		}
	})

	t.Run("legacy lmark.json-only starter upgraded with workspace realism.json returns false in checkStarterSceneUnmodified and Check", func(t *testing.T) {
		tasksRoot := t.TempDir()
		taskID := "custom-legacy-lmark"
		taskDir := filepath.Join(tasksRoot, taskID)
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		railJSON := `{"scene":"custom-legacy-lmark","duration_s":2,"fps":24,"keys":[{"t":0,"pos":[0,1,3],"target":[0,1,0],"vfov":50},{"t":2,"pos":[0,1,3],"target":[0,1,0],"vfov":50}]}`
		taskJSON := `{"id":"custom-legacy-lmark","title":"Legacy","kind":"scene","suite_version":"1.0","protocol_version":"1.0","starter_dir":"starter","scene":{"tier":"anchored","duration_s":2,"capture":{"width":640,"height":360,"fps":24},"rail":"rail.json","checkpoints_s":[0.5,1.5],"zero_asset":true}}`
		lmarkCfg := `{"install":"","build":"","serve":"node serve.mjs","port":0,"entry":"/"}`
		realismCfg := `{"install":"","build":"","serve":"node custom-serve.mjs","port":0,"entry":"/"}`
		if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(taskJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("Build legacy scene\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "rail.json"), []byte(railJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "lmark.json"), []byte(lmarkCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><html><body><script type=\"module\" src=\"./src/main.js\"></script></body></html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const legacy = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		legacyTask, err := tasks.Load(taskID)
		if err != nil {
			t.Fatalf("tasks.Load(%s): %v", taskID, err)
		}

		workDir := t.TempDir()
		if err := legacyTask.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		// Untouched legacy starter -> unmodified == true
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(untouched): %v", err)
		}
		if cfgFile != "lmark.json" {
			t.Fatalf("expected untouched legacy starter cfgFile=lmark.json, got %q", cfgFile)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, legacyTask, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("expected untouched legacy starter (true, nil), got (%v, %v)", unmod, err)
		}

		// Add higher-priority realism.json to workspace -> unmodified MUST be false!
		if err := os.WriteFile(filepath.Join(workDir, "realism.json"), []byte(realismCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err = loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(upgraded): %v", err)
		}
		if cfgFile != "realism.json" {
			t.Fatalf("expected upgraded workspace cfgFile=realism.json, got %q", cfgFile)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, legacyTask, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("expected (false, nil) when legacy lmark.json starter gains realism.json, got (%v, %v)", unmod, err)
		}

		// Verify Check also defers past starter gate (StarterUnmodified == false).
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rep, err := Check(ctx, workDir, CheckOptions{
			TaskID:       taskID,
			NoBuild:      true,
			AllowStarter: false,
		})
		if err != nil {
			t.Fatalf("Check returned unexpected error: %v", err)
		}
		if rep.StarterUnmodified {
			t.Fatalf("expected Check StarterUnmodified=false when workspace adds realism.json over legacy lmark.json starter, got %+v", rep)
		}
	})
}

func TestCheckIndexHTMLStrictSHA256(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}

	cases := []struct {
		name             string
		editIndex        func(string) string
		wantStarterUnmod bool
	}{
		{
			name: "canvas CSS edit inside style tag defers to eval",
			editIndex: func(s string) string {
				return strings.Replace(s, "height: 100vh;", "height: 100vh;\n      filter: invert(1);", 1)
			},
			wantStarterUnmod: false,
		},
		{
			name: "visible full-page div overlay defers to eval",
			editIndex: func(s string) string {
				return strings.Replace(s, "<body>", `<body><div style="position:fixed;inset:0;background:#224466">Overlay</div>`, 1)
			},
			wantStarterUnmod: false,
		},
		{
			name: "custom title edit defers to eval",
			editIndex: func(s string) string {
				return strings.Replace(s, "<title>Realism-Bench Scene</title>", "<title>Custom</title>", 1)
			},
			wantStarterUnmod: false,
		},
		{
			name: "application/json data script defers to eval",
			editIndex: func(s string) string {
				return strings.Replace(s, "</body>", `<script type="application/json">{"x":1}</script></body>`, 1)
			},
			wantStarterUnmod: false,
		},
		{
			name: "CRLF-only line ending normalization stays starter unmodified",
			editIndex: func(s string) string {
				return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
			},
			wantStarterUnmod: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatalf("CopyStarter: %v", err)
			}
			idxPath := filepath.Join(workDir, "index.html")
			raw, err := os.ReadFile(idxPath)
			if err != nil {
				t.Fatal(err)
			}
			edited := tc.editIndex(string(raw))
			if edited == string(raw) {
				t.Fatalf("test edit did not modify starter index.html")
			}
			if err := os.WriteFile(idxPath, []byte(edited), 0o644); err != nil {
				t.Fatal(err)
			}

			// Use an already-cancelled context with NoBuild so non-starter cases stop immediately
			// after passing the starter gate without launching Chrome.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			rep, err := Check(ctx, workDir, CheckOptions{
				TaskID:       "r-rain-window",
				NoBuild:      true,
				AllowStarter: false,
			})
			if err != nil {
				t.Fatalf("Check returned unexpected error: %v", err)
			}
			if rep.StarterUnmodified != tc.wantStarterUnmod {
				t.Fatalf("Check StarterUnmodified = %v, want %v (FailureReason=%q)", rep.StarterUnmodified, tc.wantStarterUnmod, rep.FailureReason)
			}
		})
	}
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
			// Simulate an agent leaving harness/runner scratch files without editing or adding scene inputs.
			if err := os.WriteFile(filepath.Join(workDir, "CLAUDE.md"), []byte("# scratch notes\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(workDir, ".qwen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workDir, ".qwen", "scratch.json"), []byte(`{"note":true}`), 0o644); err != nil {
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

func TestStarterUnmodifiedWithScrubbedQwenAndDotEnv(t *testing.T) {
	tasksRoot := t.TempDir()
	taskID := "qwen-starter-scrub-check"
	taskDir := filepath.Join(tasksRoot, taskID)
	starterDir := filepath.Join(taskDir, "starter")
	if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(starterDir, ".qwen"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(`{"id":"qwen-starter-scrub-check","title":"Qwen Scrub","kind":"scene","starter_dir":"starter","scene":{"tier":"anchored","duration_s":8}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("build scene\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><html><body><script type=\"module\" src=\"./src/main.js\"></script></body></html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const untouched = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m","baseUrl":"http://liveuser:livesecret@127.0.0.1:9999/v1"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, ".env"), []byte("SECRET_KEY=topsecret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
	task, err := tasks.Load(taskID)
	if err != nil {
		t.Fatalf("tasks.Load: %v", err)
	}
	workDir := t.TempDir()
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatalf("CopyStarter: %v", err)
	}
	// Simulate pre-publish scrub of .qwen/settings.json and .env.
	_ = os.RemoveAll(filepath.Join(workDir, ".qwen"))
	_ = os.Remove(filepath.Join(workDir, ".env"))

	unmod, err := checkStarterSceneUnmodified(workDir, task, "", "", nil)
	if err != nil || !unmod {
		t.Fatalf("checkStarterSceneUnmodified after scrubbing .qwen/.env = (%v, %v), want (true, nil)", unmod, err)
	}
}

func TestStarterUnmodifiedWithScrubbedRelativeQwenHome(t *testing.T) {
	tasksRoot := t.TempDir()
	taskID := "qwen-rel-home-scrub-check"
	taskDir := filepath.Join(tasksRoot, taskID)
	starterDir := filepath.Join(taskDir, "starter")
	if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(starterDir, ".qwen-ws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(starterDir, "cfg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(`{"id":"qwen-rel-home-scrub-check","title":"Qwen Rel Scrub","kind":"scene","starter_dir":"starter","scene":{"tier":"anchored","duration_s":8}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("build scene\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><html><body><script type=\"module\" src=\"./src/main.js\"></script></body></html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const untouched = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m","baseUrl":"http://u:p@127.0.0.1:9999/v1"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, ".qwen-ws", ".env"), []byte("TOKEN=secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "cfg", "sys.json"), []byte(`{"env":{"K":"V"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
	task, err := tasks.Load(taskID)
	if err != nil {
		t.Fatalf("tasks.Load: %v", err)
	}

	t.Run("runner-owned starter_excluded.json works in completely clean shell env", func(t *testing.T) {
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")

		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		_ = os.RemoveAll(filepath.Join(workDir, ".qwen-ws"))
		_ = os.RemoveAll(filepath.Join(workDir, "cfg"))
		if err := runstore.WriteStarterExcludedManifest(runDir, []string{
			".qwen-ws/settings.json",
			".qwen-ws/.env",
			"cfg/sys.json",
		}); err != nil {
			t.Fatalf("WriteStarterExcludedManifest: %v", err)
		}

		// Manifest must contain ONLY opaque sha256 digests, never raw filenames.
		rawMan, err := os.ReadFile(filepath.Join(runDir, runstore.StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"sys.json", ".qwen-ws", "settings.json"} {
			if strings.Contains(string(rawMan), forbidden) {
				t.Fatalf("starter_excluded.json leaked raw path %q: %s", forbidden, string(rawMan))
			}
		}

		unmod, err := checkStarterSceneUnmodified(workDir, task, "", "", nil)
		if err != nil || !unmod {
			t.Fatalf("checkStarterSceneUnmodified in clean env = (%v, %v), want (true, nil)", unmod, err)
		}

		// Core scene files can never be excluded even if their hashes are forged into the manifest.
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export const untouched = false;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		forged := fmt.Sprintf(`{"version":1,"path_hashes":[%q,%q,%q,%q]}`,
			runstore.HashStarterExcludedRelPath("src/main.js"),
			runstore.HashStarterExcludedRelPath(".qwen-ws/settings.json"),
			runstore.HashStarterExcludedRelPath(".qwen-ws/.env"),
			runstore.HashStarterExcludedRelPath("cfg/sys.json"),
		)
		if err := os.WriteFile(filepath.Join(runDir, runstore.StarterExcludedFile), []byte(forged), 0o600); err != nil {
			t.Fatal(err)
		}
		unmod, err = checkStarterSceneUnmodified(workDir, task, "", "", nil)
		if err != nil || unmod {
			t.Fatalf("modified src/main.js with forged hash = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("new run with empty manifest ignores ambient shell env", func(t *testing.T) {
		t.Setenv("QWEN_HOME", "./.qwen-ws")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./cfg/sys.json")

		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		_ = os.RemoveAll(filepath.Join(workDir, ".qwen-ws"))
		_ = os.RemoveAll(filepath.Join(workDir, "cfg"))
		if err := runstore.WriteStarterExcludedManifest(runDir, nil); err != nil {
			t.Fatalf("WriteStarterExcludedManifest(empty): %v", err)
		}

		unmod, err := checkStarterSceneUnmodified(workDir, task, "", "", nil)
		if err != nil || unmod {
			t.Fatalf("new run with empty manifest should NOT trust shell env: got (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("legacy saved run without starter_excluded.json falls back deterministically in launch env", func(t *testing.T) {
		t.Setenv("QWEN_HOME", "./.qwen-ws")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./cfg/sys.json")

		installMarker := filepath.Join(t.TempDir(), "legacy-install-ran")
		cfgBody := fmt.Sprintf(`{"install":"touch %s && exit 99","build":"true","serve":"true","port":4173,"entry":"/index.html"}`, installMarker)
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(filepath.Join(starterDir, "realism.json")) })
		taskWithCfg, err := tasks.Load(taskID)
		if err != nil {
			t.Fatalf("tasks.Load(legacy with realism.json): %v", err)
		}

		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(taskID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := taskWithCfg.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		// Simulate prior binary: scrubbed .qwen-ws and cfg/sys.json, pruned empty dirs, NO starter_excluded.json!
		_ = os.RemoveAll(filepath.Join(workDir, ".qwen-ws"))
		_ = os.RemoveAll(filepath.Join(workDir, "cfg"))
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            taskID,
			SuiteVersion:    taskWithCfg.SuiteVersion,
			TaskVersion:     taskWithCfg.TaskVersion,
			ProtocolVersion: taskWithCfg.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}
		rep, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("EvalScene(legacy): %v", err)
		}
		if !rep.StarterUnmodified || rep.Passed {
			t.Fatalf("EvalScene legacy report = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				rep.StarterUnmodified, rep.Passed, rep.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("EvalScene executed cfg.Install on legacy unmodified run (marker stat err=%v)", serr)
		}

		// Modifying src/main.js on a legacy run must still evaluate as starter_unmodified=false.
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export const untouched = false;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		unmod, err := checkStarterSceneUnmodified(workDir, taskWithCfg, "", "realism.json", []byte(cfgBody))
		if err != nil || unmod {
			t.Fatalf("legacy modified src/main.js = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("corrupt starter_excluded.json fails closed", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		if err := os.WriteFile(filepath.Join(runDir, runstore.StarterExcludedFile), []byte(`{"version":99,"path_hashes":["bad"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := checkStarterSceneUnmodified(workDir, task, "", "", nil); err == nil {
			t.Fatal("corrupt starter_excluded.json = nil error, want fail-closed error")
		}
	})

	t.Run("EvalScene with saved run starter_excluded.json rejects in clean env before npm install", func(t *testing.T) {
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")

		installMarker := filepath.Join(t.TempDir(), "install-ran")
		cfgBody := fmt.Sprintf(`{"install":"touch %s && exit 99","build":"true","serve":"true","port":4173,"entry":"/index.html"}`, installMarker)
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		taskWithCfg, err := tasks.Load(taskID)
		if err != nil {
			t.Fatalf("tasks.Load(with realism.json): %v", err)
		}

		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(taskID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := taskWithCfg.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		_ = os.RemoveAll(filepath.Join(workDir, ".qwen-ws"))
		_ = os.RemoveAll(filepath.Join(workDir, "cfg"))
		if err := runstore.WriteStarterExcludedManifest(runDir, []string{
			".qwen-ws/settings.json",
			".qwen-ws/.env",
			"cfg/sys.json",
		}); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            taskID,
			SuiteVersion:    taskWithCfg.SuiteVersion,
			TaskVersion:     taskWithCfg.TaskVersion,
			ProtocolVersion: taskWithCfg.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}
		rep, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("EvalScene: %v", err)
		}
		if !rep.StarterUnmodified || rep.Passed {
			t.Fatalf("EvalScene clean-env report = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				rep.StarterUnmodified, rep.Passed, rep.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("EvalScene executed cfg.Install despite starter_unmodified=true (marker stat err=%v)", serr)
		}
	})

	t.Run("Finding 5 legacy-space: manifestless run with disk starter dir literally named ' starter ' detects starter_unmodified=true before install", func(t *testing.T) {
		spaceTasksDir := t.TempDir()
		spaceTaskID := "r-legacy-space-starter"
		spaceTaskDir := filepath.Join(spaceTasksDir, spaceTaskID)
		spaceStarterDir := filepath.Join(spaceTaskDir, " starter ")
		if err := os.MkdirAll(filepath.Join(spaceStarterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(spaceStarterDir, "cfg"), 0o755); err != nil {
			t.Fatal(err)
		}
		installMarker := filepath.Join(t.TempDir(), "install-should-not-run")
		cfgBody := fmt.Sprintf(`{"install":"touch %s && exit 99","build":"true","serve":"true","port":4173,"entry":"/index.html"}`, installMarker)
		if err := os.WriteFile(filepath.Join(spaceStarterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spaceStarterDir, "index.html"), []byte("<!doctype html><html></html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spaceStarterDir, "src", "main.js"), []byte("export const untouched = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spaceStarterDir, "cfg", "sys.json"), []byte(`{"env":{"TOKEN":"SECRET"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spaceTaskDir, "PROMPT.md"), []byte("build a scene\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spaceTaskDir, "task.json"), []byte(`{"id":"r-legacy-space-starter","title":"Legacy Space","kind":"scene","starter_dir":" starter ","scene":{"tier":"anchored","duration_s":8}}`), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv("REALISM_BENCH_TASKS_DIR", spaceTasksDir)
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./cfg/sys.json")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "")
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "")

		spaceTask, err := tasks.Load(spaceTaskID)
		if err != nil {
			t.Fatalf("tasks.Load(%s): %v", spaceTaskID, err)
		}
		diskRoot, ok, err := spaceTask.DiskStarterDir()
		if err != nil || !ok || filepath.Base(diskRoot) != " starter " {
			t.Fatalf("DiskStarterDir() = (%q, %v, %v), want basename ' starter '", diskRoot, ok, err)
		}

		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(spaceTaskID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := spaceTask.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		// Simulate historical scrubbed run without starter_excluded.json.
		_ = os.RemoveAll(filepath.Join(workDir, "cfg"))
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            spaceTaskID,
			SuiteVersion:    spaceTask.SuiteVersion,
			TaskVersion:     spaceTask.TaskVersion,
			ProtocolVersion: spaceTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		rep, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("EvalScene(legacy-space): %v", err)
		}
		if !rep.StarterUnmodified || rep.Passed {
			t.Fatalf("EvalScene(legacy-space) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				rep.StarterUnmodified, rep.Passed, rep.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("EvalScene(legacy-space) executed install despite starter_unmodified=true (stat err=%v)", serr)
		}
	})
}

func TestFix47StarterGateNewlyAddedSceneFiles(t *testing.T) {
	t.Run("additive first-party file src/rain.mjs passes starter gate in checkStarterSceneUnmodified, Check, and Run", func(t *testing.T) {
		tasksRoot := t.TempDir()
		taskID := "custom-additive-rain"
		taskDir := filepath.Join(tasksRoot, taskID)
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		railJSON := `{"scene":"custom-additive-rain","duration_s":2,"fps":24,"keys":[{"t":0,"pos":[0,1,3],"target":[0,1,0],"vfov":50},{"t":2,"pos":[0,1,3],"target":[0,1,0],"vfov":50}]}`
		taskJSON := `{"id":"custom-additive-rain","title":"Additive Rain","kind":"scene","suite_version":"2.0","protocol_version":"1.0","starter_dir":"starter","scene":{"tier":"anchored","duration_s":2,"capture":{"width":640,"height":360,"fps":24},"rail":"rail.json","checkpoints_s":[0.5,1.5],"zero_asset":true}}`
		cfgBody := `{"install":"exit 3","build":"","serve":"node serve.mjs --port {port}","port":0,"entry":"/"}`
		mainJS := "export async function render() {\n  try {\n    const mod = await import('./rain.mjs');\n    return mod.renderRain();\n  } catch {\n    return '<svg></svg>';\n  }\n}\n"
		indexHTML := "<!doctype html><html><body><script type=\"module\">import { render } from './src/main.js'; render();</script></body></html>\n"
		if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(taskJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("Implement procedural rain in src/rain.mjs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "rail.json"), []byte(railJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte(indexHTML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte(mainJS), 0o644); err != nil {
			t.Fatal(err)
		}

		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksRoot)
		customTask, err := tasks.Load(taskID)
		if err != nil {
			t.Fatalf("tasks.Load(%s): %v", taskID, err)
		}

		// Untouched custom starter -> (true, nil) and Check fails fast with StarterUnmodified=true.
		untouchedDir := t.TempDir()
		if err := customTask.CopyStarter(untouchedDir); err != nil {
			t.Fatalf("CopyStarter(untouched): %v", err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(untouchedDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(untouched): %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(untouchedDir, customTask, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched custom starter = (%v, %v), want (true, nil)", unmod, err)
		}
		untouchedRep, err := Check(context.Background(), untouchedDir, CheckOptions{TaskID: taskID})
		if err != nil {
			t.Fatalf("Check(untouched): %v", err)
		}
		if !untouchedRep.StarterUnmodified || untouchedRep.Passed {
			t.Fatalf("Check(untouched) = {StarterUnmodified:%v Passed:%v}, want {true false}", untouchedRep.StarterUnmodified, untouchedRep.Passed)
		}

		// Submission adds ONLY src/rain.mjs while leaving every starter file byte-identical.
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(taskID, "qwen", "station/weights")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter(submission): %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "src", "rain.mjs"), []byte("export function renderRain() { return '<svg><line x1=\"0\" y1=\"0\" x2=\"1\" y2=\"10\"/></svg>'; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMeta(runDir, runstore.RunMeta{
			ID:              runID,
			Task:            taskID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "test",
			Harness:         "qwen",
			Model:           "station/weights",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		cfg, cfgFile, cfgRaw, err = loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(submission): %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, customTask, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("submission with added src/rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}

		// Both Check and Run must proceed past the starter gate (StarterUnmodified == false).
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		chkRep, err := Check(ctx, workDir, CheckOptions{
			TaskID:  taskID,
			NoBuild: true,
		})
		if err != nil {
			t.Fatalf("Check(submission): %v", err)
		}
		if chkRep.StarterUnmodified {
			t.Fatalf("Check(submission) set StarterUnmodified=true despite added src/rain.mjs: %+v", chkRep)
		}
		// The install fails, so Run ends right after the starter gate.
		runRep, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("Run(submission): %v", err)
		}
		if runRep.StarterUnmodified || runRep.InstallExit != 3 {
			t.Fatalf("Run(submission) did not get past the starter gate to the install despite added src/rain.mjs: %+v", runRep)
		}
	})

	t.Run("untouched r-rain-window with runner, build, VCS, harness, OS extras, inactive lmark.json, and empty dir still returns true", func(t *testing.T) {
		task, err := tasks.Load("r-rain-window")
		if err != nil {
			t.Fatalf("tasks.Load(r-rain-window): %v", err)
		}
		dir := t.TempDir()
		if err := task.CopyStarter(dir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		extraFiles := map[string]string{
			"PROMPT.md":                 "prompt\n",
			"rail.json":                 `{"scene":"r-rain-window"}`,
			"package-lock.json":         `{"lockfileVersion":3}`,
			"node_modules/foo/index.js": "export const x = 1;\n",
			"dist/bundle.js":            "console.log('dist');\n",
			".git/HEAD":                 "ref: refs/heads/main\n",
			".qwen/tmp.json":            `{"ok":true}`,
			".claude/settings.json":     `{"ok":true}`,
			".env":                      "KEY=val\n",
			".env.local":                "KEY=local\n",
			".DS_Store":                 "os-meta",
			"src/.DS_Store":             "nested-os-meta",
			"src/Thumbs.db":             "win-meta",
			"CLAUDE.md":                 "# claude\n",
			"AGENTS.md":                 "# agents\n",
			"lmark.json":                `{"serve":"node inactive.mjs"}`,
		}
		for rel, content := range extraFiles {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(dir, "src", "empty"), 0o755); err != nil {
			t.Fatal(err)
		}

		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		unmod, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw)
		if err != nil || !unmod {
			t.Fatalf("untouched r-rain-window with excluded extras = (%v, %v), want (true, nil)", unmod, err)
		}
	})

	t.Run("newly added symlink or FIFO outside excluded dirs returns false without following or blocking", func(t *testing.T) {
		task, err := tasks.Load("r-rain-window")
		if err != nil {
			t.Fatalf("tasks.Load(r-rain-window): %v", err)
		}

		// Symlink outside excluded dirs (even dangling/escaping) returns (false, nil) without following.
		symDir := t.TempDir()
		if err := task.CopyStarter(symDir); err != nil {
			t.Fatalf("CopyStarter(symlink): %v", err)
		}
		outsideTarget := filepath.Join(t.TempDir(), "nonexistent-outside.js")
		if err := os.Symlink(outsideTarget, filepath.Join(symDir, "src", "added-link.js")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable on windows: %v", err)
			}
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(symDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(symlink): %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(symDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("newly added symlink src/added-link.js = (%v, %v), want (false, nil)", unmod, err)
		}

		// FIFO outside excluded dirs returns (false, nil) immediately without blocking.
		if runtime.GOOS == "windows" {
			t.Skip("POSIX FIFO test skipped on windows")
		}
		fifoDir := t.TempDir()
		if err := task.CopyStarter(fifoDir); err != nil {
			t.Fatalf("CopyStarter(fifo): %v", err)
		}
		fifoPath := filepath.Join(fifoDir, "src", "added-fifo.js")
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo %s failed: %v (%s)", fifoPath, err, string(out))
		}
		cfg, cfgFile, cfgRaw, err = loadSceneConfigBounded(fifoDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded(fifo): %v", err)
		}
		type result struct {
			unmod bool
			err   error
		}
		ch := make(chan result, 1)
		go func() {
			u, e := checkStarterSceneUnmodified(fifoDir, task, cfg.Entry, cfgFile, cfgRaw)
			ch <- result{unmod: u, err: e}
		}()
		select {
		case res := <-ch:
			if res.err != nil || res.unmod {
				t.Fatalf("newly added FIFO src/added-fifo.js = (%v, %v), want (false, nil)", res.unmod, res.err)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "checkStarterSceneUnmodified blocked on newly added FIFO src/added-fifo.js")
		}
	})

	t.Run("Fix 48 HIGH 1: generated Node profiling and diagnostic outputs excluded while real scene files still trigger", func(t *testing.T) {
		task, err := tasks.Load("r-rain-window")
		if err != nil {
			t.Fatalf("tasks.Load(r-rain-window): %v", err)
		}

		// Excluded generated Node/V8 profiling, coverage & diagnostic outputs must keep untouched starter unmodified.
		validV8Log := "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\ntick,0x1,100,0,0x0,0\n"
		excludedFiles := map[string]string{
			"CPU.20261207.153012.12345.0.001.cpuprofile":             "{}\n",
			"Heap.20261207.153012.12345.0.001.heapprofile":           "{}\n",
			"Heap.20261207.153012.12345.0.001.heapsnapshot":          "{}\n",
			"profiles/CPU.20261207.153012.12345.0.002.CPUPROFILE":    "{}\n",
			"profiles/Heap.20261207.153012.12345.0.002.HeapSnapshot": "{}\n",
			"coverage/coverage-12345-1765123456789-0.json":           "{}\n",
			"coverage-99-1765123456789-1.json":                       "{}\n",
			"isolate-0x555-1234-v8.log":                              validV8Log,
			"diag/isolate-0x555-1234-v8.log":                         validV8Log,
			"node_trace.1.log":                                       `{"traceEvents":[]}` + "\n",
			"diag/node_trace.42.log":                                 `{"traceEvents":[]}` + "\n",
			"report.20261207.153012.12345.0.001.json":                "{}\n",
			"reports/report.20261207.153012.12345.0.001.json":        "{}\n",
			"npm-debug.log":   "{}\n",
			"npm-debug.log.1": "{}\n",
			"yarn-debug.log":  "{}\n",
			"yarn-error.log":  "{}\n",
			"pnpm-debug.log":  "{}\n",
		}
		dir := t.TempDir()
		if err := task.CopyStarter(dir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		for rel, body := range excludedFiles {
			dst := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched r-rain-window with generated Node diagnostic files = (%v, %v), want (true, nil)", unmod, err)
		}

		// Positive controls: ordinary source/data files (including report.json, coverage.json,
		// coverage/rain.mjs, malformed patterns, and nested package-manager logs) MUST NOT be excluded.
		nonExcludedFiles := []string{
			"report.json",
			"report.2026.01.1.0.1.json",
			"coverage.json",
			"coverage/coverage.json",
			"coverage/rain.mjs",
			"coverage-scene.json",
			"coverage/coverage-123-456.json",
			"coverage/coverage-123-456-789-0.json",
			"coverage/coverage-abc-123-0.json",
			"src/rain.mjs",
			"src/npm-debug.log",
			"node_trace.log",
			"node_trace.foo.log",
			"isolate-v8.log",
			"isolate--v8.log",
		}
		for _, rel := range nonExcludedFiles {
			t.Run("not_excluded_"+strings.ReplaceAll(rel, "/", "_"), func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				dst := filepath.Join(d, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("// added\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with added %q = (%v, %v), want (false, nil)", rel, unmod, err)
				}
			})
		}
	})
}

func TestFix50StarterGateCompileCacheAndDiagnosticManifest(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}

	t.Run("NODE_COMPILE_CACHE entries excluded while source files in same dir still count", func(t *testing.T) {
		dir := t.TempDir()
		if err := task.CopyStarter(dir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		cacheEntries := []string{
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/0a56b14b",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/712488c2",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/8e9c99c2",
			"v22.23.1-arm64-deadbeef/1234abcd",
			"nested/cache/v22.23.1-ia32-01234567-1000/0123456789abcdef",
		}
		for _, rel := range cacheEntries {
			dst := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte("binary-cache"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched r-rain-window with NODE_COMPILE_CACHE entries = (%v, %v), want (true, nil)", unmod, err)
		}

		// Positive controls: user source files in the SAME compile-cache directories or malformed tags MUST NOT be excluded.
		nonExcluded := []string{
			"node-compile-cache/rain.mjs",
			"node-compile-cache/scene.js",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/rain.mjs",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/0a56b14b.js",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/0A56B14B",
			"node-compile-cache/v22.23.1-x64-9ac5647c-1000/0123456789abcdef0",
			"node-compile-cache/v22.23-x64-9ac5647c-1000/0a56b14b",
			"node-compile-cache/v22.23.1-X64-9ac5647c-1000/0a56b14b",
			"node-compile-cache/v22.23.1-x64-9ac5647c-uid/0a56b14b",
			"src/0a56b14b",
			"0a56b14b",
			"src/rain.mjs",
		}
		for _, rel := range nonExcluded {
			t.Run("not_excluded_"+strings.ReplaceAll(rel, "/", "_"), func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				// Also populate a real compile-cache entry alongside the user file.
				cacheFile := filepath.Join(d, "node-compile-cache", "v22.23.1-x64-9ac5647c-1000", "0a56b14b")
				if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cacheFile, []byte("cache"), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(d, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("// user file\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with added %q = (%v, %v), want (false, nil)", rel, unmod, err)
				}
			})
		}
	})

	t.Run("custom-named CPU profile recorded in starter_excluded.json discounted while sibling rain.mjs counts", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "qwen-profile.json"), []byte(`{"nodes":[],"samples":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifest(runDir, []string{"qwen-profile.json"}); err != nil {
			t.Fatalf("WriteStarterExcludedManifest: %v", err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("workspace with manifest-excluded qwen-profile.json = (%v, %v), want (true, nil)", unmod, err)
		}

		// Adding rain.mjs in the SAME root directory must mark workspace modified.
		if err := os.WriteFile(filepath.Join(workDir, "rain.mjs"), []byte("export const rain = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("workspace with qwen-profile.json + rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}
	})
}

func TestFix51StarterDiagnosticJSONSchemaDetection(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}

	validSchemas := map[string]string{
		"qwen-profile.json":          `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":"","lineNumber":-1,"columnNumber":-1}}],"startTime":1000,"endTime":2000,"samples":[1],"timeDeltas":[100]}`,
		"profiles/heap.json":         `{"head":{"callFrame":{"functionName":"(root)","scriptId":"0","url":""},"selfSize":0,"id":1,"children":[]},"samples":[]}`,
		"timeline.json":              `{"traceEvents":[{"pid":123,"tid":123,"ts":1000,"ph":"X","cat":"v8","name":"V8.DeserializeIsolate","dur":10,"args":{}}]}`,
		"traces/empty-trace.json":    `{"traceEvents":[],"metadata":{"clock-domain":"LINUX_CLOCK_MONOTONIC"}}`,
		"custom-report.json":         `{"header":{"reportVersion":5,"event":"JavaScript API","nodejsVersion":"v22.23.1"},"javascriptHeap":{},"sharedObjects":[]}`,
		"snapshots/custom-snap.json": `{"snapshot":{"meta":{"node_fields":[]},"node_count":1,"edge_count":0},"nodes":[],"edges":[],"strings":[]}`,
	}

	t.Run("all 5 V8/Node diagnostic JSON schemas discounted without starter_excluded.json", func(t *testing.T) {
		dir := t.TempDir()
		if err := task.CopyStarter(dir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		for rel, body := range validSchemas {
			dst := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(dir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(dir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched workspace with all 5 diagnostic JSON schemas = (%v, %v), want (true, nil)", unmod, err)
		}

		// Adding rain.mjs or src/rain.mjs in the same workspace MUST mark modified.
		for _, added := range []string{"rain.mjs", "src/rain.mjs", "traces/rain.mjs"} {
			t.Run("sibling_"+strings.ReplaceAll(added, "/", "_"), func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				if err := os.WriteFile(filepath.Join(d, "qwen-profile.json"), []byte(validSchemas["qwen-profile.json"]), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "timeline.json"), []byte(validSchemas["timeline.json"]), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(d, filepath.FromSlash(added))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("export const rain = 1;\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with diagnostic JSON + %q = (%v, %v), want (false, nil)", added, unmod, err)
				}
			})
		}
	})

	t.Run("ordinary scene JSON, unknown top-level keys, malformed fields, symlinks, and FIFOs never discounted", func(t *testing.T) {
		nonDiagnosticJSON := map[string]string{
			"scene_data.json":        `{"drops":20,"wind":0.5}`,
			"nodes_numbers.json":     `{"nodes":[1,2,3]}`,
			"empty_cpu_nodes.json":   `{"nodes":[],"startTime":1,"endTime":2}`,
			"cpu_extra_key.json":     `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2,"extra":true}`,
			"heap_extra_key.json":    `{"head":{"callFrame":{"functionName":"(root)","scriptId":"0","url":""},"selfSize":0,"id":1,"children":[]},"samples":[],"extra":1}`,
			"trace_extra_key.json":   `{"traceEvents":[],"extra":true}`,
			"trace_null_events.json": `{"traceEvents":null}`,
			"trace_bad_event.json":   `{"traceEvents":[{"pid":"1","tid":1,"ts":1,"ph":"X","cat":"v8","name":"x"}]}`,
			"report_extra_key.json":  `{"header":{"reportVersion":5,"event":"e","nodejsVersion":"v22"},"scene":true}`,
			"snap_extra_key.json":    `{"snapshot":{"meta":{},"node_count":1,"edge_count":0},"nodes":[],"edges":[],"strings":[],"extra":1}`,
			"json_array.json":        `[{"nodes":[]}]`,
			"invalid.json":           `{not valid json`,
		}
		for rel, body := range nonDiagnosticJSON {
			t.Run(rel, func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				if err := os.WriteFile(filepath.Join(d, rel), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with non-diagnostic %q = (%v, %v), want (false, nil)", rel, unmod, err)
				}
			})
		}

		if runtime.GOOS != "windows" {
			t.Run("symlink_json_not_discounted", func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				target := filepath.Join(t.TempDir(), "real-prof.json")
				if err := os.WriteFile(target, []byte(validSchemas["qwen-profile.json"]), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(d, "qwen-profile.json")); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with symlinked qwen-profile.json = (%v, %v), want (false, nil)", unmod, err)
				}
			})

			t.Run("fifo_json_does_not_block_and_counts_as_added", func(t *testing.T) {
				if _, err := exec.LookPath("mkfifo"); err != nil {
					t.Skip("mkfifo not available")
				}
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				fifoPath := filepath.Join(d, "pipe.json")
				if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo: %v (%s)", err, string(out))
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with FIFO pipe.json = (%v, %v), want (false, nil)", unmod, err)
				}
			})
		}
	})

	t.Run("real host Node-generated diagnostic JSON outputs recognized", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH")
		}
		d := t.TempDir()
		if err := task.CopyStarter(d); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		cmds := [][]string{
			{"--cpu-prof", "--cpu-prof-name=live-cpu.json", "-e", "for(let i=0;i<2e5;i++){}"},
			{"--heap-prof", "--heap-prof-name=live-heap.json", "-e", "const a=[]; for(let i=0;i<1e4;i++) a.push({i});"},
			{"--trace-event-categories=v8", "--trace-event-file-pattern=live-trace-cat.json", "-e", "1+1"},
			{"--trace-events-enabled", "--trace-event-file-pattern=live-trace-en.json", "-e", "1+1"},
			{"--report-filename=live-report.json", "-e", "process.report.writeReport()"},
			{"-e", "require('v8').writeHeapSnapshot('live-snap.json')"},
		}
		for _, args := range cmds {
			cmd := exec.Command(nodePath, args...)
			cmd.Dir = d
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node %v failed: %v (%s)", args, err, string(out))
			}
		}
		c, cf, cr, err := loadSceneConfigBounded(d)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || !unmod {
			t.Fatalf("untouched workspace with all 6 live Node JSON diagnostics = (%v, %v), want (true, nil)", unmod, err)
		}
	})
}

func TestFix52ExtensionAgnosticNodeDiagnosticJSONAndSceneGuards(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("load r-rain-window: %v", err)
	}

	validCPU := `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":100,"endTime":200,"samples":[1],"timeDeltas":[10]}`
	validTrace := `{"traceEvents":[{"pid":42,"tid":42,"ts":123,"ph":"X","cat":"v8","name":"V8.Execute"}]}`

	t.Run("non-json diagnostic extensions discounted on untouched starter", func(t *testing.T) {
		diagFiles := map[string]string{
			"timeline.1.log":  validTrace,
			"qwen.prof":       validCPU,
			"diag/trace.out":  validTrace,
			"trace-run.trace": validTrace,
			"cpu-dump.txt":    validCPU,
			"rawcpuprofile":   validCPU,
		}
		for rel, body := range diagFiles {
			t.Run(rel, func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				full := filepath.Join(d, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || !unmod {
					t.Fatalf("untouched workspace with %q = (%v, %v), want (true, nil)", rel, unmod, err)
				}
			})
		}
	})

	t.Run("ordinary logs, scene JSON, and scene source extensions never discounted", func(t *testing.T) {
		addedFiles := map[string]string{
			"notes.log":    "hello world\n",
			"scene.json":   `{"drops":20}`,
			"rain.mjs":     validTrace,
			"src/rain.mjs": "export const drops = 20;\n",
			"shader.glsl":  validCPU,
			"README.md":    validTrace,
		}
		for rel, body := range addedFiles {
			t.Run(rel, func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				full := filepath.Join(d, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with %q = (%v, %v), want (false, nil)", rel, unmod, err)
				}
			})
		}
	})

	t.Run("live Node rotated trace log and qwen.prof discounted while sibling source clears flag", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH")
		}
		d := t.TempDir()
		if err := task.CopyStarter(d); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		cmds := [][]string{
			{"--trace-event-categories=v8", "--trace-event-file-pattern=timeline.${rotation}.log", "-e", "1+1"},
			{"--cpu-prof", "--cpu-prof-name=qwen.prof", "-e", "for(let i=0;i<2e5;i++){}"},
		}
		for _, args := range cmds {
			cmd := exec.Command(nodePath, args...)
			cmd.Dir = d
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node %v failed: %v (%s)", args, err, string(out))
			}
		}
		c, cf, cr, err := loadSceneConfigBounded(d)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || !unmod {
			t.Fatalf("untouched workspace with live timeline.1.log + qwen.prof = (%v, %v), want (true, nil)", unmod, err)
		}
		if err := os.WriteFile(filepath.Join(d, "src", "rain.mjs"), []byte("export const drops = 20;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
			t.Fatalf("workspace with live diagnostics + src/rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}
	})
}

func TestFix53V8ProfileLogAndContentValidation(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}

	validV8Log := "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\nprofiler,begin,1000\ntick,0x1,100,0,0x0,0\n"

	t.Run("custom V8 profile log and single non-per-isolate log discounted without manifest", func(t *testing.T) {
		d := t.TempDir()
		if err := task.CopyStarter(d); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		for _, rel := range []string{"isolate-0x15082000-12345-qwen-profile.log", "single.log", "profiles/custom.prof"} {
			full := filepath.Join(d, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(validV8Log), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		c, cf, cr, err := loadSceneConfigBounded(d)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || !unmod {
			t.Fatalf("untouched workspace with V8 profile logs = (%v, %v), want (true, nil)", unmod, err)
		}
		if err := os.WriteFile(filepath.Join(d, "rain.mjs"), []byte("export const drops = 10;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
			t.Fatalf("workspace with V8 profile logs + rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("fake content behind V8 or trace filenames and scene extensions never discounted", func(t *testing.T) {
		badFiles := map[string]string{
			"isolate-0x555-1234-v8.log":           `{"frame":2,"rain":0.8}`,
			"isolate-0x555-1234-qwen-profile.log": "export const rain = 1;\n",
			"node_trace.1.log":                    `{"frame":2,"rain":0.8}`,
			"frame.2.json":                        `{"frame":2,"rain":0.8}`,
			"single.log":                          "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\n",
			"tampered.log":                        validV8Log + "export const hiddenScene = true;\n",
			"rain.mjs":                            validV8Log,
		}
		for rel, body := range badFiles {
			t.Run(rel, func(t *testing.T) {
				d := t.TempDir()
				if err := task.CopyStarter(d); err != nil {
					t.Fatalf("CopyStarter: %v", err)
				}
				if err := os.WriteFile(filepath.Join(d, rel), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				c, cf, cr, err := loadSceneConfigBounded(d)
				if err != nil {
					t.Fatalf("loadSceneConfigBounded: %v", err)
				}
				if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
					t.Fatalf("workspace with non-diagnostic %q = (%v, %v), want (false, nil)", rel, unmod, err)
				}
			})
		}
	})

	t.Run("live host Node --prof --logfile and --no-logfile-per-isolate discounted", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH")
		}
		d := t.TempDir()
		if err := task.CopyStarter(d); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		cmds := [][]string{
			{"--prof", "--logfile=qwen-profile.log", "-e", "for(let i=0;i<2e5;i++){}"},
			{"--prof", "--no-logfile-per-isolate", "--logfile=single.log", "-e", "for(let i=0;i<1e5;i++){}"},
		}
		for _, args := range cmds {
			cmd := exec.Command(nodePath, args...)
			cmd.Dir = d
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("node %v failed: %v (%s)", args, err, string(out))
			}
		}
		c, cf, cr, err := loadSceneConfigBounded(d)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || !unmod {
			t.Fatalf("untouched workspace with live V8 --prof logs = (%v, %v), want (true, nil)", unmod, err)
		}
		if err := os.WriteFile(filepath.Join(d, "src", "rain.mjs"), []byte("export const drops = 20;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(d, task, c.Entry, cf, cr); err != nil || unmod {
			t.Fatalf("workspace with live V8 --prof logs + src/rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}
	})
}

func TestFix54StarterGateLargeV8ICLogAndContentBoundDiagnostics(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}
	sha256Digest := func(b []byte) string {
		s := sha256.Sum256(b)
		return "sha256:" + hex.EncodeToString(s[:])
	}

	t.Run("HIGH 1: >32 MiB V8 --prof --log-ic log discounted with and without manifest while sibling asset triggers", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}

		// Write a ~34 MiB valid V8 --prof --log-ic file directly via streaming to keep test RAM low.
		logName := "isolate-0x15082000-4242-v8.log"
		logPath := filepath.Join(workDir, logName)
		f, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		writeChunk := func(s string) {
			if _, err := f.WriteString(s); err != nil {
				t.Fatal(err)
			}
			_, _ = h.Write([]byte(s))
		}
		writeChunk("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\ntick,0x1,100,0,0x0,0\n")
		icBlock := strings.Repeat("LoadIC,0x1,10,1,0x2,0,0,prop,1,1\nStoreIC,0x1,10,1,0x2,0,0,prop,1,1\nKeyedLoadIC,0x1,10,1,0x2,0,0,0,1,1\n", 1024)
		for i := 0; i < 350; i++ { // ~36 MiB total
			writeChunk(icBlock)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		logHash := "sha256:" + hex.EncodeToString(h.Sum(nil))

		// 1. With content-bound starter_excluded.json diagnostic_entries -> unmodified=true.
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, nil, []runstore.StarterExcludedDiagnostic{
			{PathHash: runstore.HashStarterExcludedRelPath(logName), ContentHash: logHash},
		}); err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics: %v", err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched workspace with >32 MiB V8 IC log + manifest = (%v, %v), want (true, nil)", unmod, err)
		}

		// 2. Without starter_excluded.json -> streaming live validation STILL discounts >32 MiB V8 IC log!
		if err := os.Remove(filepath.Join(runDir, runstore.StarterExcludedFile)); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("untouched workspace with >32 MiB V8 IC log without manifest = (%v, %v), want (true, nil)", unmod, err)
		}

		// 3. Adding a genuine scene asset rain.mjs alongside the >32 MiB log clears starter_unmodified.
		if err := os.WriteFile(filepath.Join(workDir, "rain.mjs"), []byte("export const drops = 20;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("workspace with >32 MiB V8 IC log + rain.mjs = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("HIGH 4: replacing diagnostic_entries file with scene keyframe clears starter_unmodified", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		traceBody := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		if err := os.WriteFile(filepath.Join(workDir, "frame.1.json"), traceBody, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []runstore.StarterExcludedDiagnostic{
			{PathHash: runstore.HashStarterExcludedRelPath("frame.1.json"), ContentHash: sha256Digest(traceBody)},
		}); err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics: %v", err)
		}

		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		// Original trace intact -> starter_unmodified=true.
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("intact frame.1.json trace = (%v, %v), want (true, nil)", unmod, err)
		}

		// Replace frame.1.json with genuine scene keyframe while keeping original starter_excluded.json -> starter_unmodified=false!
		if err := os.WriteFile(filepath.Join(workDir, "frame.1.json"), []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("replaced frame.1.json scene keyframe = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("HIGH 3 + HIGH 4: Node WebStorage sqlite content-bound entry rejected when swapped for scene DB", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		lsBody := []byte("SQLite format 3\x00node-webstorage-fixture-bytes")
		if err := os.WriteFile(filepath.Join(workDir, "ls.sqlite"), lsBody, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, nil, []runstore.StarterExcludedDiagnostic{
			{PathHash: runstore.HashStarterExcludedRelPath("ls.sqlite"), ContentHash: sha256Digest(lsBody)},
		}); err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics: %v", err)
		}

		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatalf("loadSceneConfigBounded: %v", err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("intact ls.sqlite content-bound entry = (%v, %v), want (true, nil)", unmod, err)
		}

		// Replace ls.sqlite with a different SQLite scene DB -> starter_unmodified=false!
		if err := os.WriteFile(filepath.Join(workDir, "ls.sqlite"), []byte("SQLite format 3\x00scene-keyframes-db"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("replaced ls.sqlite scene DB = (%v, %v), want (false, nil)", unmod, err)
		}
	})
}

func TestFix55OversizedDiagnosticsWebStorageRevalidationAndLegacyV1(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}
	sha256Digest := func(b []byte) string {
		s := sha256.Sum256(b)
		return "sha256:" + hex.EncodeToString(s[:])
	}

	makeInstallMarkerTask := func(t *testing.T, id string) (tasks.Task, string) {
		t.Helper()
		tasksDir := t.TempDir()
		taskDir := filepath.Join(tasksDir, id)
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		installMarker := filepath.Join(t.TempDir(), "install-ran")
		cfgBody := fmt.Sprintf(`{"install":"touch %s && exit 99","build":"true","serve":"true","port":4173,"entry":"/index.html"}`, installMarker)
		if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><script type=module src=/src/main.js></script>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		taskJSON := fmt.Sprintf(`{"id":%q,"title":"Fix55 Test","kind":"scene","suite_version":"2.0","protocol_version":"1.0","starter_dir":"starter","scene":{"tier":"anchored","duration_s":2,"capture":{"width":640,"height":360,"fps":24},"rail":"rail.json","checkpoints_s":[0.5,1.5],"zero_asset":true}}`, id)
		railJSON := fmt.Sprintf(`{"scene":%q,"duration_s":2,"fps":24,"keys":[{"t":0,"pos":[0,1,3],"target":[0,1,0],"vfov":50},{"t":2,"pos":[0,1,3],"target":[0,1,0],"vfov":50}]}`, id)
		if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(taskJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("Build test scene\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "rail.json"), []byte(railJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REALISM_BENCH_TASKS_DIR", tasksDir)
		loaded, err := tasks.Load(id)
		if err != nil {
			t.Fatalf("tasks.Load(%s): %v", id, err)
		}
		return loaded, installMarker
	}

	t.Run("HIGH 1: oversized valid-prefix V8 log fails closed when untouched and reaches build when rain.mjs added", func(t *testing.T) {
		origV8Cap := maxV8ProfileLogBytesCheck
		maxV8ProfileLogBytesCheck = 1024
		t.Cleanup(func() { maxV8ProfileLogBytesCheck = origV8Cap })

		customTask, installMarker := makeInstallMarkerTask(t, "r-fix55-oversized-v8")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		// Write a valid-prefix V8 map log exceeding lowered maxV8ProfileLogBytesCheck (1 KiB).
		bigLog := "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\n" +
			strings.Repeat("map-create,100,0x1000\nmap,Transition,100,0x1000,0x2000,0x3000,0,rain\n", 40)
		if err := os.WriteFile(filepath.Join(workDir, "isolate-0x1-99-v8.log"), []byte(bigLog), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Untouched workspace -> eval.Run fails closed with Passed=false, StarterUnmodified=false, 0 npm calls!
		rep, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(oversized V8 log): %v", err)
		}
		if rep.Passed || rep.StarterUnmodified || !strings.Contains(rep.FailureReason, "starter verification failed") || !strings.Contains(rep.FailureReason, "exceeds bounded verification limit") {
			t.Fatalf("eval.Run(oversized V8 log) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed verification error",
				rep.Passed, rep.StarterUnmodified, rep.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("eval.Run executed install despite oversized V8 log (marker stat err=%v)", serr)
		}

		// 2. eval.Check also fails closed with 0 npm calls!
		chkRep, err := Check(context.Background(), workDir, CheckOptions{TaskID: customTask.ID})
		if err != nil {
			t.Fatalf("eval.Check(oversized V8 log): %v", err)
		}
		if chkRep.Passed || chkRep.StarterUnmodified || !strings.Contains(chkRep.FailureReason, "starter verification failed") {
			t.Fatalf("eval.Check(oversized V8 log) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed",
				chkRep.Passed, chkRep.StarterUnmodified, chkRep.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("eval.Check executed install despite oversized V8 log (marker stat err=%v)", serr)
		}

		// 3. Adding an adjacent genuine scene file rain.mjs clears starter_unmodified and reaches build!
		if err := os.WriteFile(filepath.Join(workDir, "rain.mjs"), []byte("export const drops = 42;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repWithScene, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(oversized V8 log + rain.mjs): %v", err)
		}
		if repWithScene.StarterUnmodified || repWithScene.InstallExit != 99 {
			t.Fatalf("eval.Run(oversized V8 log + rain.mjs) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached (InstallExit=99)",
				repWithScene.StarterUnmodified, repWithScene.InstallExit, repWithScene.FailureReason)
		}
		if _, serr := os.Stat(installMarker); serr != nil {
			t.Fatalf("expected install marker after adding rain.mjs: %v", serr)
		}
	})

	t.Run("HIGH 1b: oversized valid-prefix diagnostic JSON fails closed while oversized scene JSON reaches build", func(t *testing.T) {
		origJSONCap := maxNodeDiagnosticBytesCheck
		maxNodeDiagnosticBytesCheck = 512
		t.Cleanup(func() { maxNodeDiagnosticBytesCheck = origJSONCap })

		workDir := t.TempDir()
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatal(err)
		}
		// Oversized traceEvents JSON -> fails closed.
		bigTrace := `{"traceEvents":[` + strings.Repeat(`{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"},`, 20) + `]}`
		tracePath := filepath.Join(workDir, "huge-trace.json")
		if err := os.WriteFile(tracePath, []byte(bigTrace), 0o644); err != nil {
			t.Fatal(err)
		}
		unmod, serr := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw)
		if unmod || serr == nil || !strings.Contains(serr.Error(), "exceeds bounded verification limit") {
			t.Fatalf("oversized trace JSON = (%v, %v), want (false, exceeds bounded verification limit)", unmod, serr)
		}

		// Replace with oversized genuine scene JSON (not diagnostic prefix) -> clears starter_unmodified!
		bigScene := `{"nodes":[` + strings.Repeat(`{"id":1,"x":0.5,"y":0.25},`, 40) + `]}`
		if err := os.WriteFile(tracePath, []byte(bigScene), 0o644); err != nil {
			t.Fatal(err)
		}
		unmod, serr = checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw)
		if serr != nil || unmod {
			t.Fatalf("oversized scene JSON = (%v, %v), want (false, nil)", unmod, serr)
		}
	})

	t.Run("HIGH 2: live Node WebStorage ls.sqlite revalidation after update, without manifest, and keyframes control", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		pyPath, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 not installed")
		}
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		lsPath := filepath.Join(workDir, "ls.sqlite")
		if out, err := exec.Command(nodePath, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("rain","0.5")`).CombinedOutput(); err != nil {
			t.Skipf("node --experimental-webstorage unavailable: %v (%s)", err, string(out))
		}
		initialBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []runstore.StarterExcludedDiagnostic{
			{
				PathHash:    runstore.HashStarterExcludedRelPath("ls.sqlite"),
				ContentHash: sha256Digest(initialBytes),
				Kind:        "localstorage",
			},
		}); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Intact ls.sqlite with v2 manifest -> unmodified=true.
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("intact ls.sqlite with v2 manifest = (%v, %v), want (true, nil)", unmod, err)
		}

		// 2. Second localStorage.setItem mutates ls.sqlite while original v2 manifest stays unchanged -> STILL unmodified=true!
		if out, err := exec.Command(nodePath, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("rain","0.99")`).CombinedOutput(); err != nil {
			t.Fatalf("second localStorage.setItem failed: %v (%s)", err, string(out))
		}
		updatedBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		if sha256Digest(updatedBytes) == sha256Digest(initialBytes) {
			t.Fatal("expected second localStorage.setItem to change ls.sqlite digest")
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("updated ls.sqlite with original v2 manifest = (%v, %v), want (true, nil)", unmod, err)
		}

		// 3. Evaluate ls.sqlite with starter_excluded.json ABSENT -> STILL unmodified=true!
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		savedMan, err := os.ReadFile(manPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("genuine ls.sqlite with manifest absent = (%v, %v), want (true, nil)", unmod, err)
		}

		// 4. Replace ls.sqlite with genuine keyframes SQLite DB (both without and with manifest) -> unmodified=false!
		if err := os.Remove(lsPath); err != nil {
			t.Fatal(err)
		}
		pyCmd := fmt.Sprintf(`import sqlite3; c=sqlite3.connect(%q); c.execute("CREATE TABLE keyframes(frame INT, rain REAL)"); c.execute("INSERT INTO keyframes VALUES (2, 0.8)"); c.commit(); c.close()`, lsPath)
		if out, err := exec.Command(pyPath, "-c", pyCmd).CombinedOutput(); err != nil {
			t.Fatalf("create keyframes sqlite failed: %v (%s)", err, string(out))
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("keyframes DB at ls.sqlite without manifest = (%v, %v), want (false, nil)", unmod, err)
		}
		if err := os.WriteFile(manPath, savedMan, 0o600); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("keyframes DB at ls.sqlite with v2 manifest = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("HIGH 2b: persisted warnings/tls_keylog kinds revalidate appended diagnostic lines and reject scene swaps", func(t *testing.T) {
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		warnInit := []byte("(node:1234) ExperimentalWarning: Web Storage is an experimental feature.\n")
		warnPath := filepath.Join(workDir, "node-warn.txt")
		if err := os.WriteFile(warnPath, warnInit, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, nil, []runstore.StarterExcludedDiagnostic{
			{PathHash: runstore.HashStarterExcludedRelPath("node-warn.txt"), ContentHash: sha256Digest(warnInit), Kind: "warnings"},
		}); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatal(err)
		}
		// Appended valid warning line -> revalidates via persisted kind="warnings" -> unmodified=true.
		warnUpdated := append(append([]byte{}, warnInit...), []byte("(node:1234) DeprecationWarning: test\n")...)
		if err := os.WriteFile(warnPath, warnUpdated, 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("appended valid warnings with persisted kind = (%v, %v), want (true, nil)", unmod, err)
		}
		// Replaced with scene text -> fails warnings validation -> unmodified=false.
		if err := os.WriteFile(warnPath, []byte("rain intensity = 0.8\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("replaced warnings file with scene text = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("HIGH 3: legacy v1 manifest handles known configs, live traces, and ambiguous replaced paths explicitly", func(t *testing.T) {
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix55-legacy-v1")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		// Write legacy v1 manifest mixing .qwen-ws/settings.json and frame.1.json in path_hashes.
		legacyV1 := fmt.Sprintf(`{"version":1,"path_hashes":[%q,%q]}`+"\n",
			runstore.HashStarterExcludedRelPath(".qwen-ws/settings.json"),
			runstore.HashStarterExcludedRelPath("frame.1.json"),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(legacyV1), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen-ws"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen-ws", "settings.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		validTrace := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		framePath := filepath.Join(workDir, "frame.1.json")
		if err := os.WriteFile(framePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Known config (.qwen-ws/settings.json) + genuine trace (frame.1.json) under v1 -> starter_unmodified=true, 0 npm calls!
		repIntact, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(v1 intact): %v", err)
		}
		if !repIntact.StarterUnmodified || repIntact.Passed {
			t.Fatalf("eval.Run(v1 intact) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repIntact.StarterUnmodified, repIntact.Passed, repIntact.FailureReason)
		}

		// 2. Replace frame.1.json with scene keyframe while keeping v1 manifest -> fails closed with explicit legacy v1 error (NEVER starter_unmodified=true), 0 npm calls!
		if err := os.WriteFile(framePath, []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		repAmbig, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(v1 ambiguous): %v", err)
		}
		if repAmbig.Passed || repAmbig.StarterUnmodified || !strings.Contains(repAmbig.FailureReason, "legacy v1") || !strings.Contains(repAmbig.FailureReason, runstore.StarterExcludedFile) {
			t.Fatalf("eval.Run(v1 ambiguous) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed legacy v1 provenance error",
				repAmbig.Passed, repAmbig.StarterUnmodified, repAmbig.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("eval.Run executed install despite ambiguous legacy v1 hash (marker stat err=%v)", serr)
		}

		// 3. Moving only the legacy v1 manifest aside -> reaches build!
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		repNoMan, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(v1 manifest removed): %v", err)
		}
		if repNoMan.StarterUnmodified || repNoMan.InstallExit != 99 {
			t.Fatalf("eval.Run(v1 manifest removed) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached (InstallExit=99)",
				repNoMan.StarterUnmodified, repNoMan.InstallExit, repNoMan.FailureReason)
		}

		// 4. New v2 manifest unconditionally excludes recreated custom scrubbed config file runtime-defaults.json -> starter_unmodified=true!
		if err := os.Remove(framePath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "runtime-defaults.json"), []byte(`{"custom":"recreated"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runstore.WriteStarterExcludedManifest(runDir, []string{".qwen-ws/settings.json", "runtime-defaults.json"}); err != nil {
			t.Fatal(err)
		}
		repV2Config, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(v2 recreated custom config): %v", err)
		}
		if !repV2Config.StarterUnmodified || repV2Config.Passed {
			t.Fatalf("eval.Run(v2 recreated custom config) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repV2Config.StarterUnmodified, repV2Config.Passed, repV2Config.FailureReason)
		}
	})
}

func makeInstallMarkerTask(t *testing.T, id string) (tasks.Task, string) {
	t.Helper()
	tasksDir := t.TempDir()
	taskDir := filepath.Join(tasksDir, id)
	starterDir := filepath.Join(taskDir, "starter")
	if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	installMarker := filepath.Join(t.TempDir(), "install-ran")
	cfgBody := fmt.Sprintf(`{"install":"touch %s && exit 99","build":"true","serve":"true","port":4173,"entry":"/index.html"}`, installMarker)
	if err := os.WriteFile(filepath.Join(starterDir, "realism.json"), []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html><script type=module src=/src/main.js></script>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = true;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	taskJSON := fmt.Sprintf(`{"id":%q,"title":"Fix56 Test","kind":"scene","suite_version":"2.0","protocol_version":"1.0","starter_dir":"starter","scene":{"tier":"anchored","duration_s":2,"capture":{"width":640,"height":360,"fps":24},"rail":"rail.json","checkpoints_s":[0.5,1.5],"zero_asset":true}}`, id)
	railJSON := fmt.Sprintf(`{"scene":%q,"duration_s":2,"fps":24,"keys":[{"t":0,"pos":[0,1,3],"target":[0,1,0],"vfov":50},{"t":2,"pos":[0,1,3],"target":[0,1,0],"vfov":50}]}`, id)
	if err := os.WriteFile(filepath.Join(taskDir, "task.json"), []byte(taskJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "PROMPT.md"), []byte("Build test scene\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "rail.json"), []byte(railJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REALISM_BENCH_TASKS_DIR", tasksDir)
	loaded, err := tasks.Load(id)
	if err != nil {
		t.Fatalf("tasks.Load(%s): %v", id, err)
	}
	return loaded, installMarker
}

func TestFix56SQLiteCompanionsV1DiagCompatAndConfigRelPath(t *testing.T) {
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatalf("tasks.Load(r-rain-window): %v", err)
	}
	sha256Digest := func(b []byte) string {
		s := sha256.Sum256(b)
		return "sha256:" + hex.EncodeToString(s[:])
	}

	t.Run("HIGH 1: SQLite WAL/SHM/Journal companions verified in context of WebStorage DB", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		runDir := t.TempDir()
		workDir := filepath.Join(runDir, "workspace")
		if err := task.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		lsPath := filepath.Join(workDir, "ls.sqlite")
		if out, err := exec.Command(nodePath, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("k","v1")`).CombinedOutput(); err != nil {
			t.Skipf("node --experimental-webstorage unavailable: %v (%s)", err, string(out))
		}
		initialBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := runstore.WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []runstore.StarterExcludedDiagnostic{
			{
				PathHash:    runstore.HashStarterExcludedRelPath("ls.sqlite"),
				ContentHash: sha256Digest(initialBytes),
				Kind:        "localstorage",
			},
		}); err != nil {
			t.Fatal(err)
		}
		cfg, cfgFile, cfgRaw, err := loadSceneConfigBounded(workDir)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Second Node process updates localStorage and exits via process.exit(0), leaving -wal and -shm.
		if out, err := exec.Command(nodePath, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("k","v2"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Fatalf("second localStorage.setItem + process.exit(0): %v (%s)", err, string(out))
		}
		if _, err := os.Stat(lsPath + "-wal"); err != nil {
			t.Fatalf("expected ls.sqlite-wal: %v", err)
		}
		if _, err := os.Stat(lsPath + "-shm"); err != nil {
			t.Fatalf("expected ls.sqlite-shm: %v", err)
		}
		// With v2 manifest intact -> unmodified=true.
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("ls.sqlite + -wal + -shm with v2 manifest = (%v, %v), want (true, nil)", unmod, err)
		}
		// With manifest removed -> unmodified=true.
		savedMan, err := os.ReadFile(manPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || !unmod {
			t.Fatalf("ls.sqlite + -wal + -shm without manifest = (%v, %v), want (true, nil)", unmod, err)
		}
		// Adjacent scene edit rain.mjs alongside ls.sqlite + -wal + -shm -> unmodified=false!
		rainPath := filepath.Join(workDir, "rain.mjs")
		if err := os.WriteFile(rainPath, []byte("export const rain = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("adjacent rain.mjs alongside ls.sqlite + -wal + -shm = (%v, %v), want (false, nil)", unmod, err)
		}
		if err := os.Remove(rainPath); err != nil {
			t.Fatal(err)
		}
		// Tamper with ls.sqlite-shm bytes -> unmodified=false!
		origSHM, err := os.ReadFile(lsPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		tamperedSHM := append([]byte(nil), origSHM...)
		tamperedSHM[12] ^= 0xff
		if err := os.WriteFile(lsPath+"-shm", tamperedSHM, 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("tampered ls.sqlite-shm = (%v, %v), want (false, nil)", unmod, err)
		}
		if err := os.WriteFile(lsPath+"-shm", origSHM, 0o644); err != nil {
			t.Fatal(err)
		}

		// 2. Smuggle CREATE TABLE keyframes(id INTEGER) into ls.sqlite-wal while main DB still matches manifest digest!
		if err := os.WriteFile(manPath, savedMan, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lsPath, initialBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(lsPath + "-wal")
		_ = os.Remove(lsPath + "-shm")
		smuggleJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA journal_mode=WAL; CREATE TABLE keyframes(id INTEGER); INSERT INTO keyframes VALUES (1);'); process.exit(0);`, lsPath)
		if out, err := exec.Command(nodePath, "-e", smuggleJS).CombinedOutput(); err != nil {
			t.Fatalf("smuggle keyframes into WAL failed: %v (%s)", err, string(out))
		}
		afterSmuggleDB, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		if sha256Digest(afterSmuggleDB) != sha256Digest(initialBytes) {
			t.Fatalf("expected main ls.sqlite digest to stay equal while keyframes lives in -wal")
		}
		if unmod, err := checkStarterSceneUnmodified(workDir, task, cfg.Entry, cfgFile, cfgRaw); err != nil || unmod {
			t.Fatalf("smuggled keyframes in ls.sqlite-wal with intact manifest = (%v, %v), want (false, nil)", unmod, err)
		}

		// 3. Brand-new 4 KiB ls.sqlite created with process.exit(0) (DDL lives in -wal, no manifest) -> unmodified=true!
		brandRunDir := t.TempDir()
		brandWorkDir := filepath.Join(brandRunDir, "workspace")
		if err := task.CopyStarter(brandWorkDir); err != nil {
			t.Fatal(err)
		}
		brandLS := filepath.Join(brandWorkDir, "ls.sqlite")
		if out, err := exec.Command(nodePath, "--experimental-webstorage", "--localstorage-file="+brandLS, "-e", `localStorage.getItem("x"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Fatalf("brand-new process.exit(0) failed: %v (%s)", err, string(out))
		}
		bCfg, bCfgFile, bCfgRaw, err := loadSceneConfigBounded(brandWorkDir)
		if err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(brandWorkDir, task, bCfg.Entry, bCfgFile, bCfgRaw); err != nil || !unmod {
			t.Fatalf("brand-new 4 KiB ls.sqlite + WAL + SHM (no manifest) = (%v, %v), want (true, nil)", unmod, err)
		}

		// 4. Truncated 0-byte -journal next to verified DB -> unmodified=true; orphaned -wal or scene rain.sqlite+WAL -> unmodified=false!
		jRunDir := t.TempDir()
		jWorkDir := filepath.Join(jRunDir, "workspace")
		if err := task.CopyStarter(jWorkDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jWorkDir, "ls.sqlite"), initialBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jWorkDir, "ls.sqlite-journal"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		jCfg, jCfgFile, jCfgRaw, err := loadSceneConfigBounded(jWorkDir)
		if err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(jWorkDir, task, jCfg.Entry, jCfgFile, jCfgRaw); err != nil || !unmod {
			t.Fatalf("0-byte TRUNCATE ls.sqlite-journal = (%v, %v), want (true, nil)", unmod, err)
		}
		// Orphaned -wal without base DB -> unmodified=false!
		if err := os.WriteFile(filepath.Join(jWorkDir, "orphan.sqlite-wal"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if unmod, err := checkStarterSceneUnmodified(jWorkDir, task, jCfg.Entry, jCfgFile, jCfgRaw); err != nil || unmod {
			t.Fatalf("orphaned orphan.sqlite-wal = (%v, %v), want (false, nil)", unmod, err)
		}
		_ = os.Remove(filepath.Join(jWorkDir, "orphan.sqlite-wal"))
		// Genuine scene DB rain.sqlite + WAL + SHM -> unmodified=false!
		scenePath := filepath.Join(jWorkDir, "rain.sqlite")
		sceneJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA journal_mode=WAL; CREATE TABLE keyframes(frame INT, rain REAL); INSERT INTO keyframes VALUES (2, 0.8);'); process.exit(0);`, scenePath)
		if out, err := exec.Command(nodePath, "-e", sceneJS).CombinedOutput(); err != nil {
			t.Fatalf("create scene WAL DB failed: %v (%s)", err, string(out))
		}
		if unmod, err := checkStarterSceneUnmodified(jWorkDir, task, jCfg.Entry, jCfgFile, jCfgRaw); err != nil || unmod {
			t.Fatalf("scene rain.sqlite + WAL + SHM = (%v, %v), want (false, nil)", unmod, err)
		}
	})

	t.Run("HIGH 2: historical d55aecdb v1 manifest with diagnostic_entries", func(t *testing.T) {
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix56-d55-v1")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		validTrace := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		framePath := filepath.Join(workDir, "frame.1.json")
		if err := os.WriteFile(framePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}
		// Exact d55aecdb v1 manifest format (no "kind" field).
		d55Manifest := fmt.Sprintf(`{"version":1,"path_hashes":[%q],"diagnostic_entries":[{"path_hash":%q,"content_hash":%q}]}`+"\n",
			runstore.HashStarterExcludedRelPath(".qwen/settings.json"),
			runstore.HashStarterExcludedRelPath("frame.1.json"),
			sha256Digest(validTrace),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(d55Manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Untouched workspace -> starter_unmodified=true, passed=false, 0 npm calls.
		repUntouched, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 untouched): %v", err)
		}
		if !repUntouched.StarterUnmodified || repUntouched.Passed {
			t.Fatalf("eval.Run(d55 untouched) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repUntouched.StarterUnmodified, repUntouched.Passed, repUntouched.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls for untouched d55 run, marker stat err=%v", serr)
		}

		// 2. Replace frame.1.json with scene keyframe JSON while keeping d55 manifest -> reaches build!
		if err := os.WriteFile(framePath, []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		repSwapped, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 swapped frame.1.json): %v", err)
		}
		if repSwapped.StarterUnmodified || repSwapped.InstallExit != 99 {
			t.Fatalf("eval.Run(d55 swapped frame.1.json) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached (InstallExit=99)",
				repSwapped.StarterUnmodified, repSwapped.InstallExit, repSwapped.FailureReason)
		}

		// 3. Restore frame.1.json and edit src/main.js with d55 manifest intact -> reaches build (NO manifest error!).
		if err := os.WriteFile(framePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export const edited = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repEdited, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 edited src/main.js): %v", err)
		}
		if repEdited.StarterUnmodified || repEdited.InstallExit != 99 {
			t.Fatalf("eval.Run(d55 edited src/main.js) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached (InstallExit=99)",
				repEdited.StarterUnmodified, repEdited.InstallExit, repEdited.FailureReason)
		}
	})

	t.Run("HIGH 3: isKnownQwenConfigRelPath rejects root/non-qwen settings.json and legacy v1 root settings.json fails closed", func(t *testing.T) {
		for _, wantTrue := range []string{
			".qwen-ws/settings.json",
			".qwen_ws/settings.json",
			"home/.qwen/settings.json",
			".qwen-home/.qwen/settings.json",
			".qwen-home/.qwen/mcp-oauth-tokens.json",
			".qwen_home/oauth_creds.json",
			".qwen/installation_id",
			".qwen-ws/.env",
		} {
			if !isKnownQwenConfigRelPath(wantTrue) {
				t.Fatalf("isKnownQwenConfigRelPath(%q) = false, want true", wantTrue)
			}
		}
		for _, wantFalse := range []string{
			"settings.json",
			"oauth_creds.json",
			"assets/settings.json",
			"src/settings.json",
			"config/settings.json",
			"qwen/settings.json",
			".qwenfoo/settings.json",
			".qwen-ws/frames/settings.json",
			".qwen-ws/.qwen-frames/settings.json",
			"sub/.qwen-custom/mcp-oauth-tokens.json",
			".qwen-ws/frame.1.json",
			".qwen-ws/rain.mjs",
			"/settings.json",
			"/.qwen/settings.json",
			"",
		} {
			if isKnownQwenConfigRelPath(wantFalse) {
				t.Fatalf("isKnownQwenConfigRelPath(%q) = true, want false", wantFalse)
			}
		}

		customTask, installMarker := makeInstallMarkerTask(t, "r-fix56-d4f-root-settings")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		// Exact d4fdb492 path-only v1 manifest containing root settings.json AND .qwen-ws/settings.json.
		d4fManifest := fmt.Sprintf(`{"version":1,"path_hashes":[%q,%q]}`+"\n",
			runstore.HashStarterExcludedRelPath("settings.json"),
			runstore.HashStarterExcludedRelPath(".qwen-ws/settings.json"),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(d4fManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen-ws"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen-ws", "settings.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		validTrace := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		rootSettingsPath := filepath.Join(workDir, "settings.json")
		if err := os.WriteFile(rootSettingsPath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Intact V8 trace at root settings.json + .qwen-ws/settings.json -> starter_unmodified=true, 0 npm calls.
		repIntact, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f intact root settings.json): %v", err)
		}
		if !repIntact.StarterUnmodified || repIntact.Passed {
			t.Fatalf("eval.Run(d4f intact root settings.json) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repIntact.StarterUnmodified, repIntact.Passed, repIntact.FailureReason)
		}

		// 2. Replace root settings.json with scene keyframe JSON (manifest intact) -> fail-closed legacy v1 error (NEVER starter_unmodified=true!), 0 npm calls.
		if err := os.WriteFile(rootSettingsPath, []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		repSwapped, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f swapped root settings.json): %v", err)
		}
		if repSwapped.Passed || repSwapped.StarterUnmodified || !strings.Contains(repSwapped.FailureReason, "legacy v1") || !strings.Contains(repSwapped.FailureReason, `"settings.json"`) {
			t.Fatalf("eval.Run(d4f swapped root settings.json) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed legacy v1 provenance error naming settings.json",
				repSwapped.Passed, repSwapped.StarterUnmodified, repSwapped.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on ambiguous legacy v1 root settings.json, marker stat err=%v", serr)
		}

		// 3. Adding genuine src/rain.mjs alongside replaced root settings.json -> reaches build!
		rainPath := filepath.Join(workDir, "src", "rain.mjs")
		if err := os.WriteFile(rainPath, []byte("export const rain = 0.8;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repWithScene, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f swapped root settings.json + src/rain.mjs): %v", err)
		}
		if repWithScene.StarterUnmodified || repWithScene.InstallExit != 99 {
			t.Fatalf("eval.Run(d4f swapped root settings.json + src/rain.mjs) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repWithScene.StarterUnmodified, repWithScene.InstallExit, repWithScene.FailureReason)
		}
		if err := os.Remove(rainPath); err != nil {
			t.Fatal(err)
		}

		// 4. Moving manifest aside -> replaced root settings.json reaches build!
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		repNoMan, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f manifest removed): %v", err)
		}
		if repNoMan.StarterUnmodified || repNoMan.InstallExit != 99 {
			t.Fatalf("eval.Run(d4f manifest removed) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repNoMan.StarterUnmodified, repNoMan.InstallExit, repNoMan.FailureReason)
		}
	})
}

func TestFix57OversizedWALSHMRegionCapacityNestedTraceAndV1ContentBoundConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix-only test (fake npm shell script + node)")
	}
	sha256Digest := func(b []byte) string {
		sum := sha256.Sum256(b)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	walChecksumLE := func(data []byte) (uint32, uint32) {
		var s0, s1 uint32
		for i := 0; i+8 <= len(data); i += 8 {
			x0 := binary.LittleEndian.Uint32(data[i : i+4])
			x1 := binary.LittleEndian.Uint32(data[i+4 : i+8])
			s0 += x0 + s1
			s1 += x1 + s0
		}
		return s0, s1
	}

	t.Run("HIGH 1: oversized Web Storage WAL (>limit) fails closed with and without manifest, while adjacent scene file reaches build", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH")
		}
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix57-oversized-wal")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		dbPath := filepath.Join(workDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.setItem("init","1")`).CombinedOutput(); err != nil {
			t.Fatalf("node webstorage init failed: %v (%s)", err, string(out))
		}
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// Record v2 manifest with ls.sqlite localstorage entry.
		v2Manifest := fmt.Sprintf(`{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":%q,"content_hash":%q,"kind":"localstorage"}]}`+"\n",
			runstore.HashStarterExcludedRelPath("ls.sqlite"),
			sha256Digest(dbBytes),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(v2Manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		// Hold a reader snapshot and write enough real Web Storage updates to produce a >256 KiB WAL.
		genJS := fmt.Sprintf(`
const {DatabaseSync} = require('node:sqlite');
const reader = new DatabaseSync(%q);
reader.exec('BEGIN; SELECT count(*) FROM nodejs_webstorage;');
const pad = 'x'.repeat(2000);
for (let i = 0; i < 80; i++) {
  localStorage.setItem('k' + (i %% 8), i + ':' + pad);
}
process.exit(0);
`, dbPath)
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", genJS).CombinedOutput(); err != nil {
			t.Fatalf("node oversized WAL setup failed: %v (%s)", err, string(out))
		}
		walInfo, err := os.Stat(dbPath + "-wal")
		if err != nil || walInfo.Size() <= 256<<10 {
			t.Fatalf("expected WAL > 256 KiB, stat=(%v, %v)", walInfo, err)
		}

		// Lower maxNodeDiagnosticBytesCheck to 256 KiB so the genuine WAL exceeds the cap.
		origCap := maxNodeDiagnosticBytesCheck
		maxNodeDiagnosticBytesCheck = 256 << 10
		t.Cleanup(func() { maxNodeDiagnosticBytesCheck = origCap })

		// 1. With v2 manifest -> fail closed (StarterUnmodified=false, Passed=false, 0 npm calls, bounded verification limit).
		repWithMan, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(oversized WAL with manifest): %v", err)
		}
		if repWithMan.Passed || repWithMan.StarterUnmodified || !strings.Contains(repWithMan.FailureReason, "exceeds bounded verification limit") {
			t.Fatalf("eval.Run(oversized WAL with manifest) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed bounded verification limit",
				repWithMan.Passed, repWithMan.StarterUnmodified, repWithMan.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on oversized WAL with manifest, marker stat err=%v", serr)
		}

		// 2. Without manifest -> fail closed (StarterUnmodified=false, Passed=false, 0 npm calls, bounded verification limit).
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		repNoMan, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(oversized WAL without manifest): %v", err)
		}
		if repNoMan.Passed || repNoMan.StarterUnmodified || !strings.Contains(repNoMan.FailureReason, "exceeds bounded verification limit") {
			t.Fatalf("eval.Run(oversized WAL without manifest) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed bounded verification limit",
				repNoMan.Passed, repNoMan.StarterUnmodified, repNoMan.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on oversized WAL without manifest, marker stat err=%v", serr)
		}

		// 3. Adding adjacent scene file src/rain.mjs -> reaches build!
		rainPath := filepath.Join(workDir, "src", "rain.mjs")
		if err := os.WriteFile(rainPath, []byte("export const rain = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repWithScene, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(oversized WAL + src/rain.mjs): %v", err)
		}
		if repWithScene.StarterUnmodified || repWithScene.InstallExit != 99 {
			t.Fatalf("eval.Run(oversized WAL + src/rain.mjs) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repWithScene.StarterUnmodified, repWithScene.InstallExit, repWithScene.FailureReason)
		}
		if err := os.Remove(rainPath); err != nil {
			t.Fatal(err)
		}

		// 4. Normal close removes -wal/-shm -> starter_unmodified=true, 0 npm calls.
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `if (!localStorage.getItem("init")) process.exit(2)`).CombinedOutput(); err != nil {
			t.Fatalf("normal close check failed: %v (%s)", err, string(out))
		}
		repClosed, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(after normal close): %v", err)
		}
		if !repClosed.StarterUnmodified || repClosed.Passed {
			t.Fatalf("eval.Run(after normal close) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repClosed.StarterUnmodified, repClosed.Passed, repClosed.FailureReason)
		}
	})

	t.Run("HIGH 2: multi-region SHM (>4062 frames) intact is untouched, truncated or forged mxFrame reaches build", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH")
		}
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix57-multiregion-shm")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		dbPath := filepath.Join(workDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.setItem("init","1")`).CombinedOutput(); err != nil {
			t.Fatalf("node webstorage init failed: %v (%s)", err, string(out))
		}
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		v2Manifest := fmt.Sprintf(`{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":%q,"content_hash":%q,"kind":"localstorage"}]}`+"\n",
			runstore.HashStarterExcludedRelPath("ls.sqlite"),
			sha256Digest(dbBytes),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(v2Manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		genJS := fmt.Sprintf(`
const {DatabaseSync} = require('node:sqlite');
const reader = new DatabaseSync(%q);
reader.exec('BEGIN; SELECT count(*) FROM nodejs_webstorage;');
const pad = 'x'.repeat(2000);
for (let i = 0; i < 4800; i++) {
  localStorage.setItem('k' + (i %% 8), i + ':' + pad);
}
process.exit(0);
`, dbPath)
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", genJS).CombinedOutput(); err != nil {
			t.Fatalf("multi-region WAL setup failed: %v (%s)", err, string(out))
		}
		shmPath := dbPath + "-shm"
		intactSHM, err := os.ReadFile(shmPath)
		if err != nil || len(intactSHM) < 65536 {
			t.Fatalf("expected >=65536-byte SHM, len=%d err=%v", len(intactSHM), err)
		}

		// 1. Intact 65,536-byte SHM with manifest -> starter_unmodified=true, 0 npm calls.
		repIntact, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(intact multi-region SHM): %v", err)
		}
		if !repIntact.StarterUnmodified || repIntact.Passed {
			t.Fatalf("eval.Run(intact multi-region SHM) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repIntact.StarterUnmodified, repIntact.Passed, repIntact.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on intact multi-region SHM, marker stat err=%v", serr)
		}

		// 2. Truncated 32,768-byte SHM with manifest -> reaches build (InstallExit=99)!
		if err := os.WriteFile(shmPath, intactSHM[:32768], 0o600); err != nil {
			t.Fatal(err)
		}
		repTrunc, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(truncated 32KiB SHM): %v", err)
		}
		if repTrunc.StarterUnmodified || repTrunc.InstallExit != 99 {
			t.Fatalf("eval.Run(truncated 32KiB SHM) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repTrunc.StarterUnmodified, repTrunc.InstallExit, repTrunc.FailureReason)
		}

		// 3. Forged 32,768-byte SHM with lowered mxFrame=1 and valid checksum -> reaches build!
		forgedSHM := append([]byte(nil), intactSHM[:32768]...)
		binary.LittleEndian.PutUint32(forgedSHM[16:20], 1)
		c0, c1 := walChecksumLE(forgedSHM[0:40])
		binary.LittleEndian.PutUint32(forgedSHM[40:44], c0)
		binary.LittleEndian.PutUint32(forgedSHM[44:48], c1)
		copy(forgedSHM[48:96], forgedSHM[0:48])
		if err := os.WriteFile(shmPath, forgedSHM, 0o600); err != nil {
			t.Fatal(err)
		}
		repForged, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(forged mxFrame=1 SHM): %v", err)
		}
		if repForged.StarterUnmodified || repForged.InstallExit != 99 {
			t.Fatalf("eval.Run(forged mxFrame=1 SHM) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repForged.StarterUnmodified, repForged.InstallExit, repForged.FailureReason)
		}

		// 4. Restore intact SHM and remove manifest -> starter_unmodified=true!
		if err := os.WriteFile(shmPath, intactSHM, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		repNoManIntact, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(intact multi-region SHM without manifest): %v", err)
		}
		if !repNoManIntact.StarterUnmodified || repNoManIntact.Passed {
			t.Fatalf("eval.Run(intact multi-region SHM without manifest) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repNoManIntact.StarterUnmodified, repNoManIntact.Passed, repNoManIntact.FailureReason)
		}
	})

	t.Run("HIGH 3: path-only v1 nested .qwen-ws/frames/settings.json replacement fails closed while direct .qwen-ws/settings.json stays untouched", func(t *testing.T) {
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix57-d4f-nested-trace")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		d4fManifest := fmt.Sprintf(`{"version":1,"path_hashes":[%q,%q]}`+"\n",
			runstore.HashStarterExcludedRelPath(".qwen-ws/settings.json"),
			runstore.HashStarterExcludedRelPath(".qwen-ws/frames/settings.json"),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(d4fManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen-ws", "frames"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen-ws", "settings.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		validTrace := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		nestedTracePath := filepath.Join(workDir, ".qwen-ws", "frames", "settings.json")
		if err := os.WriteFile(nestedTracePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Intact V8 trace at .qwen-ws/frames/settings.json + .qwen-ws/settings.json -> untouched, 0 npm calls.
		repIntact, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f intact nested trace): %v", err)
		}
		if !repIntact.StarterUnmodified || repIntact.Passed {
			t.Fatalf("eval.Run(d4f intact nested trace) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repIntact.StarterUnmodified, repIntact.Passed, repIntact.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on intact nested trace, marker stat err=%v", serr)
		}

		// 2. Replace .qwen-ws/frames/settings.json with scene keyframe JSON -> explicit legacy v1 provenance failure citing ".qwen-ws/frames/settings.json"!
		if err := os.WriteFile(nestedTracePath, []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		repSwapped, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f swapped nested trace): %v", err)
		}
		if repSwapped.Passed || repSwapped.StarterUnmodified || !strings.Contains(repSwapped.FailureReason, "legacy v1") || !strings.Contains(repSwapped.FailureReason, `".qwen-ws/frames/settings.json"`) {
			t.Fatalf("eval.Run(d4f swapped nested trace) = {Passed:%v StarterUnmodified:%v Reason:%q}, want fail-closed legacy v1 provenance error naming .qwen-ws/frames/settings.json",
				repSwapped.Passed, repSwapped.StarterUnmodified, repSwapped.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on legacy v1 provenance failure, marker stat err=%v", serr)
		}

		// 3. Move manifest aside -> replaced nested trace reaches build!
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		repNoMan, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d4f nested trace manifest removed): %v", err)
		}
		if repNoMan.StarterUnmodified || repNoMan.InstallExit != 99 {
			t.Fatalf("eval.Run(d4f nested trace manifest removed) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repNoMan.StarterUnmodified, repNoMan.InstallExit, repNoMan.FailureReason)
		}
	})

	t.Run("HIGH 4: content-bound v1 (d55aecdb) preserves path_hashes config provenance for recreated runtime-defaults.json", func(t *testing.T) {
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix57-d55-config-provenance")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		validTrace := []byte(`{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}]}` + "\n")
		framePath := filepath.Join(workDir, "frame.1.json")
		if err := os.WriteFile(framePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}
		// Exact d55aecdb content-bound v1 manifest: runtime-defaults.json in path_hashes + frame.1.json in diagnostic_entries (no kind).
		d55Manifest := fmt.Sprintf(`{"version":1,"path_hashes":[%q],"diagnostic_entries":[{"path_hash":%q,"content_hash":%q}]}`+"\n",
			runstore.HashStarterExcludedRelPath("runtime-defaults.json"),
			runstore.HashStarterExcludedRelPath("frame.1.json"),
			sha256Digest(validTrace),
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(d55Manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Recreate runtime-defaults.json at its original path + intact frame.1.json -> starter_unmodified=true, 0 npm calls!
		runtimeDefaultsPath := filepath.Join(workDir, "runtime-defaults.json")
		if err := os.WriteFile(runtimeDefaultsPath, []byte(`{"theme":"dark","model":"qwen"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		repRecreated, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 recreated runtime-defaults.json): %v", err)
		}
		if !repRecreated.StarterUnmodified || repRecreated.Passed {
			t.Fatalf("eval.Run(d55 recreated runtime-defaults.json) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
				repRecreated.StarterUnmodified, repRecreated.Passed, repRecreated.FailureReason)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on recreated d55 config, marker stat err=%v", serr)
		}

		// 2. Move runtime-defaults.json contents to sibling scene path -> reaches build!
		siblingPath := filepath.Join(workDir, "scene-defaults.json")
		if err := os.Rename(runtimeDefaultsPath, siblingPath); err != nil {
			t.Fatal(err)
		}
		repSibling, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 moved config to sibling scene path): %v", err)
		}
		if repSibling.StarterUnmodified || repSibling.InstallExit != 99 {
			t.Fatalf("eval.Run(d55 moved config to sibling scene path) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repSibling.StarterUnmodified, repSibling.InstallExit, repSibling.FailureReason)
		}
		if err := os.Rename(siblingPath, runtimeDefaultsPath); err != nil {
			t.Fatal(err)
		}

		// 3. Replace frame.1.json with scene keyframe JSON -> reaches build!
		if err := os.WriteFile(framePath, []byte(`{"frame":2,"rain":0.8}`), 0o644); err != nil {
			t.Fatal(err)
		}
		repSwappedFrame, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 replaced frame.1.json): %v", err)
		}
		if repSwappedFrame.StarterUnmodified || repSwappedFrame.InstallExit != 99 {
			t.Fatalf("eval.Run(d55 replaced frame.1.json) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repSwappedFrame.StarterUnmodified, repSwappedFrame.InstallExit, repSwappedFrame.FailureReason)
		}

		// 4. Restore frame.1.json and edit src/main.js -> reaches build!
		if err := os.WriteFile(framePath, validTrace, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export const edited = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repEdited, err := Run(context.Background(), store, runID, Options{})
		if err != nil {
			t.Fatalf("eval.Run(d55 edited src/main.js): %v", err)
		}
		if repEdited.StarterUnmodified || repEdited.InstallExit != 99 {
			t.Fatalf("eval.Run(d55 edited src/main.js) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
				repEdited.StarterUnmodified, repEdited.InstallExit, repEdited.FailureReason)
		}
	})
}

func TestFix58RootGitfileAndWebStorageDDLValidation(t *testing.T) {
	t.Run("HIGH 1: root .git gitfile layout handled without following target across Check and Run", func(t *testing.T) {
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix58-gitfile")
		resetMarker := func(t *testing.T) {
			t.Helper()
			_ = os.Remove(installMarker)
		}
		assertUntouchedBoth := func(t *testing.T, label, workDir string, store *runstore.Store, runID string) {
			t.Helper()
			resetMarker(t)
			repCheck, err := Check(context.Background(), workDir, CheckOptions{TaskID: customTask.ID})
			if err != nil {
				t.Fatalf("Check(%s): %v", label, err)
			}
			if !repCheck.StarterUnmodified || repCheck.Passed {
				t.Fatalf("Check(%s) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
					label, repCheck.StarterUnmodified, repCheck.Passed, repCheck.FailureReason)
			}
			if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("Check(%s): expected 0 npm calls, marker stat err=%v", label, serr)
			}
			if store != nil && runID != "" {
				resetMarker(t)
				repRun, err := Run(context.Background(), store, runID, Options{})
				if err != nil {
					t.Fatalf("Run(%s): %v", label, err)
				}
				if !repRun.StarterUnmodified || repRun.Passed {
					t.Fatalf("Run(%s) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
						label, repRun.StarterUnmodified, repRun.Passed, repRun.FailureReason)
				}
				if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
					t.Fatalf("Run(%s): expected 0 npm calls, marker stat err=%v", label, serr)
				}
			}
		}
		assertReachesBuildBoth := func(t *testing.T, label, workDir string, store *runstore.Store, runID string) {
			t.Helper()
			resetMarker(t)
			repCheck, err := Check(context.Background(), workDir, CheckOptions{TaskID: customTask.ID})
			if err != nil {
				t.Fatalf("Check(%s): %v", label, err)
			}
			if repCheck.StarterUnmodified || repCheck.InstallExit != 99 {
				t.Fatalf("Check(%s) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
					label, repCheck.StarterUnmodified, repCheck.InstallExit, repCheck.FailureReason)
			}
			if store != nil && runID != "" {
				resetMarker(t)
				repRun, err := Run(context.Background(), store, runID, Options{})
				if err != nil {
					t.Fatalf("Run(%s): %v", label, err)
				}
				if repRun.StarterUnmodified || repRun.InstallExit != 99 {
					t.Fatalf("Run(%s) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
						label, repRun.StarterUnmodified, repRun.InstallExit, repRun.FailureReason)
				}
			}
		}

		newSavedRun := func(t *testing.T) (*runstore.Store, string, string) {
			t.Helper()
			store, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
			if err != nil {
				t.Fatal(err)
			}
			workDir := filepath.Join(runDir, "workspace")
			if err := customTask.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			meta := runstore.RunMeta{
				ID:              runID,
				Task:            customTask.ID,
				SuiteVersion:    customTask.SuiteVersion,
				TaskVersion:     customTask.TaskVersion,
				ProtocolVersion: customTask.ProtocolVersion,
				User:            "tester",
				Harness:         "qwen",
				Model:           "test-model",
				StartedAt:       time.Now().UTC(),
				EndedAt:         time.Now().UTC(),
			}
			if err := store.SaveMeta(runDir, meta); err != nil {
				t.Fatal(err)
			}
			return store, runID, workDir
		}

		// 1. Standard .git/ directory -> untouched on both Check and Run.
		storeDir, runIDDir, workDirDir := newSavedRun(t)
		if err := os.MkdirAll(filepath.Join(workDirDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDirDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertUntouchedBoth(t, "standard .git dir", workDirDir, storeDir, runIDDir)

		// 2. Real git separate-git-dir and git worktree add layouts -> untouched on both Check and Run.
		if gitPath, gerr := exec.LookPath("git"); gerr == nil {
			storeSep, runIDSep, workDirSep := newSavedRun(t)
			sepMeta := filepath.Join(t.TempDir(), "meta.git")
			if out, err := exec.Command(gitPath, "init", "--separate-git-dir", sepMeta, workDirSep).CombinedOutput(); err != nil {
				t.Fatalf("git init --separate-git-dir: %v (%s)", err, string(out))
			}
			assertUntouchedBoth(t, "git separate-git-dir", workDirSep, storeSep, runIDSep)

			// Genuine scene edit inside separate-git-dir workspace -> reaches build on both Check and Run.
			if err := os.WriteFile(filepath.Join(workDirSep, "rain.mjs"), []byte("export const rain = 0.8;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			assertReachesBuildBoth(t, "separate-git-dir + rain.mjs", workDirSep, storeSep, runIDSep)

			// Real git worktree add layout.
			mainRepo := t.TempDir()
			if err := customTask.CopyStarter(mainRepo); err != nil {
				t.Fatal(err)
			}
			runGit := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.Command(gitPath, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
					"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com",
				)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v (%s)", args, err, string(out))
				}
			}
			runGit(mainRepo, "init")
			runGit(mainRepo, "add", "-A")
			runGit(mainRepo, "commit", "-m", "starter")

			storeWT, runIDWT, workDirWT := newSavedRun(t)
			if err := os.RemoveAll(workDirWT); err != nil {
				t.Fatal(err)
			}
			runGit(mainRepo, "worktree", "add", "-b", "wt-test", workDirWT)
			assertUntouchedBoth(t, "git worktree add", workDirWT, storeWT, runIDWT)
		}

		// 3. Valid gitfile variants (CRLF, relative path, nonexistent target never followed).
		for _, tc := range []struct {
			name    string
			content string
		}{
			{name: "CRLF gitfile", content: "gitdir: /nonexistent/fix58/meta.git\r\n"},
			{name: "relative gitfile", content: "gitdir: ../meta.git\n"},
			{name: "no trailing newline gitfile", content: "gitdir: /nonexistent/fix58/no-newline.git"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st, rid, wd := newSavedRun(t)
				if err := os.WriteFile(filepath.Join(wd, ".git"), []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
				assertUntouchedBoth(t, tc.name, wd, st, rid)
			})
		}

		// 4. Forged / invalid root .git files and nested sub/.git -> reach build on both Check and Run.
		invalidGitFiles := []struct {
			name    string
			relPath string
			content []byte
		}{
			{name: "JSON payload in root .git", relPath: ".git", content: []byte(`{"frame":2}` + "\n")},
			{name: "multiline root .git", relPath: ".git", content: []byte("gitdir: /tmp/meta.git\nextra\n")},
			{name: "no space after gitdir:", relPath: ".git", content: []byte("gitdir:/tmp/meta.git\n")},
			{name: "empty gitdir path", relPath: ".git", content: []byte("gitdir: \n")},
			{name: "whitespace-only gitdir path", relPath: ".git", content: []byte("gitdir:   \t \n")},
			{name: "NUL byte in gitdir path", relPath: ".git", content: []byte("gitdir: /tmp/meta\x00.git\n")},
			{name: "oversized >8KiB gitfile", relPath: ".git", content: append([]byte("gitdir: /"), bytes.Repeat([]byte("a"), tasks.MaxGitFileBytes)...)},
			{name: "nested sub/.git regular file", relPath: "sub/.git", content: []byte("gitdir: /tmp/meta.git\n")},
		}
		for _, tc := range invalidGitFiles {
			t.Run(tc.name, func(t *testing.T) {
				st, rid, wd := newSavedRun(t)
				target := filepath.Join(wd, filepath.FromSlash(tc.relPath))
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, tc.content, 0o644); err != nil {
					t.Fatal(err)
				}
				assertReachesBuildBoth(t, tc.name, wd, st, rid)
			})
		}

		// 5. Symlink and FIFO at root .git (non-Windows) -> never followed, never blocks, reaches build!
		if runtime.GOOS != "windows" {
			t.Run("symlink root .git", func(t *testing.T) {
				st, rid, wd := newSavedRun(t)
				outside := filepath.Join(t.TempDir(), "real-gitfile")
				if err := os.WriteFile(outside, []byte("gitdir: /tmp/meta.git\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(wd, ".git")); err != nil {
					t.Fatal(err)
				}
				assertReachesBuildBoth(t, "symlink root .git", wd, st, rid)
			})

			t.Run("FIFO root .git does not block", func(t *testing.T) {
				st, rid, wd := newSavedRun(t)
				fifoPath := filepath.Join(wd, ".git")
				if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo %s: %v (%s)", fifoPath, err, string(out))
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					assertReachesBuildBoth(t, "FIFO root .git", wd, st, rid)
				}()
				select {
				case <-done:
				case <-hangtest.TimedOut():
					hangtest.Fatalf(t, "starter gate blocked on FIFO root .git")
				}
			})
		}
	})

	t.Run("HIGH 2: ALTER TABLE on Web Storage ls.sqlite reaches build in WAL and after close with and without manifest", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not available")
		}
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix58-webstorage-ddl")
		store, err := runstore.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
		if err != nil {
			t.Fatal(err)
		}
		workDir := filepath.Join(runDir, "workspace")
		if err := customTask.CopyStarter(workDir); err != nil {
			t.Fatal(err)
		}
		meta := runstore.RunMeta{
			ID:              runID,
			Task:            customTask.ID,
			SuiteVersion:    customTask.SuiteVersion,
			TaskVersion:     customTask.TaskVersion,
			ProtocolVersion: customTask.ProtocolVersion,
			User:            "tester",
			Harness:         "qwen",
			Model:           "test-model",
			StartedAt:       time.Now().UTC(),
			EndedAt:         time.Now().UTC(),
		}
		if err := store.SaveMeta(runDir, meta); err != nil {
			t.Fatal(err)
		}

		lsPath := filepath.Join(workDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("init","1");`).CombinedOutput(); err != nil {
			t.Fatalf("seed ls.sqlite: %v (%s)", err, string(out))
		}
		origDBBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		sha256Digest := func(b []byte) string {
			sum := sha256.Sum256(b)
			return "sha256:" + hex.EncodeToString(sum[:])
		}
		origHash := sha256Digest(origDBBytes)
		v2Manifest := fmt.Sprintf(`{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":%q,"content_hash":%q,"kind":"localstorage"}]}`+"\n",
			runstore.HashStarterExcludedRelPath("ls.sqlite"),
			origHash,
		)
		manPath := filepath.Join(runDir, runstore.StarterExcludedFile)
		if err := os.WriteFile(manPath, []byte(v2Manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Control: ordinary update + ANALYZE in WAL -> untouched with and without manifest!
		analyzeJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.prepare('INSERT OR REPLACE INTO nodejs_webstorage(key, value) VALUES (?, ?)').run(Buffer.from('a','utf16le'), Buffer.from('b','utf16le')); db.exec('ANALYZE;'); process.exit(0);`, lsPath)
		if out, err := exec.Command(hostNode, "-e", analyzeJS).CombinedOutput(); err != nil {
			t.Fatalf("control ANALYZE WAL: %v (%s)", err, string(out))
		}
		_ = os.Remove(installMarker)
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || !rep.StarterUnmodified || rep.Passed {
			t.Fatalf("Run(ANALYZE WAL + manifest) = (%+v, %v), want untouched", rep, err)
		}
		if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected 0 npm calls on ANALYZE WAL, marker stat err=%v", serr)
		}
		// Close normally -> still untouched!
		closeJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.prepare('SELECT 1 FROM sqlite_master LIMIT 1').get(); db.close();`, lsPath)
		if out, err := exec.Command(hostNode, "-e", closeJS).CombinedOutput(); err != nil {
			t.Fatalf("close after ANALYZE: %v (%s)", err, string(out))
		}
		if _, serr := os.Stat(lsPath + "-wal"); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected WAL removed after ANALYZE close, stat err=%v", serr)
		}
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || !rep.StarterUnmodified || rep.Passed {
			t.Fatalf("Run(ANALYZE closed + manifest) = (%+v, %v), want untouched", rep, err)
		}

		// Reset ls.sqlite to original bytes matching v2 manifest digest.
		if err := os.WriteFile(lsPath, origDBBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// 2. ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL + UPDATE -> lives in WAL while main file still matches v2 manifest digest!
		alterJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL; UPDATE nodejs_webstorage SET rain_intensity = 0.8;'); process.exit(0);`, lsPath)
		if out, err := exec.Command(hostNode, "-e", alterJS).CombinedOutput(); err != nil {
			t.Fatalf("ALTER TABLE WAL: %v (%s)", err, string(out))
		}
		curMainBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		if sha256Digest(curMainBytes) != origHash {
			t.Fatalf("expected main ls.sqlite digest to still match v2 manifest while ALTER TABLE is in WAL")
		}
		// With manifest present -> reaches build!
		_ = os.Remove(installMarker)
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || rep.StarterUnmodified || rep.InstallExit != 99 {
			t.Fatalf("Run(ALTER TABLE in WAL + manifest) = {StarterUnmodified:%v InstallExit:%d Reason:%q err:%v}, want build reached",
				rep.StarterUnmodified, rep.InstallExit, rep.FailureReason, err)
		}
		// Without manifest -> reaches build!
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(installMarker)
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || rep.StarterUnmodified || rep.InstallExit != 99 {
			t.Fatalf("Run(ALTER TABLE in WAL, no manifest) = {StarterUnmodified:%v InstallExit:%d Reason:%q err:%v}, want build reached",
				rep.StarterUnmodified, rep.InstallExit, rep.FailureReason, err)
		}

		// 3. Normal close (WAL removed, main ls.sqlite digest changed) -> reaches build both WITH and WITHOUT manifest!
		if out, err := exec.Command(hostNode, "-e", closeJS).CombinedOutput(); err != nil {
			t.Fatalf("close after ALTER TABLE: %v (%s)", err, string(out))
		}
		if _, serr := os.Stat(lsPath + "-wal"); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected WAL removed after ALTER TABLE close, stat err=%v", serr)
		}
		closedMainBytes, err := os.ReadFile(lsPath)
		if err != nil {
			t.Fatal(err)
		}
		if sha256Digest(closedMainBytes) == origHash {
			t.Fatalf("expected main ls.sqlite digest to change after ALTER TABLE checkpoint+close")
		}
		if err := os.WriteFile(manPath, []byte(v2Manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(installMarker)
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || rep.StarterUnmodified || rep.InstallExit != 99 {
			t.Fatalf("Run(ALTER TABLE closed + manifest) = {StarterUnmodified:%v InstallExit:%d Reason:%q err:%v}, want build reached",
				rep.StarterUnmodified, rep.InstallExit, rep.FailureReason, err)
		}
		if err := os.Remove(manPath); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(installMarker)
		if rep, err := Run(context.Background(), store, runID, Options{}); err != nil || rep.StarterUnmodified || rep.InstallExit != 99 {
			t.Fatalf("Run(ALTER TABLE closed, no manifest) = {StarterUnmodified:%v InstallExit:%d Reason:%q err:%v}, want build reached",
				rep.StarterUnmodified, rep.InstallExit, rep.FailureReason, err)
		}
	})
}

func TestFix59DiskStarterTemplateRootGitFile(t *testing.T) {
	runMatrix := func(t *testing.T, label string, setupTemplateGitFile func(t *testing.T, starterDir string)) {
		t.Helper()
		customTask, installMarker := makeInstallMarkerTask(t, "r-fix59-disk-gitfile")
		starterDir := filepath.Join(customTask.Dir, customTask.StarterDir)
		setupTemplateGitFile(t, starterDir)

		// Verify ListStarterFiles omits .git and CopyStarter does not copy .git into staged workspaces.
		listed, err := customTask.ListStarterFiles()
		if err != nil {
			t.Fatalf("%s ListStarterFiles: %v", label, err)
		}
		for _, rel := range listed {
			if rel == ".git" {
				t.Fatalf("%s ListStarterFiles unexpectedly included .git: %v", label, listed)
			}
		}

		resetMarker := func(t *testing.T) {
			t.Helper()
			_ = os.Remove(installMarker)
		}
		assertUntouchedBoth := func(t *testing.T, subLabel, workDir string, store *runstore.Store, runID string) {
			t.Helper()
			resetMarker(t)
			repCheck, err := Check(context.Background(), workDir, CheckOptions{TaskID: customTask.ID})
			if err != nil {
				t.Fatalf("%s Check(%s): %v", label, subLabel, err)
			}
			if !repCheck.StarterUnmodified || repCheck.Passed {
				t.Fatalf("%s Check(%s) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
					label, subLabel, repCheck.StarterUnmodified, repCheck.Passed, repCheck.FailureReason)
			}
			if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("%s Check(%s): expected 0 npm calls, marker stat err=%v", label, subLabel, serr)
			}
			resetMarker(t)
			repRun, err := Run(context.Background(), store, runID, Options{})
			if err != nil {
				t.Fatalf("%s Run(%s): %v", label, subLabel, err)
			}
			if !repRun.StarterUnmodified || repRun.Passed {
				t.Fatalf("%s Run(%s) = {StarterUnmodified:%v Passed:%v Reason:%q}, want {true false}",
					label, subLabel, repRun.StarterUnmodified, repRun.Passed, repRun.FailureReason)
			}
			if _, serr := os.Stat(installMarker); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("%s Run(%s): expected 0 npm calls, marker stat err=%v", label, subLabel, serr)
			}
		}
		assertReachesBuildBoth := func(t *testing.T, subLabel, workDir string, store *runstore.Store, runID string) {
			t.Helper()
			resetMarker(t)
			repCheck, err := Check(context.Background(), workDir, CheckOptions{TaskID: customTask.ID})
			if err != nil {
				t.Fatalf("%s Check(%s): %v", label, subLabel, err)
			}
			if repCheck.StarterUnmodified || repCheck.InstallExit != 99 {
				t.Fatalf("%s Check(%s) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
					label, subLabel, repCheck.StarterUnmodified, repCheck.InstallExit, repCheck.FailureReason)
			}
			resetMarker(t)
			repRun, err := Run(context.Background(), store, runID, Options{})
			if err != nil {
				t.Fatalf("%s Run(%s): %v", label, subLabel, err)
			}
			if repRun.StarterUnmodified || repRun.InstallExit != 99 {
				t.Fatalf("%s Run(%s) = {StarterUnmodified:%v InstallExit:%d Reason:%q}, want build reached",
					label, subLabel, repRun.StarterUnmodified, repRun.InstallExit, repRun.FailureReason)
			}
		}
		newSavedRun := func(t *testing.T) (*runstore.Store, string, string) {
			t.Helper()
			store, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runID, runDir, err := store.NewRunDir(customTask.ID, "qwen", "test-model")
			if err != nil {
				t.Fatal(err)
			}
			workDir := filepath.Join(runDir, "workspace")
			if err := customTask.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			if _, serr := os.Lstat(filepath.Join(workDir, ".git")); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("%s CopyStarter leaked template .git into workspace (lstat err=%v)", label, serr)
			}
			meta := runstore.RunMeta{
				ID:              runID,
				Task:            customTask.ID,
				SuiteVersion:    customTask.SuiteVersion,
				TaskVersion:     customTask.TaskVersion,
				ProtocolVersion: customTask.ProtocolVersion,
				User:            "tester",
				Harness:         "qwen",
				Model:           "test-model",
				StartedAt:       time.Now().UTC(),
				EndedAt:         time.Now().UTC(),
			}
			if err := store.SaveMeta(runDir, meta); err != nil {
				t.Fatal(err)
			}
			return store, runID, workDir
		}

		// 1. Untouched submission with ordinary .git/ directory -> untouched, zero npm calls.
		storeDir, runIDDir, workDirDir := newSavedRun(t)
		if err := os.MkdirAll(filepath.Join(workDirDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDirDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertUntouchedBoth(t, "untouched with ordinary .git dir", workDirDir, storeDir, runIDDir)

		// 2. Same submission with genuine src/main.js edit -> starter_unmodified=false, reaches build.
		if err := os.WriteFile(filepath.Join(workDirDir, "src", "main.js"), []byte("export const edited = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertReachesBuildBoth(t, "ordinary .git dir + genuine src/main.js edit", workDirDir, storeDir, runIDDir)

		// 3. Untouched submission with its own distinct valid root .git gitfile -> untouched, zero npm calls.
		storeGitFile, runIDGitFile, workDirGitFile := newSavedRun(t)
		if err := os.WriteFile(filepath.Join(workDirGitFile, ".git"), []byte("gitdir: /nonexistent/submission/distinct.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertUntouchedBoth(t, "untouched with distinct valid root .git gitfile", workDirGitFile, storeGitFile, runIDGitFile)

		// 4. Negative controls: malformed root .git, multiline .git, nested sub/.git, symlink .git -> reach build.
		for _, tc := range []struct {
			name    string
			relPath string
			content []byte
		}{
			{name: "forged JSON root .git", relPath: ".git", content: []byte("{\"frame\":2}\n")},
			{name: "multiline root .git", relPath: ".git", content: []byte("gitdir: /tmp/sub.git\nextra\n")},
			{name: "nested sub/.git", relPath: "sub/.git", content: []byte("gitdir: /tmp/sub.git\n")},
		} {
			st, rid, wd := newSavedRun(t)
			target := filepath.Join(wd, filepath.FromSlash(tc.relPath))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, tc.content, 0o644); err != nil {
				t.Fatal(err)
			}
			assertReachesBuildBoth(t, tc.name, wd, st, rid)
		}
		if runtime.GOOS != "windows" {
			st, rid, wd := newSavedRun(t)
			outside := filepath.Join(t.TempDir(), "real-gitfile")
			if err := os.WriteFile(outside, []byte("gitdir: /tmp/sub.git\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(wd, ".git")); err != nil {
				t.Fatal(err)
			}
			assertReachesBuildBoth(t, "symlink root .git", wd, st, rid)
		}
	}

	t.Run("nonexistent-target disk starter gitfile", func(t *testing.T) {
		runMatrix(t, "nonexistent-target", func(t *testing.T, starterDir string) {
			if err := os.WriteFile(filepath.Join(starterDir, ".git"), []byte("gitdir: /nonexistent/d15/tpl.git\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
	})

	if gitPath, gerr := exec.LookPath("git"); gerr == nil {
		t.Run("real separate-git-dir disk starter template", func(t *testing.T) {
			runMatrix(t, "real separate-git-dir", func(t *testing.T, starterDir string) {
				sepMeta := filepath.Join(t.TempDir(), "template-meta.git")
				if out, err := exec.Command(gitPath, "init", "--separate-git-dir", sepMeta, starterDir).CombinedOutput(); err != nil {
					t.Fatalf("git init --separate-git-dir: %v (%s)", err, string(out))
				}
			})
		})
	}
}
