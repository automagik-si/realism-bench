//go:build unix

package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/metrics"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
)

// inChild runs one job of TestBoundedReadsChild in a process that cannot take much memory or time, whatever the
// code under test does. An evaluator without limits once used up the memory of a whole machine here.
func inChild(t *testing.T, job, dir string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBoundedReadsChild$", "-test.v")
	cmd.Env = append(os.Environ(), "RB_BOUNDED_JOB="+job, "RB_BOUNDED_DIR="+dir)
	setProcessGroup(cmd) // a program that the job started must not stay behind
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal("it never ends")
	}
	_, result, ok := strings.Cut(string(out), "RESULT ")
	if err != nil || !ok {
		t.Fatalf("%v: %.2000s", err, out)
	}
	result, _, _ = strings.Cut(result, "\n")
	return result
}

func TestBoundedReadsChild(t *testing.T) {
	job, dir := os.Getenv("RB_BOUNDED_JOB"), os.Getenv("RB_BOUNDED_DIR")
	if job == "" {
		t.Skip("only for inChild")
	}
	const most = 2 << 30
	// The race detector reserves terabytes of addresses, so there only the watch below counts.
	var pages uint64
	if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
		if _, err := fmt.Sscan(string(raw), &pages); err == nil && pages*uint64(os.Getpagesize()) < 8<<30 {
			var limit syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_AS, &limit); err != nil {
				t.Fatal(err)
			}
			wanted := pages*uint64(os.Getpagesize()) + 2*most
			limit.Cur, limit.Max = min(limit.Cur, wanted), min(limit.Max, wanted) // never above what we were given
			if err := syscall.Setrlimit(syscall.RLIMIT_AS, &limit); err != nil {
				t.Fatal(err)
			}
		}
	}
	go func() {
		used := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
		for ; ; time.Sleep(2 * time.Millisecond) {
			if metrics.Read(used); used[0].Value.Uint64() > most {
				fmt.Println("it takes more and more memory")
				os.Exit(3)
			}
		}
	}()
	switch job {
	case "audit", "audit up to 1 MB":
		if job != "audit" {
			scenefile.MaxTotalBytes = 1 << 20
		}
		raw, _ := json.Marshal(AuditScene(dir, DefaultPolicy()))
		fmt.Printf("RESULT %s\n", raw)
	case "output":
		code, out := runShell(t.Context(), dir, "head -c 3000000000 /dev/zero; echo; echo the end", time.Minute, nil)
		fmt.Printf("RESULT %d %s\n", code, tailLine(out))
	case "film", "film in two parts":
		parts := [][2]float64{{0, 5}}
		if job != "film" {
			parts = [][2]float64{{0, 2}, {2, 5}}
		}
		fmt.Printf("RESULT %q\n", cutArenaSegments(t.Context(), filepath.Join(dir, "film"), dir, parts, 5, DefaultPolicy()))
	}
}

func TestSceneFilesWithoutEnd(t *testing.T) {
	kinds := map[string]struct {
		make func(path string) error
		want string
	}{
		"a device": {func(p string) error { return os.Symlink("/dev/zero", p) }, "it is not a regular file"},
		"a pipe":   {func(p string) error { return syscall.Mkfifo(p, 0o644) }, "it is not a regular file"},
		"a socket": {func(p string) error { // a long path is no address
			dir, err := os.MkdirTemp("/tmp", "rb")
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			l, err := net.Listen("unix", filepath.Join(dir, "s"))
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = l.Close() })
			return os.Symlink(filepath.Join(dir, "s"), p)
		}, "it is not a regular file"},
		"a huge file": {func(p string) error { return errors.Join(os.WriteFile(p, nil, 0o644), os.Truncate(p, 64<<20+1)) }, "it is larger than 64 MB"},
	}
	for _, name := range []string{"package.json", "package-lock.json", "src/x.js", "serve.mjs", "dist/x.js", "dist/x.html"} {
		for kind, k := range kinds {
			t.Run(kind+" as "+name, func(t *testing.T) {
				dir := honestScene(t)
				path := filepath.Join(dir, filepath.FromSlash(name))
				_ = os.Remove(path)
				if err := k.make(path); err != nil {
					t.Fatal(err)
				}
				var res AuditResult
				if err := json.Unmarshal([]byte(inChild(t, "audit", dir)), &res); err != nil {
					t.Fatal(err)
				}
				got := slices.Concat(res.DepViolations, res.ZeroAssetViolations)
				if want := name + " cannot be checked: " + k.want; len(got) != 1 || got[0] != want || res.ZeroAssetOK {
					t.Errorf("got %q, want %q", got, want)
				}
			})
		}
	}
	t.Run("a device that only the hash of dist reads", func(t *testing.T) {
		dir := honestScene(t)
		if err := os.Symlink("/dev/zero", filepath.Join(dir, "dist", "x.bin")); err != nil {
			t.Fatal(err)
		}
		if got := inChild(t, "audit", dir); !strings.Contains(got, "disallowed file type in dist/: x.bin") || !strings.Contains(got, `"BuildSHA256":""`) {
			t.Error(got)
		}
	})
	t.Run("output", func(t *testing.T) {
		if got := inChild(t, "output", t.TempDir()); got != "0 the end" {
			t.Error(got)
		}
	})
	t.Run("a film", func(t *testing.T) {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("needs ffmpeg")
		}
		film := func(p string) error {
			return exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x240:rate=30:duration=5", "-pix_fmt", "yuv420p", "-f", "mp4", p).Run()
		}
		sized := func(size int64) func(string) error {
			return func(p string) error { return errors.Join(os.WriteFile(p, nil, 0o644), os.Truncate(p, size)) }
		}
		for _, tc := range []struct {
			name       string
			make       func(path string) error
			whole, two string
		}{
			{"a film", film, `["segments/seg_0.mp4"]`, `["segments/seg_0.mp4" "segments/seg_1.mp4"]`},
			{"a large film", sized(100 << 20), `["segments/seg_0.mp4"]`, "[]"}, // it has no pictures to cut
			{"a film above the limit", sized(maxFilmBytes + 1), "[]", "[]"},
			{"a device", kinds["a device"].make, "[]", "[]"},
			{"a pipe", kinds["a pipe"].make, "[]", "[]"},
		} {
			dir := t.TempDir()
			path := filepath.Join(dir, "film")
			if err := tc.make(path); err != nil {
				t.Fatal(tc.name, err)
			}
			if got := inChild(t, "film", dir); got != tc.whole {
				t.Errorf("%s as a whole: got %s, want %s", tc.name, got, tc.whole)
			} else if got != "[]" {
				from, _ := os.ReadFile(path)
				if to, err := os.ReadFile(filepath.Join(dir, "seg_0.mp4")); err != nil || !slices.Equal(from, to) {
					t.Errorf("%s: the copy differs: %v", tc.name, err)
				}
			}
			if got := inChild(t, "film in two parts", dir); got != tc.two {
				t.Errorf("%s in two parts: got %s, want %s", tc.name, got, tc.two)
			}
		}
	})
	t.Run("a copy that fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "film")
		if err := os.WriteFile(path, []byte("film"), 0o644); err != nil {
			t.Fatal(err)
		}
		stopped, stop := context.WithCancel(t.Context())
		stop()
		for name, tc := range map[string]struct {
			ctx  context.Context
			size int64
		}{"stopped": {stopped, 4}, "a film that got shorter": {t.Context(), 5}} {
			film, _, err := scenefile.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			err = copyFilm(tc.ctx, film, tc.size, path+".copy")
			_ = film.Close()
			if _, serr := os.Stat(path + ".copy"); err == nil || !errors.Is(serr, os.ErrNotExist) {
				t.Errorf("%s: %v, and the copy: %v", name, err, serr)
			}
		}
	})
}

