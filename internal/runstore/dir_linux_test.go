//go:build linux

package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPublishStagedRunDirFailsClosedWhenRenameat2Unsupported(t *testing.T) {
	cases := []struct {
		name  string
		errno unix.Errno
	}{
		{name: "EOPNOTSUPP", errno: unix.EOPNOTSUPP},
		{name: "ENOSYS", errno: unix.ENOSYS},
		{name: "EINVAL", errno: unix.EINVAL},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_, stageDir, finalDir, err := st.ReserveStagingRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
			if err != nil {
				t.Fatal(err)
			}
			stagedFile := filepath.Join(stageDir, "staged.txt")
			if err := os.WriteFile(stagedFile, []byte("staged-payload"), 0o644); err != nil {
				t.Fatal(err)
			}

			orig := linuxRenameat2
			t.Cleanup(func() { linuxRenameat2 = orig })
			linuxRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
				return tc.errno
			}

			err = st.PublishStagedRunDir(stageDir, finalDir)
			if !errors.Is(err, tc.errno) {
				t.Fatalf("PublishStagedRunDir error = %v, want errors.Is(_, %v)", err, tc.errno)
			}
			assertPathMissing(t, finalDir)

			fi, err := os.Lstat(stageDir)
			if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
				t.Fatalf("staged dir after failed publish: fi=%v err=%v, want dir mode 0700", fi, err)
			}
			got, err := os.ReadFile(stagedFile)
			if err != nil || string(got) != "staged-payload" {
				t.Fatalf("staged file corrupted or missing: got=%q err=%v", string(got), err)
			}
		})
	}
}

func TestPublishStagedRunDirRefusesConcurrentEmptyDestination(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, stageDir, finalDir, err := st.ReserveStagingRunDir("r-rain-window", "omp", "Qwen/Qwen4-35B-A3B")
	if err != nil {
		t.Fatal(err)
	}
	stagedFile := filepath.Join(stageDir, "staged.txt")
	if err := os.WriteFile(stagedFile, []byte("staged-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		called   bool
		gotFlags uint
		mkdirErr error
	)
	orig := linuxRenameat2
	t.Cleanup(func() { linuxRenameat2 = orig })
	linuxRenameat2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		called = true
		gotFlags = flags
		// Simulate a concurrent actor creating an empty directory at finalDir after
		// PublishStagedRunDir's entryExists pre-check has already passed.
		if err := os.Mkdir(finalDir, 0o755); err != nil {
			mkdirErr = err
			return err
		}
		return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags)
	}

	err = st.PublishStagedRunDir(stageDir, finalDir)
	if mkdirErr != nil {
		t.Fatalf("failed to inject concurrent empty destination: %v", mkdirErr)
	}
	if !called {
		t.Fatal("linuxRenameat2 stub was not invoked")
	}
	if gotFlags != unix.RENAME_NOREPLACE {
		t.Fatalf("linuxRenameat2 flags = %#x, want RENAME_NOREPLACE (%#x)", gotFlags, unix.RENAME_NOREPLACE)
	}
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("PublishStagedRunDir error = %v, want errors.Is(_, os.ErrExist)", err)
	}

	fi, err := os.Lstat(finalDir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("finalDir should remain an existing directory: fi=%v err=%v", fi, err)
	}
	assertDirEmpty(t, finalDir)
	assertPathMissing(t, filepath.Join(finalDir, "staged.txt"))

	sfi, err := os.Lstat(stageDir)
	if err != nil || !sfi.IsDir() || sfi.Mode().Perm() != 0o700 {
		t.Fatalf("staged dir after TOCTOU collision: fi=%v err=%v, want dir mode 0700", sfi, err)
	}
	got, err := os.ReadFile(stagedFile)
	if err != nil || string(got) != "staged-payload" {
		t.Fatalf("staged file corrupted or missing: got=%q err=%v", string(got), err)
	}
}
