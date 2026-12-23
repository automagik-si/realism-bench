//go:build unix

package scenefile

import (
	"errors"
	"os"
	"path/filepath"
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
		os.Symlink("/dev/zero", at("device")),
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
	// It says that it is empty.
	if raw, err := Read("/proc/self/status", 10); err == nil || len(raw) > 0 {
		t.Errorf("a file that grows: %q, %v", raw, err)
	}
}
