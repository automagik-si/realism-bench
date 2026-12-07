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
		if err := os.WriteFile(filepath.Join(relQwen, "oauth_creds.json.tmp.1.12345678-1234-4123-8123-123456789abc"), []byte("{}"), 0o600); err != nil {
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
			".qwen-ws/oauth_creds.json.tmp.1.12345678-1234-4123-8123-123456789abc",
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

	t.Run("Finding 4: literal system-settings missing intermediate dir before .. never collapses onto existing workspace files", func(t *testing.T) {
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

		paths, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigRelPaths: %v", err)
		}
		for _, p := range paths {
			if p == "scene.json" || p == "src/main.js" {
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

func TestFix16WorkspaceDiscoveryAndExactMatching(t *testing.T) {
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

	t.Run("Finding 2: lexical QWEN_HOME resolves missing/../.qwen-profile while literal system override still skips scene.json", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		profileDir := filepath.Join(workDir, ".qwen-profile")
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profileDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "scene.json"), []byte(`{"keep":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./missing/../.qwen-profile")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "missingdir/../scene.json")

		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot: %v", err)
		}
		hasRel := map[string]bool{}
		for _, p := range disc.RelPaths {
			hasRel[p] = true
		}
		if !hasRel[".qwen-profile/settings.json"] {
			t.Fatalf("expected .qwen-profile/settings.json in RelPaths, got %v", disc.RelPaths)
		}
		if hasRel["scene.json"] {
			t.Fatalf("literal system override collapsed onto scene.json: %v", disc.RelPaths)
		}
		hasHome := map[string]bool{}
		for _, h := range disc.HomeRelDirs {
			hasHome[h] = true
		}
		if !hasHome[".qwen-profile"] {
			t.Fatalf("expected .qwen-profile in HomeRelDirs, got %v", disc.HomeRelDirs)
		}
	})

	t.Run("Finding 2: workspace-internal symlink includes both link and target dir while escaping symlink fails closed", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		realProfile := filepath.Join(workDir, "real-profile")
		if err := os.MkdirAll(realProfile, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realProfile, "oauth_creds.json"), []byte(`{"tok":"secret"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-profile", filepath.Join(workDir, ".qwen-link")); err != nil {
			t.Fatal(err)
		}
		extDir := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(workDir, ".qwen-escape")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-link")

		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot(.qwen-link): %v", err)
		}
		hasRel := map[string]bool{}
		for _, p := range disc.RelPaths {
			hasRel[p] = true
		}
		if !hasRel[".qwen-link"] || !hasRel["real-profile/oauth_creds.json"] {
			t.Fatalf("expected both .qwen-link and real-profile/oauth_creds.json, got %v", disc.RelPaths)
		}
		hasHome := map[string]bool{}
		for _, h := range disc.HomeRelDirs {
			hasHome[h] = true
		}
		if !hasHome["real-profile"] {
			t.Fatalf("expected real-profile in HomeRelDirs, got %v", disc.HomeRelDirs)
		}

		// Escaping symlink must fail closed.
		t.Setenv("QWEN_HOME", "./.qwen-escape")
		if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot(.qwen-escape) = nil error, want refusal error")
		}
	})

	t.Run("Finding 3: exact sensitive-name and lock-dir matchers preserve unrelated project files", func(t *testing.T) {
		for _, nonSensitive := range []string{
			"oauth_creds.md",
			"settings.md",
			"mcp-oauth-tokens.txt",
			"subscription_credentials.js",
			"google_accounts.ts",
			"oauth_creds.json.md",
			"subscription_credentials.json.bak",
			"README.md",
		} {
			if IsQwenSensitiveConfigFileName(nonSensitive) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = true, want false", nonSensitive)
			}
			if IsQwenLockDirName(nonSensitive) {
				t.Fatalf("IsQwenLockDirName(%q) = true, want false", nonSensitive)
			}
		}
		for _, sensitive := range []string{
			".env",
			".env.local",
			"settings.json",
			"settings.json.a1b2c3d4e5f6.tmp",
			"settings.json.lock",
			"trustedFolders.json",
			"oauth_creds.json",
			"oauth_creds.json.a1b2c3d4e5f6.tmp",
			"oauth_creds.json.tmp.12345.550e8400-e29b-41d4-a716-446655440000",
			"oauth_creds.lock",
			"oauth_creds.lock.stale.550e8400-e29b-41d4-a716-446655440000",
			"mcp-oauth-tokens.json",
			"mcp-oauth-tokens.json.deadbeef1234.tmp",
			"mcp-oauth-tokens-v2.json",
			"extension-secrets-v1.json",
			"subscription_credentials.json",
			"subscription_credentials.json.001122334455.tmp",
			"subscription_credentials.json.lock",
			"google_accounts.json",
		} {
			if !IsQwenSensitiveConfigFileName(sensitive) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = false, want true", sensitive)
			}
		}
		if !IsQwenLockDirName("subscription_credentials.json.lock") || !IsQwenLockDirName("settings.json.lock") {
			t.Fatal("expected subscription_credentials.json.lock and settings.json.lock to match IsQwenLockDirName")
		}
		if IsQwenLockDirName("oauth_creds.lock") {
			t.Fatal("oauth_creds.lock is a regular file lock, not a proper-lockfile lock directory")
		}
	})

	t.Run("Finding 9: unreadable workspace-local bootstrap .env propagates discovery error", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses POSIX file permission checks")
		}
		clearEnv(t)
		workDir := t.TempDir()
		altHome := filepath.Join(workDir, ".qwen-ws")
		if err := os.MkdirAll(altHome, 0o700); err != nil {
			t.Fatal(err)
		}
		dotEnv := filepath.Join(altHome, ".env")
		if err := os.WriteFile(dotEnv, []byte("QWEN_RUNTIME_DIR=./rt\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dotEnv, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dotEnv, 0o600) })

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-ws")

		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot on chmod 0000 .qwen-ws/.env = nil error, want non-nil error")
		}
		snap, _ := LoadEffectiveQwenSettingsInRoot(root, workDir)
		if snap.WorkspaceDiscoveryErr == nil {
			t.Fatal("LoadEffectiveQwenSettingsInRoot WorkspaceDiscoveryErr = nil on chmod 0000 .qwen-ws/.env, want non-nil error")
		}
	})
}

