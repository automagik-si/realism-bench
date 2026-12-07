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

func TestFix10QwenOverridesLegalUnixBackslashFilename(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_AUTH_TYPE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"QWEN_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("QWEN_CODE_SYSTEM_SETTINGS_PATH with team\\options.json and derived system-defaults.json", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		sysDir := t.TempDir()
		workDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		bsPath := filepath.Join(sysDir, `team\options.json`)
		if err := os.WriteFile(bsPath, []byte(`{"modelProviders":{"openai":[{"id":"m-bs","baseUrl":"http://127.0.0.1:8191/v1"}]},"model":{"name":"m-bs"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", bsPath)

		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-bs" || base != "http://127.0.0.1:8191/v1" {
			t.Fatalf("system settings team\\options.json got (%q, %q, %v), want (m-bs, http://127.0.0.1:8191/v1, true)", mid, base, ok)
		}

		// Derived system-defaults.json sibling next to team\options.json.
		if err := os.WriteFile(bsPath, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sysDir, "system-defaults.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-bs-def","baseUrl":"http://127.0.0.1:8192/v1"}]},"model":{"name":"m-bs-def"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, mid, base, ok = ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-bs-def" || base != "http://127.0.0.1:8192/v1" {
			t.Fatalf("derived defaults next to team\\options.json got (%q, %q, %v), want (m-bs-def, http://127.0.0.1:8192/v1, true)", mid, base, ok)
		}
	})

	t.Run("QWEN_CODE_SYSTEM_DEFAULTS_PATH with team\\options.json", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		sysDir := t.TempDir()
		workDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		bsDefPath := filepath.Join(sysDir, `team\options.json`)
		if err := os.WriteFile(bsDefPath, []byte(`{"modelProviders":{"openai":[{"id":"m-def-bs","baseUrl":"http://127.0.0.1:8193/v1"}]},"model":{"name":"m-def-bs"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(t.TempDir(), "missing.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", bsDefPath)

		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-def-bs" || base != "http://127.0.0.1:8193/v1" {
			t.Fatalf("system defaults team\\options.json got (%q, %q, %v), want (m-def-bs, http://127.0.0.1:8193/v1, true)", mid, base, ok)
		}
	})

	t.Run("QWEN_CODE_TRUSTED_FOLDERS_PATH with team\\options.json", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		qwenHome := filepath.Join(home, ".qwen")
		workDir := t.TempDir()
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}},"modelProviders":{"openai":[{"id":"m-tr-bs","baseUrl":"https://remote.example/v1"}]},"model":{"name":"m-tr-bs"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-tr-bs","baseUrl":"http://127.0.0.1:8194/v1"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		bsTrustPath := filepath.Join(t.TempDir(), `team\options.json`)
		if err := os.WriteFile(bsTrustPath, []byte(`{"`+workDir+`":"TRUST_FOLDER"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(t.TempDir(), "missing.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(t.TempDir(), "missing-def.json"))
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", bsTrustPath)

		_, mid, base, ok := ResolveQwenActiveEndpointWithCWD("", workDir)
		if !ok || mid != "m-tr-bs" || base != "http://127.0.0.1:8194/v1" {
			t.Fatalf("trust file team\\options.json got (%q, %q, %v), want (m-tr-bs, http://127.0.0.1:8194/v1, true)", mid, base, ok)
		}
	})

	t.Run("FIFO and leaf symlink at team\\options.json are still rejected without blocking", func(t *testing.T) {
		clearEnv(t)
		qwenHome := t.TempDir()
		sysDir := t.TempDir()
		fifoPath := filepath.Join(sysDir, `team\fifo.json`)
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		t.Setenv("QWEN_HOME", qwenHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", fifoPath)
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "missing.json"))

		errCh := make(chan error, 1)
		go func() {
			_, err := LoadEffectiveQwenSettings("")
			errCh <- err
		}()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected error reading FIFO at team\\fifo.json")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("LoadEffectiveQwenSettings blocked on FIFO at team\\fifo.json")
		}

		realFile := filepath.Join(t.TempDir(), "real.json")
		if err := os.WriteFile(realFile, []byte(`{"model":{"name":"bad"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(sysDir, `team\sym.json`)
		if err := os.Symlink(realFile, symPath); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", symPath)
		if _, err := LoadEffectiveQwenSettings(""); err == nil {
			t.Fatal("expected error rejecting symlink at team\\sym.json")
		}
	})
}

func TestFix15WorkspaceConfigDiscovery(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("Finding 2: discovers Qwen credential caches in .qwen and workspace-relative QWEN_HOME only", func(t *testing.T) {
		clearEnv(t)
		home := t.TempDir()
		workDir := t.TempDir()
		relQwen := filepath.Join(workDir, ".qwen-ws")
		if err := os.MkdirAll(relQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(relQwen, "oauth_creds.json.tmp.1"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		paths, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigRelPaths: %v", err)
		}
		has := map[string]bool{}
		for _, p := range paths {
			has[p] = true
		}
		for _, want := range []string{
			".qwen/oauth_creds.json",
			".qwen/mcp-oauth-tokens.json",
			".qwen/subscription_credentials.json",
			".qwen/google_accounts.json",
			".qwen-ws/oauth_creds.json",
			".qwen-ws/oauth_creds.lock",
			".qwen-ws/oauth_creds.json.tmp.1",
			".qwen-ws/mcp-oauth-tokens.json",
			".qwen-ws/subscription_credentials.json",
			".qwen-ws/google_accounts.json",
		} {
			if !has[want] {
				t.Fatalf("expected %q in discovered paths, got %v", want, paths)
			}
		}
	})

	t.Run("Finding 3: preserves exact whitespace in literal filenames", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "opts.json ")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", " ")

		paths, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigRelPaths: %v", err)
		}
		has := map[string]bool{}
		for _, p := range paths {
			has[p] = true
		}
		if !has["opts.json "] || !has[" "] {
			t.Fatalf("expected literal \"opts.json \" and \" \" in paths, got %v", paths)
		}
		if has["opts.json"] {
			t.Fatalf("unrelated \"opts.json\" must not be selected when setting is \"opts.json \": %v", paths)
		}
	})

	t.Run("Finding 4: missing intermediate dir before .. never collapses onto existing workspace files", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "scene.json"), []byte(`{"keep":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export const keep = 1;\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "missingdir/../scene.json")
		t.Setenv("QWEN_HOME", "missingdir/../src")

		paths, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigRelPaths: %v", err)
		}
		for _, p := range paths {
			if p == "scene.json" || p == "src/main.js" || p == "src/settings.json" || p == "src/.env" {
				t.Fatalf("missing intermediate dir collapsed onto real workspace path %q: %v", p, paths)
			}
		}
	})

	t.Run("Finding 6: chmod 0111 alternate Qwen home propagates discovery error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses POSIX directory permission checks")
		}
		clearEnv(t)
		workDir := t.TempDir()
		altHome := filepath.Join(workDir, ".qwen-ws")
		if err := os.MkdirAll(altHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(altHome, ".env.secret"), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(altHome, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(altHome, 0o700) })

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		if _, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workDir); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigRelPaths on chmod 0111 .qwen-ws = nil error, want non-nil error")
		}
	})
}