func TestSceneFilesTogether(t *testing.T) {
	pol := DefaultPolicy()
	t.Run("bytes", func(t *testing.T) {
		dir := honestScene(t)
		for i := range 9 { // the hash of dist/ alone is above the smaller limit too
			path := filepath.Join(dir, []string{"src", "dist", "dist"}[i%3], fmt.Sprintf("x%d.js", i))
			if err := errors.Join(os.WriteFile(path, nil, 0o644), os.Truncate(path, 240<<10)); err != nil {
				t.Fatal(err)
			}
		}
		if got := inChild(t, "audit", dir); !strings.Contains(got, `"ZeroAssetOK":true`) {
			t.Errorf("below the limit: %s", got)
		}
		const want = "the scene cannot be checked: it has more than 20000 files or 1 MB"
		if got := inChild(t, "audit up to 1 MB", dir); strings.Count(got, want) != 1 || !strings.Contains(got, `"BuildSHA256":""`) {
			t.Error(got)
		}
	})
	t.Run("bytes of the last file", func(t *testing.T) {
		dir := honestScene(t)
		if err := os.Truncate(filepath.Join(dir, "dist", "index.js"), 1<<20); err != nil {
			t.Fatal(err)
		}
		if got := inChild(t, "audit up to 1 MB", dir); strings.Count(got, "it has more than 20000 files or 1 MB") != 1 {
			t.Error(got)
		}
	})
	t.Run("files", func(t *testing.T) {
		dir := honestScene(t)
		for i := range scenefile.MaxFiles {
			if err := os.WriteFile(filepath.Join(dir, "src", fmt.Sprint(i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := AuditScene(dir, pol).ZeroAssetViolations; !slices.Equal(got, []string{"the scene cannot be checked: it has more than 20000 files or 256 MB"}) {
			t.Error(got)
		}
	})
	t.Run("links as before", func(t *testing.T) {
		dir := honestScene(t)
		for link, to := range map[string]string{"src/link.js": "main.js", "src/nothing.js": "none.js", "src/folder.js": ".", "dist/link.js": "index.js"} {
			if err := os.Symlink(to, filepath.Join(dir, filepath.FromSlash(link))); err != nil {
				t.Fatal(err)
			}
		}
		one := AuditScene(dir, pol)
		if !one.ZeroAssetOK || one.BuildSHA256 == "" || one.FirstPartySourceBytes != 2*len("import 'three';") {
			t.Errorf("%+v", one)
		}
		if err := os.WriteFile(filepath.Join(dir, "src", "main.js"), []byte("import 'other';"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := AuditScene(dir, pol).ImportViolations; len(got) != 2 {
			t.Errorf("a link to a file must be read: %q", got)
		}
	})
}

// honestScene has nothing that the audit complains about.
func honestScene(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"package.json":      `{"dependencies":{"three":"0.187.0"}}`,
		"package-lock.json": `{"packages":{"node_modules/three":{"version":"0.187.0","integrity":"sha512-x"}}}`,
		"src/main.js":       "import 'three';",
		"dist/index.js":     "0",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
