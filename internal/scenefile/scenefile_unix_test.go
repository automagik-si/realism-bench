//go:build unix

package scenefile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

func TestRead(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, err := range []error{
		os.WriteFile(at("file"), []byte("1234"), 0o644),
		os.WriteFile(at("large"), []byte("12345"), 0o644),
		os.Symlink("file", at("link")),
		os.Symlink("none", at("dangling")),
		os.Symlink(os.DevNull, at("device")), // one with an end, in case the check is ever missing
		syscall.Mkfifo(at("pipe"), 0o644),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, want string
		refused    bool
		err        error
	}{
		{name: "file", want: "1234"},
		{name: "link", want: "1234"},
		{name: "large", refused: true},
		{name: "device", refused: true},
		{name: "pipe", refused: true},
		{name: "dangling", err: os.ErrNotExist},
		{name: ".", err: syscall.EISDIR},
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			raw, err := Read(at(tc.name), 4)
			if string(raw) != tc.want || errors.Is(err, ErrRefused) != tc.refused || tc.err != nil && !errors.Is(err, tc.err) || err == nil != (tc.want != "") {
				t.Errorf("%s: %q, %v", tc.name, raw, err)
			}
		}()
		select {
		case <-done:
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "%s blocks", tc.name)
		}
	}
	if runtime.GOOS == "linux" { // it says that it is empty, as a file does that grows
		if raw, err := Read("/proc/self/status", 10); !errors.Is(err, ErrRefused) || err.Error() != "it is larger than 10 bytes" || len(raw) > 0 {
			t.Errorf("a file that grows: %q, %v", raw, err)
		}
	}
}

func TestCountLinesHasLimits(t *testing.T) {
	exts := map[string]bool{".js": true}
	t.Run("bytes", func(t *testing.T) {
		old := MaxTotalBytes
		MaxTotalBytes = 6
		t.Cleanup(func() { MaxTotalBytes = old })
		dir := t.TempDir()
		for _, name := range []string{"a.js", "b.js", "c.js", "d.txt", "skipped/e.js"} {
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("1\n2\n"), 0o644)); err != nil {
				t.Fatal(err)
			}
		}
		if files, lines := CountLines(dir, exts, "skipped"); files != 2 || lines != 4 {
			t.Errorf("above the limit: %d files with %d lines", files, lines)
		}
		MaxTotalBytes = old
		if files, lines := CountLines(dir, exts, "skipped"); files != 3 || lines != 6 {
			t.Errorf("below the limit: %d files with %d lines", files, lines)
		}
	})
	t.Run("files", func(t *testing.T) {
		dir := t.TempDir()
		for i := range MaxFiles + 5 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.js", i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if files, _ := CountLines(dir, exts); files != MaxFiles {
			t.Errorf("%d files", files)
		}
	})
}
