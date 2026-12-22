//go:build unix

package tasks

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

func TestOpenAndReadRegularFileNonBlockInRootUnix(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(sub, "data.txt")
	if err := os.WriteFile(regPath, []byte("hello-root"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(sub, "hardlink.txt")
	if err := os.Link(regPath, linkPath); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(sub, "sym.txt")
	if err := os.Symlink("data.txt", symPath); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(sub, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Regular file with single link returns nlink == 1.
	singlePath := filepath.Join(sub, "single.txt")
	if err := os.WriteFile(singlePath, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	sf, sinfo, snlink, err := OpenRegularFileNonBlockInRoot(root, "sub/single.txt")
	if err != nil {
		t.Fatalf("OpenRegularFileNonBlockInRoot(sub/single.txt): %v", err)
	}
	if sinfo.Size() != 3 || snlink != 1 {
		_ = sf.Close()
		t.Fatalf("single.txt got (size=%d, nlink=%d), want (3, 1)", sinfo.Size(), snlink)
	}
	// Verify Unix fstat reports nlink == 0 once the directory entry is unlinked while open.
	if err := os.Remove(singlePath); err != nil {
		_ = sf.Close()
		t.Fatal(err)
	}
	var unlinkedSt unix.Stat_t
	if err := fstatNoIntr(int(sf.Fd()), &unlinkedSt); err != nil {
		_ = sf.Close()
		t.Fatalf("fstat unlinked fd: %v", err)
	}
	_ = sf.Close()
	if uint64(unlinkedSt.Nlink) != 0 {
		t.Fatalf("unlinked fd nlink = %d, want 0", unlinkedSt.Nlink)
	}

	// Regular file with hardlink returns nlink == 2.
	f, info, nlink, err := OpenRegularFileNonBlockInRoot(root, "sub/data.txt")
	if err != nil {
		t.Fatalf("OpenRegularFileNonBlockInRoot(sub/data.txt): %v", err)
	}
	_ = f.Close()
	if info.Size() != int64(len("hello-root")) || nlink != 2 {
		t.Fatalf("got (size=%d, nlink=%d), want (10, 2)", info.Size(), nlink)
	}

	// ReadBoundedRegularFileInRoot reads bounded bytes and enforces limit.
	got, err := ReadBoundedRegularFileInRoot(root, "sub/data.txt", 64)
	if err != nil || string(got) != "hello-root" {
		t.Fatalf("ReadBoundedRegularFileInRoot = (%q, %v), want (hello-root, nil)", string(got), err)
	}
	if _, err := ReadBoundedRegularFileInRoot(root, "sub/data.txt", 4); err == nil {
		t.Fatal("ReadBoundedRegularFileInRoot(maxBytes=4) = nil error, want size limit error")
	}

	// Symlink must be refused.
	if f, _, _, err := OpenRegularFileNonBlockInRoot(root, "sub/sym.txt"); err == nil {
		_ = f.Close()
		t.Fatal("OpenRegularFileNonBlockInRoot(sub/sym.txt) = nil error, want symlink refusal")
	}

	// FIFO must fail without blocking.
	done := make(chan error, 1)
	go func() {
		_, err := ReadBoundedRegularFileInRoot(root, "sub/pipe.fifo", 64)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ReadBoundedRegularFileInRoot(sub/pipe.fifo) = nil error, want non-regular error")
		}
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "ReadBoundedRegularFileInRoot blocked on FIFO")
	}
}

func TestCopyDiskTreeRejectsFIFOAndSymlinkNonBlocking(t *testing.T) {
	t.Run("normal disk tree copies regular files and skips node_modules dist and .git", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "ws")
		for rel, body := range map[string]string{
			"index.html":        "<h1>ok</h1>\n",
			"sub/app.js":        "console.log(1)\n",
			"node_modules/a.js": "skip\n",
			"dist/bundle.js":    "skip\n",
			".git/config":       "skip\n",
		} {
			p := filepath.Join(src, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := copyDiskTree(src, dst); err != nil {
			t.Fatalf("copyDiskTree(valid): %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "sub", "app.js"))
		if err != nil || string(got) != "console.log(1)\n" {
			t.Fatalf("copied sub/app.js = (%q, %v), want console.log(1)", string(got), err)
		}
		for _, skipped := range []string{"node_modules", "dist", ".git"} {
			if _, err := os.Lstat(filepath.Join(dst, skipped)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be skipped, lstat err=%v", skipped, err)
			}
		}
	})

	t.Run("FIFO in disk starter fails promptly without blocking", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "ws")
		if err := os.MkdirAll(filepath.Join(src, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(src, ".qwen", "settings.json"), 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- copyDiskTree(src, dst)
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("copyDiskTree(FIFO) = nil error, want non-regular refusal")
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "copyDiskTree blocked on FIFO in disk starter")
		}
	})

	t.Run("symlink in disk starter is refused", func(t *testing.T) {
		src := t.TempDir()
		dst := filepath.Join(t.TempDir(), "ws")
		outside := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(src, "leak.txt")); err != nil {
			t.Fatal(err)
		}
		if err := copyDiskTree(src, dst); err == nil {
			t.Fatal("copyDiskTree(symlink) = nil error, want symlink refusal")
		}
	})
}
