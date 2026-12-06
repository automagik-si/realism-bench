//go:build unix

package harness

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadQwenSettingsWithCWDRejectsFIFOWithoutBlocking(t *testing.T) {
	qwenHome := t.TempDir()
	sysDir := t.TempDir()
	t.Setenv("QWEN_HOME", qwenHome)
	t.Setenv("QWEN_RUNTIME_DIR", "")
	t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
	t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

	fifoPath := filepath.Join(qwenHome, "settings.json")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifoPath, err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := ReadQwenSettingsWithCWD("")
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected non-nil error reading FIFO settings.json")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadQwenSettingsWithCWD blocked on FIFO at settings.json")
	}
}

func TestReadQwenSystemSettingsRejectsFIFOAndSymlinkWithoutBlocking(t *testing.T) {
	t.Run("FIFO at QWEN_CODE_SYSTEM_SETTINGS_PATH", func(t *testing.T) {
		qwenHome := t.TempDir()
		sysDir := t.TempDir()
		fifoPath := filepath.Join(sysDir, "settings.json")
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", fifoPath)
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

		errCh := make(chan error, 1)
		go func() {
			_, err := LoadEffectiveQwenSettings("")
			errCh <- err
		}()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected non-nil error reading FIFO system settings")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("LoadEffectiveQwenSettings blocked on FIFO system settings")
		}
	})

	t.Run("symlink at QWEN_CODE_SYSTEM_DEFAULTS_PATH", func(t *testing.T) {
		qwenHome := t.TempDir()
		sysDir := t.TempDir()
		realTarget := filepath.Join(t.TempDir(), "real.json")
		if err := os.WriteFile(realTarget, []byte(`{"model":{"name":"bad"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(sysDir, "system-defaults.json")
		if err := os.Symlink(realTarget, symPath); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", symPath)

		if _, err := LoadEffectiveQwenSettings(""); err == nil {
			t.Fatal("expected error rejecting symlink system-defaults.json")
		}
	})
}
