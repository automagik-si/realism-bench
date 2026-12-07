//go:build unix

package tasks

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

	// FIFO must fail immediately without blocking (<500ms).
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
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ReadBoundedRegularFileInRoot blocked on FIFO")
	}
}
