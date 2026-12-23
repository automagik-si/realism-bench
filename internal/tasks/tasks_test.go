package tasks

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

func TestBuiltinTasksFallback(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	t.Setenv("REALISM_BENCH_TASKS_DIR", "")
	t.Setenv("LMARK_TASKS_DIR", "")

	list, err := List()
	if err != nil {
		t.Fatalf("List() failed outside repo: %v", err)
	}
	if len(list) < 5 {
		t.Fatalf("expected at least 5 built-in scenes, got %d", len(list))
	}
	dusk, err := Load("dusk-regatta")
	if err != nil {
		t.Fatalf("Load(dusk-regatta) failed: %v", err)
	}
	if dusk.Prompt == "" || dusk.Title == "" || dusk.SuiteVersion != "1.0" {
		t.Fatalf("dusk-regatta unexpected v1 task: %+v", dusk)
	}

	// Verify embedded v2.0 prompts load outside repo too
	listV2, err := ListForSuite("2.0")
	if err != nil {
		t.Fatalf("ListForSuite(2.0) failed outside repo: %v", err)
	}
	if len(listV2) != len(list) {
		t.Fatalf("v2 list length %d != v1 %d", len(listV2), len(list))
	}
	for _, sceneID := range []string{"r-rain-window", "r-glass-counter", "r-wet-lot", "dusk-regatta", "last-call"} {
		t1, err := LoadForSuite(sceneID, "1.0")
		if err != nil {
			t.Fatalf("LoadForSuite(%s, 1.0): %v", sceneID, err)
		}
		t2, err := LoadForSuite(sceneID, "2.0")
		if err != nil {
			t.Fatalf("LoadForSuite(%s, 2.0): %v", sceneID, err)
		}
		if t1.SuiteVersion != "1.0" || t2.SuiteVersion != "2.0" {
			t.Fatalf("%s suite versions mismatch: v1=%q v2=%q", sceneID, t1.SuiteVersion, t2.SuiteVersion)
		}
		if t1.Prompt == t2.Prompt {
			t.Fatalf("%s v2 prompt should differ from v1 prompt", sceneID)
		}
		if !strings.Contains(t2.Prompt, "Parallel Swarm") || !strings.Contains(t2.Prompt, "src/scene/shared.js") {
			t.Fatalf("%s v2 prompt missing parallel swarm contract", sceneID)
		}
		if !bytes.Equal(t1.RailBytes, t2.RailBytes) {
			t.Fatalf("%s v1 and v2 rails must match identically", sceneID)
		}
	}
}