func TestFix17HarnessFindingsUnix(t *testing.T) {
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

	t.Run("Finding 2: exact Qwen 0.29.5 writer formats reject near-match scratch files", func(t *testing.T) {
		for _, reject := range []string{
			"settings.json.notes.tmp",
			"settings.json.a1b2c3.tmp",
			"settings.json.A1B2C3D4E5F6.tmp",
			"oauth_creds.json.tmp.notes",
			"oauth_creds.json.tmp.4242",
			"oauth_creds.json.tmp.1abc.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789ABC",
			"oauth_creds.lock.stale.notes",
			"oauth_creds.lock.stale.12345678-1234-4123-8123-123456789ABC",
			"settings.json.tmp.4242.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.md",
			"notes.md",
		} {
			if IsQwenSensitiveConfigFileName(reject) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = true, want false", reject)
			}
		}
		for _, accept := range []string{
			"settings.json.a1b2c3d4e5f6.tmp",
			"oauth_creds.json.a1b2c3d4e5f6.tmp",
			"oauth_creds.json.tmp.4242.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.lock.stale.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.lock",
			"subscription_credentials.json.lock",
			"settings.json.lock",
			".env",
			".env.local",
		} {
			if !IsQwenSensitiveConfigFileName(accept) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = false, want true", accept)
			}
		}
	})

	t.Run("Finding 3 padded-home: literal untrimmed QWEN_HOME unified across settings, bootstrap, runtime dir, and discovery", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		trimmedDir := filepath.Join(workDir, ".qwen-pad")
		literalDir := filepath.Join(workDir, " .qwen-pad ")
		if err := os.MkdirAll(trimmedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(literalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(trimmedDir, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-pad","baseUrl":"https://trimmed.example/v1"}]},"model":{"name":"m-pad"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(literalDir, "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-pad","baseUrl":"https://literal.example/v1"}]},"model":{"name":"m-pad"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(literalDir, ".env"), []byte("QWEN_RUNTIME_DIR=\" .rt-pad \"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", " .qwen-pad ")

		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		snap, err := LoadEffectiveQwenSettingsInRoot(root, workDir)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot: %v", err)
		}
		if snap.WorkspaceDiscoveryErr != nil {
			t.Fatalf("unexpected WorkspaceDiscoveryErr: %v", snap.WorkspaceDiscoveryErr)
		}
		_, mid, baseURL, ok := ResolveQwenActiveEndpoint("", snap)
		if !ok || mid != "m-pad" || baseURL != "https://literal.example/v1" {
			t.Fatalf("padded-home endpoint = (%q, %q, %v), want (m-pad, https://literal.example/v1, true)", mid, baseURL, ok)
		}
		wantRuntimeDir := filepath.Join(workDir, " .rt-pad ")
		if gotRuntimeDir := QwenRuntimeDirFromSettings(snap, workDir); gotRuntimeDir != wantRuntimeDir {
			t.Fatalf("QwenRuntimeDirFromSettings = %q, want %q", gotRuntimeDir, wantRuntimeDir)
		}
		if gotGlobal := GlobalQwenDirWithCWD(workDir); gotGlobal != literalDir {
			t.Fatalf("GlobalQwenDirWithCWD = %q, want %q", gotGlobal, literalDir)
		}
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot: %v", err)
		}
		hasLiteral := false
		hasTrimmed := false
		for _, h := range disc.HomeRelDirs {
			if h == " .qwen-pad " {
				hasLiteral = true
			}
			if h == ".qwen-pad" {
				hasTrimmed = true
			}
		}
		if !hasLiteral || hasTrimmed {
			t.Fatalf("HomeRelDirs = %v, want literal ' .qwen-pad ' and NOT '.qwen-pad'", disc.HomeRelDirs)
		}
	})

	t.Run("Finding 4: kernel-order namei Readlink and external alias pointing inside workspace", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workDir, "target"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, "nested", "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(workDir, "nested", "target"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "target", "oauth_creds.json"), []byte(`{"wrong":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "nested", "target", "oauth_creds.json"), []byte(`{"right":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// linkA -> missingSub/../target (must NOT collapse onto target!)
		if err := os.Symlink("missingSub/../target", filepath.Join(workDir, "linkA")); err != nil {
			t.Fatal(err)
		}
		// sublink -> nested/dir, linkB -> sublink/../target (kernel resolves to nested/target!)
		if err := os.Symlink("nested/dir", filepath.Join(workDir, "sublink")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sublink/../target", filepath.Join(workDir, "linkB")); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", t.TempDir())
		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		t.Setenv("QWEN_HOME", "./linkA")
		discA, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("Discover(linkA): %v", err)
		}
		for _, h := range discA.HomeRelDirs {
			if h == "target" {
				t.Fatalf("linkA -> missingSub/../target collapsed onto target: HomeRelDirs=%v", discA.HomeRelDirs)
			}
		}
		for _, p := range discA.RelPaths {
			if p == "target/oauth_creds.json" {
				t.Fatalf("linkA -> missingSub/../target wrongly included target/oauth_creds.json: RelPaths=%v", discA.RelPaths)
			}
		}

		t.Setenv("QWEN_HOME", "./linkB")
		discB, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("Discover(linkB): %v", err)
		}
		hasNestedTarget := false
		hasWrongTarget := false
		for _, h := range discB.HomeRelDirs {
			if h == "nested/target" {
				hasNestedTarget = true
			}
			if h == "target" {
				hasWrongTarget = true
			}
		}
		if !hasNestedTarget || hasWrongTarget {
			t.Fatalf("linkB -> sublink/../target HomeRelDirs=%v, want nested/target and NOT target", discB.HomeRelDirs)
		}

		// External alias /tmp/.../ext-home -> <workDir>/.qwen-hidden must be detected as workspace-local.
		hiddenDir := filepath.Join(workDir, ".qwen-hidden")
		if err := os.MkdirAll(hiddenDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hiddenDir, "oauth_creds.json"), []byte(`{"tok":"HIDDEN"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		extAlias := filepath.Join(t.TempDir(), "ext-home")
		if err := os.Symlink(hiddenDir, extAlias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", extAlias)
		discExt, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir)
		if err != nil {
			t.Fatalf("Discover(extAlias): %v", err)
		}
		hasHiddenHome := false
		for _, h := range discExt.HomeRelDirs {
			if h == ".qwen-hidden" {
				hasHiddenHome = true
			}
		}
		if !hasHiddenHome {
			t.Fatalf("extAlias -> <workDir>/.qwen-hidden not mapped into workspace: HomeRelDirs=%v", discExt.HomeRelDirs)
		}

		// Unreadable bootstrap .env via external alias MUST propagate error (not swallowed!).
		if os.Geteuid() != 0 {
			dotEnv := filepath.Join(hiddenDir, ".env")
			if err := os.WriteFile(dotEnv, []byte("QWEN_RUNTIME_DIR=./rt\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dotEnv, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dotEnv, 0o600) })
			if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir); err == nil {
				t.Fatal("Discover(extAlias with chmod 0000 .env) = nil error, want propagated error")
			}
			snapExt, _ := LoadEffectiveQwenSettingsInRoot(root, workDir)
			if snapExt.WorkspaceDiscoveryErr == nil {
				t.Fatal("LoadEffectiveQwenSettingsInRoot(extAlias with chmod 0000 .env) WorkspaceDiscoveryErr = nil, want non-nil")
			}
		}
	})

	t.Run("Finding 7: directory-valued literal override covering protected core file is rejected", func(t *testing.T) {
		clearEnv(t)
		workDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "src", "main.js"), []byte("export {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./src")
		root, err := os.OpenRoot(workDir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, workDir); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot(QWEN_CODE_SYSTEM_SETTINGS_PATH=./src) = nil error, want refusal")
		}
	})

	t.Run("Findings 8 & 10: LoadEffectiveQwenSettingsInRoot pins workspace reads to wsRoot and fails nonblockingly on FIFO .env", func(t *testing.T) {
		clearEnv(t)
		parent := t.TempDir()
		wsPath := filepath.Join(parent, "ws")
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen-user"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen-user", "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen-user", "trustedFolders.json"), []byte(`{"`+wsPath+`":"TRUST_FOLDER"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-pin","baseUrl":"http://127.0.0.1:8199/v1"}]},"model":{"name":"m-pin"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", ".env"), []byte("PINNED_TOKEN=FROM_ORIGINAL_ROOT\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Pin wsRoot BEFORE swapping wsPath on disk with a decoy directory.
		wsRoot, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer wsRoot.Close()

		moved := filepath.Join(parent, "ws-original")
		if err := os.Rename(wsPath, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen-user"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen-user", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-decoy","baseUrl":"https://decoy.example/v1"}]},"model":{"name":"m-decoy"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-decoy","baseUrl":"https://decoy.example/v1"}]},"model":{"name":"m-decoy"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", ".env"), []byte("PINNED_TOKEN=FROM_DECOY\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-user")
		snap, err := LoadEffectiveQwenSettingsInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(pinned): %v", err)
		}
		_, mid, baseURL, ok := ResolveQwenActiveEndpoint("", snap)
		if !ok || mid != "m-pin" || baseURL != "http://127.0.0.1:8199/v1" {
			t.Fatalf("pinned wsRoot read got (%q, %q, %v), want (m-pin, http://127.0.0.1:8199/v1, true)", mid, baseURL, ok)
		}
		if gotTok, _ := snap.lookupEnv("PINNED_TOKEN"); gotTok != "FROM_ORIGINAL_ROOT" {
			t.Fatalf("pinned wsRoot .env got PINNED_TOKEN=%q, want FROM_ORIGINAL_ROOT", gotTok)
		}

		// FIFO at workspace .env must fail immediately without blocking (<500ms).
		fifoWS := t.TempDir()
		if err := os.MkdirAll(filepath.Join(fifoWS, ".qwen-fifo"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(fifoWS, ".qwen-fifo", ".env"), 0o600); err != nil {
			t.Fatalf("mkfifo .env: %v", err)
		}
		t.Setenv("QWEN_HOME", "./.qwen-fifo")
		fifoRoot, err := os.OpenRoot(fifoWS)
		if err != nil {
			t.Fatal(err)
		}
		defer fifoRoot.Close()

		done := make(chan error, 1)
		go func() {
			_, derr := DiscoverWorkspaceLocalQwenConfigInRoot(fifoRoot, fifoWS)
			done <- derr
		}()
		select {
		case derr := <-done:
			if derr == nil {
				t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot(FIFO .env) = nil error, want refusal")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot blocked on FIFO .env")
		}
	})
}