func TestNormalizeSuiteVersion(t *testing.T) {
	cases := map[string]string{
		"":     "1.0",
		"1":    "1.0",
		"1.0":  "1.0",
		"v1":   "1.0",
		"v1.0": "1.0",
		"2":    "2.0",
		"2.0":  "2.0",
		"v2":   "2.0",
		"V2.0": "2.0",
	}
	for in, want := range cases {
		got, err := NormalizeSuiteVersion(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeSuiteVersion(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, in := range []string{"3.0", "v", "V", " v "} {
		if _, err := NormalizeSuiteVersion(in); err == nil {
			t.Fatalf("expected error for unsupported suite %q", in)
		}
	}
}

func TestReadStarterFile(t *testing.T) {
	// 1. Embedded scene tasks (force BuiltinFS fallback by clearing tasks dir & chdir to temp dir)
	t.Run("embedded scenes", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		if err := os.Chdir(tmp); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWD) }()
		t.Setenv("REALISM_BENCH_TASKS_DIR", "")
		t.Setenv("LMARK_TASKS_DIR", "")

		for _, sceneID := range []string{"r-rain-window", "dusk-regatta"} {
			task, err := Load(sceneID)
			if err != nil {
				t.Fatalf("Load(%s): %v", sceneID, err)
			}
			mainBytes, err := task.ReadStarterFile("src/main.js")
			if err != nil {
				t.Fatalf("%s ReadStarterFile(src/main.js): %v", sceneID, err)
			}
			if !strings.Contains(string(mainBytes), "three") {
				t.Fatalf("%s starter src/main.js unexpected content", sceneID)
			}
			idxBytes, err := task.ReadStarterFile("index.html")
			if err != nil {
				t.Fatalf("%s ReadStarterFile(index.html): %v", sceneID, err)
			}
			if !strings.Contains(string(idxBytes), "src/main.js") {
				t.Fatalf("%s starter index.html missing src/main.js reference", sceneID)
			}
		}
	})

	// 2. Path traversal and invalid relative path refusal
	t.Run("rejects traversal and invalid paths", func(t *testing.T) {
		task, err := Load("r-rain-window")
		if err != nil {
			t.Fatalf("Load(r-rain-window): %v", err)
		}
		badPaths := []string{
			"",
			".",
			"..",
			"../etc/passwd",
			"src/../../etc/passwd",
			"/etc/passwd",
			`a\b`,
			"src/main.js\x00",
		}
		for _, p := range badPaths {
			if _, err := task.ReadStarterFile(p); err == nil {
				t.Fatalf("ReadStarterFile(%q) expected error, got nil", p)
			}
		}
	})

	// 3. Empty StarterDir returns os.ErrNotExist
	t.Run("empty StarterDir", func(t *testing.T) {
		task := Task{ID: "custom-task", StarterDir: ""}
		_, err := task.ReadStarterFile("src/main.js")
		if !os.IsNotExist(err) {
			t.Fatalf("expected os.ErrNotExist, got %v", err)
		}
	})

	// 4. Disk-backed starter files take precedence over embedded BuiltinFS
	t.Run("disk-backed starter", func(t *testing.T) {
		root := t.TempDir()
		taskDir := filepath.Join(root, "r-rain-window")
		starterDir := filepath.Join(root, "_custom-starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		wantMain := []byte("// disk starter main\n")
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), wantMain, 0o644); err != nil {
			t.Fatal(err)
		}
		// Write a sibling file outside starterDir to verify traversal refusal on disk too
		if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		task := Task{
			ID:         "r-rain-window",
			Dir:        taskDir,
			StarterDir: "../_custom-starter",
		}
		got, err := task.ReadStarterFile("src/main.js")
		if err != nil {
			t.Fatalf("disk ReadStarterFile(src/main.js): %v", err)
		}
		if !bytes.Equal(got, wantMain) {
			t.Fatalf("got %q, want %q", got, wantMain)
		}
		if _, err := task.ReadStarterFile("../secret.txt"); err == nil {
			t.Fatalf("expected error reading file outside disk starter dir")
		}
	})

	// 5. Rejects symlinks, symlinked directories, and oversized files in disk-backed starter
	t.Run("rejects symlinks and oversized starter files", func(t *testing.T) {
		root := t.TempDir()
		taskDir := filepath.Join(root, "r-rain-window")
		starterDir := filepath.Join(root, "_sym-starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(root, "outside.js")
		if err := os.WriteFile(outsideFile, []byte("outside secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(starterDir, "src", "main.js")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "huge.js"), make([]byte, maxStarterFileBytes+1), 0o644); err != nil {
			t.Fatal(err)
		}
		task := Task{
			ID:         "r-rain-window",
			Dir:        taskDir,
			StarterDir: "../_sym-starter",
		}
		if _, err := task.ReadStarterFile("src/main.js"); err == nil || os.IsNotExist(err) {
			t.Fatalf("expected explicit non-NotExist error for symlinked starter file, got %v", err)
		}
		if _, err := task.ReadStarterFile("huge.js"); err == nil || os.IsNotExist(err) {
			t.Fatalf("expected explicit non-NotExist error for oversized starter file, got %v", err)
		}
	})
}

func TestListStarterFiles(t *testing.T) {
	want := []string{
		"index.html",
		"package.json",
		"realism.json",
		"serve.mjs",
		"src/main.js",
		"src/realism/contract.js",
		"src/realism/prng.js",
		"src/realism/rail.js",
		"vite.config.js",
	}

	t.Run("disk-backed starter lists all active files excluding rail.json and package-lock.json", func(t *testing.T) {
		task, err := Load("r-rain-window")
		if err != nil {
			t.Fatalf("Load(r-rain-window): %v", err)
		}
		got, err := task.ListStarterFiles()
		if err != nil {
			t.Fatalf("ListStarterFiles: %v", err)
		}
		if len(got) != len(want) {
			t.Fatalf("ListStarterFiles = %v (len %d), want %v (len %d)", got, len(got), want, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ListStarterFiles[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("embedded starter lists identical active files", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		tmp := t.TempDir()
		if err := os.Chdir(tmp); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWD) }()
		t.Setenv("REALISM_BENCH_TASKS_DIR", "")
		t.Setenv("LMARK_TASKS_DIR", "")

		task, err := Load("r-rain-window")
		if err != nil {
			t.Fatalf("Load(r-rain-window): %v", err)
		}
		got, err := task.ListStarterFiles()
		if err != nil {
			t.Fatalf("embedded ListStarterFiles: %v", err)
		}
		if len(got) != len(want) {
			t.Fatalf("embedded ListStarterFiles = %v (len %d), want %v (len %d)", got, len(got), want, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("embedded ListStarterFiles[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	})

	t.Run("excludes .qwen runtime directory and root .env files", func(t *testing.T) {
		root := t.TempDir()
		starter := filepath.Join(root, "starter")
		for _, rel := range []string{
			"index.html",
			"src/main.js",
			".qwen/settings.json",
			".qwen/.env",
			".env",
			".env.local",
		} {
			full := filepath.Join(starter, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		task := Task{ID: "custom-qwen", Dir: root, StarterDir: "starter"}
		got, err := task.ListStarterFiles()
		if err != nil {
			t.Fatalf("ListStarterFiles: %v", err)
		}
		wantFiles := []string{"index.html", "src/main.js"}
		if len(got) != len(wantFiles) || got[0] != wantFiles[0] || got[1] != wantFiles[1] {
			t.Fatalf("ListStarterFiles = %v, want %v", got, wantFiles)
		}
	})
}

func TestReadBoundedRegularFileLeafInDir(t *testing.T) {
	dir := t.TempDir()

	// Portable starter reader MUST still reject backslashes on all platforms.
	if _, err := ReadBoundedRegularFileInDir(dir, `team\options.json`, 4096); err == nil {
		t.Fatal("ReadBoundedRegularFileInDir must continue to reject backslash in portable starter paths")
	}

	// Invalid leaf names must be rejected everywhere.
	for _, bad := range []string{"", ".", "..", "a/b", "bad\x00name"} {
		if _, err := ReadBoundedRegularFileLeafInDir(dir, bad, 4096); err == nil {
			t.Fatalf("ReadBoundedRegularFileLeafInDir(%q) unexpectedly succeeded", bad)
		}
	}

	if runtime.GOOS == "windows" {
		if _, err := ReadBoundedRegularFileLeafInDir(dir, `team\options.json`, 4096); err == nil {
			t.Fatal("ReadBoundedRegularFileLeafInDir must reject backslash on Windows")
		}
		return
	}

	// Legal Unix filename containing literal '\' must succeed via ReadBoundedRegularFileLeafInDir.
	leaf := `team\options.json`
	want := []byte(`{"ok":true}`)
	if err := os.WriteFile(filepath.Join(dir, leaf), want, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadBoundedRegularFileLeafInDir(dir, leaf, 4096)
	if err != nil {
		t.Fatalf("ReadBoundedRegularFileLeafInDir(%q): %v", leaf, err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %q, want %q", string(got), string(want))
	}

	// Size bound must still be enforced.
	if _, err := ReadBoundedRegularFileLeafInDir(dir, leaf, 4); err == nil {
		t.Fatal("expected size limit error")
	}

	// Leaf symlink must still be rejected.
	symLeaf := `sym\options.json`
	if err := os.Symlink(filepath.Join(dir, leaf), filepath.Join(dir, symLeaf)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBoundedRegularFileLeafInDir(dir, symLeaf, 4096); err == nil {
		t.Fatal("expected symlink rejection on ReadBoundedRegularFileLeafInDir")
	}
}

func TestFix26RejectSymlinkDiskStarterRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink starter root test")
	}

	realStarter := filepath.Join(t.TempDir(), "real-starter")
	if err := os.MkdirAll(filepath.Join(realStarter, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realStarter, "index.html"), []byte("<h1>starter</h1>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realStarter, "src", "main.js"), []byte("console.log('starter')\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	taskDir := t.TempDir()
	starterLink := filepath.Join(taskDir, "starter")
	if err := os.Symlink(realStarter, starterLink); err != nil {
		t.Fatal(err)
	}

	// Use an ID that also exists in BuiltinFS (r-rain-window) so any accidental fallback
	// to BuiltinFS instead of rejecting the symlinked disk starter root is caught immediately.
	task := Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter"}

	if dir, hasDisk, err := task.DiskStarterDir(); err == nil || hasDisk || dir != "" || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("DiskStarterDir(symlink root) = (%q, %v, %v), want explicit symlink error", dir, hasDisk, err)
	}

	workDir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := task.CopyStarter(workDir); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("CopyStarter(symlink root) = %v, want explicit symlink error (no BuiltinFS fallback)", err)
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("CopyStarter(symlink root) staged unexpected entries: %v", entries)
	}

	if files, err := task.ListStarterFiles(); err == nil || len(files) != 0 || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("ListStarterFiles(symlink root) = (%v, %v), want explicit symlink error", files, err)
	}

	if data, err := task.ReadStarterFile("src/main.js"); err == nil || len(data) != 0 || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("ReadStarterFile(symlink root) = (%q, %v), want explicit symlink error", string(data), err)
	}

	// Also verify a regular file at StarterDir is rejected consistently across all 4 methods.
	fileTaskDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fileTaskDir, "starter"), []byte("not-a-dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileTask := Task{ID: "r-rain-window", Dir: fileTaskDir, StarterDir: "starter"}
	if _, hasDisk, err := fileTask.DiskStarterDir(); err == nil || hasDisk {
		t.Fatalf("DiskStarterDir(regular file) = (hasDisk=%v, err=%v), want error", hasDisk, err)
	}
	if err := fileTask.CopyStarter(workDir); err == nil {
		t.Fatal("CopyStarter(regular file) = nil, want error")
	}
	if _, err := fileTask.ListStarterFiles(); err == nil {
		t.Fatal("ListStarterFiles(regular file) = nil, want error")
	}
	if _, err := fileTask.ReadStarterFile("src/main.js"); err == nil {
		t.Fatal("ReadStarterFile(regular file) = nil, want error")
	}
}

func TestFix59RootGitFileValidationAndStarterExclusion(t *testing.T) {
	t.Run("IsValidGitFileContent", func(t *testing.T) {
		exactMax := append([]byte("gitdir: /"), bytes.Repeat([]byte("a"), MaxGitFileBytes-len("gitdir: /"))...)
		overMax := append([]byte("gitdir: /"), bytes.Repeat([]byte("a"), MaxGitFileBytes-len("gitdir: /")+1)...)
		cases := []struct {
			name string
			data []byte
			want bool
		}{
			{name: "LF absolute", data: []byte("gitdir: /tmp/meta.git\n"), want: true},
			{name: "CRLF absolute", data: []byte("gitdir: /tmp/meta.git\r\n"), want: true},
			{name: "no newline relative", data: []byte("gitdir: ../meta.git"), want: true},
			{name: "nonexistent target", data: []byte("gitdir: /nonexistent/d15/tpl.git\n"), want: true},
			{name: "exact max bytes", data: exactMax, want: true},
			{name: "over max bytes", data: overMax, want: false},
			{name: "missing space", data: []byte("gitdir:/tmp/meta.git\n"), want: false},
			{name: "empty", data: []byte(""), want: false},
			{name: "empty target", data: []byte("gitdir: \n"), want: false},
			{name: "whitespace-only target", data: []byte("gitdir:   \t \r\n"), want: false},
			{name: "multiline LF", data: []byte("gitdir: /tmp/meta.git\nextra\n"), want: false},
			{name: "multiline CRLF", data: []byte("gitdir: /tmp/meta.git\r\nextra"), want: false},
			{name: "embedded NUL", data: []byte("gitdir: /tmp/meta\x00.git\n"), want: false},
			{name: "JSON payload", data: []byte("{\"frame\":2}\n"), want: false},
		}
		for _, tc := range cases {
			if got := IsValidGitFileContent(tc.data); got != tc.want {
				t.Fatalf("IsValidGitFileContent(%s) = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("IsRootGitMetadataFileInRoot", func(t *testing.T) {
		checkFile := func(t *testing.T, name string, content []byte, want bool) {
			t.Helper()
			dir := t.TempDir()
			full := filepath.Join(dir, name)
			if err := os.WriteFile(full, content, 0o644); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			st, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if got := IsRootGitMetadataFileInRoot(root, name, st); got != want {
				t.Fatalf("IsRootGitMetadataFileInRoot(%q) = %v, want %v", name, got, want)
			}
		}

		checkFile(t, ".git", []byte("gitdir: /nonexistent/d15/tpl.git\n"), true)
		checkFile(t, ".git", []byte("gitdir: /nonexistent/d15/tpl.git\r\n"), true)
		checkFile(t, ".git", []byte("gitdir: ../tpl.git"), true)
		checkFile(t, ".git", []byte("gitdir:/tmp/meta.git\n"), false)
		checkFile(t, ".git", []byte("gitdir: \n"), false)
		checkFile(t, ".git", []byte("gitdir: /tmp/meta.git\nextra\n"), false)
		checkFile(t, ".git", []byte("gitdir: /tmp/meta\x00.git\n"), false)
		checkFile(t, ".git", append([]byte("gitdir: /"), bytes.Repeat([]byte("a"), MaxGitFileBytes)...), false)
		checkFile(t, ".git", []byte("{\"frame\":2}\n"), false)
		checkFile(t, "not-git", []byte("gitdir: /tmp/meta.git\n"), false)

		if IsRootGitMetadataFileInRoot(nil, ".git", nil) {
			t.Fatal("nil root/stat must return false")
		}

		// Directory named .git -> false.
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		st, err := root.Lstat(".git")
		if err != nil {
			t.Fatal(err)
		}
		if IsRootGitMetadataFileInRoot(root, ".git", st) {
			t.Fatal("directory .git must return false from IsRootGitMetadataFileInRoot")
		}

		if runtime.GOOS != "windows" {
			// Symlink .git -> false without following target.
			symDir := t.TempDir()
			outside := filepath.Join(t.TempDir(), "real-gitfile")
			if err := os.WriteFile(outside, []byte("gitdir: /tmp/meta.git\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(symDir, ".git")); err != nil {
				t.Fatal(err)
			}
			symRoot, err := os.OpenRoot(symDir)
			if err != nil {
				t.Fatal(err)
			}
			defer symRoot.Close()
			symSt, err := symRoot.Lstat(".git")
			if err != nil {
				t.Fatal(err)
			}
			if IsRootGitMetadataFileInRoot(symRoot, ".git", symSt) {
				t.Fatal("symlink .git must return false")
			}

			// FIFO .git -> false without blocking.
			fifoDir := t.TempDir()
			fifoPath := filepath.Join(fifoDir, ".git")
			if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo %s: %v (%s)", fifoPath, err, string(out))
			}
			fifoRoot, err := os.OpenRoot(fifoDir)
			if err != nil {
				t.Fatal(err)
			}
			defer fifoRoot.Close()
			fifoSt, err := fifoRoot.Lstat(".git")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan bool, 1)
			go func() {
				done <- IsRootGitMetadataFileInRoot(fifoRoot, ".git", fifoSt)
			}()
			select {
			case got := <-done:
				if got {
					t.Fatal("FIFO .git must return false")
				}
			case <-hangtest.TimedOut():
				hangtest.Fatalf(t, "IsRootGitMetadataFileInRoot blocked on FIFO .git")
			}
		}
	})

	makeStarter := func(t *testing.T) (string, Task) {
		t.Helper()
		taskDir := t.TempDir()
		starterDir := filepath.Join(taskDir, "starter")
		if err := os.MkdirAll(filepath.Join(starterDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "src", "main.js"), []byte("export const starter = true;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return starterDir, Task{ID: "r-fix59-disk-tpl", Dir: taskDir, StarterDir: "starter"}
	}

	assertExcludedInListAndCopy := func(t *testing.T, label string, task Task) {
		t.Helper()
		got, err := task.ListStarterFiles()
		if err != nil {
			t.Fatalf("%s ListStarterFiles: %v", label, err)
		}
		want := []string{"index.html", "src/main.js"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("%s ListStarterFiles = %v, want %v", label, got, want)
		}
		dst := filepath.Join(t.TempDir(), "staged")
		if err := task.CopyStarter(dst); err != nil {
			t.Fatalf("%s CopyStarter: %v", label, err)
		}
		if _, err := os.Lstat(filepath.Join(dst, ".git")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s CopyStarter unexpectedly staged .git (lstat err=%v)", label, err)
		}
		if _, err := os.Stat(filepath.Join(dst, "src", "main.js")); err != nil {
			t.Fatalf("%s CopyStarter missing src/main.js: %v", label, err)
		}
	}

	t.Run("disk starter with nonexistent-target gitfile excludes .git in ListStarterFiles and CopyStarter", func(t *testing.T) {
		starterDir, task := makeStarter(t)
		if err := os.WriteFile(filepath.Join(starterDir, ".git"), []byte("gitdir: /nonexistent/d15/tpl.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertExcludedInListAndCopy(t, "nonexistent-target gitfile", task)
	})

	if gitPath, gerr := exec.LookPath("git"); gerr == nil {
		t.Run("disk starter with real git init --separate-git-dir excludes .git in ListStarterFiles and CopyStarter", func(t *testing.T) {
			starterDir, task := makeStarter(t)
			sepMeta := filepath.Join(t.TempDir(), "tpl.git")
			if out, err := exec.Command(gitPath, "init", "--separate-git-dir", sepMeta, starterDir).CombinedOutput(); err != nil {
				t.Fatalf("git init --separate-git-dir: %v (%s)", err, string(out))
			}
			assertExcludedInListAndCopy(t, "separate-git-dir", task)
		})

		t.Run("disk starter with real linked git worktree excludes .git in ListStarterFiles and CopyStarter", func(t *testing.T) {
			mainRepo, _ := makeStarter(t)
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

			taskDir := t.TempDir()
			starterWT := filepath.Join(taskDir, "starter")
			runGit(mainRepo, "worktree", "add", "-b", "tpl-wt", starterWT)
			task := Task{ID: "r-fix59-wt-tpl", Dir: taskDir, StarterDir: "starter"}
			assertExcludedInListAndCopy(t, "linked worktree", task)
		})
	}

	t.Run("disk starter with malformed root .git or nested sub/.git is NOT skipped", func(t *testing.T) {
		starterDir, task := makeStarter(t)
		if err := os.WriteFile(filepath.Join(starterDir, ".git"), []byte("{\"frame\":2}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(starterDir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starterDir, "sub", ".git"), []byte("gitdir: /nonexistent/d15/sub.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := task.ListStarterFiles()
		if err != nil {
			t.Fatalf("ListStarterFiles: %v", err)
		}
		want := []string{".git", "index.html", "src/main.js", "sub/.git"}
		if len(got) != len(want) {
			t.Fatalf("ListStarterFiles = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ListStarterFiles[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
			}
		}
		dst := filepath.Join(t.TempDir(), "staged")
		if err := task.CopyStarter(dst); err != nil {
			t.Fatalf("CopyStarter: %v", err)
		}
		for _, rel := range []string{".git", "sub/.git"} {
			if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(rel))); err != nil {
				t.Fatalf("CopyStarter unexpectedly skipped %s: %v", rel, err)
			}
		}
	})
}
