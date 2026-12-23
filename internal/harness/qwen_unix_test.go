//go:build unix

package harness

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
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
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "ReadQwenSettingsWithCWD blocked on FIFO at settings.json")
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettings blocked on FIFO system settings")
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettings blocked on FIFO at team\\fifo.json")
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

		// FIFO at workspace .env must fail without blocking.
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
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "DiscoverWorkspaceLocalQwenConfigInRoot blocked on FIFO .env")
		}
	})
}

func TestFix18HarnessPIDUUIDv4PinnedAbsenceTrustAndBounceBackUnix(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL", "QWEN_MODEL",
			"GEMINI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("Finding 2: canonical decimal PID (1..10 digits, no leading zero) and RFC 4122 UUIDv4", func(t *testing.T) {
		nonSensitive := []string{
			"oauth_creds.lock.stale.00000000-0000-0000-0000-000000000000",           // nil UUID (not v4)
			"oauth_creds.lock.stale.12345678-1234-1123-8123-123456789abc",           // version 1, not 4
			"oauth_creds.lock.stale.12345678-1234-4123-0123-123456789abc",           // invalid variant 0
			"oauth_creds.lock.stale.12345678-1234-4123-c123-123456789abc",           // invalid variant c
			"oauth_creds.json.tmp.0.12345678-1234-4123-8123-123456789abc",           // PID 0
			"oauth_creds.json.tmp.01234.12345678-1234-4123-8123-123456789abc",       // zero-padded PID
			"oauth_creds.json.tmp.12345678901.12345678-1234-4123-8123-123456789abc", // 11-digit PID
			"oauth_creds.json.tmp.4242.00000000-0000-0000-0000-000000000000",        // valid PID + nil UUID
			"oauth_creds.md",
		}
		for _, name := range nonSensitive {
			if IsQwenSensitiveConfigFileName(name) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = true, want false", name)
			}
		}

		sensitive := []string{
			"oauth_creds.json.tmp.1.12345678-1234-4123-8123-123456789abc",
			"oauth_creds.json.tmp.4242.12345678-1234-4123-9123-123456789abc",
			"oauth_creds.json.tmp.4294967295.12345678-1234-4123-a123-123456789abc",
			"oauth_creds.lock.stale.12345678-1234-4123-b123-123456789abc",
			"settings.json.a1b2c3d4e5f6.tmp",
		}
		for _, name := range sensitive {
			if !IsQwenSensitiveConfigFileName(name) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = false, want true", name)
			}
		}
	})

	t.Run("Finding 3: absent or non-dir local overrides never fall back to swapped decoy workspace", func(t *testing.T) {
		clearEnv(t)
		parent := t.TempDir()
		wsPath := filepath.Join(parent, "ws")
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "notadir"), []byte("regular-file"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Workspace settings.json is only active if folder trust allows wsPath.
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-ws-untrusted","baseUrl":"http://127.0.0.1:9111/v1"}]},"model":{"name":"m-ws-untrusted"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// User home has folderTrust enabled and a safe user model.
		userHome := filepath.Join(parent, "user-home")
		if err := os.MkdirAll(filepath.Join(userHome, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userHome, ".qwen", "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}},"modelProviders":{"openai":[{"id":"m-user","baseUrl":"http://127.0.0.1:8123/v1"}]},"model":{"name":"m-user"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Pin wsRoot BEFORE swapping wsPath on disk with a decoy containing ./missing/{sys,defaults,trust}.json and ./notadir/sys.json.
		wsRoot, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer wsRoot.Close()

		if err := os.Rename(wsPath, filepath.Join(parent, "ws-orig")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "missing"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "notadir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "missing", "sys.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-decoy-sys","baseUrl":"https://decoy-sys.example/v1"}]},"model":{"name":"m-decoy-sys"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "missing", "defaults.json"), []byte(`{"advanced":{"runtimeOutputDir":"/tmp/decoy-defaults-rt"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "missing", "trust.json"), []byte(`{"`+wsPath+`":"TRUST_FOLDER"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "notadir", "sys.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-decoy-notadir","baseUrl":"https://decoy-notadir.example/v1"}]},"model":{"name":"m-decoy-notadir"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", userHome)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./missing/sys.json")
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./missing/defaults.json")
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "./missing/trust.json")

		snap, err := LoadEffectiveQwenSettingsInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(missing local overrides): %v", err)
		}
		_, mid, baseURL, ok := ResolveQwenActiveEndpoint("", snap)
		if !ok || mid != "m-user" || baseURL != "http://127.0.0.1:8123/v1" {
			t.Fatalf("got endpoint (%q, %q, %v), want user-only (m-user, http://127.0.0.1:8123/v1, true); decoy sys/trust leaked!", mid, baseURL, ok)
		}
		if snap.Advanced.RuntimeOutputDir != "" {
			t.Fatalf("decoy defaults leaked: RuntimeOutputDir=%q, want empty", snap.Advanced.RuntimeOutputDir)
		}

		// Non-directory parent inside pinned root must also never fall back to decoy dir,
		// and for operator settings paths it propagates ENOTDIR via LoadErr (matching Qwen 0.29.5 exit 52).
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./notadir/sys.json")
		snap2, err := LoadEffectiveQwenSettingsInRoot(wsRoot, wsPath)
		if err == nil || !isOperatorNotDirErr(err) || snap2.LoadErr == nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(notadir local override) = (err=%v, LoadErr=%v), want ENOTDIR LoadErr", err, snap2.LoadErr)
		}
		if snap2.WorkspaceDiscoveryErr != nil {
			t.Fatalf("notadir operator override set WorkspaceDiscoveryErr=%v, want nil", snap2.WorkspaceDiscoveryErr)
		}
		_, mid2, baseURL2, ok2 := ResolveQwenActiveEndpoint("", snap2)
		if ok2 || mid2 != "" || baseURL2 != "" {
			t.Fatalf("notadir parent leaked endpoint: got (%q, %q, %v), want empty/false", mid2, baseURL2, ok2)
		}

		// Non-operator trustedFolders override with non-directory parent still treats as absent and never leaks decoy trust.
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./missing/sys.json")
		t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "./notadir/trust.json")
		snap3, err := LoadEffectiveQwenSettingsInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(notadir trustedFolders override): %v", err)
		}
		_, mid3, baseURL3, ok3 := ResolveQwenActiveEndpoint("", snap3)
		if !ok3 || mid3 != "m-user" || baseURL3 != "http://127.0.0.1:8123/v1" {
			t.Fatalf("notadir trustedFolders override got (%q, %q, %v), want (m-user, http://127.0.0.1:8123/v1, true)", mid3, baseURL3, ok3)
		}
	})

	t.Run("Finding 3: pinned trust rule canonicalization ignores decoy workspace symlink swap", func(t *testing.T) {
		clearEnv(t)
		parent := t.TempDir()
		wsPath := filepath.Join(parent, "ws")
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{"modelProviders":{"openai":[{"id":"m-ws-secret","baseUrl":"http://127.0.0.1:9222/v1"}]},"model":{"name":"m-ws-secret"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		userHome := filepath.Join(parent, "home")
		if err := os.MkdirAll(filepath.Join(userHome, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userHome, ".qwen", "settings.json"), []byte(`{"security":{"folderTrust":{"enabled":true}},"modelProviders":{"openai":[{"id":"m-user","baseUrl":"http://127.0.0.1:8124/v1"}]},"model":{"name":"m-user"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// Rule trusts only ./sub (a child dir, NOT wsPath itself!).
		if err := os.WriteFile(filepath.Join(userHome, ".qwen", "trustedFolders.json"), []byte(`{"./sub":"TRUST_FOLDER"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		wsRoot, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer wsRoot.Close()

		// Swap wsPath with a decoy where ./sub is a symlink to wsPath itself!
		// Live filepath.EvalSymlinks(wsPath/sub) would resolve to wsPath and falsely trust wsPath.
		if err := os.Rename(wsPath, filepath.Join(parent, "ws-orig")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(wsPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(wsPath, filepath.Join(wsPath, "sub")); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", userHome)
		snap, err := LoadEffectiveQwenSettingsInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot: %v", err)
		}
		_, mid, _, ok := ResolveQwenActiveEndpoint("", snap)
		if !ok || mid != "m-user" {
			t.Fatalf("decoy trust rule symlink falsely trusted workspace: got model %q (ok=%v), want m-user", mid, ok)
		}
	})

	t.Run("Finding 3 polish: bounce-back home symlink reclassifies inside wsRoot while true escape still refuses", func(t *testing.T) {
		clearEnv(t)
		parent := t.TempDir()
		wsPath := filepath.Join(parent, "ws")
		extDir := filepath.Join(parent, "ext")
		if err := os.MkdirAll(filepath.Join(wsPath, "real-home"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "real-home", "oauth_creds.json"), []byte(`{"token":"BOUNCE_SECRET"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// ws/.qwen-bounce -> ext/back -> ws/real-home (bounces outside and physically returns inside wsRoot!)
		if err := os.Symlink(filepath.Join(wsPath, "real-home"), filepath.Join(extDir, "back")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(extDir, "back"), filepath.Join(wsPath, ".qwen-bounce")); err != nil {
			t.Fatal(err)
		}
		// ws/.qwen-escape -> ext/outside (stays outside!)
		if err := os.MkdirAll(filepath.Join(extDir, "outside"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(extDir, "outside"), filepath.Join(wsPath, ".qwen-escape")); err != nil {
			t.Fatal(err)
		}

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_HOME", "./.qwen-bounce")
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot(bounce-back home): %v", err)
		}
		foundHome := false
		for _, h := range disc.HomeRelDirs {
			if h == "real-home" {
				foundHome = true
			}
		}
		if !foundHome {
			t.Fatalf("bounce-back home real-home missing from HomeRelDirs: %v", disc.HomeRelDirs)
		}
		foundLink := false
		foundCred := false
		for _, r := range disc.RelPaths {
			if r == ".qwen-bounce" {
				foundLink = true
			}
			if r == "real-home/oauth_creds.json" {
				foundCred = true
			}
		}
		if !foundLink || !foundCred {
			t.Fatalf("bounce-back discovery missing link or cred in RelPaths=%v", disc.RelPaths)
		}

		// True escape must still be refused!
		t.Setenv("QWEN_HOME", "./.qwen-escape")
		if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot(escaping home) = nil error, want refusal")
		}
	})

	t.Run("Finding 6: case-insensitive protected core override ./SRC/MAIN.JS rejected", func(t *testing.T) {
		clearEnv(t)
		wsPath := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsPath, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "src", "main.js"), []byte("export {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		t.Setenv("HOME", t.TempDir())
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./SRC/MAIN.JS")
		if _, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath); err == nil {
			t.Fatal("DiscoverWorkspaceLocalQwenConfigInRoot(./SRC/MAIN.JS) = nil error, want refusal")
		}
	})
}

func TestFix19Final6AstraHarnessFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_AUTH_TYPE", "OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL",
			"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "GEMINI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	t.Run("Finding 1: wsPathLocalAbsent retains clean intendedRel without collapsing missingdir/..", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())

		wsPath := t.TempDir()
		if err := os.WriteFile(filepath.Join(wsPath, "scene.json"), []byte(`{"scene":"KEEP"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		// config/ is absent, so config/team.json is wsPathLocalAbsent with clean intendedRel.
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "config/team.json")
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot(config/team.json): %v", err)
		}
		foundTeam := false
		foundDefaults := false
		for _, r := range disc.RelPaths {
			if r == "config/team.json" {
				foundTeam = true
			}
			if r == "config/system-defaults.json" {
				foundDefaults = true
			}
		}
		if !foundTeam || !foundDefaults {
			t.Fatalf("expected config/team.json and derived config/system-defaults.json in RelPaths, got %v", disc.RelPaths)
		}

		// Settings load must still treat config/team.json as absent (never falling back to process pathname).
		wsSwapParent := t.TempDir()
		wsLive := filepath.Join(wsSwapParent, "ws")
		if err := os.MkdirAll(wsLive, 0o755); err != nil {
			t.Fatal(err)
		}
		pinnedRoot, err := os.OpenRoot(wsLive)
		if err != nil {
			t.Fatal(err)
		}
		defer pinnedRoot.Close()
		wsMoved := filepath.Join(wsSwapParent, "ws-moved")
		if err := os.Rename(wsLive, wsMoved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsLive, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsLive, "config", "team.json"), []byte(`{"modelProviders":{"openai":[{"id":"decoy","baseUrl":"http://127.0.0.1:9999/v1"}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, _ := LoadEffectiveQwenSettingsInRoot(pinnedRoot, wsLive)
		if cfg.WorkspaceDiscoveryErr != nil {
			t.Fatalf("unexpected WorkspaceDiscoveryErr for absent config/team.json: %v", cfg.WorkspaceDiscoveryErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); ok && strings.Contains(ep, "9999") {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot fell back to swapped decoy config/team.json: %q", ep)
		}

		// Control: missingdir/../scene.json MUST NEVER collapse onto existing scene.json.
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "missingdir/../scene.json")
		discCtrl, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot(missingdir/../scene.json): %v", err)
		}
		for _, r := range discCtrl.RelPaths {
			if r == "scene.json" {
				t.Fatalf("missingdir/../scene.json erroneously collapsed into scene.json in RelPaths: %v", discCtrl.RelPaths)
			}
		}
	})

	t.Run("Finding 3: DiscoverWorkspaceLocalQwenConfigInRoot records verified HomeIdentities for existing physical homes only", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		wsPath := t.TempDir()
		homeAPath := filepath.Join(wsPath, "homeA")
		if err := os.MkdirAll(homeAPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("homeA", filepath.Join(wsPath, ".qwen-link")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", "./.qwen-link")

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot: %v", err)
		}
		homeAInfo, err := os.Stat(homeAPath)
		if err != nil {
			t.Fatal(err)
		}
		recorded, ok := disc.HomeIdentities["homeA"]
		if !ok || recorded == nil || !os.SameFile(homeAInfo, recorded) {
			t.Fatalf("expected HomeIdentities[homeA] matching physical homeA inode, got ok=%v recorded=%v", ok, recorded)
		}
		if _, hasAbsent := disc.HomeIdentities[".qwen"]; hasAbsent {
			t.Fatalf("absent .qwen should not be recorded in HomeIdentities: %v", disc.HomeIdentities)
		}
		if _, hasLink := disc.HomeIdentities[".qwen-link"]; hasLink {
			t.Fatalf("symlink .qwen-link should not be recorded in HomeIdentities: %v", disc.HomeIdentities)
		}
	})

	t.Run("Finding 4: TRUST_PARENT applies dirname before canonicalization (Qwen 0.29.5 parity) and propagates re-entry error", func(t *testing.T) {
		clearEnv(t)
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		userQwen := filepath.Join(fakeHome, ".qwen")
		if err := os.MkdirAll(userQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userQwen, "settings.json"), []byte(`{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "user-model"},
			"modelProviders": {"openai": [{"id": "user-model", "baseUrl": "https://user.example.com/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		wsPath := t.TempDir()
		extSub := filepath.Join(t.TempDir(), "ext", "sub")
		if err := os.MkdirAll(extSub, 0o755); err != nil {
			t.Fatal(err)
		}
		symlinkedChild := filepath.Join(wsPath, "symlinked-child")
		if err := os.Symlink(extSub, symlinkedChild); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{
			"model": {"name": "ws-model"},
			"modelProviders": {"openai": [{"id": "ws-model", "baseUrl": "http://127.0.0.1:8123/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		writeTrust := func(content string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(userQwen, "trustedFolders.json"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		// 1. TRUST_PARENT on <workspace>/symlinked-child -> dirname is <workspace> -> trusted!
		writeTrust(`{"` + symlinkedChild + `": "TRUST_PARENT"}`)
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(TRUST_PARENT symlinked-child): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8123/v1" {
			t.Fatalf("TRUST_PARENT symlinked-child endpoint = (%q, %v), want workspace provider http://127.0.0.1:8123/v1", ep, ok)
		}

		// 2. Direct TRUST_FOLDER control -> trusted!
		writeTrust(`{"` + wsPath + `": "TRUST_FOLDER"}`)
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(TRUST_FOLDER): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8123/v1" {
			t.Fatalf("TRUST_FOLDER endpoint = (%q, %v), want workspace provider http://127.0.0.1:8123/v1", ep, ok)
		}

		// 3. DO_NOT_TRUST control (and tie with TRUST_PARENT on symlinked-child) -> untrusted (user provider)!
		writeTrust(`{"` + symlinkedChild + `": "TRUST_PARENT", "` + wsPath + `": "DO_NOT_TRUST"}`)
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(DO_NOT_TRUST tie): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("DO_NOT_TRUST tie endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}

		// 4. Propagated re-entry identity error at canonicalQwenTrustPathInRoot (:1768):
		// wsRoot is pinned to origWS containing bounce -> extAlias -> wsPath; then wsPath is
		// moved and replaced with a decoy directory so resolveExternalPathIntoWorkspace detects
		// workspace root identity mismatch and MUST propagate the error instead of falling through.
		swapBase := t.TempDir()
		swapWS := filepath.Join(swapBase, "ws")
		if err := os.MkdirAll(swapWS, 0o755); err != nil {
			t.Fatal(err)
		}
		extAlias := filepath.Join(t.TempDir(), "ext-to-ws")
		if err := os.Symlink(swapWS, extAlias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extAlias, filepath.Join(swapWS, "bounce")); err != nil {
			t.Fatal(err)
		}
		pinnedRoot, err := os.OpenRoot(swapWS)
		if err != nil {
			t.Fatal(err)
		}
		defer pinnedRoot.Close()

		if err := os.Rename(swapWS, filepath.Join(swapBase, "ws-moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(swapWS, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTrust(`{"` + filepath.Join(swapWS, "bounce") + `": "TRUST_FOLDER"}`)
		cfgSwap, _ := LoadEffectiveQwenSettingsInRoot(pinnedRoot, swapWS)
		if cfgSwap.WorkspaceDiscoveryErr == nil || !strings.Contains(cfgSwap.WorkspaceDiscoveryErr.Error(), "workspace root identity mismatch") {
			t.Fatalf("expected propagated workspace root identity mismatch error from trust re-entry, got %v", cfgSwap.WorkspaceDiscoveryErr)
		}
	})
}

func TestFix20AstraFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	t.Run("Finding 1: DiscoverAndPinWorkspaceLocalQwenConfigInRoot pins open *os.Root handles preventing inode reuse and closes cleanly", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("HOME", t.TempDir())
		wsPath := t.TempDir()
		homeAPath := filepath.Join(wsPath, "homeA")
		if err := os.MkdirAll(homeAPath, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", "./homeA")

		wsRoot, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer wsRoot.Close()

		disc, err := DiscoverAndPinWorkspaceLocalQwenConfigInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("DiscoverAndPinWorkspaceLocalQwenConfigInRoot: %v", err)
		}
		pinnedA, ok := disc.HomeRoots["homeA"]
		if !ok || pinnedA == nil {
			t.Fatalf("expected pinned *os.Root handle for homeA, got %v", disc.HomeRoots)
		}
		origInfo, err := pinnedA.Stat(".")
		if err != nil {
			t.Fatalf("pinnedA.Stat(.): %v", err)
		}

		// Delete empty homeA and immediately recreate it at the exact same pathname (ext4 inode-reuse pattern).
		// Because pinnedA holds an open directory fd, POSIX kernels cannot recycle origInfo's inode.
		if err := os.Remove(homeAPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(homeAPath, 0o755); err != nil {
			t.Fatal(err)
		}
		newInfo, err := os.Stat(homeAPath)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(origInfo, newInfo) {
			t.Fatalf("expected distinct inode while pinnedA is open; SameFile returned true")
		}

		if err := disc.Close(); err != nil {
			t.Fatalf("disc.Close(): %v", err)
		}
		if err := disc.Close(); err != nil {
			t.Fatalf("second disc.Close() should be idempotent, got: %v", err)
		}
		if _, serr := pinnedA.Stat("."); !errors.Is(serr, os.ErrClosed) {
			t.Fatalf("expected pinnedA closed after disc.Close(), got stat err=%v", serr)
		}

		// Pinning "." (QWEN_HOME=.) must return an independent handle whose Close() does not close wsRoot.
		t.Setenv("QWEN_HOME", ".")
		discDot, err := DiscoverAndPinWorkspaceLocalQwenConfigInRoot(wsRoot, wsPath)
		if err != nil {
			t.Fatalf("DiscoverAndPinWorkspaceLocalQwenConfigInRoot(.): %v", err)
		}
		if discDot.HomeRoots["."] == nil {
			t.Fatalf("expected pinned handle for '.', got %v", discDot.HomeRoots)
		}
		if err := discDot.Close(); err != nil {
			t.Fatalf("discDot.Close(): %v", err)
		}
		if _, serr := wsRoot.Stat("."); serr != nil {
			t.Fatalf("closing pinned '.' handle must not close wsRoot, got err=%v", serr)
		}
	})

	t.Run("Finding 3: qwenTrustPathVariantsInRoot normalizes lexically BEFORE realpath (Qwen 0.29.5 parity)", func(t *testing.T) {
		clearEnv(t)
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		userQwen := filepath.Join(fakeHome, ".qwen")
		if err := os.MkdirAll(userQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userQwen, "settings.json"), []byte(`{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "user-model"},
			"modelProviders": {"openai": [{"id": "user-model", "baseUrl": "https://user.example.com/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		base := t.TempDir()
		wsPath := filepath.Join(base, "ws")
		nestedDir := filepath.Join(wsPath, "nested", "dir")
		if err := os.MkdirAll(nestedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(nestedDir, filepath.Join(wsPath, "symlink-to-child")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{
			"model": {"name": "ws-model"},
			"modelProviders": {"openai": [{"id": "ws-model", "baseUrl": "http://127.0.0.1:8234/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		absWS, realWS := resolveWorkspaceBoundsInRoot(root, wsPath)
		// 1. <ws>/symlink-to-child/../.. lexically resolves to <base> (workspace parent), NOT <ws>.
		rawRuleParent := wsPath + "/symlink-to-child/../.."
		vars, err := qwenTrustPathVariantsInRoot(root, absWS, realWS, rawRuleParent, wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(%q): %v", rawRuleParent, err)
		}
		wantParent, _ := filepath.EvalSymlinks(base)
		wantParent = filepath.Clean(wantParent)
		if len(vars) != 1 || vars[0] != wantParent {
			t.Fatalf("qwenTrustPathVariantsInRoot(%q) = %v, want [%q] (must NOT include workspace %q)", rawRuleParent, vars, wantParent, wsPath)
		}

		// Competing rules: DO_NOT_TRUST on <ws>/symlink-to-child/../.. (depth = parent) vs TRUST_FOLDER on <ws> (depth = parent+1).
		// Workspace TRUST_FOLDER wins by depth -> workspace provider selected!
		writeTrust := func(content string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(userQwen, "trustedFolders.json"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writeTrust(fmt.Sprintf(`{%q: "DO_NOT_TRUST", %q: "TRUST_FOLDER"}`, rawRuleParent, wsPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot: %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8234/v1" {
			t.Fatalf("symlink/.. competing rules endpoint = (%q, %v), want workspace provider http://127.0.0.1:8234/v1", ep, ok)
		}

		// 2. <ws>/symlink-to-child/.. lexically resolves to <ws> (depth = parent+1), NOT <ws>/nested.
		// Competing rules: TRUST_FOLDER on <base> (depth = parent) vs DO_NOT_TRUST on <ws>/symlink-to-child/.. (depth = parent+1).
		// DO_NOT_TRUST wins by depth -> user provider selected!
		rawRuleWS := wsPath + "/symlink-to-child/.."
		writeTrust(fmt.Sprintf(`{%q: "TRUST_FOLDER", %q: "DO_NOT_TRUST"}`, base, rawRuleWS))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(ws deny via symlink/..): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("symlink/.. deny endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}

		// 3. Relative rule "./symlink-to-child/../.." behaves identically to absolute spelling.
		writeTrust(fmt.Sprintf(`{"./symlink-to-child/../..": "DO_NOT_TRUST", %q: "TRUST_FOLDER"}`, wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(relative symlink/../..): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8234/v1" {
			t.Fatalf("relative symlink/../.. endpoint = (%q, %v), want workspace provider http://127.0.0.1:8234/v1", ep, ok)
		}
	})

	t.Run("Finding 4: evalQwenWorkspaceTrustInRoot matches trust levels strictly without TrimSpace", func(t *testing.T) {
		clearEnv(t)
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		userQwen := filepath.Join(fakeHome, ".qwen")
		if err := os.MkdirAll(userQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userQwen, "settings.json"), []byte(`{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "user-model"},
			"modelProviders": {"openai": [{"id": "user-model", "baseUrl": "https://user.example.com/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		wsPath := t.TempDir()
		childPath := filepath.Join(wsPath, "child")
		if err := os.MkdirAll(childPath, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{
			"model": {"name": "ws-model"},
			"modelProviders": {"openai": [{"id": "ws-model", "baseUrl": "http://127.0.0.1:8235/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		writeTrust := func(content string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(userQwen, "trustedFolders.json"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Valid TRUST_PARENT + whitespace-padded " DO_NOT_TRUST " on workspace -> padded deny ignored -> workspace provider!
		writeTrust(fmt.Sprintf(`{%q: "TRUST_PARENT", %q: " DO_NOT_TRUST "}`, childPath, wsPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(padded deny): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8235/v1" {
			t.Fatalf("padded deny endpoint = (%q, %v), want workspace provider http://127.0.0.1:8235/v1", ep, ok)
		}

		// Whitespace-padded " TRUST_FOLDER " alone -> ignored -> untrusted (user provider)!
		writeTrust(fmt.Sprintf(`{%q: " TRUST_FOLDER "}`, wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(padded allow): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("padded allow endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}

		// Whitespace-padded "\tTRUST_PARENT\n" alone -> ignored -> untrusted (user provider)!
		writeTrust(fmt.Sprintf(`{%q: "\tTRUST_PARENT\n"}`, childPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(padded TRUST_PARENT): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("padded TRUST_PARENT endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}
	})
}

func TestFix21AstraFindings(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	setupTrustFixture := func(t *testing.T) (userQwen, wsPath string, root *os.Root, writeTrust func(string)) {
		t.Helper()
		clearEnv(t)
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		userQwen = filepath.Join(fakeHome, ".qwen")
		if err := os.MkdirAll(userQwen, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userQwen, "settings.json"), []byte(`{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "user-model"},
			"modelProviders": {"openai": [{"id": "user-model", "baseUrl": "https://user.example.com/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		wsPath = t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{
			"model": {"name": "ws-model"},
			"modelProviders": {"openai": [{"id": "ws-model", "baseUrl": "http://127.0.0.1:8241/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}

		var err error
		root, err = os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		writeTrust = func(content string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(userQwen, "trustedFolders.json"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return userQwen, wsPath, root, writeTrust
	}

	t.Run("Finding 3: alias-target Node fs.realpathSync-compatible trust link-target handling while preserving literal file reads", func(t *testing.T) {
		_, wsPath, root, writeTrust := setupTrustFixture(t)
		realWS, err := filepath.EvalSymlinks(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "nested", "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "other"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nested/dir", filepath.Join(wsPath, "sublink")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sublink/..", filepath.Join(wsPath, "alias")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nonexistent/..", filepath.Join(wsPath, "badalias")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("sublink/../other", filepath.Join(wsPath, "aliasOther")); err != nil {
			t.Fatal(err)
		}

		aliasPath := filepath.Join(wsPath, "alias")
		vars, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, aliasPath, wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(alias): %v", err)
		}
		hasWS := false
		for _, v := range vars {
			if v == realWS || v == wsPath {
				hasWS = true
			}
		}
		if !hasWS {
			t.Fatalf("qwenTrustPathVariantsInRoot(alias) = %v, want to include workspace %q", vars, realWS)
		}

		// Dangling symlink (nonexistent/..) must fail binding.stat parity check -> no workspace variant.
		badVars, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, filepath.Join(wsPath, "badalias"), wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(badalias): %v", err)
		}
		for _, v := range badVars {
			if v == realWS || v == wsPath {
				t.Fatalf("qwenTrustPathVariantsInRoot(badalias) = %v, must NOT include workspace %q", badVars, realWS)
			}
		}

		// aliasOther (sublink/../other) fails kernel stat until nested/other exists, then resolves to ws/other.
		otherVarsBefore, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, filepath.Join(wsPath, "aliasOther"), wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(aliasOther before): %v", err)
		}
		wantOther := filepath.Join(realWS, "other")
		for _, v := range otherVarsBefore {
			if v == wantOther {
				t.Fatalf("aliasOther resolved to %q before nested/other existed: %v", wantOther, otherVarsBefore)
			}
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "nested", "other"), 0o755); err != nil {
			t.Fatal(err)
		}
		otherVarsAfter, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, filepath.Join(wsPath, "aliasOther"), wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(aliasOther after): %v", err)
		}
		foundOther := false
		for _, v := range otherVarsAfter {
			if v == wantOther {
				foundOther = true
			}
		}
		if !foundOther {
			t.Fatalf("aliasOther after nested/other created = %v, want to include %q", otherVarsAfter, wantOther)
		}

		// End-to-end: TRUST_FOLDER on alias selects workspace provider!
		writeTrust(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, aliasPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(alias TRUST_FOLDER): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("alias TRUST_FOLDER endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}
		// Unpinned LoadEffectiveQwenSettings must agree identically!
		cfgNoRoot, err := LoadEffectiveQwenSettings(wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettings(alias TRUST_FOLDER): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfgNoRoot); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("unpinned alias TRUST_FOLDER endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// TRUST_PARENT on alias/child -> dirname is alias -> trusts workspace!
		writeTrust(fmt.Sprintf(`{%q: "TRUST_PARENT"}`, filepath.Join(aliasPath, "child")))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(alias/child TRUST_PARENT): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("alias/child TRUST_PARENT endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// Literal settings-file reads MUST still follow POSIX kernel namei (alias/sys.json -> nested/sys.json, NOT ws/sys.json).
		if err := os.WriteFile(filepath.Join(wsPath, "nested", "sys.json"), []byte(`{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "nested-sys-model"},
			"modelProviders": {"openai": [{"id": "nested-sys-model", "baseUrl": "http://127.0.0.1:8249/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "sys.json"), []byte(`{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "wrong-root-sys-model"},
			"modelProviders": {"openai": [{"id": "wrong-root-sys-model", "baseUrl": "http://127.0.0.1:8299/v1"}]}
		}`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(wsPath, "alias", "sys.json"))
		cfgSys, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(literal alias/sys.json): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfgSys); !ok || ep != "http://127.0.0.1:8249/v1" {
			t.Fatalf("literal alias/sys.json endpoint = (%q, %v), want kernel-namei nested/sys.json http://127.0.0.1:8249/v1", ep, ok)
		}
	})

	t.Run("Finding 4: mixed-types trustedFolders.json skips non-string values individually without discarding valid siblings", func(t *testing.T) {
		_, wsPath, root, writeTrust := setupTrustFixture(t)

		writeTrust(fmt.Sprintf(`{%q: "TRUST_FOLDER", "/unrelated-bool": true, "/unrelated-num": 42, "/unrelated-null": null, "/unrelated-obj": {}, "/unrelated-arr": ["TRUST_FOLDER"]}`, wsPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(mixed-types allow): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("mixed-types allow endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// Non-string value on workspace itself is ignored -> undecided (user provider).
		writeTrust(fmt.Sprintf(`{%q: true}`, wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(bool on workspace): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("bool on workspace endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}
	})

	t.Run("Finding 5: cwd-empty rule key resolves to launch directory workDir for TRUST_FOLDER, TRUST_PARENT, and DO_NOT_TRUST", func(t *testing.T) {
		_, wsPath, root, writeTrust := setupTrustFixture(t)

		// Empty key TRUST_FOLDER -> trusts workDir (workspace provider).
		writeTrust(`{"": "TRUST_FOLDER"}`)
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(empty TRUST_FOLDER): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("empty TRUST_FOLDER endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// Empty key TRUST_PARENT -> path.dirname("") == "." -> resolves to workDir (workspace provider).
		writeTrust(`{"": "TRUST_PARENT"}`)
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(empty TRUST_PARENT): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("empty TRUST_PARENT endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// Empty key DO_NOT_TRUST beats parent TRUST_FOLDER and ties with exact workspace TRUST_FOLDER -> user provider.
		writeTrust(fmt.Sprintf(`{"": "DO_NOT_TRUST", %q: "TRUST_FOLDER"}`, filepath.Dir(wsPath)))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(empty DO_NOT_TRUST vs parent): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("empty DO_NOT_TRUST vs parent endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}

		writeTrust(fmt.Sprintf(`{"": "DO_NOT_TRUST", %q: "TRUST_FOLDER"}`, wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(empty DO_NOT_TRUST tie): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("empty DO_NOT_TRUST tie endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}
	})
}

func TestFix22HarnessReentryExistsAndHugeNumberTrustRules(t *testing.T) {
	setupTrustFixture := func(t *testing.T) (baseDir, wsPath string, root *os.Root, writeTrust func(body string)) {
		t.Helper()
		baseDir = t.TempDir()
		homeDir := filepath.Join(baseDir, "home")
		wsPath = filepath.Join(baseDir, "ws")
		if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		for _, k := range []string{"QWEN_HOME", "QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH"} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
		if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(`{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "user-model"},
			"modelProviders": {"openai": [{"id": "user-model", "baseUrl": "https://user.example.com/v1"}]}
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(`{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "ws-model"},
			"modelProviders": {"openai": [{"id": "ws-model", "baseUrl": "http://127.0.0.1:8241/v1"}]}
		}`), 0o600); err != nil {
			t.Fatal(err)
		}
		var err error
		root, err = os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		writeTrust = func(body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "trustedFolders.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return baseDir, wsPath, root, writeTrust
	}

	t.Run("Finding 3: workspace re-entry symlink with absent kernel target omits realpath variant matching Node fs.realpathSync", func(t *testing.T) {
		baseDir, wsPath, root, writeTrust := setupTrustFixture(t)
		realWS, err := filepath.EvalSymlinks(wsPath)
		if err != nil {
			t.Fatal(err)
		}

		// Construct ws/s -> ../ext/mid/../to_ws where:
		// - ext/mid -> ws/sub/a (exists)
		// - ext/to_ws -> ws (exists, so lexical ../ext/mid/../to_ws -> ../ext/to_ws -> ws!)
		// - ws/sub/to_ws is ABSENT, so kernel stat(ws/s) -> ws/sub/a/../to_ws -> ws/sub/to_ws fails ENOENT!
		extDir := filepath.Join(baseDir, "ext")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, "sub", "a"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(wsPath, "sub", "a"), filepath.Join(extDir, "mid")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(wsPath, filepath.Join(extDir, "to_ws")); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(wsPath, "s")
		if err := os.Symlink("../ext/mid/../to_ws", linkPath); err != nil {
			t.Fatal(err)
		}

		// Inventory helper MUST still report inside=true for absent re-entered path, while WithExists reports exists=false.
		escapedTarget := extDir + "/mid/../to_ws"
		relInv, insideInv, invErr := resolveExternalPathIntoWorkspace(root, wsPath, realWS, escapedTarget, false)
		if invErr != nil || !insideInv || relInv != "sub/to_ws" {
			t.Fatalf("resolveExternalPathIntoWorkspace(absent re-entry) = (%q, %v, %v), want (\"sub/to_ws\", true, nil)", relInv, insideInv, invErr)
		}
		relEx, insideEx, existsEx, exErr := resolveExternalPathIntoWorkspaceWithExists(root, wsPath, realWS, escapedTarget, false)
		if exErr != nil || !insideEx || existsEx || relEx != "sub/to_ws" {
			t.Fatalf("resolveExternalPathIntoWorkspaceWithExists(absent re-entry) = (%q, %v, %v, %v), want (\"sub/to_ws\", true, false, nil)", relEx, insideEx, existsEx, exErr)
		}

		// Trust variants must omit the nonexistent realpath variant (matching Node fs.realpathSync ENOENT).
		variants, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, linkPath, wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(absent re-entry): %v", err)
		}
		if len(variants) != 1 || variants[0] != filepath.Clean(linkPath) {
			t.Fatalf("qwenTrustPathVariantsInRoot(absent re-entry) = %v, want only [%q]", variants, filepath.Clean(linkPath))
		}

		writeTrust(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, linkPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(absent re-entry): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("absent re-entry endpoint = (%q, %v), want untrusted user provider https://user.example.com/v1", ep, ok)
		}

		// Positive control: once kernel-order target ws/sub/to_ws EXISTS, Node binding.stat succeeds
		// and lexical normalization resolves ws/s -> ext/to_ws -> ws, trusting the workspace.
		if err := os.MkdirAll(filepath.Join(wsPath, "sub", "to_ws"), 0o755); err != nil {
			t.Fatal(err)
		}
		variantsPos, err := qwenTrustPathVariantsInRoot(root, wsPath, realWS, linkPath, wsPath)
		if err != nil {
			t.Fatalf("qwenTrustPathVariantsInRoot(existing re-entry): %v", err)
		}
		foundRealWS := false
		for _, v := range variantsPos {
			if v == filepath.Clean(realWS) {
				foundRealWS = true
				break
			}
		}
		if !foundRealWS {
			t.Fatalf("qwenTrustPathVariantsInRoot(existing re-entry) = %v, want variant %q", variantsPos, filepath.Clean(realWS))
		}
		cfgPos, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(existing re-entry): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfgPos); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("existing re-entry endpoint = (%q, %v), want trusted workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}
	})

	t.Run("Finding 4: out-of-range JSON numbers like 1e309 in trustedFolders.json skip cleanly without dropping valid sibling rules", func(t *testing.T) {
		_, wsPath, root, writeTrust := setupTrustFixture(t)

		writeTrust(fmt.Sprintf(`{"/huge": 1e309, "/neg-huge": -1e309, "/null-val": null, %q: "TRUST_FOLDER"}`, wsPath))
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(1e309 sibling allow): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("1e309 sibling allow endpoint = (%q, %v), want workspace provider http://127.0.0.1:8241/v1", ep, ok)
		}

		// Explicit DO_NOT_TRUST sibling alongside 1e309 still overrides parent TRUST_FOLDER.
		writeTrust(fmt.Sprintf(`{"/huge": 1e309, %q: "TRUST_FOLDER", %q: "DO_NOT_TRUST"}`, filepath.Dir(wsPath), wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(1e309 sibling deny): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("1e309 sibling deny endpoint = (%q, %v), want user provider https://user.example.com/v1", ep, ok)
		}

		// Malformed JSON control must still return undecided (user provider).
		writeTrust(fmt.Sprintf(`{"/bad": , %q: "TRUST_FOLDER"}`, wsPath))
		cfg, err = LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(malformed JSON): %v", err)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || ep != "https://user.example.com/v1" {
			t.Fatalf("malformed JSON endpoint = (%q, %v), want undecided user provider https://user.example.com/v1", ep, ok)
		}
	})
}

func TestFix23HarnessJSONCParity(t *testing.T) {
	t.Run("sanitizeJSONC direct syntax parity table", func(t *testing.T) {
		validCases := []struct {
			name string
			raw  string
		}{
			{name: "cr_line_comment", raw: "// note\r{\"/ws\":\"TRUST_FOLDER\"}"},
			{name: "crlf_line_comment", raw: "// note\r\n{\"/ws\":\"TRUST_FOLDER\"}"},
			{name: "lf_line_comment", raw: "// note\n{\"/ws\":\"TRUST_FOLDER\"}"},
			{name: "eof_line_comment", raw: "{\"/ws\":\"TRUST_FOLDER\"}//eof"},
			{name: "empty_block_comment", raw: "/**/{}"},
			{name: "triple_star_block_comment", raw: "/***/{}"},
			{name: "comments_inside_strings", raw: `{"a":"// not a comment /* neither */",}`},
			{name: "valid_trailing_comma_object", raw: `{"/ws":"TRUST_FOLDER",}`},
			{name: "valid_trailing_comma_cr_comment", raw: "{\"a\":1, // c\r}"},
			{name: "valid_trailing_comma_array_block_comment", raw: `[1, /* c */ ]`},
			{name: "valid_trailing_comma_huge_number", raw: `{"/huge":1e309,"/ws":"TRUST_FOLDER",}`},
			{name: "valid_single_bom", raw: "\xef\xbb\xbf{\"a\":1,}"},
			{name: "valid_nested_trailing_commas", raw: `{"a":[1,2,],"b":{},}`},
		}
		for _, tc := range validCases {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				clean, err := sanitizeJSONC([]byte(tc.raw))
				if err != nil {
					t.Fatalf("sanitizeJSONC(%q) unexpected error: %v", tc.raw, err)
				}
				var rawObj json.RawMessage
				if err := json.Unmarshal(clean, &rawObj); err != nil {
					t.Fatalf("json.Unmarshal(sanitizeJSONC(%q) = %q) failed: %v", tc.raw, string(clean), err)
				}
			})
		}

		invalidCases := []struct {
			name string
			raw  string
		}{
			{name: "unclosed_block_after_obj", raw: `{} /* unclosed`},
			{name: "slash_star_slash_after_obj", raw: `{} /*/`},
			{name: "bare_open_block", raw: `/*`},
			{name: "unclosed_block_after_key", raw: `{"a":1}/*`},
			{name: "comma_only_object", raw: `{,}`},
			{name: "comma_only_array", raw: `[,]`},
			{name: "double_trailing_comma_array", raw: `[1,,]`},
			{name: "double_trailing_comma_object", raw: `{"a":1,,}`},
			{name: "colon_comma_object", raw: `{"a":,}`},
			{name: "comment_then_comma_object", raw: `{/*c*/,}`},
			{name: "nested_comma_only_array", raw: `{"a":[,]}`},
			{name: "leading_comma", raw: `,}`},
			{name: "double_bom", raw: "\xef\xbb\xbf\xef\xbb\xbf{}"},
			{name: "block_comment_no_token_merge_num", raw: `{"a":1/*c*/2}`},
			{name: "block_comment_no_token_merge_ident", raw: `{"a":tru/*c*/e}`},
		}
		for _, tc := range invalidCases {
			t.Run("invalid/"+tc.name, func(t *testing.T) {
				clean, err := sanitizeJSONC([]byte(tc.raw))
				if err != nil {
					return
				}
				var rawObj json.RawMessage
				if uerr := json.Unmarshal(clean, &rawObj); uerr == nil {
					t.Fatalf("expected error for %q, but sanitizeJSONC produced valid JSON %q", tc.raw, string(clean))
				}
			})
		}
	})

	t.Run("CR CRLF LF EOF comments and malformed JSONC affect trust and settings identically to Qwen", func(t *testing.T) {
		baseDir := t.TempDir()
		homeDir := filepath.Join(baseDir, "home")
		wsPath := filepath.Join(baseDir, "ws")
		if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		for _, k := range []string{"QWEN_HOME", "QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH"} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
		writeUserSettings := func(body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeWSSettings := func(body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeTrust := func(body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "trustedFolders.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		userJSON := `{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "station/weights"},
			"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "https://station.example.com/v1"}]}
		}`
		wsJSON := `{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "local/weights"},
			"modelProviders": {"openai": [{"id": "local/weights", "baseUrl": "http://127.0.0.1:8241/v1"}]}
		}`
		writeUserSettings(userJSON)
		writeWSSettings(wsJSON)

		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		// Valid CR, CRLF, LF, EOF comments, empty block comment, and valid trailing comma + 1e309
		// must all select workspace local/weights + local endpoint locality.
		validTrustCases := []struct {
			name string
			body string
		}{
			{name: "cr_comment", body: fmt.Sprintf("// note\r{%q:\"TRUST_FOLDER\"}", wsPath)},
			{name: "crlf_comment", body: fmt.Sprintf("// note\r\n{%q:\"TRUST_FOLDER\"}", wsPath)},
			{name: "lf_comment", body: fmt.Sprintf("// note\n{%q:\"TRUST_FOLDER\"}", wsPath)},
			{name: "eof_comment", body: fmt.Sprintf("{%q:\"TRUST_FOLDER\"}// eof", wsPath)},
			{name: "empty_block_and_trailing_comma", body: fmt.Sprintf("/**/{%q:\"TRUST_FOLDER\", // c\r}", wsPath)},
			{name: "huge_number_and_trailing_comma", body: fmt.Sprintf("{\"/huge\":1e309,\"/neg\":-1e309,%q:\"TRUST_FOLDER\",}", wsPath)},
		}
		for _, tc := range validTrustCases {
			t.Run("trust_valid/"+tc.name, func(t *testing.T) {
				writeTrust(tc.body)
				cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
				if err != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s): %v", tc.name, err)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("", cfg)
				if !ok || model != "local/weights" || ep != "http://127.0.0.1:8241/v1" {
					t.Fatalf("%s resolved = (model=%q, ep=%q, ok=%v), want (local/weights, http://127.0.0.1:8241/v1, true)", tc.name, model, ep, ok)
				}
			})
		}

		// settings.json uses Qwen 0.29.5 strip-json-comments + strict JSON.parse + malformed-layer
		// fallback to {} (NOT jsonc-parser), so bare CR after // eats the object and falls back
		// to the user remote provider, while LF/CRLF // and unclosed /* or /*/ succeed.
		writeTrust(fmt.Sprintf("{%q:\"TRUST_FOLDER\"}", wsPath))
		writeWSSettings("// ws comment\r" + wsJSON)
		cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
		if err != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(CR comment in ws settings): %v", err)
		}
		if _, model, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || model != "station/weights" || ep != "https://station.example.com/v1" {
			t.Fatalf("CR ws settings = (%q, %q, %v), want user fallback (station/weights, https://station.example.com/v1, true)", model, ep, ok)
		}
		writeWSSettings(wsJSON)

		// Invalid block comments and misplaced commas in trustedFolders.json must fail parsing
		// and fall back to undecided (user remote provider).
		invalidTrustCases := []struct {
			name string
			body string
		}{
			{name: "unclosed_block", body: fmt.Sprintf("{%q:\"TRUST_FOLDER\"} /* unclosed", wsPath)},
			{name: "slash_star_slash", body: fmt.Sprintf("{%q:\"TRUST_FOLDER\"} /*/", wsPath)},
			{name: "comma_only", body: `{,}`},
			{name: "double_comma", body: fmt.Sprintf("{%q:\"TRUST_FOLDER\",,}", wsPath)},
			{name: "comment_comma", body: `{/*c*/,}`},
		}
		for _, tc := range invalidTrustCases {
			t.Run("trust_invalid/"+tc.name, func(t *testing.T) {
				writeTrust(tc.body)
				cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
				if err != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s): %v", tc.name, err)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("", cfg)
				if !ok || model != "station/weights" || ep != "https://station.example.com/v1" {
					t.Fatalf("%s resolved = (model=%q, ep=%q, ok=%v), want undecided user (station/weights, https://station.example.com/v1, true)", tc.name, model, ep, ok)
				}
			})
		}

		// Malformed workspace settings.json falls back to empty {} (user remote provider),
		// while appended unclosed /* and /*/ succeed (strip-json-comments parity).
		writeTrust(fmt.Sprintf("{%q:\"TRUST_FOLDER\"}", wsPath))
		for _, okBody := range []string{wsJSON + " /* unclosed", wsJSON + " /*/"} {
			writeWSSettings(okBody)
			cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
			if err != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(ws settings %q): %v", okBody, err)
			}
			if _, model, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || model != "local/weights" || ep != "http://127.0.0.1:8241/v1" {
				t.Fatalf("ws settings %q = (%q, %q, %v), want local/weights", okBody, model, ep, ok)
			}
		}
		for _, bad := range []string{`{,}`, `{"a":1,,}`, `{/*c*/,}`, `[]`, `null`, ``} {
			writeWSSettings(bad)
			cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
			if err != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(malformed ws settings %q) unexpected error: %v", bad, err)
			}
			if _, model, ep, ok := ResolveQwenActiveEndpoint("", cfg); !ok || model != "station/weights" || ep != "https://station.example.com/v1" {
				t.Fatalf("malformed ws settings %q = (%q, %q, %v), want user fallback station/weights", bad, model, ep, ok)
			}
		}
	})
}

func TestFix24SettingsLoaderAndCorruptedRecovery(t *testing.T) {
	t.Run("stripSettingsJSONComments direct parity with Qwen 0.29.5 strip-json-comments", func(t *testing.T) {
		validCases := []struct {
			name string
			raw  string
		}{
			{name: "ordinary", raw: `{"a":1}`},
			{name: "bom", raw: "\xef\xbb\xbf" + `{"a":1}`},
			{name: "lf_line_comment", raw: "// c\n{\"a\":1}"},
			{name: "crlf_line_comment", raw: "// c\r\n{\"a\":1}"},
			{name: "eof_line_comment", raw: `{"a":1}// eof`},
			{name: "closed_block", raw: `/* c */{"a":1}`},
			{name: "empty_block", raw: `/**/{"a":1}`},
			{name: "unclosed_block_after_obj", raw: `{"a":1} /* unclosed`},
			{name: "slash_star_slash_after_obj", raw: `{"a":1} /*/`},
			{name: "quoted_delimiters", raw: `{"a":"// /* */","b":"esc\" // still str","c":"esc\\"} // real`},
		}
		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				stripped := stripSettingsJSONComments([]byte(tc.raw))
				if _, err := parseOrderedJSONObject(stripped); err != nil {
					t.Fatalf("parseOrderedJSONObject(stripSettingsJSONComments(%q) = %q) failed: %v", tc.raw, string(stripped), err)
				}
			})
		}

		invalidCases := []struct {
			name string
			raw  string
		}{
			{name: "bare_cr_eats_object", raw: "// c\r{\"a\":1}"},
			{name: "trailing_comma_object", raw: `{"a":1,}`},
			{name: "trailing_comma_array", raw: `{"a":[1,]}`},
			{name: "comma_only", raw: `{,}`},
			{name: "root_array", raw: `[1,2]`},
			{name: "root_null", raw: `null`},
			{name: "empty", raw: ``},
			{name: "js_nbsp_preserved_in_comment", raw: "/*\u00a0*/{\"a\":1}"},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				stripped := stripSettingsJSONComments([]byte(tc.raw))
				if obj, err := parseOrderedJSONObject(stripped); err == nil {
					t.Fatalf("expected parse error for %q (stripped=%q), got %+v", tc.raw, string(stripped), obj)
				}
			})
		}
	})

	t.Run("Finding 1: all 5 Astra settings.json table rows and security fail-closed errors", func(t *testing.T) {
		for _, k := range []string{
			"QWEN_HOME", "QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH", "OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		qwenHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qwenHome, 0o755); err != nil {
			t.Fatal(err)
		}
		userJSON := `{
			"security": {"folderTrust": {"enabled": true}, "auth": {"selectedType": "openai"}},
			"model": {"name": "station/weights"},
			"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "https://station.example.com/v1"}]}
		}`
		if err := os.WriteFile(filepath.Join(qwenHome, "settings.json"), []byte(userJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		wsPath := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wsPath, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qwenHome, "trustedFolders.json"), []byte(fmt.Sprintf("{%q:\"TRUST_FOLDER\"}", wsPath)), 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(wsPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		wsBase := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]}}`
		wsTrailingObj := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]},}`
		wsTrailingArr := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"},]}}`

		cases := []struct {
			name   string
			body   string
			wantEP string
		}{
			{name: "ordinary_json", body: wsBase, wantEP: "http://127.0.0.1:8241/v1"},
			{name: "lf_line_comment", body: "// note\n" + wsBase, wantEP: "http://127.0.0.1:8241/v1"},
			{name: "crlf_line_comment", body: "// note\r\n" + wsBase, wantEP: "http://127.0.0.1:8241/v1"},
			{name: "bare_cr_after_comment", body: "// note\r" + wsBase, wantEP: "https://station.example.com/v1"},
			{name: "trailing_comma_object", body: wsTrailingObj, wantEP: "https://station.example.com/v1"},
			{name: "trailing_comma_array", body: wsTrailingArr, wantEP: "https://station.example.com/v1"},
			{name: "unclosed_block_comment", body: wsBase + " /* unclosed", wantEP: "http://127.0.0.1:8241/v1"},
			{name: "slash_star_slash", body: wsBase + " /*/", wantEP: "http://127.0.0.1:8241/v1"},
			{name: "malformed_comma_only", body: `{,}`, wantEP: "https://station.example.com/v1"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
				if err != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s): %v", tc.name, err)
				}
				if cfg.WorkspaceDiscoveryErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) WorkspaceDiscoveryErr = %v, want nil", tc.name, cfg.WorkspaceDiscoveryErr)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", cfg)
				if !ok || model != "station/weights" || ep != tc.wantEP {
					t.Fatalf("%s resolved = (model=%q, ep=%q, ok=%v), want (station/weights, %q, true)", tc.name, model, ep, ok, tc.wantEP)
				}
			})
		}

		// Security errors on workspace settings.json MUST still fail closed!
		t.Run("security_oversized_fails_closed", func(t *testing.T) {
			big := make([]byte, maxQwenSettingsFileBytes+64)
			for i := range big {
				big[i] = ' '
			}
			big[0], big[len(big)-1] = '{', '}'
			if err := os.WriteFile(filepath.Join(wsPath, ".qwen", "settings.json"), big, 0o600); err != nil {
				t.Fatal(err)
			}
			snap, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
			if err == nil || snap.WorkspaceDiscoveryErr == nil {
				t.Fatalf("oversized workspace settings.json = (err=%v, discErr=%v), want both non-nil", err, snap.WorkspaceDiscoveryErr)
			}
		})

		t.Run("security_chmod_0000_fails_closed", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("running as root bypasses chmod 0000")
			}
			p := filepath.Join(wsPath, ".qwen", "settings.json")
			if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
			snap, err := LoadEffectiveQwenSettingsInRoot(root, wsPath)
			if err == nil || snap.WorkspaceDiscoveryErr == nil {
				t.Fatalf("chmod 0000 workspace settings.json = (err=%v, discErr=%v), want both non-nil", err, snap.WorkspaceDiscoveryErr)
			}
		})

		t.Run("security_fifo_fails_closed_nonblocking", func(t *testing.T) {
			p := filepath.Join(wsPath, ".qwen", "settings.json")
			_ = os.Remove(p)
			if err := unix.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(p) })
			done := make(chan struct{})
			var snap QwenSettings
			var lerr error
			go func() {
				snap, lerr = LoadEffectiveQwenSettingsInRoot(root, wsPath)
				close(done)
			}()
			select {
			case <-done:
				if lerr == nil || snap.WorkspaceDiscoveryErr == nil {
					t.Fatalf("FIFO workspace settings.json = (err=%v, discErr=%v), want both non-nil", lerr, snap.WorkspaceDiscoveryErr)
				}
			case <-hangtest.TimedOut():
				hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked on FIFO workspace settings.json")
			}
		})
	})

	t.Run("Finding 2: settings.json.corrupted classification, git exclude, and discovery", func(t *testing.T) {
		if !IsQwenSensitiveConfigFileName("settings.json.corrupted") {
			t.Fatal("IsQwenSensitiveConfigFileName(settings.json.corrupted) = false, want true")
		}
		for _, unrelated := range []string{
			"app.corrupted",
			"notes.json.corrupted",
			"notes.corrupted",
			"settings.json.corrupted.bak",
			"settings.json.corrupted.lock",
			"trustedFolders.json.corrupted",
		} {
			if IsQwenSensitiveConfigFileName(unrelated) {
				t.Fatalf("IsQwenSensitiveConfigFileName(%q) = true, want false", unrelated)
			}
		}
		if IsQwenLockDirName("settings.json.corrupted.lock") {
			t.Fatal("IsQwenLockDirName(settings.json.corrupted.lock) = true, want false")
		}
		foundExclude := false
		for _, pat := range QwenHomeGitExcludePatterns() {
			if pat == "settings.json.corrupted" {
				foundExclude = true
				break
			}
		}
		if !foundExclude {
			t.Fatalf("QwenHomeGitExcludePatterns() missing settings.json.corrupted: %v", QwenHomeGitExcludePatterns())
		}

		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "custom-home"), 0o755); err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string]string{
			".qwen/settings.json.corrupted":       "{,}",
			".qwen/notes.corrupted":               "keep",
			"custom-home/settings.json.corrupted": "{,}",
			"custom-home/notes.json.corrupted":    "keep",
			"app.corrupted":                       "keep",
		} {
			if err := os.WriteFile(filepath.Join(ws, rel), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("QWEN_HOME", "./custom-home")
		root, err := os.OpenRoot(ws)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, ws)
		if err != nil {
			t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot: %v", err)
		}
		gotSet := map[string]bool{}
		for _, p := range disc.RelPaths {
			gotSet[p] = true
		}
		for _, want := range []string{".qwen/settings.json.corrupted", "custom-home/settings.json.corrupted"} {
			if !gotSet[want] {
				t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot missing %q in %v", want, disc.RelPaths)
			}
		}
		for _, unwanted := range []string{".qwen/notes.corrupted", "custom-home/notes.json.corrupted", "app.corrupted"} {
			if gotSet[unwanted] {
				t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot unexpectedly included %q in %v", unwanted, disc.RelPaths)
			}
		}
	})
}

func TestFix25OperatorSettingsLoadErrAndWorkspaceRecovery(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	loopbackJSON := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8241/v1"}]}}`

	type placement struct {
		name           string
		scope          string // "user", "system", "systemDefaults"
		workspaceLocal bool
		badBody        string
	}
	placements := []placement{
		{name: "user_external_malformed", scope: "user", workspaceLocal: false, badBody: `{,}`},
		{name: "user_workspace_local_malformed", scope: "user", workspaceLocal: true, badBody: `{,}`},
		{name: "system_external_malformed", scope: "system", workspaceLocal: false, badBody: `{,}`},
		{name: "system_workspace_local_malformed", scope: "system", workspaceLocal: true, badBody: `{,}`},
		{name: "system_defaults_external_malformed", scope: "systemDefaults", workspaceLocal: false, badBody: `{,}`},
		{name: "system_defaults_workspace_local_malformed", scope: "systemDefaults", workspaceLocal: true, badBody: `{,}`},
		{name: "user_external_array_non_object", scope: "user", workspaceLocal: false, badBody: `[]`},
		{name: "system_external_null_non_object", scope: "system", workspaceLocal: false, badBody: `null`},
	}

	for _, tc := range placements {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			extDir := t.TempDir()
			wsDir := t.TempDir()
			t.Setenv("HOME", extDir)

			extUserDir := filepath.Join(extDir, "user-home")
			extSysPath := filepath.Join(extDir, "sys", "settings.json")
			extDefPath := filepath.Join(extDir, "sys", "system-defaults.json")
			for _, d := range []string{extUserDir, filepath.Dir(extSysPath), filepath.Join(wsDir, "ws-user"), filepath.Join(wsDir, "ws-sys")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// Put valid loopback settings in a second operator layer so any discarded error would falsely resolve local!
			userPath := filepath.Join(extUserDir, "settings.json")
			sysPath := extSysPath
			defPath := extDefPath
			t.Setenv("QWEN_HOME", extUserDir)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", extSysPath)
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", extDefPath)

			switch tc.scope {
			case "user":
				if tc.workspaceLocal {
					t.Setenv("QWEN_HOME", "./ws-user")
					userPath = filepath.Join(wsDir, "ws-user", "settings.json")
				}
				if err := os.WriteFile(userPath, []byte(tc.badBody), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(sysPath, []byte(loopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			case "system":
				if tc.workspaceLocal {
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./ws-sys/settings.json")
					sysPath = filepath.Join(wsDir, "ws-sys", "settings.json")
				}
				if err := os.WriteFile(sysPath, []byte(tc.badBody), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(userPath, []byte(loopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			case "systemDefaults":
				if tc.workspaceLocal {
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./ws-sys/system-defaults.json")
					defPath = filepath.Join(wsDir, "ws-sys", "system-defaults.json")
				}
				if err := os.WriteFile(defPath, []byte(tc.badBody), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(userPath, []byte(loopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			root, err := os.OpenRoot(wsDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if err == nil || snap.LoadErr == nil {
				t.Fatalf("%s: LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil", tc.name, err, snap.LoadErr)
			}
			if snap.WorkspaceDiscoveryErr != nil {
				t.Fatalf("%s: pure parse/non-object error set WorkspaceDiscoveryErr=%v, want nil", tc.name, snap.WorkspaceDiscoveryErr)
			}
			if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || auth != "" || model != "" || ep != "" {
				t.Fatalf("%s: ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", tc.name, auth, model, ep, ok)
			}
		})
	}

	t.Run("workspace_malformed_still_recovers_to_valid_operator_layer", func(t *testing.T) {
		clearEnv(t)
		extDir := t.TempDir()
		wsDir := t.TempDir()
		t.Setenv("HOME", extDir)
		userDir := filepath.Join(extDir, "user-home")
		if err := os.MkdirAll(userDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QWEN_HOME", userDir)
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "missing-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(extDir, "missing-def.json"))
		if err := os.WriteFile(filepath.Join(userDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{,}`), 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if err != nil || snap.LoadErr != nil || snap.WorkspaceDiscoveryErr != nil {
			t.Fatalf("workspace malformed recovery = (err=%v, LoadErr=%v, discErr=%v), want all nil", err, snap.LoadErr, snap.WorkspaceDiscoveryErr)
		}
		if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8241/v1" {
			t.Fatalf("workspace malformed recovery resolved = (%q, %q, %v), want loopback", model, ep, ok)
		}
	})
}

func TestFix26OperatorExecutionSandboxAndENOTDIR(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
			"FS_MODE", "NET_MODE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	loopbackJSON := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`

	t.Run("Finding 1: invalid operator tools.executionSandbox fails via LoadErr across all 3 scopes before merge or env interpolation", func(t *testing.T) {
		invalidPolicies := []struct {
			name string
			body string
		}{
			{name: "missing_network", body: `{"tools":{"executionSandbox":{"filesystem":"read-only"}}}`},
			{name: "missing_filesystem", body: `{"tools":{"executionSandbox":{"network":"closed"}}}`},
			{name: "unknown_field", body: `{"tools":{"executionSandbox":{"filesystem":"read-only","network":"closed","extra":true}}}`},
			{name: "invalid_backend", body: `{"tools":{"executionSandbox":{"filesystem":"read-only","network":"closed","backend":"docker"}}}`},
			{name: "null_backend", body: `{"tools":{"executionSandbox":{"filesystem":"read-only","network":"closed","backend":null}}}`},
			{name: "null_policy", body: `{"tools":{"executionSandbox":null}}`},
			{name: "array_policy", body: `{"tools":{"executionSandbox":[]}}`},
			{name: "env_var_literal_not_interpolated", body: `{"tools":{"executionSandbox":{"filesystem":"$FS_MODE","network":"$NET_MODE"}}}`},
		}
		scopes := []struct {
			scope          string
			workspaceLocal bool
		}{
			{scope: "systemDefaults", workspaceLocal: false},
			{scope: "systemDefaults", workspaceLocal: true},
			{scope: "user", workspaceLocal: false},
			{scope: "user", workspaceLocal: true},
			{scope: "system", workspaceLocal: false},
			{scope: "system", workspaceLocal: true},
		}

		for _, sc := range scopes {
			for _, pol := range invalidPolicies {
				name := sc.scope
				if sc.workspaceLocal {
					name += "_local_" + pol.name
				} else {
					name += "_ext_" + pol.name
				}
				t.Run(name, func(t *testing.T) {
					clearEnv(t)
					t.Setenv("FS_MODE", "read-only")
					t.Setenv("NET_MODE", "closed")
					extDir := t.TempDir()
					wsDir := t.TempDir()
					t.Setenv("HOME", extDir)

					extUserDir := filepath.Join(extDir, "user-home")
					extSysDir := filepath.Join(extDir, "sys")
					for _, d := range []string{extUserDir, extSysDir, filepath.Join(wsDir, "ws-user"), filepath.Join(wsDir, "ws-sys")} {
						if err := os.MkdirAll(d, 0o755); err != nil {
							t.Fatal(err)
						}
					}
					extSysPath := filepath.Join(extSysDir, "settings.json")
					extDefPath := filepath.Join(extSysDir, "system-defaults.json")
					t.Setenv("QWEN_HOME", extUserDir)
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", extSysPath)
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", extDefPath)

					switch sc.scope {
					case "systemDefaults":
						target := extDefPath
						if sc.workspaceLocal {
							t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./ws-sys/system-defaults.json")
							target = filepath.Join(wsDir, "ws-sys", "system-defaults.json")
						}
						if err := os.WriteFile(target, []byte(pol.body), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(extUserDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
							t.Fatal(err)
						}
					case "user":
						target := filepath.Join(extUserDir, "settings.json")
						if sc.workspaceLocal {
							t.Setenv("QWEN_HOME", "./ws-user")
							target = filepath.Join(wsDir, "ws-user", "settings.json")
						}
						if err := os.WriteFile(target, []byte(pol.body), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(extSysPath, []byte(loopbackJSON), 0o600); err != nil {
							t.Fatal(err)
						}
					case "system":
						target := extSysPath
						if sc.workspaceLocal {
							t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./ws-sys/settings.json")
							target = filepath.Join(wsDir, "ws-sys", "settings.json")
						}
						if err := os.WriteFile(target, []byte(pol.body), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(extUserDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
							t.Fatal(err)
						}
					}

					root, err := os.OpenRoot(wsDir)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = root.Close() })

					snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if err == nil || snap.LoadErr == nil {
						t.Fatalf("%s: LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil", name, err, snap.LoadErr)
					}
					if snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("%s: WorkspaceDiscoveryErr = %v, want nil", name, snap.WorkspaceDiscoveryErr)
					}
					if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || auth != "" || model != "" || ep != "" {
						t.Fatalf("%s: ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", name, auth, model, ep, ok)
					}
				})
			}
		}

		t.Run("valid_operator_policy_and_invalid_workspace_policy_both_succeed", func(t *testing.T) {
			clearEnv(t)
			extDir := t.TempDir()
			wsDir := t.TempDir()
			t.Setenv("HOME", extDir)
			userDir := filepath.Join(extDir, "user-home")
			sysDir := filepath.Join(extDir, "sys")
			for _, d := range []string{userDir, sysDir, filepath.Join(wsDir, ".qwen")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("QWEN_HOME", userDir)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "settings.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "system-defaults.json"))

			if err := os.WriteFile(filepath.Join(sysDir, "system-defaults.json"), []byte(`{"tools":{"executionSandbox":{"filesystem":"read-only","network":"closed","backend":"auto"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(userDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			// Workspace scope is NOT validated by selectOperatorExecutionSandbox.
			if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(`{"tools":{"executionSandbox":{"filesystem":"read-only"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}

			root, err := os.OpenRoot(wsDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if err != nil || snap.LoadErr != nil || snap.WorkspaceDiscoveryErr != nil {
				t.Fatalf("valid policy load = (err=%v, LoadErr=%v, discErr=%v), want all nil", err, snap.LoadErr, snap.WorkspaceDiscoveryErr)
			}
			if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8242/v1" {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want loopback", model, ep, ok)
			}
		})
	})

	t.Run("Finding 2: preserve ENOTDIR vs ENOENT on workspace-local, home, and external operator settings paths", func(t *testing.T) {
		enotdirCases := []struct {
			name  string
			setup func(t *testing.T, extDir, wsDir string)
		}{
			{
				name: "workspace_local_system_settings_enotdir",
				setup: func(t *testing.T, extDir, wsDir string) {
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", "./operator/settings.json")
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(extDir, "missing-def.json"))
					t.Setenv("QWEN_HOME", filepath.Join(extDir, "valid-user"))
				},
			},
			{
				name: "workspace_local_system_defaults_enotdir",
				setup: func(t *testing.T, extDir, wsDir string) {
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "missing-sys.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./operator/settings.json")
					t.Setenv("QWEN_HOME", filepath.Join(extDir, "valid-user"))
				},
			},
			{
				name: "workspace_local_qwen_home_enotdir",
				setup: func(t *testing.T, extDir, wsDir string) {
					t.Setenv("QWEN_HOME", "./operator")
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "valid-sys", "settings.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(extDir, "missing-def.json"))
				},
			},
			{
				name: "workspace_local_qwen_home_nested_enotdir",
				setup: func(t *testing.T, extDir, wsDir string) {
					t.Setenv("QWEN_HOME", "./operator/sub")
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "valid-sys", "settings.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(extDir, "missing-def.json"))
				},
			},
			{
				name: "external_system_settings_enotdir",
				setup: func(t *testing.T, extDir, wsDir string) {
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "ext-operator", "settings.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(extDir, "missing-def.json"))
					t.Setenv("QWEN_HOME", filepath.Join(extDir, "valid-user"))
				},
			},
		}

		for _, tc := range enotdirCases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				extDir := t.TempDir()
				wsDir := t.TempDir()
				t.Setenv("HOME", extDir)
				for _, d := range []string{filepath.Join(extDir, "valid-user"), filepath.Join(extDir, "valid-sys")} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(extDir, "valid-user", "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(extDir, "valid-sys", "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wsDir, "operator"), []byte("not-a-dir\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(extDir, "ext-operator"), []byte("not-a-dir\n"), 0o644); err != nil {
					t.Fatal(err)
				}

				tc.setup(t, extDir, wsDir)

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				// Discovery must NOT treat ENOTDIR on operator paths as a fatal pre-run discovery error.
				if _, derr := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsDir); derr != nil {
					t.Fatalf("%s: DiscoverWorkspaceLocalQwenConfigInRoot = %v, want nil", tc.name, derr)
				}

				snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if err == nil || snap.LoadErr == nil {
					t.Fatalf("%s: LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil", tc.name, err, snap.LoadErr)
				}
				if snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("%s: WorkspaceDiscoveryErr = %v, want nil (so lmark run still executes child and records exit 52)", tc.name, snap.WorkspaceDiscoveryErr)
				}
				if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || auth != "" || model != "" || ep != "" {
					t.Fatalf("%s: ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", tc.name, auth, model, ep, ok)
				}
			})
		}

		t.Run("genuine_enoent_missing_operator_paths_remain_optional", func(t *testing.T) {
			clearEnv(t)
			extDir := t.TempDir()
			wsDir := t.TempDir()
			t.Setenv("HOME", extDir)
			if err := os.MkdirAll(filepath.Join(extDir, "valid-sys"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(extDir, "valid-sys", "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("QWEN_HOME", "./missing")
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(extDir, "valid-sys", "settings.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", "./missing/defaults.json")

			root, err := os.OpenRoot(wsDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			snap, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if err != nil || snap.LoadErr != nil || snap.WorkspaceDiscoveryErr != nil {
				t.Fatalf("genuine ENOENT load = (err=%v, LoadErr=%v, discErr=%v), want all nil", err, snap.LoadErr, snap.WorkspaceDiscoveryErr)
			}
			if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8242/v1" {
				t.Fatalf("genuine ENOENT resolved = (%q, %q, %v), want loopback", model, ep, ok)
			}
		})
	})
}

func TestFix27TrailingSlashOperatorSettingsPaths(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	loopbackJSON := `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`

	type pathCase struct {
		name      string
		makePath  func(extDir, wsDir string) string
		wantError bool
	}

	cases := []pathCase{
		// Local optional absence (ENOENT)
		{name: "local_missing_slash", makePath: func(_, _ string) string { return "./missing/" }, wantError: false},
		{name: "local_missing_double_slash", makePath: func(_, _ string) string { return "./missing//" }, wantError: false},
		{name: "local_missing_dot", makePath: func(_, _ string) string { return "./missing/." }, wantError: false},
		{name: "local_missing_dotdot", makePath: func(_, _ string) string { return "./missing/.." }, wantError: false},
		{name: "local_sym_missing_slash", makePath: func(_, _ string) string { return "./sym_missing/" }, wantError: false},
		{name: "local_sym_to_ext_missing_slash", makePath: func(_, _ string) string { return "./sym_to_ext_missing/" }, wantError: false},

		// Local non-dir / dir / FIFO errors (ENOTDIR / EISDIR)
		{name: "local_operator_slash", makePath: func(_, _ string) string { return "./operator/" }, wantError: true},
		{name: "local_operator_double_slash", makePath: func(_, _ string) string { return "./operator//" }, wantError: true},
		{name: "local_operator_dot", makePath: func(_, _ string) string { return "./operator/." }, wantError: true},
		{name: "local_operator_dotdot", makePath: func(_, _ string) string { return "./operator/.." }, wantError: true},
		{name: "local_sym_file_slash", makePath: func(_, _ string) string { return "./sym_file/" }, wantError: true},
		{name: "local_dir_slash", makePath: func(_, _ string) string { return "./dir/" }, wantError: true},
		{name: "local_dir_dot", makePath: func(_, _ string) string { return "./dir/." }, wantError: true},
		{name: "local_dir_dotdot", makePath: func(_, _ string) string { return "./dir/.." }, wantError: true},
		{name: "local_sym_dir_slash", makePath: func(_, _ string) string { return "./sym_dir/" }, wantError: true},
		{name: "local_dot_slash", makePath: func(_, _ string) string { return "./" }, wantError: true},
		{name: "local_dot", makePath: func(_, _ string) string { return "." }, wantError: true},
		{name: "local_dotdot", makePath: func(_, _ string) string { return ".." }, wantError: true},
		{name: "local_abs_ws_exact", makePath: func(_, wsDir string) string { return wsDir }, wantError: true},
		{name: "local_abs_ws_slash", makePath: func(_, wsDir string) string { return wsDir + "/" }, wantError: true},
		{name: "local_sym_to_ext_file_slash", makePath: func(_, _ string) string { return "./sym_to_ext_file/" }, wantError: true},
		{name: "local_sym_to_ext_dir_slash", makePath: func(_, _ string) string { return "./sym_to_ext_dir/" }, wantError: true},
		{name: "local_pipe_fifo_slash", makePath: func(_, _ string) string { return "./pipe.fifo/" }, wantError: true},

		// External optional absence (ENOENT)
		{name: "ext_missing_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "missing") + "/" }, wantError: false},
		{name: "ext_missing_dot", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "missing") + "/." }, wantError: false},
		{name: "ext_missing_dotdot", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "missing") + "/.." }, wantError: false},
		{name: "ext_sym_missing_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "sym_missing") + "/" }, wantError: false},

		// External non-dir / dir / FIFO errors (ENOTDIR / EISDIR)
		{name: "ext_operator_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "operator") + "/" }, wantError: true},
		{name: "ext_operator_dot", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "operator") + "/." }, wantError: true},
		{name: "ext_operator_dotdot", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "operator") + "/.." }, wantError: true},
		{name: "ext_sym_file_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "sym_file") + "/" }, wantError: true},
		{name: "ext_dir_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "dir") + "/" }, wantError: true},
		{name: "ext_sym_dir_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "sym_dir") + "/" }, wantError: true},
		{name: "ext_pipe_fifo_slash", makePath: func(extDir, _ string) string { return filepath.Join(extDir, "pipe.fifo") + "/" }, wantError: true},
		{name: "ext_root_slash", makePath: func(_, _ string) string { return "/" }, wantError: true},
	}

	scopes := []struct {
		name   string
		envKey string
		other  string
	}{
		{name: "system", envKey: "QWEN_CODE_SYSTEM_SETTINGS_PATH", other: "QWEN_CODE_SYSTEM_DEFAULTS_PATH"},
		{name: "systemDefaults", envKey: "QWEN_CODE_SYSTEM_DEFAULTS_PATH", other: "QWEN_CODE_SYSTEM_SETTINGS_PATH"},
	}

	extDir := t.TempDir()
	wsDir := t.TempDir()

	// Setup valid user home with loopback provider.
	userDir := filepath.Join(extDir, "valid-user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Setup external fixtures.
	if err := os.WriteFile(filepath.Join(extDir, "operator"), []byte("not-a-dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extDir, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "operator"), filepath.Join(extDir, "sym_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "dir"), filepath.Join(extDir, "sym_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "missing"), filepath.Join(extDir, "sym_missing")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(extDir, "pipe.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo ext pipe.fifo: %v", err)
	}

	// Setup workspace-local fixtures.
	if err := os.WriteFile(filepath.Join(wsDir, "operator"), []byte("not-a-dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("operator", filepath.Join(wsDir, "sym_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir", filepath.Join(wsDir, "sym_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(wsDir, "sym_missing")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "operator"), filepath.Join(wsDir, "sym_to_ext_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "dir"), filepath.Join(wsDir, "sym_to_ext_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(extDir, "missing"), filepath.Join(wsDir, "sym_to_ext_missing")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(wsDir, "pipe.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo ws pipe.fifo: %v", err)
	}

	root, err := os.OpenRoot(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	for _, sc := range scopes {
		for _, tc := range cases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				clearEnv(t)
				t.Setenv("HOME", extDir)
				t.Setenv("QWEN_HOME", userDir)
				t.Setenv(sc.envKey, tc.makePath(extDir, wsDir))
				t.Setenv(sc.other, filepath.Join(extDir, "absent-other.json"))

				// Discovery must remain non-fatal for all trailing-slash/dot/FIFO operator paths.
				if _, derr := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsDir); derr != nil {
					t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot = %v, want nil", derr)
				}

				type loadRes struct {
					snap QwenSettings
					err  error
				}
				doneCh := make(chan loadRes, 1)
				go func() {
					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					doneCh <- loadRes{snap: snap, err: lerr}
				}()

				var res loadRes
				select {
				case res = <-doneCh:
				case <-hangtest.TimedOut():
					hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot timed out (blocked on FIFO/path %q)", tc.makePath(extDir, wsDir))
				}

				if res.snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("WorkspaceDiscoveryErr = %v, want nil", res.snap.WorkspaceDiscoveryErr)
				}
				if tc.wantError {
					if res.err == nil || res.snap.LoadErr == nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil", res.err, res.snap.LoadErr)
					}
					if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", res.snap); ok || auth != "" || model != "" || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", auth, model, ep, ok)
					}
					return
				}
				if res.err != nil || res.snap.LoadErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both nil", res.err, res.snap.LoadErr)
				}
				if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", res.snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8242/v1" {
					t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want loopback", model, ep, ok)
				}
			})
		}
	}
}

func TestFix28LiteralOperatorPathLimits(t *testing.T) {
	const loopbackJSON = `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE", "QWEN_MODEL",
			"OPENAI_MODEL", "OPENAI_BASE_URL", "OPENAI_API_KEY",
			"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "GEMINI_MODEL", "GOOGLE_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	extDir := t.TempDir()
	wsDir := t.TempDir()
	userDir := filepath.Join(extDir, "valid-user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(wsDir, "pipe.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo ws pipe.fifo: %v", err)
	}
	if err := unix.Mkfifo(filepath.Join(extDir, "pipe.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo ext pipe.fifo: %v", err)
	}

	root, err := os.OpenRoot(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	// Direct checkLiteralPathLimitInRoot nonblocking + NUL + overlong checks.
	t.Run("direct_check_nul_and_fifo", func(t *testing.T) {
		if err := checkLiteralPathLimitInRoot(root, "./bad\x00path"); !errors.Is(err, unix.EINVAL) {
			t.Fatalf("NUL relative path err = %v, want EINVAL", err)
		}
		if err := checkLiteralPathLimitInRoot(nil, "/bad\x00path"); !errors.Is(err, unix.EINVAL) {
			t.Fatalf("NUL absolute path err = %v, want EINVAL", err)
		}
		done := make(chan error, 1)
		go func() {
			if err := checkLiteralPathLimitInRoot(root, "./pipe.fifo"); !errors.Is(err, tasks.ErrFIFO) {
				done <- fmt.Errorf("./pipe.fifo err = %v, want tasks.ErrFIFO", err)
				return
			}
			if err := checkLiteralPathLimitInRoot(root, filepath.Join(extDir, "pipe.fifo")); !errors.Is(err, tasks.ErrFIFO) {
				done <- fmt.Errorf("ext pipe.fifo err = %v, want tasks.ErrFIFO", err)
				return
			}
			if err := checkLiteralPathLimitInRoot(root, filepath.Join(extDir, "pipe.fifo")+"/"); err != nil {
				done <- fmt.Errorf("ext pipe.fifo/ err = %v, want nil (ENOTDIR handled later)", err)
				return
			}
			done <- nil
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("FIFO checkLiteralPathLimitInRoot: %v", err)
			}
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "checkLiteralPathLimitInRoot blocked on FIFO")
		}
	})

	type pathCase struct {
		name      string
		rawPath   string
		wantError bool
		linuxOnly bool
	}

	cases := []pathCase{
		{
			name:      "rel_4094_missing_slash_ok",
			rawPath:   strings.Repeat("./", 2043) + "missing/",
			wantError: false,
			linuxOnly: true,
		},
		{
			name:      "rel_4095_missing_double_slash_ok",
			rawPath:   strings.Repeat("./", 2043) + "missing//",
			wantError: false,
			linuxOnly: true,
		},
		{
			name:      "abs_4095_missing_slash_ok",
			rawPath:   "/" + strings.Repeat("./", 2043) + "missing/",
			wantError: false,
			linuxOnly: true,
		},
		{
			name:      "rel_4096_missing_slash_enametoolong",
			rawPath:   strings.Repeat("./", 2044) + "missing/",
			wantError: true,
		},
		{
			name:      "rel_4101_settings_enametoolong",
			rawPath:   strings.Repeat("./", 2044) + "settings.json",
			wantError: true,
		},
		{
			name:      "abs_4096_missing_double_slash_enametoolong",
			rawPath:   "/" + strings.Repeat("./", 2043) + "missing//",
			wantError: true,
		},
		{
			name:      "rel_258_name_max_enametoolong",
			rawPath:   "./" + strings.Repeat("a", 256),
			wantError: true,
		},
	}

	scopes := []struct {
		name   string
		envKey string
		other  string
	}{
		{name: "system_settings", envKey: "QWEN_CODE_SYSTEM_SETTINGS_PATH", other: "QWEN_CODE_SYSTEM_DEFAULTS_PATH"},
		{name: "system_defaults", envKey: "QWEN_CODE_SYSTEM_DEFAULTS_PATH", other: "QWEN_CODE_SYSTEM_SETTINGS_PATH"},
	}

	for _, sc := range scopes {
		for _, tc := range cases {
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				if tc.linuxOnly && runtime.GOOS != "linux" {
					t.Skip("exact 4096-byte PATH_MAX boundary control is Linux-specific")
				}
				clearEnv(t)
				t.Setenv("HOME", extDir)
				t.Setenv("QWEN_HOME", userDir)
				t.Setenv(sc.envKey, tc.rawPath)
				t.Setenv(sc.other, filepath.Join(extDir, "absent-other.json"))

				if _, derr := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsDir); derr != nil {
					t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot = %v, want nil", derr)
				}

				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("WorkspaceDiscoveryErr = %v, want nil", snap.WorkspaceDiscoveryErr)
				}
				if tc.wantError {
					if lerr == nil || snap.LoadErr == nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil ENAMETOOLONG", lerr, snap.LoadErr)
					}
					if !errors.Is(lerr, unix.ENAMETOOLONG) {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot err = %v, want errors.Is(_, ENAMETOOLONG)", lerr)
					}
					if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || auth != "" || model != "" || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", auth, model, ep, ok)
					}
					return
				}
				if lerr != nil || snap.LoadErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both nil", lerr, snap.LoadErr)
				}
				if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8242/v1" {
					t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want loopback", model, ep, ok)
				}
			})
		}
	}
}

func TestFix29ExternalRelativePathLimitAndFIFODetection(t *testing.T) {
	const loopbackJSON = `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
	const extOverrideJSON = `{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8299/v1"}]}}`

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_AUTH_TYPE", "QWEN_MODEL",
			"OPENAI_MODEL", "OPENAI_BASE_URL", "OPENAI_API_KEY",
			"ANTHROPIC_MODEL", "ANTHROPIC_BASE_URL", "GEMINI_MODEL", "GOOGLE_MODEL",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH", "QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
		} {
			t.Setenv(k, "")
		}
	}

	parentDir := t.TempDir()
	wsDir := filepath.Join(parentDir, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userDir := filepath.Join(parentDir, "valid-user")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "settings.json"), []byte(loopbackJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "ext.json"), []byte(extOverrideJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	parentFIFO := filepath.Join(parentDir, "pipe.fifo")
	if err := unix.Mkfifo(parentFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo parent pipe.fifo: %v", err)
	}
	parentSymFIFO := filepath.Join(parentDir, "sym_to_fifo")
	if err := os.Symlink(parentFIFO, parentSymFIFO); err != nil {
		t.Fatalf("symlink parent sym_to_fifo: %v", err)
	}
	wsFIFO := filepath.Join(wsDir, "pipe.fifo")
	if err := unix.Mkfifo(wsFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo ws pipe.fifo: %v", err)
	}
	if err := os.Symlink(parentFIFO, filepath.Join(wsDir, "sym_to_fifo")); err != nil {
		t.Fatalf("symlink ws sym_to_fifo: %v", err)
	}

	root, err := os.OpenRoot(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	scopes := []struct {
		name   string
		envKey string
		other  string
	}{
		{name: "system_settings", envKey: "QWEN_CODE_SYSTEM_SETTINGS_PATH", other: "QWEN_CODE_SYSTEM_DEFAULTS_PATH"},
		{name: "system_defaults", envKey: "QWEN_CODE_SYSTEM_DEFAULTS_PATH", other: "QWEN_CODE_SYSTEM_SETTINGS_PATH"},
	}

	t.Run("finding2_external_relative_paths_crossing_workspace_boundary", func(t *testing.T) {
		type relCase struct {
			name      string
			rawPath   string
			wantErr   bool
			wantErrIs error
			wantEP    string
			linuxOnly bool
		}
		cases := []relCase{
			{
				name:      "rel_ext_4094_missing",
				rawPath:   "../" + strings.Repeat("./", 2042) + "missing",
				wantEP:    "http://127.0.0.1:8242/v1",
				linuxOnly: true,
			},
			{
				name:      "rel_ext_4095_slash_missing",
				rawPath:   "../" + strings.Repeat("./", 2042) + "/missing",
				wantEP:    "http://127.0.0.1:8242/v1",
				linuxOnly: true,
			},
			{
				name:      "rel_ext_4095_missing_slash",
				rawPath:   "../" + strings.Repeat("./", 2042) + "missing/",
				wantEP:    "http://127.0.0.1:8242/v1",
				linuxOnly: true,
			},
			{
				name:      "rel_ext_4096_missing_enametoolong",
				rawPath:   "../" + strings.Repeat("./", 2043) + "missing",
				wantErr:   true,
				wantErrIs: unix.ENAMETOOLONG,
			},
			{
				name:      "rel_ext_long_valid_json",
				rawPath:   "../" + strings.Repeat("./", 2040) + "ext.json",
				wantEP:    "http://127.0.0.1:8299/v1",
				linuxOnly: true,
			},
			{
				name:      "rel_ext_long_file_trailing_slash_enotdir",
				rawPath:   "../" + strings.Repeat("./", 2040) + "ext.json/",
				wantErr:   true,
				wantErrIs: unix.ENOTDIR,
				linuxOnly: true,
			},
		}

		for _, sc := range scopes {
			for _, tc := range cases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					if tc.linuxOnly && runtime.GOOS != "linux" {
						t.Skip("exact Linux PATH_MAX (4096) boundary test")
					}
					clearEnv(t)
					t.Setenv("HOME", parentDir)
					t.Setenv("QWEN_HOME", userDir)
					t.Setenv(sc.envKey, tc.rawPath)
					t.Setenv(sc.other, filepath.Join(parentDir, "absent-other.json"))

					if _, derr := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsDir); derr != nil {
						t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot = %v, want nil", derr)
					}

					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("WorkspaceDiscoveryErr = %v, want nil", snap.WorkspaceDiscoveryErr)
					}
					if snap.BlockingIOErr != nil {
						t.Fatalf("BlockingIOErr = %v, want nil", snap.BlockingIOErr)
					}
					if tc.wantErr {
						if lerr == nil || snap.LoadErr == nil {
							t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want non-nil", lerr, snap.LoadErr)
						}
						if tc.wantErrIs != nil && !errors.Is(lerr, tc.wantErrIs) {
							t.Fatalf("err = %v, want errors.Is(_, %v)", lerr, tc.wantErrIs)
						}
						if auth, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || auth != "" || model != "" || ep != "" {
							t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %q, %v), want empty/false", auth, model, ep, ok)
						}
						return
					}
					if lerr != nil || snap.LoadErr != nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want nil", lerr, snap.LoadErr)
					}
					wantEP := tc.wantEP
					if sc.envKey == "QWEN_CODE_SYSTEM_DEFAULTS_PATH" && tc.name == "rel_ext_long_valid_json" {
						// user layer overrides systemDefaults
						wantEP = "http://127.0.0.1:8242/v1"
					}
					if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != wantEP {
						t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want (station/weights, %q, true)", model, ep, ok, wantEP)
					}
				})
			}
		}
	})

	t.Run("finding3_fifo_and_symlink_to_fifo_populate_blocking_io_err", func(t *testing.T) {
		fifoCases := []struct {
			name            string
			rawPath         string
			wantBlockingErr bool
		}{
			{name: "abs_bare_fifo", rawPath: parentFIFO, wantBlockingErr: true},
			{name: "rel_ext_bare_fifo", rawPath: "../pipe.fifo", wantBlockingErr: true},
			{name: "rel_ws_bare_fifo", rawPath: "./pipe.fifo", wantBlockingErr: true},
			{name: "abs_symlink_to_fifo", rawPath: parentSymFIFO, wantBlockingErr: true},
			{name: "rel_ext_symlink_to_fifo", rawPath: "../sym_to_fifo", wantBlockingErr: true},
			{name: "rel_ws_symlink_to_fifo", rawPath: "./sym_to_fifo", wantBlockingErr: true},
			{name: "abs_fifo_trailing_slash_enotdir_control", rawPath: parentFIFO + "/", wantBlockingErr: false},
			{name: "rel_ext_fifo_trailing_slash_enotdir_control", rawPath: "../pipe.fifo/", wantBlockingErr: false},
		}

		for _, sc := range scopes {
			for _, tc := range fifoCases {
				t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
					clearEnv(t)
					t.Setenv("HOME", parentDir)
					t.Setenv("QWEN_HOME", userDir)
					t.Setenv(sc.envKey, tc.rawPath)
					t.Setenv(sc.other, filepath.Join(parentDir, "absent-other.json"))

					if _, derr := DiscoverWorkspaceLocalQwenConfigInRoot(root, wsDir); derr != nil {
						t.Fatalf("DiscoverWorkspaceLocalQwenConfigInRoot = %v, want nil", derr)
					}

					done := make(chan struct{})
					var snap QwenSettings
					var lerr error
					go func() {
						snap, lerr = LoadEffectiveQwenSettingsInRoot(root, wsDir)
						close(done)
					}()
					select {
					case <-done:
					case <-hangtest.TimedOut():
						hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked on %q", tc.rawPath)
					}

					if lerr == nil || snap.LoadErr == nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v), want both non-nil", lerr, snap.LoadErr)
					}
					if tc.wantBlockingErr {
						if !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) {
							t.Fatalf("BlockingIOErr = %v, want errors.Is(_, tasks.ErrFIFO)", snap.BlockingIOErr)
						}
					} else if snap.BlockingIOErr != nil {
						t.Fatalf("BlockingIOErr = %v, want nil for trailing-slash ENOTDIR control", snap.BlockingIOErr)
					}
				})
			}
		}

		// Also verify QWEN_HOME/settings.json, QWEN_CODE_TRUSTED_FOLDERS_PATH, and
		// QWEN_HOME/trustedFolders.json (bare FIFO and symlink-to-FIFO).
		t.Run("qwen_home_settings_fifo_and_symlink", func(t *testing.T) {
			for _, kind := range []string{"bare", "symlink"} {
				t.Run(kind, func(t *testing.T) {
					clearEnv(t)
					qHome := t.TempDir()
					dst := filepath.Join(qHome, "settings.json")
					if kind == "bare" {
						if err := unix.Mkfifo(dst, 0o600); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.Symlink(parentFIFO, dst); err != nil {
							t.Fatal(err)
						}
					}
					t.Setenv("HOME", parentDir)
					t.Setenv("QWEN_HOME", qHome)
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(parentDir, "absent-sys.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(parentDir, "absent-def.json"))

					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) {
						t.Fatalf("QWEN_HOME/settings.json (%s) = (err=%v, BlockingIOErr=%v), want tasks.ErrFIFO", kind, lerr, snap.BlockingIOErr)
					}
				})
			}
		})

		t.Run("trusted_folders_override_and_default_fifo", func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				setup func(t *testing.T, qHome string)
			}{
				{
					name: "env_override_bare_fifo",
					setup: func(t *testing.T, _ string) {
						t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", parentFIFO)
					},
				},
				{
					name: "env_override_symlink_to_fifo",
					setup: func(t *testing.T, _ string) {
						t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", parentSymFIFO)
					},
				},
				{
					name: "default_trusted_folders_bare_fifo",
					setup: func(t *testing.T, qHome string) {
						if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
							t.Fatal(err)
						}
					},
				},
				{
					name: "default_trusted_folders_symlink_to_fifo",
					setup: func(t *testing.T, qHome string) {
						if err := os.Symlink(parentFIFO, filepath.Join(qHome, "trustedFolders.json")); err != nil {
							t.Fatal(err)
						}
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					clearEnv(t)
					qHome := t.TempDir()
					const trustEnabledLoopbackJSON = `{"security":{"auth":{"selectedType":"openai"},"folderTrust":{"enabled":true}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledLoopbackJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", parentDir)
					t.Setenv("QWEN_HOME", qHome)
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(parentDir, "absent-sys.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(parentDir, "absent-def.json"))
					tc.setup(t, qHome)

					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) {
						t.Fatalf("%s = (err=%v, BlockingIOErr=%v), want tasks.ErrFIFO", tc.name, lerr, snap.BlockingIOErr)
					}
				})
			}
		})
	})
}

func TestFix30FIFOPreflightParity(t *testing.T) {
	const (
		trustDisabledJSON = `{"security":{"auth":{"selectedType":"openai"},"folderTrust":{"enabled":false}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
		trustEnabledJSON  = `{"security":{"auth":{"selectedType":"openai"},"folderTrust":{"enabled":true}},"model":{"name":"station/weights"},"modelProviders":{"openai":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8242/v1"}]}}`
		wsProviderJSON    = `{"model":{"name":"ws/weights"},"modelProviders":{"openai":[{"id":"ws/weights","baseUrl":"http://127.0.0.1:8299/v1"}]}}`
	)

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		done := make(chan struct{})
		var (
			snap QwenSettings
			err  error
		)
		go func() {
			snap, err = LoadEffectiveQwenSettingsInRoot(root, wsDir)
			close(done)
		}()
		select {
		case <-done:
			return snap, err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked on FIFO")
			return QwenSettings{}, nil
		}
	}

	t.Run("finding1_trust_file_effective_path_parity", func(t *testing.T) {
		t.Run("regular_override_shadows_unused_default_fifo", func(t *testing.T) {
			for _, kind := range []string{"bare", "symlink"} {
				t.Run(kind, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qHome := filepath.Join(homeDir, "qwen-home")
					wsDir := filepath.Join(t.TempDir(), "ws")
					if err := os.MkdirAll(qHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"), []byte(wsProviderJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					defaultTF := filepath.Join(qHome, "trustedFolders.json")
					if kind == "bare" {
						if err := unix.Mkfifo(defaultTF, 0o600); err != nil {
							t.Fatal(err)
						}
					} else {
						targetFIFO := filepath.Join(t.TempDir(), "target.fifo")
						if err := unix.Mkfifo(targetFIFO, 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(targetFIFO, defaultTF); err != nil {
							t.Fatal(err)
						}
					}
					overrideTF := filepath.Join(t.TempDir(), "override-trusted.json")
					if err := os.WriteFile(overrideTF, []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, wsDir)), 0o600); err != nil {
						t.Fatal(err)
					}

					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qHome)
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", overrideTF)
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

					root, err := os.OpenRoot(wsDir)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = root.Close() })

					snap, lerr := mustLoadNonBlocking(t, root, wsDir)
					if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("got (err=%v, LoadErr=%v, BlockingIOErr=%v, WorkspaceDiscoveryErr=%v), want all nil",
							lerr, snap.LoadErr, snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
					}
					if _, model, ep, ok := ResolveQwenActiveEndpoint("ws/weights", snap); !ok || model != "ws/weights" || ep != "http://127.0.0.1:8299/v1" {
						t.Fatalf("ResolveQwenActiveEndpoint = (%q, %q, %v), want trusted workspace provider", model, ep, ok)
					}
				})
			}
		})

		t.Run("folder_trust_disabled_allows_both_default_and_override_fifos", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			wsDir := filepath.Join(t.TempDir(), "ws")
			if err := os.MkdirAll(qHome, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(wsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
				t.Fatal(err)
			}
			overrideFIFO := filepath.Join(t.TempDir(), "override.fifo")
			if err := unix.Mkfifo(overrideFIFO, 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", overrideFIFO)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			root, err := os.OpenRoot(wsDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			snap, lerr := mustLoadNonBlocking(t, root, wsDir)
			if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
				t.Fatalf("got (err=%v, LoadErr=%v, BlockingIOErr=%v, WorkspaceDiscoveryErr=%v), want all nil",
					lerr, snap.LoadErr, snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
			}
		})

		t.Run("folder_trust_enabled_refuses_active_trust_fifo", func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				wantLocalErr bool
				setup        func(t *testing.T, homeDir, qHome, parentDir, wsDir string)
			}{
				{
					name:         "active_override_abs_bare_fifo",
					wantLocalErr: false,
					setup: func(t *testing.T, _, _, parentDir, _ string) {
						f := filepath.Join(parentDir, "tf-abs.fifo")
						if err := unix.Mkfifo(f, 0o600); err != nil {
							t.Fatal(err)
						}
						t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", f)
					},
				},
				{
					name:         "active_override_rel_ext_symlink_to_fifo",
					wantLocalErr: false,
					setup: func(t *testing.T, _, _, parentDir, _ string) {
						f := filepath.Join(parentDir, "tf-target.fifo")
						if err := unix.Mkfifo(f, 0o600); err != nil {
							t.Fatal(err)
						}
						sym := filepath.Join(parentDir, "tf-sym.json")
						if err := os.Symlink(f, sym); err != nil {
							t.Fatal(err)
						}
						t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "../tf-sym.json")
					},
				},
				{
					name:         "active_override_ws_local_bare_fifo",
					wantLocalErr: true,
					setup: func(t *testing.T, _, _, _, wsDir string) {
						f := filepath.Join(wsDir, "tf-local.fifo")
						if err := unix.Mkfifo(f, 0o600); err != nil {
							t.Fatal(err)
						}
						t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "./tf-local.fifo")
					},
				},
				{
					name:         "active_default_bare_fifo",
					wantLocalErr: false,
					setup: func(t *testing.T, _, qHome, _, _ string) {
						if err := unix.Mkfifo(filepath.Join(qHome, "trustedFolders.json"), 0o600); err != nil {
							t.Fatal(err)
						}
					},
				},
				{
					name:         "active_default_symlink_to_fifo",
					wantLocalErr: false,
					setup: func(t *testing.T, _, qHome, parentDir, _ string) {
						f := filepath.Join(parentDir, "tf-def-target.fifo")
						if err := unix.Mkfifo(f, 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(f, filepath.Join(qHome, "trustedFolders.json")); err != nil {
							t.Fatal(err)
						}
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					clearEnv(t)
					homeDir := t.TempDir()
					qHome := filepath.Join(homeDir, "qwen-home")
					parentDir := t.TempDir()
					wsDir := filepath.Join(parentDir, "ws")
					if err := os.MkdirAll(qHome, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(wsDir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					t.Setenv("HOME", homeDir)
					t.Setenv("QWEN_HOME", qHome)
					t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
					t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))
					tc.setup(t, homeDir, qHome, parentDir, wsDir)

					root, err := os.OpenRoot(wsDir)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = root.Close() })

					snap, lerr := mustLoadNonBlocking(t, root, wsDir)
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) || !errors.Is(snap.LoadErr, tasks.ErrFIFO) {
						t.Fatalf("got (err=%v, BlockingIOErr=%v, LoadErr=%v), want tasks.ErrFIFO", lerr, snap.BlockingIOErr, snap.LoadErr)
					}
					if tc.wantLocalErr && snap.WorkspaceDiscoveryErr == nil {
						t.Fatalf("WorkspaceDiscoveryErr = nil, want non-nil for workspace-local trust FIFO")
					}
					if !tc.wantLocalErr && snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("WorkspaceDiscoveryErr = %v, want nil for external trust FIFO", snap.WorkspaceDiscoveryErr)
					}
				})
			}
		})
	})

	t.Run("finding2_effective_external_dotenv_fifo_parity", func(t *testing.T) {
		type dotenvCase struct {
			name            string
			wantBlockingErr bool
			wantLocalErr    bool
			setup           func(t *testing.T, homeDir, qParent, qHome, ancDir, wsDir string)
		}
		cases := []dotenvCase{
			{
				name:            "qwen_home_dotenv_bare_fifo",
				wantBlockingErr: true,
				setup: func(t *testing.T, _, _, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := unix.Mkfifo(filepath.Join(qHome, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "qwen_home_dotenv_symlink_to_fifo",
				wantBlockingErr: true,
				setup: func(t *testing.T, _, _, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					target := filepath.Join(t.TempDir(), "dotenv-target.fifo")
					if err := unix.Mkfifo(target, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Join(qHome, ".env")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "qwen_home_dotenv_fifo_when_all_bootstrap_keys_set",
				wantBlockingErr: true,
				setup: func(t *testing.T, _, _, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					for _, k := range qwenHomeEnvBootstrapKeys {
						if k != "QWEN_HOME" {
							t.Setenv(k, "preset")
						}
					}
					if err := unix.Mkfifo(filepath.Join(qHome, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "home_dotenv_bare_fifo_when_qwen_home_unset",
				wantBlockingErr: true,
				setup: func(t *testing.T, homeDir, _, _, _, _ string) {
					if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(homeDir, ".qwen", "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(homeDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "home_dotenv_bare_fifo_when_qwen_home_set_still_effective_via_findEnvFiles",
				wantBlockingErr: true,
				setup: func(t *testing.T, homeDir, _, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := unix.Mkfifo(filepath.Join(homeDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "home_legacy_qwen_dotenv_fifo_when_qwen_home_set_still_effective_via_findEnvFiles",
				wantBlockingErr: true,
				setup: func(t *testing.T, homeDir, _, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.MkdirAll(filepath.Join(homeDir, ".qwen"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(homeDir, ".qwen", ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "unused_dirname_qwen_home_dotenv_fifo_when_qwen_home_custom",
				wantBlockingErr: false,
				setup: func(t *testing.T, _, qParent, qHome, _, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := unix.Mkfifo(filepath.Join(qParent, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "trusted_ancestor_dotenv_bare_fifo",
				wantBlockingErr: true,
				setup: func(t *testing.T, _, _, qHome, ancDir, wsDir string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, wsDir)), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "trusted_ancestor_dotenv_symlink_to_fifo",
				wantBlockingErr: true,
				setup: func(t *testing.T, _, _, qHome, ancDir, wsDir string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, wsDir)), 0o600); err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(t.TempDir(), "anc-target.fifo")
					if err := unix.Mkfifo(target, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Join(ancDir, ".env")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "untrusted_ancestor_dotenv_fifo_allowed",
				wantBlockingErr: false,
				setup: func(t *testing.T, _, _, qHome, ancDir, _ string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "do_not_trust_ancestor_dotenv_fifo_allowed",
				wantBlockingErr: false,
				setup: func(t *testing.T, _, _, qHome, ancDir, wsDir string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(fmt.Sprintf(`{%q: "TRUST_FOLDER", %q: "DO_NOT_TRUST"}`, wsDir, ancDir)), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "shadowed_ancestor_dotenv_fifo_allowed",
				wantBlockingErr: false,
				setup: func(t *testing.T, _, _, qHome, ancDir, wsDir string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("LOCAL_KEY=ok\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:            "workspace_local_trusted_dotenv_bare_fifo",
				wantBlockingErr: true,
				wantLocalErr:    true,
				setup: func(t *testing.T, _, _, qHome, _, wsDir string) {
					t.Setenv("QWEN_HOME", qHome)
					if err := unix.Mkfifo(filepath.Join(wsDir, ".env"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qParent := t.TempDir()
				qHome := filepath.Join(qParent, "custom-qwen")
				ancDir := t.TempDir()
				wsDir := filepath.Join(ancDir, "ws")
				for _, d := range []string{qHome, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustDisabledJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))
				tc.setup(t, homeDir, qParent, qHome, ancDir, wsDir)

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if tc.wantBlockingErr {
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) || !errors.Is(snap.LoadErr, tasks.ErrFIFO) {
						t.Fatalf("got (err=%v, BlockingIOErr=%v, LoadErr=%v), want tasks.ErrFIFO", lerr, snap.BlockingIOErr, snap.LoadErr)
					}
					if tc.wantLocalErr && snap.WorkspaceDiscoveryErr == nil {
						t.Fatalf("WorkspaceDiscoveryErr = nil, want non-nil for workspace-local dotenv FIFO")
					}
					if !tc.wantLocalErr && snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("WorkspaceDiscoveryErr = %v, want nil for external dotenv FIFO", snap.WorkspaceDiscoveryErr)
					}
				} else {
					if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
						t.Fatalf("got (err=%v, LoadErr=%v, BlockingIOErr=%v, WorkspaceDiscoveryErr=%v), want all nil",
							lerr, snap.LoadErr, snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
					}
				}
			})
		}
	})
}

func TestFix31QwenMigrationDanglingDotEnvAndTrustSymlinks(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME", "QWEN_RUNTIME_DIR", "QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH", "QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"OPENAI_BASE_URL", "OPENAI_MODEL", "QWEN_MODEL", "QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			snap QwenSettings
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			ch <- res{snap: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.snap, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked on FIFO")
			return QwenSettings{}, nil
		}
	}

	t.Run("Finding 1: V1ToV2Migration version gating, folderTrust untrusted ancestor FIFO skip, and V5ToV4Migration", func(t *testing.T) {
		sysLoopbackJSON := `{
			"security": {"auth": {"selectedType": "openai"}},
			"model": {"name": "station/weights"},
			"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8241/v1"}]}
		}`

		cases := []struct {
			name            string
			userSettings    string
			wantBlockingErr bool
			wantEP          string
		}{
			{
				name:            "v1_explicit_folderTrust_true_skips_untrusted_ancestor_fifo",
				userSettings:    `{"$version": 1, "folderTrust": true}`,
				wantBlockingErr: false,
				wantEP:          "http://127.0.0.1:8241/v1",
			},
			{
				name:            "no_version_folderTrust_true_skips_untrusted_ancestor_fifo",
				userSettings:    `{"folderTrust": true}`,
				wantBlockingErr: false,
				wantEP:          "http://127.0.0.1:8241/v1",
			},
			{
				name:            "v4_top_level_folderTrust_does_not_migrate_admits_ancestor_fifo",
				userSettings:    `{"$version": 4, "folderTrust": true}`,
				wantBlockingErr: true,
			},
			{
				name:            "v4_nested_folderTrust_enabled_skips_untrusted_ancestor_fifo",
				userSettings:    `{"$version": 4, "security": {"folderTrust": {"enabled": true}}}`,
				wantBlockingErr: false,
				wantEP:          "http://127.0.0.1:8241/v1",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				ancDir := t.TempDir()
				wsDir := filepath.Join(ancDir, "ws")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if tc.wantBlockingErr {
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) {
						t.Fatalf("got (err=%v, BlockingIOErr=%v), want tasks.ErrFIFO", lerr, snap.BlockingIOErr)
					}
					return
				}
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("got (err=%v, LoadErr=%v, BlockingIOErr=%v, WorkspaceDiscoveryErr=%v), want all nil",
						lerr, snap.LoadErr, snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
				}
				if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (model=%q, ep=%q, ok=%v), want (station/weights, %q, true)", model, ep, ok, tc.wantEP)
				}
			})
		}

		t.Run("v1_combined_folderTrust_selectedAuthType_model_and_existing_security_auth", func(t *testing.T) {
			clearEnv(t)
			homeDir := t.TempDir()
			qHome := filepath.Join(homeDir, "qwen-home")
			ancDir := t.TempDir()
			wsDir := filepath.Join(ancDir, "ws")
			for _, d := range []string{qHome, wsDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// Combined v1 keys migrate all three cleanly.
			v1Combined := `{
				"$version": 1,
				"folderTrust": true,
				"selectedAuthType": "openai",
				"model": "station/weights",
				"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8242/v1"}]}
			}`
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(v1Combined), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "trustedFolders.json"), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(filepath.Join(ancDir, ".env"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", homeDir)
			t.Setenv("QWEN_HOME", qHome)
			t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

			root, err := os.OpenRoot(wsDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			snap, lerr := mustLoadNonBlocking(t, root, wsDir)
			if lerr != nil || snap.BlockingIOErr != nil {
				t.Fatalf("v1 combined load = (err=%v, BlockingIOErr=%v), want nil", lerr, snap.BlockingIOErr)
			}
			if auth, model, ep, ok := ResolveQwenActiveEndpoint("", snap); !ok || auth != "openai" || model != "station/weights" || ep != "http://127.0.0.1:8242/v1" {
				t.Fatalf("v1 combined resolved = (auth=%q, model=%q, ep=%q, ok=%v), want (openai, station/weights, http://127.0.0.1:8242/v1, true)", auth, model, ep, ok)
			}

			// v1 with existing security.auth preserves security.auth alongside migrated security.folderTrust.enabled.
			v1WithExistingSec := `{
				"$version": 1,
				"folderTrust": true,
				"security": {"auth": {"selectedType": "openai"}},
				"model": "station/weights",
				"modelProviders": {"openai": [{"id": "station/weights", "baseUrl": "http://127.0.0.1:8243/v1"}]}
			}`
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(v1WithExistingSec), 0o600); err != nil {
				t.Fatal(err)
			}
			snap2, lerr2 := mustLoadNonBlocking(t, root, wsDir)
			if lerr2 != nil || snap2.BlockingIOErr != nil {
				t.Fatalf("v1 with security.auth load = (err=%v, BlockingIOErr=%v), want nil", lerr2, snap2.BlockingIOErr)
			}
			if auth, model, ep, ok := ResolveQwenActiveEndpoint("", snap2); !ok || auth != "openai" || model != "station/weights" || ep != "http://127.0.0.1:8243/v1" {
				t.Fatalf("v1 with security.auth resolved = (auth=%q, model=%q, ep=%q, ok=%v), want (openai, station/weights, http://127.0.0.1:8243/v1, true)", auth, model, ep, ok)
			}
		})

		t.Run("v5_to_v4_unwraps_wrapped_modelProviders_with_and_without_version", func(t *testing.T) {
			for _, body := range []string{
				`{"$version":5,"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":{"protocol":"openai","models":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8244/v1"}]}}}`,
				`{"security":{"auth":{"selectedType":"openai"}},"model":{"name":"station/weights"},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"http://127.0.0.1:8244/v1"}]}}}`,
			} {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				wsDir := t.TempDir()
				if err := os.MkdirAll(qHome, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				_ = root.Close()
				if lerr != nil {
					t.Fatalf("v5 load (%s): %v", body, lerr)
				}
				if _, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || model != "station/weights" || ep != "http://127.0.0.1:8244/v1" {
					t.Fatalf("v5 resolved = (model=%q, ep=%q, ok=%v), want (station/weights, http://127.0.0.1:8244/v1, true)", model, ep, ok)
				}
			}
		})
	})

	t.Run("Finding 2: dangling external ancestor .env symlink skipped while regular ancestor and symlink-to-regular .env load", func(t *testing.T) {
		for _, ancKind := range []string{"regular_ancestor", "symlink_to_regular_ancestor"} {
			t.Run(ancKind, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				storeDir := t.TempDir()
				stagingDir := filepath.Join(storeDir, ".staging")
				wsDir := filepath.Join(stagingDir, "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				userSettings := `{"security":{"folderTrust":{"enabled":false},"auth":{"selectedType":"openai"}}}`
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userSettings), 0o600); err != nil {
					t.Fatal(err)
				}
				// Dangling symlink closer to workspace MUST NOT hide valid store/.env.
				if err := os.Symlink("missing-sibling", filepath.Join(stagingDir, ".env")); err != nil {
					t.Fatal(err)
				}
				if ancKind == "regular_ancestor" {
					if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8245/v1\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					extReal := filepath.Join(t.TempDir(), "external-real.env")
					if err := os.WriteFile(extReal, []byte("OPENAI_BASE_URL=http://127.0.0.1:8245/v1\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(extReal, filepath.Join(storeDir, ".env")); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, BlockingIOErr=%v), want nil", lerr, snap.BlockingIOErr)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || model != "station/weights" || ep != "http://127.0.0.1:8245/v1" {
					t.Fatalf("ResolveQwenActiveEndpoint = (model=%q, ep=%q, ok=%v), want (station/weights, http://127.0.0.1:8245/v1, true)", model, ep, ok)
				}
			})
		}
	})

	t.Run("Finding 3: external trustedFolders.json symlinks to regular JSON grant trust while symlinks to FIFO fail nonblockingly", func(t *testing.T) {
		trustEnabledJSON := `{"security":{"folderTrust":{"enabled":true},"auth":{"selectedType":"openai"}}}`

		cases := []struct {
			name            string
			mode            string // "override_abs", "override_rel_ext", "default_home"
			targetFIFO      bool
			wantBlockingErr bool
		}{
			{name: "override_abs_symlink_to_regular_json", mode: "override_abs", targetFIFO: false},
			{name: "override_rel_ext_symlink_to_regular_json", mode: "override_rel_ext", targetFIFO: false},
			{name: "default_qwen_home_symlink_to_regular_json", mode: "default_home", targetFIFO: false},
			{name: "override_abs_symlink_to_fifo_refused", mode: "override_abs", targetFIFO: true, wantBlockingErr: true},
			{name: "override_rel_ext_symlink_to_fifo_refused", mode: "override_rel_ext", targetFIFO: true, wantBlockingErr: true},
			{name: "default_qwen_home_symlink_to_fifo_refused", mode: "default_home", targetFIFO: true, wantBlockingErr: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(trustEnabledJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL=http://127.0.0.1:8246/v1\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				targetDir := t.TempDir()
				targetPath := filepath.Join(targetDir, "real-trusted-folders.json")
				if tc.targetFIFO {
					if err := unix.Mkfifo(targetPath, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					body := fmt.Sprintf(`{%q: "TRUST_FOLDER"}`, storeDir)
					if err := os.WriteFile(targetPath, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				switch tc.mode {
				case "override_abs":
					sym := filepath.Join(homeDir, "trust-link.json")
					if err := os.Symlink(targetPath, sym); err != nil {
						t.Fatal(err)
					}
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", sym)
				case "override_rel_ext":
					sym := filepath.Join(storeDir, "rel-trust-link.json")
					if err := os.Symlink(targetPath, sym); err != nil {
						t.Fatal(err)
					}
					// Relative external path from wsDir (<store>/.staging/alpha/run-1/workspace) to <store>/rel-trust-link.json.
					t.Setenv("QWEN_CODE_TRUSTED_FOLDERS_PATH", "../../../../rel-trust-link.json")
				case "default_home":
					if err := os.Symlink(targetPath, filepath.Join(qHome, "trustedFolders.json")); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(homeDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(homeDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if tc.wantBlockingErr {
					if lerr == nil || !errors.Is(snap.BlockingIOErr, tasks.ErrFIFO) {
						t.Fatalf("got (err=%v, BlockingIOErr=%v), want tasks.ErrFIFO", lerr, snap.BlockingIOErr)
					}
					return
				}
				if lerr != nil || snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("got (err=%v, BlockingIOErr=%v, WorkspaceDiscoveryErr=%v), want all nil",
						lerr, snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || model != "station/weights" || ep != "http://127.0.0.1:8246/v1" {
					t.Fatalf("ResolveQwenActiveEndpoint = (model=%q, ep=%q, ok=%v), want (station/weights, http://127.0.0.1:8246/v1, true)", model, ep, ok)
				}
			})
		}
	})
}

func TestFix32QwenConvergenceSchedulerAndOverflowVersion(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"QWEN_MODEL",
			"QWEN_AUTH_TYPE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			snap QwenSettings
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			ch <- res{snap: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.snap, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked")
			return QwenSettings{}, nil
		}
	}

	t.Run("Finding 1: CONVERGENCE_MIGRATIONS scheduler runs V1->V2->V3->V4 before V5->V4", func(t *testing.T) {
		sysOpenAIJSON := `{"security":{"auth":{"selectedType":"openai"}}}`
		fallbackURL := "http://127.0.0.1:8261/v1/fallback"
		remoteURL := "https://unused.invalid/v1"

		cases := []struct {
			name     string
			userJSON string
			wantEP   string
		}{
			{
				name:     "versionless_gitCoAuthor_bool_false_runs_v3_to_v4_blocks_v5_unwrap",
				userJSON: `{"general":{"gitCoAuthor":false},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
			{
				name:     "versionless_gitCoAuthor_string_yes_runs_v3_to_v4_blocks_v5_unwrap",
				userJSON: `{"general":{"gitCoAuthor":"yes"},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
			{
				name:     "versionless_gitCoAuthor_null_runs_v3_to_v4_blocks_v5_unwrap",
				userJSON: `{"general":{"gitCoAuthor":null},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
			{
				name:     "versionless_gitCoAuthor_array_runs_v3_to_v4_blocks_v5_unwrap",
				userJSON: `{"general":{"gitCoAuthor":[true]},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
			{
				name:     "explicit_v5_with_gitCoAuthor_false_unwraps_remote_provider",
				userJSON: `{"$version":5,"general":{"gitCoAuthor":false},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   remoteURL,
			},
			{
				name:     "explicit_v5_without_gitCoAuthor_unwraps_remote_provider",
				userJSON: `{"$version":5,"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   remoteURL,
			},
			{
				name:     "versionless_wrapped_without_gitCoAuthor_unwraps_remote_provider",
				userJSON: `{"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   remoteURL,
			},
			{
				name:     "versionless_wrapped_with_object_gitCoAuthor_unwraps_remote_provider",
				userJSON: `{"general":{"gitCoAuthor":{"commit":true,"pr":false}},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   remoteURL,
			},
			{
				name:     "versionless_v1_folderTrust_chains_v1_v2_v3_v4_blocks_v5_unwrap",
				userJSON: `{"folderTrust":true,"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
			{
				name:     "explicit_v4_skips_all_migrations_keeps_wrapped_provider",
				userJSON: `{"$version":4,"general":{"gitCoAuthor":false},"modelProviders":{"openai":{"models":[{"id":"station/weights","baseUrl":"https://unused.invalid/v1"}]}}}`,
				wantEP:   fallbackURL,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				wsDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysOpenAIJSON), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("OPENAI_BASE_URL", fallbackURL)

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, model, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || model != "station/weights" || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (model=%q, ep=%q, ok=%v), want (station/weights, %q, true)", model, ep, ok, tc.wantEP)
				}
			})
		}

		t.Run("v2_to_v3_and_v3_to_v4_field_conversions", func(t *testing.T) {
			rawV2 := `{
				"$version": 2,
				"general": {"disableAutoUpdate": false, "disableUpdateNag": "TRUE", "gitCoAuthor": " enabled "},
				"ui": {"accessibility": {"disableLoadingPhrases": "false"}},
				"context": {"fileFiltering": {"disableFuzzySearch": true}},
				"model": {"generationConfig": {"disableCacheControl": 123}}
			}`
			obj, err := parseOrderedJSONObject([]byte(rawV2))
			if err != nil {
				t.Fatal(err)
			}
			migrated := migrateQwenSettingsLayerInMemory(obj)

			ver, ok := migrated.Get("$version")
			if !ok {
				t.Fatal("missing $version after migration")
			}
			if n, isNum := jsonNumericValue(ver); !isNum || n != 4 {
				t.Fatalf("$version = %v, want 4", ver)
			}
			if _, exists := getOrderedJSONNestedProperty(migrated, "general.disableAutoUpdate"); exists {
				t.Fatal("general.disableAutoUpdate should be removed by V2->V3")
			}
			if _, exists := getOrderedJSONNestedProperty(migrated, "general.disableUpdateNag"); exists {
				t.Fatal("general.disableUpdateNag should be removed by V2->V3")
			}
			if v, exists := getOrderedJSONNestedProperty(migrated, "general.enableAutoUpdate"); !exists || v != false {
				t.Fatalf("general.enableAutoUpdate = (%v, %v), want (false, true)", v, exists)
			}
			if v, exists := getOrderedJSONNestedProperty(migrated, "ui.accessibility.enableLoadingPhrases"); !exists || v != true {
				t.Fatalf("ui.accessibility.enableLoadingPhrases = (%v, %v), want (true, true)", v, exists)
			}
			if v, exists := getOrderedJSONNestedProperty(migrated, "context.fileFiltering.enableFuzzySearch"); !exists || v != false {
				t.Fatalf("context.fileFiltering.enableFuzzySearch = (%v, %v), want (false, true)", v, exists)
			}
			if _, exists := getOrderedJSONNestedProperty(migrated, "model.generationConfig.disableCacheControl"); exists {
				t.Fatal("invalid model.generationConfig.disableCacheControl should be removed by V2->V3")
			}
			if _, exists := getOrderedJSONNestedProperty(migrated, "model.generationConfig.enableCacheControl"); exists {
				t.Fatal("invalid disableCacheControl must not write enableCacheControl")
			}
			commit, okC := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.commit")
			pr, okP := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.pr")
			if !okC || commit != true || !okP || pr != true {
				t.Fatalf("general.gitCoAuthor = (commit=%v/%v, pr=%v/%v), want (true, true)", commit, okC, pr, okP)
			}
		})
	})

	t.Run("Finding 2: jsonNumericValue preserves IEEE-754 +/-Inf and underflow 0 on strconv.ErrRange", func(t *testing.T) {
		if f, ok := jsonNumericValue(json.Number("1e309")); !ok || !math.IsInf(f, 1) {
			t.Fatalf("jsonNumericValue(1e309) = (%v, %v), want (+Inf, true)", f, ok)
		}
		if f, ok := jsonNumericValue(json.Number("-1e309")); !ok || !math.IsInf(f, -1) {
			t.Fatalf("jsonNumericValue(-1e309) = (%v, %v), want (-Inf, true)", f, ok)
		}
		if f, ok := jsonNumericValue(json.Number("1e-400")); !ok || f != 0 {
			t.Fatalf("jsonNumericValue(1e-400) = (%v, %v), want (0, true)", f, ok)
		}
		if f, ok := jsonNumericValue(json.Number("4")); !ok || f != 4 {
			t.Fatalf("jsonNumericValue(4) = (%v, %v), want (4, true)", f, ok)
		}
		if f, ok := jsonNumericValue(json.Number("not-a-number")); ok || f != 0 {
			t.Fatalf("jsonNumericValue(not-a-number) = (%v, %v), want (0, false)", f, ok)
		}

		sysOpenAIJSON := `{"security":{"auth":{"selectedType":"openai"}}}`
		ancURL := "http://127.0.0.1:8262/v1"

		cases := []struct {
			name     string
			userJSON string
			wantEP   string
			wantOK   bool
		}{
			{
				name:     "positive_overflow_1e309_suppresses_v1_migration_loads_ancestor_url",
				userJSON: `{"$version":1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantEP:   ancURL,
				wantOK:   true,
			},
			{
				name:     "finite_v4_control_suppresses_v1_migration_loads_ancestor_url",
				userJSON: `{"$version":4,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantEP:   ancURL,
				wantOK:   true,
			},
			{
				name:     "negative_overflow_neg1e309_runs_v1_migration_excludes_ancestor_url",
				userJSON: `{"$version":-1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantEP:   "",
				wantOK:   false,
			},
			{
				name:     "underflow_1e_minus_400_runs_v1_migration_excludes_ancestor_url",
				userJSON: `{"$version":1e-400,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`,
				wantEP:   "",
				wantOK:   false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysOpenAIJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL="+ancURL+"\nD15_MARKER=loaded\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if ok != tc.wantOK || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, %v)", ep, ok, tc.wantEP, tc.wantOK)
				}
			})
		}
	})
}

func TestFix33QwenDotEnvWhitespaceExcludedEnvVarsAndMigrationTrim(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"D15_MARKER",
			"DEBUG",
			"DEBUG_MODE",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			snap QwenSettings
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			ch <- res{snap: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.snap, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked")
			return QwenSettings{}, nil
		}
	}

	t.Run("Finding 1: parseQwenDotEnv matches Qwen 0.29.5 ECMAScript whitespace", func(t *testing.T) {
		cases := []struct {
			name  string
			input string
			want  map[string]string
		}{
			{
				name:  "leading_nbsp_before_key",
				input: "\u00a0KEY=val\n",
				want:  map[string]string{"KEY": "val"},
			},
			{
				name:  "bom_around_unquoted_value",
				input: "KEY=\ufeffhttp://127.0.0.1:8331/v1/ancestor\ufeff\n",
				want:  map[string]string{"KEY": "http://127.0.0.1:8331/v1/ancestor"},
			},
			{
				name:  "leading_nel_u0085_must_not_match",
				input: "\u0085KEY=val\n",
				want:  map[string]string{},
			},
			{
				name:  "nel_u0085_around_value_must_not_trim",
				input: "KEY=\u0085val\u0085\n",
				want:  map[string]string{"KEY": "\u0085val\u0085"},
			},
			{
				name:  "export_and_equals_with_nbsp",
				input: "export\u00a0KEY\u00a0=\u00a0val\n",
				want:  map[string]string{"KEY": "val"},
			},
			{
				name:  "colon_separator_with_nbsp",
				input: "KEY:\u00a0val\n",
				want:  map[string]string{"KEY": "val"},
			},
			{
				name:  "quoted_value_with_nbsp_and_comment",
				input: "KEY=\u00a0\"quoted\"\u00a0# comment\n",
				want:  map[string]string{"KEY": "quoted"},
			},
			{
				name:  "empty_value_does_not_swallow_next_line",
				input: "FOO=\nBAR=1\n",
				want:  map[string]string{"FOO": "", "BAR": "1"},
			},
			{
				name:  "multiline_single_double_backtick_quotes",
				input: "SQ='a\nb'\nDQ=\"c\\nd\ne\"\nBT=`f\ng`\nNEXT=ok\n",
				want:  map[string]string{"SQ": "a\nb", "DQ": "c\nd\ne", "BT": "f\ng", "NEXT": "ok"},
			},
			{
				name:  "other_ecmascript_inline_spaces",
				input: "\v\f\u3000K1\u2003=\u202fval1\u205f\n\ufeffK2=\u2028val2\u2029\n",
				want:  map[string]string{"K1": "val1", "K2": "val2"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := parseQwenDotEnv([]byte(tc.input))
				if len(got) != len(tc.want) {
					t.Fatalf("parseQwenDotEnv(%q) = %#v, want %#v", tc.input, got, tc.want)
				}
				for k, wv := range tc.want {
					if gv, ok := got[k]; !ok || gv != wv {
						t.Fatalf("parseQwenDotEnv(%q)[%q] = (%q, %v), want (%q, true)", tc.input, k, gv, ok, wv)
					}
				}
			})
		}

		sysRemoteJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"https://unused.invalid/v1"}}}`
		userJSON := `{"$version":1e309,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER"]}`
		ancURL := "http://127.0.0.1:8331/v1/ancestor"

		e2eCases := []struct {
			name   string
			dotEnv string
			wantEP string
		}{
			{
				name:   "ancestor_leading_nbsp_selects_loopback",
				dotEnv: "D15_MARKER=loaded\n\u00a0OPENAI_BASE_URL=" + ancURL + "\n",
				wantEP: ancURL,
			},
			{
				name:   "ancestor_bom_wrapped_value_selects_loopback",
				dotEnv: "D15_MARKER=loaded\nOPENAI_BASE_URL=\ufeff" + ancURL + "\ufeff\n",
				wantEP: ancURL,
			},
			{
				name:   "ancestor_leading_u0085_falls_back_to_remote",
				dotEnv: "D15_MARKER=loaded\n\u0085OPENAI_BASE_URL=" + ancURL + "\n",
				wantEP: "https://unused.invalid/v1",
			},
		}

		for _, tc := range e2eCases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysRemoteJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, tc.wantEP)
				}
			})
		}
	})

	t.Run("Finding 2: advanced.excludedEnvVars preserves string members alongside non-strings", func(t *testing.T) {
		decodeCases := []struct {
			name    string
			rawJSON string
			wantNil bool
			want    []string
		}{
			{
				name:    "mixed_strings_and_non_strings",
				rawJSON: `{"advanced":{"excludedEnvVars":["OPENAI_BASE_URL","D15_MARKER",7,null,true,{},[]]}}`,
				wantNil: false,
				want:    []string{"OPENAI_BASE_URL", "D15_MARKER"},
			},
			{
				name:    "non_string_only_array_is_non_nil_empty",
				rawJSON: `{"advanced":{"excludedEnvVars":[7,true,null]}}`,
				wantNil: false,
				want:    []string{},
			},
			{
				name:    "empty_array_is_non_nil_empty",
				rawJSON: `{"advanced":{"excludedEnvVars":[]}}`,
				wantNil: false,
				want:    []string{},
			},
			{
				name:    "null_remains_nil",
				rawJSON: `{"advanced":{"excludedEnvVars":null}}`,
				wantNil: true,
			},
			{
				name:    "absent_remains_nil",
				rawJSON: `{"advanced":{}}`,
				wantNil: true,
			},
			{
				name:    "non_array_remains_nil",
				rawJSON: `{"advanced":{"excludedEnvVars":7}}`,
				wantNil: true,
			},
		}

		for _, tc := range decodeCases {
			t.Run("decode_"+tc.name, func(t *testing.T) {
				var s QwenSettings
				if err := json.Unmarshal([]byte(tc.rawJSON), &s); err != nil {
					t.Fatalf("Unmarshal(%s): %v", tc.rawJSON, err)
				}
				if tc.wantNil {
					if s.Advanced.ExcludedEnvVars != nil {
						t.Fatalf("ExcludedEnvVars = %#v, want nil", s.Advanced.ExcludedEnvVars)
					}
					return
				}
				if s.Advanced.ExcludedEnvVars == nil {
					t.Fatalf("ExcludedEnvVars = nil, want non-nil %#v", tc.want)
				}
				if len(s.Advanced.ExcludedEnvVars) != len(tc.want) {
					t.Fatalf("ExcludedEnvVars = %#v, want %#v", s.Advanced.ExcludedEnvVars, tc.want)
				}
				for i, w := range tc.want {
					if s.Advanced.ExcludedEnvVars[i] != w {
						t.Fatalf("ExcludedEnvVars[%d] = %q, want %q", i, s.Advanced.ExcludedEnvVars[i], w)
					}
				}
			})
		}

		fallbackURL := "http://127.0.0.1:8332/v1/fallback"
		remoteURL := "https://unused.invalid/v1"
		sysLoopbackJSON := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`

		e2eCases := []struct {
			name        string
			userJSON    string
			wantEP      string
			wantDebugOK bool
			wantMarker  bool
		}{
			{
				name:        "v1_mixed_excludes_openai_and_marker_allows_debug",
				userJSON:    `{"$version":1,"excludedProjectEnvVars":["OPENAI_BASE_URL","D15_MARKER",7]}`,
				wantEP:      fallbackURL,
				wantDebugOK: true,
				wantMarker:  false,
			},
			{
				name:        "v4_non_string_only_overrides_defaults_allows_debug_and_remote",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":[7,true,null]}}`,
				wantEP:      remoteURL,
				wantDebugOK: true,
				wantMarker:  true,
			},
			{
				name:        "v4_empty_array_overrides_defaults_allows_debug_and_remote",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":[]}}`,
				wantEP:      remoteURL,
				wantDebugOK: true,
				wantMarker:  true,
			},
			{
				name:        "v4_null_uses_defaults_excludes_debug_allows_remote",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":null}}`,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantMarker:  true,
			},
			{
				name:        "v4_absent_uses_defaults_excludes_debug_allows_remote",
				userJSON:    `{"$version":4}`,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantMarker:  true,
			},
		}

		for _, tc := range e2eCases {
			t.Run("e2e_"+tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopbackJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				dotEnv := "OPENAI_BASE_URL=" + remoteURL + "\nD15_MARKER=loaded\nDEBUG=from_env\n"
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, tc.wantEP)
				}
				_, gotDebug := snap.lookupEnv("DEBUG")
				if gotDebug != tc.wantDebugOK {
					t.Fatalf("lookupEnv(DEBUG) ok = %v, want %v", gotDebug, tc.wantDebugOK)
				}
				_, gotMarker := snap.lookupEnv("D15_MARKER")
				if gotMarker != tc.wantMarker {
					t.Fatalf("lookupEnv(D15_MARKER) ok = %v, want %v", gotMarker, tc.wantMarker)
				}
			})
		}
	})

	t.Run("Finding 3: V2->V3 and V3->V4 string migrations use trimECMAScriptSpace", func(t *testing.T) {
		t.Run("uFEFF_trimmed_like_JS", func(t *testing.T) {
			raw := "{\"$version\":2,\"general\":{\"disableAutoUpdate\":\"\ufefftrue\ufeff\",\"gitCoAuthor\":\"\ufeffyes\ufeff\"}}"
			obj, err := parseOrderedJSONObject([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			migrated := migrateQwenSettingsLayerInMemory(obj)
			autoUpdate, okAU := getOrderedJSONNestedProperty(migrated, "general.enableAutoUpdate")
			if !okAU || autoUpdate != false {
				t.Fatalf("general.enableAutoUpdate = (%v, %v), want (false, true)", autoUpdate, okAU)
			}
			commit, okC := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.commit")
			pr, okP := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.pr")
			if !okC || commit != true || !okP || pr != true {
				t.Fatalf("general.gitCoAuthor = (commit=%v/%v, pr=%v/%v), want (true, true)", commit, okC, pr, okP)
			}
		})

		t.Run("u0085_not_trimmed_like_JS", func(t *testing.T) {
			raw := "{\"$version\":2,\"general\":{\"disableAutoUpdate\":\"\u0085true\u0085\",\"gitCoAuthor\":\"\u0085yes\u0085\"}}"
			obj, err := parseOrderedJSONObject([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			migrated := migrateQwenSettingsLayerInMemory(obj)
			if v, okAU := getOrderedJSONNestedProperty(migrated, "general.enableAutoUpdate"); okAU {
				t.Fatalf("general.enableAutoUpdate = (%v, true), want absent", v)
			}
			commit, okC := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.commit")
			pr, okP := getOrderedJSONNestedProperty(migrated, "general.gitCoAuthor.pr")
			if !okC || commit != false || !okP || pr != false {
				t.Fatalf("general.gitCoAuthor = (commit=%v/%v, pr=%v/%v), want (false, false)", commit, okC, pr, okP)
			}
		})
	})
}

func TestFix34QwenDotEnvGrammarLineTerminatorsAndStringExcludedEnvVars(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"D15_MARKER",
			"DEBUG",
			"DEBUG_MODE",
			"VAR_A",
			"VAR_B",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			snap QwenSettings
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			ch <- res{snap: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.snap, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked")
			return QwenSettings{}, nil
		}
	}

	assertMapEqual := func(t *testing.T, label string, got, want map[string]string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %#v, want %#v", label, got, want)
		}
		for k, wv := range want {
			if gv, ok := got[k]; !ok || gv != wv {
				t.Fatalf("%s[%q] = (%q, %v), want (%q, true)", label, k, gv, ok, wv)
			}
		}
	}

	t.Run("Findings 1 & 2: parseQwenDotEnv exact JS dotenv.parse cases", func(t *testing.T) {
		cases := []struct {
			name  string
			input string
			want  map[string]string
		}{
			{
				name:  "lf_before_quoted_url",
				input: "OPENAI_BASE_URL=\n\"http://127.0.0.1:8341/v1/ancestor\"\n",
				want:  map[string]string{"OPENAI_BASE_URL": "http://127.0.0.1:8341/v1/ancestor"},
			},
			{
				name:  "crlf_before_quoted_url",
				input: "OPENAI_BASE_URL=\r\n\"http://127.0.0.1:8341/v1/ancestor\"\r\n",
				want:  map[string]string{"OPENAI_BASE_URL": "http://127.0.0.1:8341/v1/ancestor"},
			},
			{
				name:  "spaces_and_lf_before_quoted",
				input: "K=   \n\"quoted\"\n",
				want:  map[string]string{"K": "quoted"},
			},
			{
				name:  "lf_before_equals",
				input: "K\n=val\n",
				want:  map[string]string{"K": "val"},
			},
			{
				name:  "lf_after_colon",
				input: "K:\nval\n",
				want:  map[string]string{"K": "val"},
			},
			{
				name:  "double_lf_after_colon_before_quoted",
				input: "K:\n\n\"val\"\n",
				want:  map[string]string{"K": "val"},
			},
			{
				name:  "export_lf_key",
				input: "export\nK=val\n",
				want:  map[string]string{"K": "val"},
			},
			{
				name:  "export_lf_equals_backtracks_to_key_export",
				input: "export\n=val\n",
				want:  map[string]string{"export": "val"},
			},
			{
				name:  "empty_value_lf_next_line_control",
				input: "K=\nNEXT=ok\n",
				want:  map[string]string{"K": "", "NEXT": "ok"},
			},
			{
				name:  "spaces_lf_next_line_control",
				input: "K=   \nNEXT=ok\n",
				want:  map[string]string{"K": "", "NEXT": "ok"},
			},
			{
				name:  "empty_value_lf_comment_next_line",
				input: "K=\n#comment\nNEXT=ok\n",
				want:  map[string]string{"K": "", "NEXT": "ok"},
			},
			{
				name:  "quoted_with_trailing_text_falls_back_to_unquoted",
				input: "K=\"a\" trailing\n",
				want:  map[string]string{"K": "\"a\" trailing"},
			},
			{
				name:  "lf_quoted_with_trailing_text_falls_back_to_empty",
				input: "K=\n\"a\" trailing\n",
				want:  map[string]string{"K": ""},
			},
			{
				name:  "single_quoted_escaped_apostrophe",
				input: "K='a\\'b'\n",
				want:  map[string]string{"K": `a\'b`},
			},
			{
				name:  "single_quoted_trailing_double_backslash",
				input: "K='a\\\\'\n",
				want:  map[string]string{"K": `a\\`},
			},
			{
				name:  "quadruple_double_quote",
				input: "K=\"\"\"\"\n",
				want:  map[string]string{"K": `""`},
			},
			{
				name:  "u2028_terminates_comment_before_next_assignment",
				input: "D15_MARKER=loaded # note\u2028OPENAI_BASE_URL=http://127.0.0.1:8342/v1/ancestor\n",
				want: map[string]string{
					"D15_MARKER":      "loaded",
					"OPENAI_BASE_URL": "http://127.0.0.1:8342/v1/ancestor",
				},
			},
			{
				name:  "u2029_terminates_comment_before_next_assignment",
				input: "D15_MARKER=loaded # note\u2029OPENAI_BASE_URL=http://127.0.0.1:8342/v1/ancestor\n",
				want: map[string]string{
					"D15_MARKER":      "loaded",
					"OPENAI_BASE_URL": "http://127.0.0.1:8342/v1/ancestor",
				},
			},
			{
				name:  "u2028_preserved_inside_unquoted_value",
				input: "K=foo\u2028BAR=baz\n",
				want:  map[string]string{"K": "foo\u2028BAR=baz"},
			},
			{
				name:  "u2028_multiline_quote_strip_inside_value",
				input: "K=foo\u2028\"bar\"\n",
				want:  map[string]string{"K": "foo\u2028bar"},
			},
			{
				name:  "u2028_two_different_quotes_global_strip",
				input: "K=foo\u2028\"a\"\u2028'b'\n",
				want:  map[string]string{"K": "foo\u2028a\u2028b"},
			},
			{
				name:  "quoted_value_followed_by_u2028_next_assignment",
				input: "K=\"val\"\u2028NEXT=ok\n",
				want:  map[string]string{"K": "val", "NEXT": "ok"},
			},
			{
				name:  "u2028_before_quoted_value",
				input: "K=\u2028\"val\"\n",
				want:  map[string]string{"K": "val"},
			},
			{
				name:  "u0085_before_quoted_value_is_not_ecmascript_ws",
				input: "K=\u0085\"val\"\n",
				want:  map[string]string{"K": "\u0085\"val\""},
			},
			{
				name:  "escaped_quote_backtracks_when_outer_quote_has_trailing",
				input: "K='a\\' # comment\nb=2' trailing\n",
				want:  map[string]string{"K": `a\`, "b": "2' trailing"},
			},
			{
				name:  "unclosed_double_quote_still_expands_escapes",
				input: "K=\"unclosed\\nfoo\\rbar\n",
				want:  map[string]string{"K": "\"unclosed\nfoo\rbar"},
			},
			{
				name:  "many_blank_lines_before_comment_linear_time",
				input: strings.Repeat("\n", 20000) + "# only comment\nKEY=ok\n",
				want:  map[string]string{"KEY": "ok"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assertMapEqual(t, tc.name, parseQwenDotEnv([]byte(tc.input)), tc.want)
			})
		}
	})

	t.Run("Differential oracle against installed Qwen 0.29.5 chunk-U5CLHIFL.js dotenv.parse", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		qwenPath, err := exec.LookPath("qwen")
		if err != nil {
			t.Skip("qwen not installed")
		}
		realQwen, err := filepath.EvalSymlinks(qwenPath)
		if err != nil {
			t.Skipf("eval symlinks for qwen: %v", err)
		}
		chunkPath := filepath.Join(filepath.Dir(realQwen), "chunks", "chunk-U5CLHIFL.js")
		if _, err := os.Stat(chunkPath); err != nil {
			t.Skipf("Qwen dotenv chunk not found at %s: %v", chunkPath, err)
		}

		// Build 150+ adversarial cases including EVERY ECMA-262 whitespace code point and U+0085 in multiple positions.
		var inputs []string
		inputs = append(inputs,
			"",
			"\n",
			"\r\n",
			"\r",
			"\ufeffKEY=val\n",
			"\ufeff# comment\nKEY=val\n",
			"OPENAI_BASE_URL=\n\"http://127.0.0.1:8000/v1/ancestor\"\n",
			"OPENAI_BASE_URL=\r\n\"http://127.0.0.1:8000/v1/ancestor\"\r\n",
			"OPENAI_BASE_URL=\r\"http://127.0.0.1:8000/v1/ancestor\"\r",
			"K=   \n\"quoted\"\n",
			"K\n=val\n",
			"K\r\n=val\r\n",
			"K:\nval\n",
			"K:\n\n\"val\"\n",
			"K:   \n\"val\"\n",
			"K:\nNEXT=ok\n",
			"K: \nNEXT=ok\n",
			"K:\n\nNEXT=ok\n",
			"K:a\n",
			"K:=1\n",
			"K: =1\n",
			"K =: 1\n",
			"K\n: 1\n",
			"export\nK=val\n",
			"export\n=val\n",
			"export = 1\n",
			"export: 1\n",
			"export=1\n",
			"export_foo=1\n",
			"export export=1\n",
			"export\nexport K=1\n",
			"export\nexport=1\n",
			"export foo\nbar=1\n",
			"EXPORT K=1\n",
			"K=\nNEXT=ok\n",
			"K=   \nNEXT=ok\n",
			"K=\n\nNEXT=ok\n",
			"K=\n#comment\nNEXT=ok\n",
			"K=   \n#comment\nNEXT=ok\n",
			"K=\n#c1\u2028NEXT=ok\n",
			"K=\n#c1\u2029NEXT=ok\n",
			"K=\"a\" trailing\n",
			"K=\n\"a\" trailing\n",
			"K=   \n\"a\" trailing\n",
			"K=\u2028\"a\" trailing\n",
			"K='a\\'b'\n",
			"K='a\\\\'\n",
			"K='a\\''\n",
			"K='a\\\\'b'\n",
			"K='a\\' # c\nb'\n",
			"K='a\\' # c\nb' trailing\n",
			"K='a\\' # c\nb=2' trailing\n",
			"K=\"a\\\"\"\n",
			"K=\"a\\\\\"\n",
			"K=\"a\\\\\\\"\"\n",
			"K=\"a\\\"b\n",
			"K=\"a\\\n",
			"K=\"a\\\" # c\nNEXT=1\n",
			"K=\"\"\"\"\n",
			"K=\"a\"\"b\"\n",
			"K=\"a\" \"b\"\n",
			"K=\"a\\nb\" trailing\n",
			"K=\"unclosed\\nfoo\\rbar\n",
			"K='unclosed\\nfoo'\n",
			"K=`back\\ntick\nline2`\nNEXT=1\n",
			"K=`a\\`b`\n",
			"K=\"\"\n",
			"K=\"\n",
			"K=''\n",
			"K='\n",
			"D15_MARKER=loaded # note\u2028OPENAI_BASE_URL=http://127.0.0.1:9000/v1\n",
			"D15_MARKER=loaded # note\u2029OPENAI_BASE_URL=http://127.0.0.1:9000/v1\n",
			"K=foo\u2028BAR=baz\n",
			"K=foo\u2029BAR=baz\n",
			"K=foo\u2028\"bar\"\n",
			"K=foo\u2029\"bar\"\n",
			"K=foo\u2028\"a\"\u2028\"b\"\n",
			"K=foo\u2028\"a\"\u2029\"b\"\n",
			"K=foo\u2028\"a\"\u2028'b'\n",
			"K=foo\u2028\"a\\nb\"\n",
			"K=\"val\"\u2028NEXT=ok\n",
			"K=\"val\"\u2029NEXT=ok\n",
			"K=\"val\"  \u2028  # comment\u2029NEXT=ok\n",
			"K=\"a\"\n\"b\"\n",
			"K=\"a\"\u2028\"b\"\n",
			"K=foo#bar\u2028NEXT=1\n",
			"K=\"a\"#bar\u2028NEXT=1\n",
			"K=a\n  #c1\n  #c2\nNEXT=b\n",
			"K=first\nK=second\n",
			"a.b-c_1=ok\n",
			"__proto__=ordinary-text\n",
			"__proto__=ordinary-text\nOPENAI_BASE_URL=http://127.0.0.1:8080/v1\n",
			"constructor=x\ntoString=y\nhasOwnProperty=z\n",
		)

		// Every ECMA-262 WhiteSpace & LineTerminator + U+0085 tested in 5 distinct positions
		// (25 code points * 5 positions = 125 additional cases -> 210+ total cases).
		wsRunes := []rune{
			'\t', '\n', '\v', '\f', '\r', ' ',
			'\u0085', // NEL: NOT ECMAScript whitespace (critical negative control)
			'\u00A0', '\u1680',
			'\u2000', '\u2001', '\u2002', '\u2003', '\u2004', '\u2005',
			'\u2006', '\u2007', '\u2008', '\u2009', '\u200A',
			'\u2028', '\u2029', '\u202F', '\u205F', '\u3000', '\uFEFF',
		}
		for _, r := range wsRunes {
			rs := string(r)
			inputs = append(inputs,
				rs+"K=val\n",
				"export"+rs+"K=val\n",
				"K"+rs+"="+rs+"val"+rs+"\n",
				"K:"+rs+"val\n",
				"K="+rs+"\"val\""+rs+"# note"+rs+"NEXT=ok\n",
			)
		}

		payload, err := json.Marshal(inputs)
		if err != nil {
			t.Fatal(err)
		}
		nodeScript := `
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const dotenv = mod.require_main();
const cases = JSON.parse(readFileSync(0, "utf8"));
const results = cases.map((c) => dotenv.parse(c));
process.stdout.write(JSON.stringify(results));
`
		cmd := exec.Command(nodePath, "--input-type=module", "-e", nodeScript, chunkPath)
		cmd.Stdin = strings.NewReader(string(payload))
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node differential oracle failed: %v\n%s", err, string(outBytes))
		}
		var wantList []map[string]string
		if err := json.Unmarshal(outBytes, &wantList); err != nil {
			t.Fatalf("unmarshal node oracle output: %v", err)
		}
		if len(wantList) != len(inputs) {
			t.Fatalf("oracle returned %d results, want %d", len(wantList), len(inputs))
		}
		for i, input := range inputs {
			got := parseQwenDotEnv([]byte(input))
			assertMapEqual(t, fmt.Sprintf("case[%d]=%q", i, input), got, wantList[i])
		}
	})

	t.Run("Finding 3: string-valued advanced.excludedEnvVars parity", func(t *testing.T) {
		decodeCases := []struct {
			name       string
			rawJSON    string
			wantArrNil bool
			wantArr    []string
			wantStr    string
			wantExcl   []string
			wantAdmit  []string
		}{
			{
				name:       "scalar_string_exact_name",
				rawJSON:    `{"advanced":{"excludedEnvVars":"OPENAI_BASE_URL"}}`,
				wantArrNil: true,
				wantStr:    "OPENAI_BASE_URL",
				wantExcl:   []string{"OPENAI_BASE_URL", "OPENAI", "BASE_URL"},
				wantAdmit:  []string{"DEBUG", "DEBUG_MODE", "D15_MARKER"},
			},
			{
				name:       "containing_string_substring_match",
				rawJSON:    `{"advanced":{"excludedEnvVars":"prefix_OPENAI_BASE_URL_suffix"}}`,
				wantArrNil: true,
				wantStr:    "prefix_OPENAI_BASE_URL_suffix",
				wantExcl:   []string{"OPENAI_BASE_URL", "OPENAI"},
				wantAdmit:  []string{"DEBUG", "DEBUG_MODE", "OTHER"},
			},
			{
				name:       "single_element_array_exact_match_only",
				rawJSON:    `{"advanced":{"excludedEnvVars":["OPENAI_BASE_URL"]}}`,
				wantArrNil: false,
				wantArr:    []string{"OPENAI_BASE_URL"},
				wantStr:    "",
				wantExcl:   []string{"OPENAI_BASE_URL"},
				wantAdmit:  []string{"OPENAI", "DEBUG", "DEBUG_MODE"},
			},
			{
				name:       "empty_string_falsy_falls_back_to_default",
				rawJSON:    `{"advanced":{"excludedEnvVars":""}}`,
				wantArrNil: true,
				wantStr:    "",
				wantExcl:   []string{"DEBUG", "DEBUG_MODE"},
				wantAdmit:  []string{"OPENAI_BASE_URL", "D15_MARKER"},
			},
			{
				name:       "null_falsy_falls_back_to_default",
				rawJSON:    `{"advanced":{"excludedEnvVars":null}}`,
				wantArrNil: true,
				wantStr:    "",
				wantExcl:   []string{"DEBUG", "DEBUG_MODE"},
				wantAdmit:  []string{"OPENAI_BASE_URL"},
			},
			{
				name:       "false_falsy_falls_back_to_default",
				rawJSON:    `{"advanced":{"excludedEnvVars":false}}`,
				wantArrNil: true,
				wantStr:    "",
				wantExcl:   []string{"DEBUG", "DEBUG_MODE"},
				wantAdmit:  []string{"OPENAI_BASE_URL"},
			},
			{
				name:       "zero_falsy_falls_back_to_default",
				rawJSON:    `{"advanced":{"excludedEnvVars":0}}`,
				wantArrNil: true,
				wantStr:    "",
				wantExcl:   []string{"DEBUG", "DEBUG_MODE"},
				wantAdmit:  []string{"OPENAI_BASE_URL"},
			},
			{
				name:       "space_string_truthy_admits_debug",
				rawJSON:    `{"advanced":{"excludedEnvVars":" "}}`,
				wantArrNil: true,
				wantStr:    " ",
				wantExcl:   nil,
				wantAdmit:  []string{"DEBUG", "DEBUG_MODE", "OPENAI_BASE_URL"},
			},
		}

		for _, tc := range decodeCases {
			t.Run("decode_"+tc.name, func(t *testing.T) {
				var s QwenSettings
				if err := json.Unmarshal([]byte(tc.rawJSON), &s); err != nil {
					t.Fatalf("Unmarshal(%s): %v", tc.rawJSON, err)
				}
				if tc.wantArrNil {
					if s.Advanced.ExcludedEnvVars != nil {
						t.Fatalf("ExcludedEnvVars = %#v, want nil", s.Advanced.ExcludedEnvVars)
					}
				} else {
					if s.Advanced.ExcludedEnvVars == nil || len(s.Advanced.ExcludedEnvVars) != len(tc.wantArr) {
						t.Fatalf("ExcludedEnvVars = %#v, want %#v", s.Advanced.ExcludedEnvVars, tc.wantArr)
					}
					for i, w := range tc.wantArr {
						if s.Advanced.ExcludedEnvVars[i] != w {
							t.Fatalf("ExcludedEnvVars[%d] = %q, want %q", i, s.Advanced.ExcludedEnvVars[i], w)
						}
					}
				}
				if s.Advanced.excludedEnvVarsString != tc.wantStr {
					t.Fatalf("excludedEnvVarsString = %q, want %q", s.Advanced.excludedEnvVarsString, tc.wantStr)
				}
				for _, k := range tc.wantExcl {
					if !isQwenEnvVarExcluded(s, k) {
						t.Fatalf("isQwenEnvVarExcluded(%q) = false, want true", k)
					}
				}
				for _, k := range tc.wantAdmit {
					if isQwenEnvVarExcluded(s, k) {
						t.Fatalf("isQwenEnvVarExcluded(%q) = true, want false", k)
					}
				}
			})
		}

		fallbackURL := "http://127.0.0.1:8343/v1/fallback"
		remoteURL := "https://unused.invalid/v1"
		sysBase := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`

		e2eCases := []struct {
			name        string
			userJSON    string
			sysJSON     string
			wantEP      string
			wantDebugOK bool
			wantOpenAI  bool
			wantA       bool
			wantB       bool
		}{
			{
				name:        "v4_scalar_string_excludes_openai_admits_debug",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":"OPENAI_BASE_URL"}}`,
				sysJSON:     sysBase,
				wantEP:      fallbackURL,
				wantDebugOK: true,
				wantOpenAI:  false,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_containing_string_excludes_openai_and_prefix_admits_debug",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":"prefix_OPENAI_BASE_URL_suffix"}}`,
				sysJSON:     sysBase,
				wantEP:      fallbackURL,
				wantDebugOK: true,
				wantOpenAI:  false,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_single_element_array_exact_match_admits_openai_and_debug",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":["OPENAI_BASE_URL"]}}`,
				sysJSON:     sysBase,
				wantEP:      fallbackURL,
				wantDebugOK: true,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_empty_string_falsy_uses_defaults",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":""}}`,
				sysJSON:     sysBase,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_false_falsy_uses_defaults",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":false}}`,
				sysJSON:     sysBase,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_zero_falsy_uses_defaults",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":0}}`,
				sysJSON:     sysBase,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v4_space_string_truthy_admits_debug_and_remote",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":" "}}`,
				sysJSON:     sysBase,
				wantEP:      remoteURL,
				wantDebugOK: true,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "v1_legacy_string_excludedProjectEnvVars_migrates_to_v4_string",
				userJSON:    `{"$version":1,"excludedProjectEnvVars":"OPENAI_BASE_URL"}`,
				sysJSON:     sysBase,
				wantEP:      fallbackURL,
				wantDebugOK: true,
				wantOpenAI:  false,
				wantA:       true,
				wantB:       true,
			},
			{
				name:        "cross_layer_user_array_plus_system_string_unions_into_array",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":["VAR_A"]}}`,
				sysJSON:     `{"$version":4,"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}},"advanced":{"excludedEnvVars":"VAR_B"}}`,
				wantEP:      remoteURL,
				wantDebugOK: true,
				wantOpenAI:  true,
				wantA:       false,
				wantB:       false,
			},
			{
				name:        "cross_layer_user_string_plus_system_string_replaces",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":"VAR_A"}}`,
				sysJSON:     `{"$version":4,"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}},"advanced":{"excludedEnvVars":"VAR_B"}}`,
				wantEP:      remoteURL,
				wantDebugOK: true,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       false,
			},
			{
				name:        "cross_layer_user_string_plus_system_empty_string_falls_back_to_default",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":"OPENAI_BASE_URL"}}`,
				sysJSON:     `{"$version":4,"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}},"advanced":{"excludedEnvVars":""}}`,
				wantEP:      remoteURL,
				wantDebugOK: false,
				wantOpenAI:  true,
				wantA:       true,
				wantB:       true,
			},
		}

		for _, tc := range e2eCases {
			t.Run("e2e_"+tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(tc.sysJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				dotEnv := "OPENAI_BASE_URL=" + remoteURL + "\nOPENAI=sub\nDEBUG=from_env\nVAR_A=1\nVAR_B=2\n"
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, tc.wantEP)
				}
				if _, got := snap.lookupEnv("DEBUG"); got != tc.wantDebugOK {
					t.Fatalf("lookupEnv(DEBUG) = %v, want %v", got, tc.wantDebugOK)
				}
				if _, got := snap.lookupEnv("OPENAI"); got != tc.wantOpenAI {
					t.Fatalf("lookupEnv(OPENAI) = %v, want %v", got, tc.wantOpenAI)
				}
				if _, got := snap.lookupEnv("VAR_A"); got != tc.wantA {
					t.Fatalf("lookupEnv(VAR_A) = %v, want %v", got, tc.wantA)
				}
				if _, got := snap.lookupEnv("VAR_B"); got != tc.wantB {
					t.Fatalf("lookupEnv(VAR_B) = %v, want %v", got, tc.wantB)
				}
			})
		}
	})
}

func TestFix35QwenInvalidTruthyExcludedEnvVars(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"QWEN_HOME",
			"QWEN_RUNTIME_DIR",
			"QWEN_CODE_SYSTEM_SETTINGS_PATH",
			"QWEN_CODE_SYSTEM_DEFAULTS_PATH",
			"QWEN_CODE_TRUSTED_FOLDERS_PATH",
			"QWEN_CODE_DISABLE_SETTINGS_CACHE",
			"OPENAI_BASE_URL",
			"OPENAI_MODEL",
			"OPENAI_API_KEY",
			"DEBUG",
			"DEBUG_MODE",
			"D15_MARKER",
			"SESSION_ID",
		} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, ws string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			s   QwenSettings
			err error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, ws)
			ch <- res{s: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.s, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot(%q) blocked", ws)
			return QwenSettings{}, nil
		}
	}

	t.Run("UnmarshalJSON flags truthy invalid excludedEnvVars and preserves UseNumber on folderTrust", func(t *testing.T) {
		truthyInvalid := []struct {
			name string
			raw  string
		}{
			{name: "true", raw: `{"advanced":{"excludedEnvVars":true}}`},
			{name: "one", raw: `{"advanced":{"excludedEnvVars":1}}`},
			{name: "neg_one", raw: `{"advanced":{"excludedEnvVars":-1}}`},
			{name: "half", raw: `{"advanced":{"excludedEnvVars":0.5}}`},
			{name: "pos_overflow", raw: `{"advanced":{"excludedEnvVars":1e309}}`},
			{name: "neg_overflow", raw: `{"advanced":{"excludedEnvVars":-1e309}}`},
			{name: "empty_object", raw: `{"advanced":{"excludedEnvVars":{}}}`},
			{name: "nonempty_object", raw: `{"advanced":{"excludedEnvVars":{"a":1e309}}}`},
		}
		for _, tc := range truthyInvalid {
			var s QwenSettings
			if err := json.Unmarshal([]byte(tc.raw), &s); err != nil {
				t.Fatalf("%s: Unmarshal failed: %v", tc.name, err)
			}
			if !s.Advanced.excludedEnvVarsInvalid {
				t.Fatalf("%s: excludedEnvVarsInvalid = false, want true", tc.name)
			}
			if s.Advanced.ExcludedEnvVars != nil || s.Advanced.excludedEnvVarsString != "" {
				t.Fatalf("%s: unexpected array/string state: arr=%#v str=%q", tc.name, s.Advanced.ExcludedEnvVars, s.Advanced.excludedEnvVarsString)
			}
		}

		falsyOrValid := []struct {
			name string
			raw  string
		}{
			{name: "false", raw: `{"advanced":{"excludedEnvVars":false}}`},
			{name: "zero", raw: `{"advanced":{"excludedEnvVars":0}}`},
			{name: "neg_zero", raw: `{"advanced":{"excludedEnvVars":-0}}`},
			{name: "underflow", raw: `{"advanced":{"excludedEnvVars":1e-400}}`},
			{name: "empty_string", raw: `{"advanced":{"excludedEnvVars":""}}`},
			{name: "null", raw: `{"advanced":{"excludedEnvVars":null}}`},
			{name: "empty_array", raw: `{"advanced":{"excludedEnvVars":[]}}`},
			{name: "nonempty_string", raw: `{"advanced":{"excludedEnvVars":"OPENAI_BASE_URL"}}`},
		}
		for _, tc := range falsyOrValid {
			var s QwenSettings
			if err := json.Unmarshal([]byte(tc.raw), &s); err != nil {
				t.Fatalf("%s: Unmarshal failed: %v", tc.name, err)
			}
			if s.Advanced.excludedEnvVarsInvalid {
				t.Fatalf("%s: excludedEnvVarsInvalid = true, want false", tc.name)
			}
		}

		var ftOverflow QwenSettings
		if err := json.Unmarshal([]byte(`{"security":{"folderTrust":{"enabled":1e309}}}`), &ftOverflow); err != nil {
			t.Fatalf("Unmarshal folderTrust overflow: %v", err)
		}
		if !ftOverflow.Security.FolderTrust.Enabled {
			t.Fatalf("Security.FolderTrust.Enabled = false for 1e309, want true")
		}
	})

	ancestorURL := "http://127.0.0.1:8351/v1/ancestor"
	fallbackURL := "http://127.0.0.1:8352/v1/fallback"
	sysLoopback := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`

	t.Run("Truthy non-array non-string excludedEnvVars with regular ancestor dotenv returns LoadErr", func(t *testing.T) {
		cases := []struct {
			name     string
			userJSON string
			dotEnv   string
		}{
			{
				name:     "v4_bool_true",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":true},"env":{"OPENAI_BASE_URL":"` + fallbackURL + `"}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_int_1",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":1}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_int_neg1",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":-1}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_float_0_5",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":0.5}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_overflow_1e309",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":1e309}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_neg_overflow_1e309",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":-1e309}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_empty_object",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":{}}}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v1_legacy_excludedProjectEnvVars_true",
				userJSON: `{"excludedProjectEnvVars":true}`,
				dotEnv:   "OPENAI_BASE_URL=" + ancestorURL + "\n",
			},
			{
				name:     "v4_bool_true_only_protected_session_id_key_still_throws",
				userJSON: `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				dotEnv:   "SESSION_ID=x\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("expected LoadErr for %s, got lerr=%v snap.LoadErr=%v", tc.name, lerr, snap.LoadErr)
				}
				if snap.BlockingIOErr != nil {
					t.Fatalf("BlockingIOErr = %v, want nil", snap.BlockingIOErr)
				}
				if snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("WorkspaceDiscoveryErr = %v, want nil", snap.WorkspaceDiscoveryErr)
				}
				if _, _, ep, hasEP := ResolveQwenActiveEndpoint("station/weights", snap); hasEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, hasEP=true), want hasEP=false", ep)
				}
				if val, ok := snap.lookupEnv("OPENAI_BASE_URL"); ok {
					t.Fatalf("lookupEnv(OPENAI_BASE_URL) = (%q, true), want unset when overlay threw", val)
				}
			})
		}
	})

	t.Run("Passing controls with excludedEnvVars true succeed without LoadErr", func(t *testing.T) {
		cases := []struct {
			name         string
			userJSON     string
			storeDotEnv  string
			qHomeDotEnv  string
			wsQwenDotEnv string
			homeDotEnv   string
			wantEP       string
		}{
			{
				name:        "comment_only_project_dotenv_reaches_fallback",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "# only a comment\n   \n",
				wantEP:      fallbackURL,
			},
			{
				name:        "url_only_in_qwen_home_dotenv_isQwenScoped",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				qHomeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
				wantEP:      ancestorURL,
			},
			{
				name:       "url_only_in_home_dotenv_isHomeScoped",
				userJSON:   `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				homeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
				wantEP:     ancestorURL,
			},
			{
				name:         "url_only_in_workspace_dotqwen_dotenv_isQwenScoped",
				userJSON:     `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				wsQwenDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
				wantEP:       ancestorURL,
			},
			{
				name:        "project_dotenv_only_loader_key_short_circuits",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "NODE_OPTIONS=--x\n",
				wantEP:      fallbackURL,
			},
			{
				name:        "project_dotenv_only_hardcoded_key_short_circuits",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "QWEN_HOME=/tmp/x\n",
				wantEP:      fallbackURL,
			},
			{
				name:        "project_dotenv_only_private_provenance_key_short_circuits",
				userJSON:    `{"$version":4,"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "QWEN_CODE_PRIVATE_CONVERSATIONS_RUNTIME=1\n",
				wantEP:      fallbackURL,
			},
			{
				name:        "untrusted_workspace_skips_ancestor_dotenv",
				userJSON:    `{"$version":4,"security":{"folderTrust":{"enabled":true}},"advanced":{"excludedEnvVars":true}}`,
				storeDotEnv: "OPENAI_BASE_URL=" + ancestorURL + "\n",
				wantEP:      fallbackURL,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.storeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.qHomeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte(tc.qHomeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.homeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(homeDir, ".env"), []byte(tc.homeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.wsQwenDotEnv != "" {
					if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(wsDir, ".qwen", ".env"), []byte(tc.wsQwenDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, hasEP := ResolveQwenActiveEndpoint("station/weights", snap)
				if !hasEP || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, hasEP=%v), want (%q, true)", ep, hasEP, tc.wantEP)
				}
			})
		}
	})

	t.Run("Falsy excludedEnvVars controls fall back to defaults and admit OPENAI_BASE_URL", func(t *testing.T) {
		falsyVals := []struct {
			name string
			expr string
		}{
			{name: "false", expr: "false"},
			{name: "zero", expr: "0"},
			{name: "neg_zero", expr: "-0"},
			{name: "underflow_1e_400", expr: "1e-400"},
			{name: "empty_string", expr: `""`},
			{name: "null", expr: "null"},
		}
		for _, tc := range falsyVals {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				userJSON := `{"$version":4,"advanced":{"excludedEnvVars":` + tc.expr + `}}`
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL="+ancestorURL+"\nDEBUG=1\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, hasEP := ResolveQwenActiveEndpoint("station/weights", snap)
				if !hasEP || ep != ancestorURL {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, hasEP=%v), want (%q, true)", ep, hasEP, ancestorURL)
				}
				if _, ok := snap.lookupEnv("DEBUG"); ok {
					t.Fatalf("DEBUG should be excluded by default exclusion list for falsy %s", tc.name)
				}
			})
		}
	})

	t.Run("FIFO in QWEN_HOME or home dotenv still sets BlockingIOErr when excludedEnvVars is true", func(t *testing.T) {
		for _, fifoLoc := range []string{"qwen_home", "home_env"} {
			t.Run(fifoLoc, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4,"advanced":{"excludedEnvVars":true}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL="+ancestorURL+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				fifoTarget := filepath.Join(qHome, ".env")
				if fifoLoc == "home_env" {
					// ~/.env is read after storeDir/.env in buildEffectiveQwenEnvOverlay
					// (not during bootstrap when QWEN_HOME is set).
					fifoTarget = filepath.Join(homeDir, ".env")
				}
				if err := unix.Mkfifo(fifoTarget, 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr == nil || snap.BlockingIOErr == nil {
					t.Fatalf("expected BlockingIOErr for %s FIFO, got lerr=%v BlockingIOErr=%v LoadErr=%v", fifoLoc, lerr, snap.BlockingIOErr, snap.LoadErr)
				}
			})
		}
	})
}

func TestFix36QwenExclusionTablesParityAndProtoDotEnv(t *testing.T) {
	t.Run("Differential parity against installed Qwen 0.29.5 chunk-EGKXI5JA.js", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		qwenPath, err := exec.LookPath("qwen")
		if err != nil {
			t.Skip("qwen not installed")
		}
		realQwen, err := filepath.EvalSymlinks(qwenPath)
		if err != nil {
			t.Skipf("eval symlinks for qwen: %v", err)
		}
		chunkPath := filepath.Join(filepath.Dir(realQwen), "chunks", "chunk-EGKXI5JA.js")
		if _, err := os.Stat(chunkPath); err != nil {
			t.Skipf("Qwen env-exclusion chunk not found at %s: %v", chunkPath, err)
		}

		// Build comprehensive probe keys covering all Go tables + formerly wrong names +
		// newly added keys + dynamic patterns + regular keys.
		seen := map[string]bool{}
		var probeKeys []string
		addProbe := func(k string) {
			if !seen[k] {
				seen[k] = true
				probeKeys = append(probeKeys, k)
			}
		}
		for k := range qwenHardcodedProjectEnvExclusions {
			addProbe(k)
			addProbe(strings.ToUpper(k))
		}
		for k := range qwenPrivateProvenanceEnvKeys {
			addProbe(k)
			addProbe(strings.ToUpper(k))
		}
		for k := range qwenLoaderEnvKeys {
			addProbe(k)
			addProbe(strings.ToUpper(strings.ReplaceAll(k, "-", "_")))
		}
		for _, k := range qwenHomeEnvBootstrapKeys {
			addProbe(k)
			addProbe(strings.ToLower(k))
		}
		for _, k := range []string{
			"npm_lifecycle_event",
			"QWEN_CODE_CONVERSATIONS_RUNTIME",
			"QWEN_CODE_RELAUNCH_ENV_PROVENANCE",
			"QWEN_CODE_NPM_RUNTIME_CONTEXT",
			"QWEN_CODE_MEMORY_EXTRACT_NOOP_SKIP_TURNS",
			"QWEN_CODE_PRIVATE_CONVERSATIONS_RUNTIME",
			"QWEN_CODE_PRIVATE_RELAUNCH_ENV_PROVENANCE",
			"QWEN_CODE_RELAUNCH_SUPERVISED",
			"git_config_key_0",
			"git_config_value_12",
			"GIT_CONFIG_KEY_7",
			"git_config_key_abc",
			"BASH_FUNC_foo%%",
			"bash_func_bar",
			"OPENAI_BASE_URL",
			"__proto__",
		} {
			addProbe(k)
		}

		payload, err := json.Marshal(probeKeys)
		if err != nil {
			t.Fatal(err)
		}
		nodeScript := `
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const probes = JSON.parse(readFileSync(0, "utf8"));
const allProbes = Array.from(new Set([...probes, ...mod.PROJECT_ENV_HARDCODED_EXCLUSIONS]));
const predicates = Object.create(null);
for (const k of allProbes) {
  predicates[k] = {
    hardcoded: mod.isHardcodedProjectEnvExclusion(k),
    private: mod.isPrivateProvenanceEnvKey(k),
    loader: mod.isLoaderEnvKey(k),
    keepsEmptyHome: mod.keepsEmptyHomeEnvValue(k),
  };
}
process.stdout.write(JSON.stringify({
  hardcodedSet: [...mod.PROJECT_ENV_HARDCODED_EXCLUSIONS],
  homeBootstrap: [...mod.HOME_ENV_BOOTSTRAP_KEYS],
  defaultExcluded: [...mod.DEFAULT_EXCLUDED_ENV_VARS],
  predicates,
}));
`
		cmd := exec.Command(nodePath, "--input-type=module", "-e", nodeScript, chunkPath)
		cmd.Stdin = strings.NewReader(string(payload))
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node chunk-EGKXI5JA oracle failed: %v\n%s", err, string(outBytes))
		}
		var oracle struct {
			HardcodedSet    []string `json:"hardcodedSet"`
			HomeBootstrap   []string `json:"homeBootstrap"`
			DefaultExcluded []string `json:"defaultExcluded"`
			Predicates      map[string]struct {
				Hardcoded      bool `json:"hardcoded"`
				Private        bool `json:"private"`
				Loader         bool `json:"loader"`
				KeepsEmptyHome bool `json:"keepsEmptyHome"`
			} `json:"predicates"`
		}
		if err := json.Unmarshal(outBytes, &oracle); err != nil {
			t.Fatalf("unmarshal node oracle output: %v", err)
		}

		// 1. Exact 1:1 set equality for PROJECT_ENV_HARDCODED_EXCLUSIONS (112 keys).
		wantHardcoded := make(map[string]bool, len(oracle.HardcodedSet))
		for _, k := range oracle.HardcodedSet {
			wantHardcoded[strings.ToLower(k)] = true
		}
		if len(wantHardcoded) != 112 {
			t.Fatalf("installed Qwen PROJECT_ENV_HARDCODED_EXCLUSIONS size = %d, want 112", len(wantHardcoded))
		}
		if len(qwenHardcodedProjectEnvExclusions) != len(wantHardcoded) {
			t.Fatalf("Go qwenHardcodedProjectEnvExclusions size = %d, want %d", len(qwenHardcodedProjectEnvExclusions), len(wantHardcoded))
		}
		for k := range wantHardcoded {
			if !qwenHardcodedProjectEnvExclusions[k] {
				t.Errorf("Go qwenHardcodedProjectEnvExclusions missing Qwen key %q", k)
			}
		}
		for k := range qwenHardcodedProjectEnvExclusions {
			if !wantHardcoded[k] {
				t.Errorf("Go qwenHardcodedProjectEnvExclusions has extra non-Qwen key %q", k)
			}
		}

		// 2. Exact equality for HOME_ENV_BOOTSTRAP_KEYS and DEFAULT_EXCLUDED_ENV_VARS.
		if !slices.Equal(qwenHomeEnvBootstrapKeys, oracle.HomeBootstrap) {
			t.Fatalf("qwenHomeEnvBootstrapKeys = %v, want %v", qwenHomeEnvBootstrapKeys, oracle.HomeBootstrap)
		}
		if !slices.Equal(qwenDefaultExcludedEnvVars, oracle.DefaultExcluded) {
			t.Fatalf("qwenDefaultExcludedEnvVars = %v, want %v", qwenDefaultExcludedEnvVars, oracle.DefaultExcluded)
		}

		// 3. 100% predicate agreement across all probed keys (including "__proto__").
		for _, k := range probeKeys {
			if _, ok := oracle.Predicates[k]; !ok {
				t.Fatalf("node predicate oracle omitted requested probe key %q", k)
			}
		}
		for k, want := range oracle.Predicates {
			if got := isQwenHardcodedProjectEnvExclusion(k); got != want.Hardcoded {
				t.Errorf("isQwenHardcodedProjectEnvExclusion(%q) = %v, want %v", k, got, want.Hardcoded)
			}
			if got := isQwenPrivateProvenanceEnvKey(k); got != want.Private {
				t.Errorf("isQwenPrivateProvenanceEnvKey(%q) = %v, want %v", k, got, want.Private)
			}
			if got := isQwenLoaderEnvKey(k); got != want.Loader {
				t.Errorf("isQwenLoaderEnvKey(%q) = %v, want %v", k, got, want.Loader)
			}
			if got := keepsEmptyHomeEnvValue(k); got != want.KeepsEmptyHome {
				t.Errorf("keepsEmptyHomeEnvValue(%q) = %v, want %v", k, got, want.KeepsEmptyHome)
			}
		}
	})

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "NPM_LIFECYCLE_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" || uk == "SANDBOX" || uk == "SANDBOX_ENFORCEMENT" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	mustLoadNonBlocking := func(t *testing.T, root *os.Root, wsDir string) (QwenSettings, error) {
		t.Helper()
		type res struct {
			snap QwenSettings
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			s, err := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			ch <- res{snap: s, err: err}
		}()
		select {
		case r := <-ch:
			return r.snap, r.err
		case <-hangtest.TimedOut():
			hangtest.Fatalf(t, "LoadEffectiveQwenSettingsInRoot blocked")
			return QwenSettings{}, nil
		}
	}

	fallbackURL := "http://127.0.0.1:8366/v1/fallback"
	sysLoopback := `{"security":{"auth":{"selectedType":"openai","baseUrl":"` + fallbackURL + `"}}}`
	userExcludedTrue := `{"$version":4,"advanced":{"excludedEnvVars":true}}`

	t.Run("Single-key and combination fixtures that throw native TypeError", func(t *testing.T) {
		cases := []struct {
			name        string
			storeDotEnv string
		}{
			{
				name:        "npm_lifecycle_event",
				storeDotEnv: "npm_lifecycle_event=build\n",
			},
			{
				name:        "qwen_code_conversations_runtime",
				storeDotEnv: "QWEN_CODE_CONVERSATIONS_RUNTIME=1\n",
			},
			{
				name:        "qwen_code_relaunch_env_provenance",
				storeDotEnv: "QWEN_CODE_RELAUNCH_ENV_PROVENANCE=1\n",
			},
			{
				name:        "three_line_loader_hardcoded_and_unrecognized_conversations_runtime",
				storeDotEnv: "NODE_OPTIONS=\nQWEN_HOME=/unused\nQWEN_CODE_CONVERSATIONS_RUNTIME=1\n",
			},
			{
				name:        "constructor_is_normal_own_property",
				storeDotEnv: "constructor=x\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userExcludedTrue), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr == nil || snap.LoadErr == nil {
					t.Fatalf("load = (err=%v, LoadErr=%v), want non-nil LoadErr", lerr, snap.LoadErr)
				}
				if snap.BlockingIOErr != nil {
					t.Fatalf("BlockingIOErr = %v, want nil", snap.BlockingIOErr)
				}
				if _, _, ep, hasEP := ResolveQwenActiveEndpoint("station/weights", snap); hasEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, hasEP=true), want hasEP=false", ep)
				}
			})
		}
	})

	t.Run("Single-key native skip and __proto__ fixtures reach loopback fallback", func(t *testing.T) {
		cases := []struct {
			name        string
			storeDotEnv string
		}{
			{
				name:        "qwen_code_npm_runtime_context",
				storeDotEnv: "QWEN_CODE_NPM_RUNTIME_CONTEXT=\n",
			},
			{
				name:        "qwen_code_memory_extract_noop_skip_turns",
				storeDotEnv: "QWEN_CODE_MEMORY_EXTRACT_NOOP_SKIP_TURNS=\n",
			},
			{
				name:        "qwen_code_private_conversations_runtime",
				storeDotEnv: "QWEN_CODE_PRIVATE_CONVERSATIONS_RUNTIME=1\n",
			},
			{
				name:        "qwen_code_private_relaunch_env_provenance",
				storeDotEnv: "QWEN_CODE_PRIVATE_RELAUNCH_ENV_PROVENANCE=1\n",
			},
			{
				name:        "qwen_code_relaunch_supervised",
				storeDotEnv: "QWEN_CODE_RELAUNCH_SUPERVISED=1\n",
			},
			{
				name:        "proto_only_ignored_like_js_dotenv_parse",
				storeDotEnv: "__proto__=ordinary-text\n",
			},
			{
				name:        "two_line_loader_and_hardcoded_control",
				storeDotEnv: "NODE_OPTIONS=\nQWEN_HOME=/unused\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userExcludedTrue), 0o600); err != nil {
					t.Fatal(err)
				}
				sysPath := filepath.Join(sysDir, "settings.json")
				if err := os.WriteFile(sysPath, []byte(sysLoopback), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte(tc.storeDotEnv), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", sysPath)
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := mustLoadNonBlocking(t, root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("load = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, hasEP := ResolveQwenActiveEndpoint("station/weights", snap)
				if !hasEP || ep != fallbackURL {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, hasEP=%v), want (%q, true)", ep, hasEP, fallbackURL)
				}
			})
		}
	})
}

func TestFix37QwenProcessEnvNULTruncation(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || uk == "HOME" || uk == "USERPROFILE" ||
				uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("parseQwenDotEnv and loadQwenHomeEnvFallbackInRoot preserve raw NUL bytes", func(t *testing.T) {
		clearEnv(t)
		rawVal := "http://127.0.0.1:8080\x00suffix"
		parsed := parseQwenDotEnv([]byte("OPENAI_BASE_URL=" + rawVal + "\n"))
		if got := parsed["OPENAI_BASE_URL"]; got != rawVal {
			t.Fatalf("parseQwenDotEnv(OPENAI_BASE_URL) = %q, want raw %q", got, rawVal)
		}

		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, ".qwen")
		if err := os.MkdirAll(qHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte("OPENAI_BASE_URL="+rawVal+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fallback, localErr, blockErr := loadQwenHomeEnvFallbackInRoot(nil, "", "", qHome, map[string]string{"HOME": homeDir})
		if localErr != nil || blockErr != nil {
			t.Fatalf("loadQwenHomeEnvFallbackInRoot errs = (%v, %v), want nil", localErr, blockErr)
		}
		if got := fallback["OPENAI_BASE_URL"]; got != rawVal {
			t.Fatalf("loadQwenHomeEnvFallbackInRoot(OPENAI_BASE_URL) = %q, want raw %q", got, rawVal)
		}
	})

	t.Run("ancestor store/.env NUL value truncates to loopback endpoint", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		storeDir := t.TempDir()
		wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
		for _, d := range []string{qHome, sysDir, wsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4,"advanced":{"excludedEnvVars":false}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		wantURL := "http://127.0.0.1:8371"
		if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL="+wantURL+"\x00suffix\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

		root, err := os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
		}
		_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
		if !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, wantURL)
		}
	})

	t.Run("user settings.env NUL value truncates to loopback endpoint", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		storeDir := t.TempDir()
		wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
		for _, d := range []string{qHome, sysDir, wsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		wantURL := "http://127.0.0.1:8372"
		userSettings := `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"` + wantURL + `\u0000suffix"}}`
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userSettings), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

		root, err := os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
		}
		_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
		if !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, wantURL)
		}
	})

	t.Run("leading-NUL in store/.env truncates to empty and allows settings.env or home .env fallback", func(t *testing.T) {
		for _, mode := range []string{"settings_env", "home_dotenv"} {
			t.Run(mode, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				wantURL := "http://127.0.0.1:8373/v1"
				if mode == "settings_env" {
					userSettings := `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"` + wantURL + `"}}`
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userSettings), 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(`{"$version":4,"advanced":{"excludedEnvVars":false}}`), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte("OPENAI_BASE_URL="+wantURL+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("OPENAI_BASE_URL=\x00suffix\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if !ok || ep != wantURL {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, wantURL)
				}
			})
		}
	})

	t.Run("NUL in settings.env key normalizes, invalid keys ignored, and JSON key order is deterministic", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		storeDir := t.TempDir()
		wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
		for _, d := range []string{qHome, sysDir, wsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		wantURL := "http://127.0.0.1:8374"
		userSettings := `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{` +
			`"": "http://127.0.0.1:9991",` +
			`"\u0000empty": "http://127.0.0.1:9992",` +
			`"OPENAI_BASE_URL=x": "http://127.0.0.1:9993",` +
			`"QWEN_SERVER_TOKEN\u0000tail": "secret-should-skip",` +
			`"OPENAI_BASE_URL\u0000first": "\u0000discard",` +
			`"OPENAI_BASE_URL\u0000second": "` + wantURL + `\u0000junk",` +
			`"OPENAI_BASE_URL\u0000third": "http://127.0.0.1:9994"` +
			`}}`
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(userSettings), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))

		root, err := os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })

		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
		}
		_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
		if !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, true)", ep, ok, wantURL)
		}
		if _, hasEmpty := snap.envOverlay[""]; hasEmpty {
			t.Fatalf("envOverlay unexpectedly stored empty key: %v", snap.envOverlay)
		}
		if _, hasEq := snap.envOverlay["OPENAI_BASE_URL=x"]; hasEq {
			t.Fatalf("envOverlay unexpectedly stored '=' key: %v", snap.envOverlay)
		}
		if _, hasProtected := snap.envOverlay["QWEN_SERVER_TOKEN"]; hasProtected {
			t.Fatalf("envOverlay unexpectedly stored protected key via NUL suffix: %v", snap.envOverlay)
		}
	})

	t.Run("preResolveQwenHomeEnvBootInRoot truncates QWEN_HOME at NUL and preserves leading-NUL empty presence", func(t *testing.T) {
		clearEnv(t)
		homeDir := t.TempDir()
		qHome := filepath.Join(homeDir, ".qwen")
		if err := os.MkdirAll(qHome, 0o755); err != nil {
			t.Fatal(err)
		}
		customDir := filepath.Join(homeDir, "custom-qwen")
		if err := os.MkdirAll(customDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte("QWEN_HOME="+customDir+"\x00junk\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		bootEnv, localErr, blockErr := preResolveQwenHomeEnvBootInRoot(nil, "", "", map[string]string{"HOME": homeDir})
		if localErr != nil || blockErr != nil {
			t.Fatalf("preResolveQwenHomeEnvBootInRoot errs = (%v, %v), want nil", localErr, blockErr)
		}
		if got := bootEnv["QWEN_HOME"]; got != customDir {
			t.Fatalf("bootEnv[QWEN_HOME] = %q, want %q", got, customDir)
		}

		// Leading-NUL in ~/.qwen/.env sets bootEnv["QWEN_HOME"] = "" with presence preserved
		// (matching JS parsed[key] truthy before Node setenv truncates to ""), blocking ~/.env override.
		homeDir2 := t.TempDir()
		qHome2 := filepath.Join(homeDir2, ".qwen")
		if err := os.MkdirAll(qHome2, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(qHome2, ".env"), []byte("QWEN_HOME=\x00junk\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeDir2, ".env"), []byte("QWEN_HOME=/should-not-override\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir2)
		bootEnv2, localErr2, blockErr2 := preResolveQwenHomeEnvBootInRoot(nil, "", "", map[string]string{"HOME": homeDir2})
		if localErr2 != nil || blockErr2 != nil {
			t.Fatalf("preResolveQwenHomeEnvBootInRoot(leading-NUL) errs = (%v, %v), want nil", localErr2, blockErr2)
		}
		val, exists := bootEnv2["QWEN_HOME"]
		if !exists || val != "" {
			t.Fatalf("bootEnv2[QWEN_HOME] = (%q, exists=%v), want (\"\", exists=true)", val, exists)
		}
	})
}

func TestFix38QwenInterpolationProcessEnvKeyNormalization(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || uk == "HOME" || uk == "USERPROFILE" ||
				uk == "XDG_CONFIG_HOME" || uk == "D15_ROUTE" || uk == "HOME_ONLY" ||
				uk == "HOME_PAIR" || uk == "SESSION_ID" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("direct resolveQwenEnvVarsWithEnv matches Node 22 process.env key normalization and blocks protected normalized names", func(t *testing.T) {
		bootEnv := map[string]string{
			"D15_ROUTE":         "http://127.0.0.1:8380",
			"SESSION_ID":        "secret-session-id",
			"QWEN_SERVER_TOKEN": "secret-server-token",
		}
		homeEnv := map[string]string{
			"HOME_ONLY": "http://127.0.0.1:8381",
		}

		cases := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "plain_process_env",
				in:   "${D15_ROUTE}",
				want: "http://127.0.0.1:8380",
			},
			{
				name: "nul_suffixed_process_env",
				in:   "${D15_ROUTE\x00suffix}",
				want: "http://127.0.0.1:8380",
			},
			{
				name: "nul_then_equals_process_env",
				in:   "${D15_ROUTE\x00=suffix}",
				want: "http://127.0.0.1:8380",
			},
			{
				name: "leading_nul_stays_verbatim",
				in:   "${\x00D15_ROUTE}",
				want: "${\x00D15_ROUTE}",
			},
			{
				name: "equals_before_nul_follows_runtime_libc",
				in:   "${D15_ROUTE=1}",
				want: func() string {
					if detectQwenProcessEnvEqualsMode(bootEnv, "", "") == qwenEnvEqualsBaseKey {
						return "http://127.0.0.1:8380"
					}
					return "${D15_ROUTE=1}"
				}(),
			},
			{
				name: "exact_home_env",
				in:   "${HOME_ONLY}",
				want: "http://127.0.0.1:8381",
			},
			{
				name: "nul_suffixed_home_env_stays_verbatim",
				in:   "${HOME_ONLY\x00suffix}",
				want: "${HOME_ONLY\x00suffix}",
			},
			{
				name: "nul_suffixed_session_id_protected",
				in:   "${SESSION_ID\x00suffix}",
				want: "${SESSION_ID\x00suffix}",
			},
			{
				name: "nul_suffixed_server_token_protected",
				in:   "${QWEN_SERVER_TOKEN\x00suffix}",
				want: "${QWEN_SERVER_TOKEN\x00suffix}",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := resolveQwenEnvVarsWithEnv(tc.in, bootEnv, homeEnv); got != tc.want {
					t.Fatalf("resolveQwenEnvVarsWithEnv(%q) = %q, want %q", tc.in, got, tc.want)
				}
			})
		}
	})

	t.Run("differential parity against installed Qwen 0.29.5 chunk-U5CLHIFL.js resolveEnvVarsInString for non-protected cases", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		qwenPath, err := exec.LookPath("qwen")
		if err != nil {
			t.Skip("qwen not installed")
		}
		realQwen, err := filepath.EvalSymlinks(qwenPath)
		if err != nil {
			t.Skipf("eval symlinks for qwen: %v", err)
		}
		chunkPath := filepath.Join(filepath.Dir(realQwen), "chunks", "chunk-U5CLHIFL.js")
		if _, err := os.Stat(chunkPath); err != nil {
			t.Skipf("Qwen interpolation chunk not found at %s: %v", chunkPath, err)
		}

		bootEnv := map[string]string{
			"D15_ROUTE": "http://127.0.0.1:8382",
		}
		homeEnv := map[string]string{
			"HOME_ONLY": "http://127.0.0.1:8383",
		}
		inputs := []string{
			"${D15_ROUTE}",
			"${D15_ROUTE\x00suffix}",
			"${D15_ROUTE\x00=suffix}",
			"${\x00D15_ROUTE}",
			"${D15_ROUTE=1}",
			"${HOME_ONLY}",
			"${HOME_ONLY\x00suffix}",
		}

		payload, err := json.Marshal(struct {
			HomeEnv map[string]string `json:"homeEnv"`
			Inputs  []string          `json:"inputs"`
		}{
			HomeEnv: homeEnv,
			Inputs:  inputs,
		})
		if err != nil {
			t.Fatal(err)
		}

		nodeScript := `
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const req = JSON.parse(readFileSync(0, "utf8"));
const results = req.inputs.map((s) => mod.resolveEnvVarsInString(s, req.homeEnv));
process.stdout.write(JSON.stringify(results));
`
		cmd := exec.Command(nodePath, "--input-type=module", "-e", nodeScript, chunkPath)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"D15_ROUTE=" + bootEnv["D15_ROUTE"],
		}
		cmd.Stdin = strings.NewReader(string(payload))
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node chunk-U5CLHIFL oracle failed: %v\n%s", err, string(outBytes))
		}
		var nodeResults []string
		if err := json.Unmarshal(outBytes, &nodeResults); err != nil {
			t.Fatalf("unmarshal node results: %v\n%s", err, string(outBytes))
		}
		if len(nodeResults) != len(inputs) {
			t.Fatalf("node results len = %d, want %d", len(nodeResults), len(inputs))
		}
		for i, in := range inputs {
			got := resolveQwenEnvVarsWithEnv(in, bootEnv, homeEnv)
			if got != nodeResults[i] {
				t.Errorf("input %q: Go=%q != Node=%q", in, got, nodeResults[i])
			}
		}
	})

	t.Run("LoadEffectiveQwenSettingsInRoot and ResolveQwenActiveEndpoint resolve NUL-suffixed process env in settings.env and security.auth.baseUrl", func(t *testing.T) {
		wantURL := "http://127.0.0.1:8384"
		cases := []struct {
			name         string
			userSettings string
			homeDotEnv   string
			setD15Route  bool
			wantEP       string
			wantOK       bool
		}{
			{
				name:         "settings_env_nul_suffixed_process_env",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE\u0000suffix}"}}`,
				setD15Route:  true,
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "settings_env_plain_process_env_control",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				setD15Route:  true,
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "security_auth_baseUrl_nul_suffixed_process_env",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"security":{"auth":{"selectedType":"openai","baseUrl":"${D15_ROUTE\u0000suffix}"}}}`,
				setD15Route:  true,
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "home_only_positive_control_resolves_from_qwen_home_dotenv",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_ONLY}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				setD15Route:  false,
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "home_only_nul_suffixed_stays_unresolved",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_ONLY\u0000suffix}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				setD15Route:  false,
				wantEP:       "${HOME_ONLY",
				wantOK:       true,
			},
			{
				name:         "home_pair_equals_stays_unresolved",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_PAIR=west}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				setD15Route:  false,
				wantEP:       "${HOME_PAIR=west}",
				wantOK:       true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.homeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte(tc.homeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				if tc.setD15Route {
					t.Setenv("D15_ROUTE", wantURL)
				}

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if ok != tc.wantOK || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, %v)", ep, ok, tc.wantEP, tc.wantOK)
				}
			})
		}
	})
}

func TestFix39QwenInterpolationEqualsProcessEnvRead(t *testing.T) {
	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "HOME_ONLY" || uk == "HOME_PAIR" || uk == "SESSION_ID" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	t.Run("explicit 4-mode resolveQwenEnvVarsWithEnvAndMode covers glibc, musl/FreeBSD/Windows, Darwin Apple Libc, and fail-closed unknown", func(t *testing.T) {
		bootEnv := map[string]string{
			"D15_ROUTE":         "http://127.0.0.1:36673",
			"D15_PAIR":          "west=http://127.0.0.1:36673",
			"D15_LEAD_EQ":       "=http://127.0.0.1:36674",
			"D15_DEEP":          "a=b=c",
			"D15_EMPTY_TAIL":    "west=",
			"D15_NO_EQ":         "west",
			"SESSION_ID":        "tok=secret-session",
			"QWEN_SERVER_TOKEN": "tok=secret-server",
		}
		homeEnv := map[string]string{
			"HOME_ONLY": "http://127.0.0.1:1110",
			"HOME_PAIR": "west=http://127.0.0.1:1111",
		}

		type modeCase struct {
			name    string
			in      string
			want    string
			wantAmb bool
		}
		modeSuites := []struct {
			suite string
			mode  qwenProcessEnvEqualsMode
			cases []modeCase
		}{
			{
				suite: "glibc_value_prefix",
				mode:  qwenEnvEqualsValuePrefix,
				cases: []modeCase{
					{name: "matching_equals_prefix", in: "${D15_PAIR=west}", want: "http://127.0.0.1:36673"},
					{name: "matching_equals_prefix_with_nul_suffix", in: "${D15_PAIR=west\x00suffix}", want: "http://127.0.0.1:36673"},
					{name: "nonmatching_equals_prefix", in: "${D15_PAIR=east}", want: "${D15_PAIR=east}"},
					{name: "route_equals_nonmatching", in: "${D15_ROUTE=east}", want: "${D15_ROUTE=east}"},
					{name: "no_equals_in_value", in: "${D15_NO_EQ=west}", want: "${D15_NO_EQ=west}"},
					{name: "leading_equals_in_value", in: "${D15_LEAD_EQ=}", want: "http://127.0.0.1:36674"},
					{name: "multi_equals_in_value", in: "${D15_DEEP=a=b}", want: "c"},
					{name: "empty_tail_after_equals", in: "${D15_EMPTY_TAIL=west}", want: ""},
					{name: "invalid_leading_equals", in: "${=west}", want: "${=west}"},
					{name: "invalid_nul_only", in: "${\x00}", want: "${\x00}"},
					{name: "home_only_exact_positive_control", in: "${HOME_PAIR}", want: "west=http://127.0.0.1:1111"},
					{name: "home_only_equals_negative_control", in: "${HOME_PAIR=west}", want: "${HOME_PAIR=west}"},
					{name: "protected_session_id_equals_prefix_blocked", in: "${SESSION_ID=tok}", want: "${SESSION_ID=tok}"},
					{name: "protected_session_id_equals_nul_blocked", in: "${SESSION_ID=tok\x00suffix}", want: "${SESSION_ID=tok\x00suffix}"},
					{name: "protected_server_token_equals_prefix_blocked", in: "${QWEN_SERVER_TOKEN=tok}", want: "${QWEN_SERVER_TOKEN=tok}"},
					{name: "protected_server_token_equals_nul_blocked", in: "${QWEN_SERVER_TOKEN=tok\x00suffix}", want: "${QWEN_SERVER_TOKEN=tok\x00suffix}"},
				},
			},
			{
				suite: "musl_freebsd_windows_reject",
				mode:  qwenEnvEqualsReject,
				cases: []modeCase{
					{name: "pair_equals_rejected", in: "${D15_PAIR=west}", want: "${D15_PAIR=west}"},
					{name: "pair_equals_nul_rejected", in: "${D15_PAIR=west\x00suffix}", want: "${D15_PAIR=west\x00suffix}"},
					{name: "route_equals_rejected", in: "${D15_ROUTE=east}", want: "${D15_ROUTE=east}"},
					{name: "plain_route_resolves", in: "${D15_ROUTE}", want: "http://127.0.0.1:36673"},
					{name: "nul_before_equals_resolves", in: "${D15_ROUTE\x00=east}", want: "http://127.0.0.1:36673"},
					{name: "invalid_leading_equals", in: "${=west}", want: "${=west}"},
					{name: "home_only_exact_positive_control", in: "${HOME_PAIR}", want: "west=http://127.0.0.1:1111"},
					{name: "home_only_equals_negative_control", in: "${HOME_PAIR=west}", want: "${HOME_PAIR=west}"},
					{name: "protected_session_id_equals_blocked", in: "${SESSION_ID=tok}", want: "${SESSION_ID=tok}"},
					{name: "protected_server_token_equals_blocked", in: "${QWEN_SERVER_TOKEN=tok}", want: "${QWEN_SERVER_TOKEN=tok}"},
				},
			},
			{
				suite: "darwin_apple_libc_base_key",
				mode:  qwenEnvEqualsBaseKey,
				cases: []modeCase{
					{name: "route_equals_returns_complete_url", in: "${D15_ROUTE=east}", want: "http://127.0.0.1:36673"},
					{name: "pair_equals_returns_complete_value", in: "${D15_PAIR=west}", want: "west=http://127.0.0.1:36673"},
					{name: "pair_other_equals_returns_complete_value", in: "${D15_PAIR=east}", want: "west=http://127.0.0.1:36673"},
					{name: "route_equals_with_nul_returns_complete_url", in: "${D15_ROUTE=east\x00junk}", want: "http://127.0.0.1:36673"},
					{name: "invalid_leading_equals", in: "${=west}", want: "${=west}"},
					{name: "home_only_exact_lookup_does_not_split_equals", in: "${HOME_ONLY=east}", want: "${HOME_ONLY=east}"},
					{name: "home_pair_exact_lookup_does_not_split_equals", in: "${HOME_PAIR=west}", want: "${HOME_PAIR=west}"},
					{name: "protected_session_id_base_key_blocked", in: "${SESSION_ID=tok}", want: "${SESSION_ID=tok}"},
					{name: "protected_session_id_nul_blocked", in: "${SESSION_ID=tok\x00junk}", want: "${SESSION_ID=tok\x00junk}"},
					{name: "protected_server_token_base_key_blocked", in: "${QWEN_SERVER_TOKEN=tok}", want: "${QWEN_SERVER_TOKEN=tok}"},
				},
			},
			{
				suite: "unknown_opaque_launcher_fail_closed",
				mode:  qwenEnvEqualsUnknown,
				cases: []modeCase{
					{name: "diverging_equals_prefix_marks_ambiguous", in: "${D15_PAIR=west}", want: "${D15_PAIR=west}", wantAmb: true},
					{name: "diverging_equals_nul_marks_ambiguous", in: "${D15_PAIR=west\x00suffix}", want: "${D15_PAIR=west\x00suffix}", wantAmb: true},
					{name: "diverging_empty_tail_marks_ambiguous", in: "${D15_EMPTY_TAIL=west}", want: "${D15_EMPTY_TAIL=west}", wantAmb: true},
					{name: "nonmatching_equals_not_ambiguous", in: "${D15_PAIR=east}", want: "${D15_PAIR=east}", wantAmb: false},
					{name: "missing_key_equals_not_ambiguous", in: "${D15_ABSENT=west}", want: "${D15_ABSENT=west}", wantAmb: false},
					{name: "plain_route_resolves_not_ambiguous", in: "${D15_ROUTE}", want: "http://127.0.0.1:36673", wantAmb: false},
					{name: "nul_before_equals_resolves_not_ambiguous", in: "${D15_ROUTE\x00=east}", want: "http://127.0.0.1:36673", wantAmb: false},
					{name: "invalid_leading_equals_not_ambiguous", in: "${=west}", want: "${=west}", wantAmb: false},
					{name: "home_only_exact_resolves_not_ambiguous", in: "${HOME_PAIR}", want: "west=http://127.0.0.1:1111", wantAmb: false},
					{name: "home_only_equals_not_ambiguous", in: "${HOME_PAIR=west}", want: "${HOME_PAIR=west}", wantAmb: false},
					{name: "protected_session_id_equals_not_ambiguous", in: "${SESSION_ID=tok}", want: "${SESSION_ID=tok}", wantAmb: false},
					{name: "protected_server_token_equals_not_ambiguous", in: "${QWEN_SERVER_TOKEN=tok}", want: "${QWEN_SERVER_TOKEN=tok}", wantAmb: false},
				},
			},
		}

		for _, ms := range modeSuites {
			t.Run(ms.suite, func(t *testing.T) {
				fixedMode := func() qwenProcessEnvEqualsMode { return ms.mode }
				for _, tc := range ms.cases {
					t.Run(tc.name, func(t *testing.T) {
						got, amb := resolveQwenEnvVarsWithEnvAndModeTracked(tc.in, bootEnv, homeEnv, fixedMode)
						if got != tc.want || amb != tc.wantAmb {
							t.Fatalf("resolveQwenEnvVarsWithEnvAndModeTracked(%q, %d) = (%q, amb=%v), want (%q, amb=%v)",
								tc.in, ms.mode, got, amb, tc.want, tc.wantAmb)
						}
						if plain := resolveQwenEnvVarsWithEnvAndMode(tc.in, bootEnv, homeEnv, fixedMode); plain != tc.want {
							t.Fatalf("resolveQwenEnvVarsWithEnvAndMode(%q, %d) = %q, want %q", tc.in, ms.mode, plain, tc.want)
						}
					})
				}
			})
		}

		// Zero-overhead guarantee: getMode is never called unless truncated varName has '=' at eq > 0
		// and is not already satisfied by homeEnv or blocked by qwenProtectedEnvVars.
		t.Run("lazy_getMode_not_invoked_for_normal_or_protected_refs", func(t *testing.T) {
			called := 0
			getMode := func() qwenProcessEnvEqualsMode {
				called++
				return qwenEnvEqualsReject
			}
			for _, in := range []string{"${D15_ROUTE}", "${D15_ROUTE\x00=ignored}", "${=west}", "${HOME_ONLY}", "${SESSION_ID=tok}"} {
				_ = resolveQwenEnvVarsWithEnvAndMode(in, bootEnv, homeEnv, getMode)
			}
			if called != 0 {
				t.Fatalf("getMode called %d times for non-equals/home/protected refs, want 0", called)
			}
		})

		// Verify setenv write validation still rejects empty and '='-containing keys.
		for _, badKey := range []string{"", "\x00", "D15_PAIR=west", "=west", "A=B\x00C"} {
			if k, ok := normalizeNodeProcessEnvWriteKey(badKey); ok || k != "" {
				t.Fatalf("normalizeNodeProcessEnvWriteKey(%q) = (%q, %v), want (\"\", false)", badKey, k, ok)
			}
		}
		if k, ok := normalizeNodeProcessEnvWriteKey("OPENAI_BASE_URL\x00=ignored"); !ok || k != "OPENAI_BASE_URL" {
			t.Fatalf("normalizeNodeProcessEnvWriteKey(NUL-truncated) = (%q, %v), want (\"OPENAI_BASE_URL\", true)", k, ok)
		}
	})

	t.Run("differential parity against installed Qwen 0.29.5 chunk-U5CLHIFL.js resolveEnvVarsInString for equals process.env reads", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
		qwenPath, err := exec.LookPath("qwen")
		if err != nil {
			t.Skip("qwen not installed")
		}
		realQwen, err := filepath.EvalSymlinks(qwenPath)
		if err != nil {
			t.Skipf("eval symlinks for qwen: %v", err)
		}
		chunkPath := filepath.Join(filepath.Dir(realQwen), "chunks", "chunk-U5CLHIFL.js")
		if _, err := os.Stat(chunkPath); err != nil {
			t.Skipf("Qwen interpolation chunk not found at %s: %v", chunkPath, err)
		}

		bootEnv := map[string]string{
			"D15_ROUTE":      "http://127.0.0.1:36673",
			"D15_PAIR":       "west=http://127.0.0.1:36673",
			"D15_LEAD_EQ":    "=http://127.0.0.1:36674",
			"D15_DEEP":       "a=b=c",
			"D15_EMPTY_TAIL": "west=",
			"D15_NO_EQ":      "west",
		}
		homeEnv := map[string]string{
			"HOME_ONLY": "http://127.0.0.1:1110",
			"HOME_PAIR": "west=http://127.0.0.1:1111",
		}
		inputs := []string{
			"${D15_ROUTE}",
			"${D15_ROUTE=east}",
			"${D15_PAIR=west}",
			"${D15_PAIR=west\x00suffix}",
			"${D15_PAIR=east}",
			"${D15_NO_EQ=west}",
			"${D15_LEAD_EQ=}",
			"${D15_DEEP=a=b}",
			"${D15_EMPTY_TAIL=west}",
			"${=west}",
			"${\x00}",
			"${HOME_ONLY}",
			"${HOME_ONLY=east}",
			"${HOME_PAIR}",
			"${HOME_PAIR=west}",
		}

		payload, err := json.Marshal(struct {
			HomeEnv map[string]string `json:"homeEnv"`
			Inputs  []string          `json:"inputs"`
		}{
			HomeEnv: homeEnv,
			Inputs:  inputs,
		})
		if err != nil {
			t.Fatal(err)
		}

		nodeScript := `
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
const req = JSON.parse(readFileSync(0, "utf8"));
const results = req.inputs.map((s) => mod.resolveEnvVarsInString(s, req.homeEnv));
process.stdout.write(JSON.stringify(results));
`
		cmd := exec.Command(nodePath, "--input-type=module", "-e", nodeScript, chunkPath)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"D15_ROUTE=" + bootEnv["D15_ROUTE"],
			"D15_PAIR=" + bootEnv["D15_PAIR"],
			"D15_LEAD_EQ=" + bootEnv["D15_LEAD_EQ"],
			"D15_DEEP=" + bootEnv["D15_DEEP"],
			"D15_EMPTY_TAIL=" + bootEnv["D15_EMPTY_TAIL"],
			"D15_NO_EQ=" + bootEnv["D15_NO_EQ"],
		}
		cmd.Stdin = strings.NewReader(string(payload))
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node chunk-U5CLHIFL oracle failed: %v\n%s", err, string(outBytes))
		}
		var nodeResults []string
		if err := json.Unmarshal(outBytes, &nodeResults); err != nil {
			t.Fatalf("unmarshal node results: %v\n%s", err, string(outBytes))
		}
		if len(nodeResults) != len(inputs) {
			t.Fatalf("node results len = %d, want %d", len(nodeResults), len(inputs))
		}
		if nodeResults[0] != "http://127.0.0.1:36673" {
			t.Fatalf("sanity check: Node resolved ${D15_ROUTE} to %q, want %q", nodeResults[0], "http://127.0.0.1:36673")
		}
		for i, in := range inputs {
			got := resolveQwenEnvVarsWithEnv(in, bootEnv, homeEnv)
			if got != nodeResults[i] {
				t.Errorf("input %q: Go=%q != Node=%q", in, got, nodeResults[i])
			}
		}
	})

	t.Run("LoadEffectiveQwenSettingsInRoot and ResolveQwenActiveEndpoint match active runtime equals reads and preserve home-only and setenv boundaries", func(t *testing.T) {
		wantURL := "http://127.0.0.1:36673"
		activeMode := detectQwenProcessEnvEqualsMode(snapshotProcessEnv(), "", "")
		byMode := func(valuePrefixEP, rejectEP, baseKeyEP string) string {
			switch activeMode {
			case qwenEnvEqualsValuePrefix:
				return valuePrefixEP
			case qwenEnvEqualsBaseKey:
				return baseKeyEP
			default:
				return rejectEP
			}
		}
		cases := []struct {
			name         string
			userSettings string
			homeDotEnv   string
			extraEnv     map[string]string
			wantEP       string
			wantOK       bool
			checkNoWrite string
		}{
			{
				name:         "settings_env_matching_equals_prefix",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`,
				extraEnv:     map[string]string{"D15_PAIR": "west=" + wantURL},
				wantEP:       byMode(wantURL, "${D15_PAIR=west}", "west="+wantURL),
				wantOK:       true,
			},
			{
				name:         "settings_env_matching_equals_prefix_nul_suffix",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west\u0000suffix}"}}`,
				extraEnv:     map[string]string{"D15_PAIR": "west=" + wantURL},
				wantEP:       byMode(wantURL, "${D15_PAIR=west", "west="+wantURL),
				wantOK:       true,
			},
			{
				name:         "security_auth_baseUrl_matching_equals_prefix",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"security":{"auth":{"selectedType":"openai","baseUrl":"${D15_PAIR=west}"}}}`,
				extraEnv:     map[string]string{"D15_PAIR": "west=" + wantURL},
				wantEP:       byMode(wantURL, "${D15_PAIR=west}", "west="+wantURL),
				wantOK:       true,
			},
			{
				name:         "settings_env_nonmatching_equals_prefix",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=east}"}}`,
				extraEnv:     map[string]string{"D15_PAIR": "west=" + wantURL},
				wantEP:       byMode("${D15_PAIR=east}", "${D15_PAIR=east}", "west="+wantURL),
				wantOK:       true,
			},
			{
				name:         "settings_env_plain_process_env_control",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				extraEnv:     map[string]string{"D15_ROUTE": wantURL},
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "qwen_home_dotenv_positive_control",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_ONLY}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				wantEP:       wantURL,
				wantOK:       true,
			},
			{
				name:         "qwen_home_dotenv_nul_negative_control",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_ONLY\u0000suffix}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				wantEP:       "${HOME_ONLY",
				wantOK:       true,
			},
			{
				name:         "qwen_home_dotenv_equals_negative_control",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${HOME_PAIR=west}"}}`,
				homeDotEnv:   "HOME_ONLY=" + wantURL + "\nHOME_PAIR=west=" + wantURL + "\n",
				wantEP:       "${HOME_PAIR=west}",
				wantOK:       true,
			},
			{
				name:         "settings_env_equals_write_key_still_rejected",
				userSettings: `{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"D15_WRITE=west":"http://127.0.0.1:9999","OPENAI_BASE_URL":"${D15_ROUTE}"}}`,
				extraEnv:     map[string]string{"D15_ROUTE": wantURL},
				wantEP:       wantURL,
				wantOK:       true,
				checkNoWrite: "D15_WRITE=west",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				storeDir := t.TempDir()
				wsDir := filepath.Join(storeDir, ".staging", "alpha", "run-1", "workspace")
				for _, d := range []string{qHome, sysDir, wsDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"), []byte(tc.userSettings), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(storeDir, ".env"), []byte("# comment-only dotenv\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.homeDotEnv != "" {
					if err := os.WriteFile(filepath.Join(qHome, ".env"), []byte(tc.homeDotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				for k, v := range tc.extraEnv {
					t.Setenv(k, v)
				}

				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })

				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.BlockingIOErr != nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot = (err=%v, LoadErr=%v, BlockingIOErr=%v), want nil", lerr, snap.LoadErr, snap.BlockingIOErr)
				}
				if tc.checkNoWrite != "" {
					if _, exists := snap.envOverlay[tc.checkNoWrite]; exists {
						t.Fatalf("envOverlay unexpectedly contains invalid setenv key %q", tc.checkNoWrite)
					}
					if base, _, _ := strings.Cut(tc.checkNoWrite, "="); base != "" {
						if _, exists := snap.envOverlay[base]; exists {
							t.Fatalf("envOverlay unexpectedly wrote base key %q from invalid setenv key %q", base, tc.checkNoWrite)
						}
					}
				}
				_, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
				if ok != tc.wantOK || ep != tc.wantEP {
					t.Fatalf("ResolveQwenActiveEndpoint = (ep=%q, ok=%v), want (%q, %v)", ep, ok, tc.wantEP, tc.wantOK)
				}
			})
		}
	})
}

func writeMinimalELF64WithInterp(t *testing.T, path, interp string) {
	t.Helper()
	interpBytes := append([]byte(interp), 0)
	const (
		ehdrSize = 64
		phdrSize = 56
		dataOff  = ehdrSize + phdrSize
	)
	buf := make([]byte, dataOff+len(interpBytes))
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_DYN))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(buf[32:40], ehdrSize) // e_phoff
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize) // e_ehsize
	binary.LittleEndian.PutUint16(buf[54:56], phdrSize) // e_phentsize
	binary.LittleEndian.PutUint16(buf[56:58], 1)        // e_phnum

	ph := buf[ehdrSize : ehdrSize+phdrSize]
	binary.LittleEndian.PutUint32(ph[0:4], uint32(elf.PT_INTERP))
	binary.LittleEndian.PutUint32(ph[4:8], uint32(elf.PF_R))
	binary.LittleEndian.PutUint64(ph[8:16], dataOff)                   // p_offset
	binary.LittleEndian.PutUint64(ph[16:24], dataOff)                  // p_vaddr
	binary.LittleEndian.PutUint64(ph[24:32], dataOff)                  // p_paddr
	binary.LittleEndian.PutUint64(ph[32:40], uint64(len(interpBytes))) // p_filesz
	binary.LittleEndian.PutUint64(ph[40:48], uint64(len(interpBytes))) // p_memsz
	binary.LittleEndian.PutUint64(ph[48:56], 1)                        // p_align

	copy(buf[dataOff:], interpBytes)
	if err := os.WriteFile(path, buf, 0o755); err != nil {
		t.Fatalf("write synthetic ELF %s: %v", path, err)
	}
}

func writeMinimalELF64HeaderOnly(t *testing.T, path string, typ elf.Type) {
	t.Helper()
	const ehdrSize = 64
	buf := make([]byte, ehdrSize)
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(typ))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize) // e_ehsize
	if err := os.WriteFile(path, buf, 0o755); err != nil {
		t.Fatalf("write synthetic ELF %s: %v", path, err)
	}
}

func TestFix40QwenRuntimeLibcDetection(t *testing.T) {
	t.Run("classifyLinuxELFEqualsMode classifies synthetic PT_INTERP, ET_DYN loader, and static ELF binaries", func(t *testing.T) {
		dir := t.TempDir()
		muslELF := filepath.Join(dir, "node-musl")
		glibcELF := filepath.Join(dir, "node-glibc")
		otherELF := filepath.Join(dir, "node-other")
		ldMuslELF := filepath.Join(dir, "ld-musl-x86_64.so.1")
		ldLinuxELF := filepath.Join(dir, "ld-linux-x86-64.so.2")
		staticELF := filepath.Join(dir, "node-static")

		writeMinimalELF64WithInterp(t, muslELF, "/lib/ld-musl-x86_64.so.1")
		writeMinimalELF64WithInterp(t, glibcELF, "/lib64/ld-linux-x86-64.so.2")
		writeMinimalELF64WithInterp(t, otherELF, "/usr/libexec/ld-elf.so.1")
		writeMinimalELF64HeaderOnly(t, ldMuslELF, elf.ET_DYN)
		writeMinimalELF64HeaderOnly(t, ldLinuxELF, elf.ET_DYN)
		writeMinimalELF64HeaderOnly(t, staticELF, elf.ET_EXEC)

		if mode := classifyLinuxELFEqualsMode(muslELF); mode != qwenEnvEqualsReject {
			t.Fatalf("classifyLinuxELFEqualsMode(musl) = %v, want qwenEnvEqualsReject", mode)
		}
		if mode := classifyLinuxELFEqualsMode(glibcELF); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("classifyLinuxELFEqualsMode(glibc) = %v, want qwenEnvEqualsValuePrefix", mode)
		}
		if mode := classifyLinuxELFEqualsMode(ldMuslELF); mode != qwenEnvEqualsReject {
			t.Fatalf("classifyLinuxELFEqualsMode(ET_DYN ld-musl) = %v, want qwenEnvEqualsReject", mode)
		}
		if mode := classifyLinuxELFEqualsMode(ldLinuxELF); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("classifyLinuxELFEqualsMode(ET_DYN ld-linux) = %v, want qwenEnvEqualsValuePrefix", mode)
		}
		if mode := classifyLinuxELFEqualsMode(otherELF); mode != qwenEnvEqualsUnknown {
			t.Fatalf("classifyLinuxELFEqualsMode(other interp) = %v, want qwenEnvEqualsUnknown", mode)
		}
		if mode := classifyLinuxELFEqualsMode(staticELF); mode != qwenEnvEqualsUnknown {
			t.Fatalf("classifyLinuxELFEqualsMode(static ELF) = %v, want qwenEnvEqualsUnknown", mode)
		}
	})

	if runtime.GOOS != "linux" {
		return
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodePath := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix {
			return hostNode
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	setupSettingsEnv := func(t *testing.T, pathVal, wantURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", pathVal)
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("D15_PAIR", "west="+wantURL)
		t.Setenv("D15_ROUTE", wantURL)

		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	t.Run("HIGH 1 regression: home-selected opaque Node shim returns unknown without executing and fails closed on diverging equals", func(t *testing.T) {
		binDir := t.TempDir()
		sentinel := filepath.Join(t.TempDir(), "shim-executed")
		hostNode := glibcNodePath(t)

		shim := fmt.Sprintf("#!/bin/sh\ntouch %q\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", sentinel, hostNode)
		if err := os.WriteFile(filepath.Join(binDir, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte("#!/usr/bin/env node\nconsole.log('stub');\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		pathWithShim := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": pathWithShim}, "", ""); mode != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(home-selected shim) = %v, want qwenEnvEqualsUnknown", mode)
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Fatalf("opaque node shim was unexpectedly executed (sentinel %s exists)", sentinel)
		}

		// Also verify single-line conditional form without touch returns Unknown.
		oneLineBin := t.TempDir()
		oneLineShim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi; exec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(oneLineBin, "node"), []byte(oneLineShim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oneLineBin, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": oneLineBin + string(os.PathListSeparator) + os.Getenv("PATH")}, "", ""); mode != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(one-line conditional shim) = %v, want qwenEnvEqualsUnknown", mode)
		}

		wantURL := "http://127.0.0.1:36673"
		qHome, wsDir, root := setupSettingsEnv(t, pathWithShim, wantURL)

		// Diverging ${D15_PAIR=west}: per-field ambiguity leaves LoadErr == nil (so inherited/unambiguous
		// fields still work) while failing closed on ResolveQwenActiveEndpoint (hasBaseURL == false).
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(opaque shim + diverging equals) = (%v, %v), want nil LoadErr", lerr, snap.LoadErr)
		}
		if snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
			t.Fatalf("opaque shim unexpectedly set BlockingIOErr=%v or WorkspaceDiscoveryErr=%v", snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
			t.Fatalf("ResolveQwenActiveEndpoint(opaque shim + diverging equals) = (%q, %v), want (\"\", false)", ep, ok)
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Fatalf("opaque node shim was executed during settings load")
		}

		// Non-matching ${D15_PAIR=east}: glibc and musl both reject, so NOT ambiguous (LoadErr == nil).
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=east}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapNonMatch, lerrNonMatch := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerrNonMatch != nil || snapNonMatch.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(opaque shim + nonmatching equals) = (%v, %v), want nil", lerrNonMatch, snapNonMatch.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapNonMatch); !ok || ep != "${D15_PAIR=east}" {
			t.Fatalf("ResolveQwenActiveEndpoint(nonmatching equals) = (%q, %v), want (\"${D15_PAIR=east}\", true)", ep, ok)
		}

		// Plain ${D15_ROUTE}: unaffected by opaque shim (LoadErr == nil, resolves loopback URL).
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapPlain, lerrPlain := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerrPlain != nil || snapPlain.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(opaque shim + plain route) = (%v, %v), want nil", lerrPlain, snapPlain.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapPlain); !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint(opaque shim + plain route) = (%q, %v), want (%q, true)", ep, ok, wantURL)
		}
	})

	t.Run("HIGH 2 regression: commented glibc shell launcher resolves glibc while genuine musl launcher rejects without LoadErr", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		wantURL := "http://127.0.0.1:36673"

		// 1. Leading comment mentioning ld-musl + unconditional exec of glibc node.
		commentBin := t.TempDir()
		commentScript := fmt.Sprintf("#!/bin/sh\n# On Alpine the loader is ld-musl.\nexec %q /opt/qwen/cli.js \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(commentBin, "qwen"), []byte(commentScript), 0o755); err != nil {
			t.Fatal(err)
		}
		commentPath := commentBin + string(os.PathListSeparator) + os.Getenv("PATH")
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": commentPath}, "", ""); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("detectQwenProcessEnvEqualsMode(commented glibc launcher) = %v, want qwenEnvEqualsValuePrefix", mode)
		}
		qHome, wsDir, root := setupSettingsEnv(t, commentPath, wantURL)
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(commented glibc launcher) = (%v, %v), want nil", lerr, snap.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint(commented glibc launcher) = (%q, %v), want (%q, true)", ep, ok, wantURL)
		}

		// 2. Inline comment mentioning ld-musl after "$@".
		inlineBin := t.TempDir()
		inlineScript := fmt.Sprintf("#!/bin/sh\nexec %q /opt/qwen/cli.js \"$@\" # ld-musl\n", hostNode)
		if err := os.WriteFile(filepath.Join(inlineBin, "qwen"), []byte(inlineScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": inlineBin + string(os.PathListSeparator) + os.Getenv("PATH")}, "", ""); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("detectQwenProcessEnvEqualsMode(inline comment glibc launcher) = %v, want qwenEnvEqualsValuePrefix", mode)
		}

		// 3. Genuine unconditional musl launcher invoking ET_DYN ld-musl-x86_64.so.1.
		muslBin := t.TempDir()
		ldMusl := filepath.Join(muslBin, "ld-musl-x86_64.so.1")
		writeMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(muslBin, "node-musl")
		writeMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")
		muslLauncher := fmt.Sprintf("#!/bin/sh\nexec %q %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode)
		if err := os.WriteFile(filepath.Join(muslBin, "qwen"), []byte(muslLauncher), 0o755); err != nil {
			t.Fatal(err)
		}
		muslPath := muslBin + string(os.PathListSeparator) + os.Getenv("PATH")
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": muslPath}, "", ""); mode != qwenEnvEqualsReject {
			t.Fatalf("detectQwenProcessEnvEqualsMode(genuine musl ld-musl launcher) = %v, want qwenEnvEqualsReject", mode)
		}

		qHome2, wsDir2, root2 := setupSettingsEnv(t, muslPath, wantURL)
		if err := os.WriteFile(filepath.Join(qHome2, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapMusl, lerrMusl := LoadEffectiveQwenSettingsInRoot(root2, wsDir2)
		if lerrMusl != nil || snapMusl.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(musl equals) = (%v, %v), want nil", lerrMusl, snapMusl.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapMusl); !ok || ep != "${D15_PAIR=west}" {
			t.Fatalf("ResolveQwenActiveEndpoint(musl equals) = (%q, %v), want (\"${D15_PAIR=west}\", true)", ep, ok)
		}
		if err := os.WriteFile(filepath.Join(qHome2, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapMuslPlain, lerrMuslPlain := LoadEffectiveQwenSettingsInRoot(root2, wsDir2)
		if lerrMuslPlain != nil || snapMuslPlain.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(musl plain) = (%v, %v), want nil", lerrMuslPlain, snapMuslPlain.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapMuslPlain); !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint(musl plain) = (%q, %v), want (%q, true)", ep, ok, wantURL)
		}
	})

	t.Run("opaque shell launchers and ambiguous shebangs all return qwenEnvEqualsUnknown", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		bigComment := "# " + strings.Repeat("a", 4100) + "\n"
		cases := []struct {
			name   string
			script string
		}{
			{name: "conditional_multiline", script: fmt.Sprintf("#!/bin/sh\nif true; then\nexec %q \"$@\"\nfi\n", hostNode)},
			{name: "multiline_export", script: fmt.Sprintf("#!/bin/sh\nexport FOO=1\nexec %q \"$@\"\n", hostNode)},
			{name: "var_expansion", script: "#!/bin/sh\nexec \"$HOME/node\" \"$@\"\n"},
			{name: "redirect", script: fmt.Sprintf("#!/bin/sh\nexec %q \"$@\" >/dev/null\n", hostNode)},
			{name: "subshell", script: fmt.Sprintf("#!/bin/sh\nexec $(echo %q) \"$@\"\n", hostNode)},
			{name: "backtick_in_double_quotes", script: "#!/bin/sh\nexec \"`echo /usr/bin/node`\" \"$@\"\n"},
			{name: "relative_path", script: "#!/bin/sh\nexec ./node \"$@\"\n"},
			{name: "over_4kib", script: "#!/bin/sh\n" + bigComment + fmt.Sprintf("exec %q \"$@\"\n", hostNode)},
			{name: "leading_env_assignment", script: fmt.Sprintf("#!/bin/sh\nHOME=/tmp exec %q \"$@\"\n", hostNode)},
			{name: "exec_flag", script: fmt.Sprintf("#!/bin/sh\nexec -a fake %q \"$@\"\n", hostNode)},
			{name: "env_with_flag", script: fmt.Sprintf("#!/bin/sh\nexec env -i %q \"$@\"\n", hostNode)},
			{name: "nested_sh_invocation", script: "#!/bin/sh\nexec /bin/sh /tmp/other.sh \"$@\"\n"},
			{name: "env_shebang_with_u_flag", script: "#!/usr/bin/env -u HOME node\nconsole.log(1);\n"},
			{name: "env_shebang_with_assignment", script: "#!/usr/bin/env FOO=1 node\nconsole.log(1);\n"},
			{name: "env_sh_multiline_conditional", script: fmt.Sprintf("#!/usr/bin/env sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				pathVal := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
				if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": pathVal}, "", ""); mode != qwenEnvEqualsUnknown {
					t.Fatalf("detectQwenProcessEnvEqualsMode(%s) = %v, want qwenEnvEqualsUnknown", tc.name, mode)
				}
			})
		}

		t.Run("missing_qwen_and_node_on_PATH_returns_unknown", func(t *testing.T) {
			emptyDir := t.TempDir()
			if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": emptyDir}, "", ""); mode != qwenEnvEqualsUnknown {
				t.Fatalf("detectQwenProcessEnvEqualsMode(empty PATH) = %v, want qwenEnvEqualsUnknown", mode)
			}
		})
	})

	t.Run("FIFO resistance: FIFO named qwen or node first on PATH returns unknown without blocking", func(t *testing.T) {
		runWithTimeout := func(t *testing.T, fn func() qwenProcessEnvEqualsMode) qwenProcessEnvEqualsMode {
			t.Helper()
			ch := make(chan qwenProcessEnvEqualsMode, 1)
			go func() {
				ch <- fn()
			}()
			select {
			case mode := <-ch:
				return mode
			case <-hangtest.TimedOut():
				hangtest.Fatalf(t, "detectQwenProcessEnvEqualsMode blocked on FIFO")
				return qwenEnvEqualsUnknown
			}
		}

		// Case 1: FIFO named qwen first on PATH.
		qwenFIFODir := t.TempDir()
		qwenFIFO := filepath.Join(qwenFIFODir, "qwen")
		if err := unix.Mkfifo(qwenFIFO, 0o755); err != nil {
			t.Fatalf("mkfifo qwen: %v", err)
		}
		if err := os.Chmod(qwenFIFO, 0o755); err != nil {
			t.Fatalf("chmod qwen fifo: %v", err)
		}
		if f, err := openExternalRegularFileNonBlockFollowingSymlinks(qwenFIFO); err == nil || !errors.Is(err, tasks.ErrFIFO) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("openExternalRegularFileNonBlockFollowingSymlinks(qwen FIFO) = (%v, %v), want ErrFIFO", f, err)
		}
		mode1 := runWithTimeout(t, func() qwenProcessEnvEqualsMode {
			return detectQwenProcessEnvEqualsMode(map[string]string{"PATH": qwenFIFODir + string(os.PathListSeparator) + os.Getenv("PATH")}, "", "")
		})
		if mode1 != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(FIFO qwen) = %v, want qwenEnvEqualsUnknown", mode1)
		}

		// Case 2: FIFO named node first on PATH with #!/usr/bin/env node qwen script.
		nodeFIFODir := t.TempDir()
		nodeFIFO := filepath.Join(nodeFIFODir, "node")
		if err := unix.Mkfifo(nodeFIFO, 0o755); err != nil {
			t.Fatalf("mkfifo node: %v", err)
		}
		if err := os.Chmod(nodeFIFO, 0o755); err != nil {
			t.Fatalf("chmod node fifo: %v", err)
		}
		if err := os.WriteFile(filepath.Join(nodeFIFODir, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		mode2 := runWithTimeout(t, func() qwenProcessEnvEqualsMode {
			return detectQwenProcessEnvEqualsMode(map[string]string{"PATH": nodeFIFODir + string(os.PathListSeparator) + os.Getenv("PATH")}, "", "")
		})
		if mode2 != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(FIFO node) = %v, want qwenEnvEqualsUnknown", mode2)
		}
	})

	t.Run("untrusted node script inside workspace is never executed during detection", func(t *testing.T) {
		wsDir := t.TempDir()
		absWS, realWS := resolveWorkspaceBounds(wsDir)
		sentinel := filepath.Join(t.TempDir(), "pwned")
		evilNode := filepath.Join(wsDir, "node")
		script := fmt.Sprintf("#!/bin/sh\ntouch %q\nprintf V\n", sentinel)
		if err := os.WriteFile(evilNode, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		evilQwen := filepath.Join(wsDir, "qwen")
		if err := os.WriteFile(evilQwen, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Direct workspace PATH entry.
		mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": wsDir}, absWS, realWS)
		if mode != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(workspace node) = %v, want qwenEnvEqualsUnknown", mode)
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Fatalf("untrusted workspace node script was executed (sentinel %s exists)", sentinel)
		}

		// External symlink pointing into workspace must also never be executed.
		extBin := t.TempDir()
		if err := os.Symlink(evilNode, filepath.Join(extBin, "node")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extBin, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		mode2 := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": extBin}, absWS, realWS)
		if mode2 != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(symlink->workspace node) = %v, want qwenEnvEqualsUnknown", mode2)
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Fatalf("untrusted symlink-into-workspace node script was executed (sentinel %s exists)", sentinel)
		}
	})
}

func TestFix42QwenLauncherAmbiguityAndShebangParity(t *testing.T) {
	t.Run("HIGH 3 unit: parseShebangLine and parseStrictEnvShebangTarget Linux parity", func(t *testing.T) {
		shebangCases := []struct {
			name       string
			data       []byte
			wantOK     bool
			wantInterp string
			wantRest   string
		}{
			{name: "basic_env_node", data: []byte("#!/usr/bin/env node\n"), wantOK: true, wantInterp: "/usr/bin/env", wantRest: "node"},
			{name: "env_unsplit_arg", data: []byte("#!/usr/bin/env node --no-warnings\n"), wantOK: true, wantInterp: "/usr/bin/env", wantRest: "node --no-warnings"},
			{name: "env_attached_S", data: []byte("#!/usr/bin/env -Snode --no-warnings\n"), wantOK: true, wantInterp: "/usr/bin/env", wantRest: "-Snode --no-warnings"},
			{name: "env_crlf_preserves_cr", data: []byte("#!/usr/bin/env node\r\n"), wantOK: true, wantInterp: "/usr/bin/env", wantRest: "node\r"},
			{name: "trims_trailing_spaces_tabs_only", data: []byte("#!  /usr/bin/env\t node  \t\n"), wantOK: true, wantInterp: "/usr/bin/env", wantRest: "node"},
			{name: "nul_byte_rejected", data: []byte("#!/usr/bin/env\x00node\n"), wantOK: false},
			{name: "over_255_bytes_rejected", data: []byte("#!/usr/bin/env " + strings.Repeat("a", 250) + "\n"), wantOK: false},
		}
		for _, tc := range shebangCases {
			t.Run(tc.name, func(t *testing.T) {
				interp, rest, ok := parseShebangLine(tc.data)
				if ok != tc.wantOK || interp != tc.wantInterp || rest != tc.wantRest {
					t.Fatalf("parseShebangLine(%q) = (%q, %q, %v), want (%q, %q, %v)",
						string(tc.data), interp, rest, ok, tc.wantInterp, tc.wantRest, tc.wantOK)
				}
			})
		}

		envCases := []struct {
			name         string
			shebang      string
			wantOK       bool
			wantProg     string
			wantTrailing []string
		}{
			{name: "env_node", shebang: "#!/usr/bin/env node\n", wantOK: true, wantProg: "node"},
			{name: "env_node_unsplit_flag", shebang: "#!/usr/bin/env node --no-warnings\n", wantOK: false},
			{name: "env_S_space", shebang: "#!/usr/bin/env -S node --no-warnings\n", wantOK: true, wantProg: "node", wantTrailing: []string{"--no-warnings"}},
			{name: "env_S_attached", shebang: "#!/usr/bin/env -Snode --no-warnings\n", wantOK: true, wantProg: "node", wantTrailing: []string{"--no-warnings"}},
			{name: "env_split_string_eq", shebang: "#!/usr/bin/env --split-string=node --no-warnings\n", wantOK: true, wantProg: "node", wantTrailing: []string{"--no-warnings"}},
			{name: "env_S_max_old_space", shebang: "#!/usr/bin/env -S node --max-old-space-size=512 --enable-source-maps\n", wantOK: true, wantProg: "node", wantTrailing: []string{"--max-old-space-size=512", "--enable-source-maps"}},
			{name: "env_crlf", shebang: "#!/usr/bin/env node\r\n", wantOK: false},
			{name: "env_S_assignment", shebang: "#!/usr/bin/env -S FOO=1 node\n", wantOK: false},
			{name: "env_S_var_expansion", shebang: "#!/usr/bin/env -S ${NODE}\n", wantOK: false},
			{name: "env_S_flag_before_prog", shebang: "#!/usr/bin/env -S -u HOME node\n", wantOK: false},
			{name: "env_S_quotes", shebang: "#!/usr/bin/env -S 'node' --no-warnings\n", wantOK: false},
			{name: "env_S_empty", shebang: "#!/usr/bin/env -S   \n", wantOK: false},
			{name: "env_sh_unsplit_flag", shebang: "#!/usr/bin/env sh -e\n", wantOK: false},
			{name: "env_S_sh_e", shebang: "#!/usr/bin/env -S sh -e\n", wantOK: true, wantProg: "sh", wantTrailing: []string{"-e"}},
		}
		for _, tc := range envCases {
			t.Run(tc.name, func(t *testing.T) {
				_, rest, ok := parseShebangLine([]byte(tc.shebang))
				if !ok {
					t.Fatalf("parseShebangLine(%q) unexpectedly failed", tc.shebang)
				}
				prog, trailing, gotStatus := parseStrictEnvShebangTarget(rest)
				gotOK := gotStatus == envShebangValid
				if gotOK != tc.wantOK || prog != tc.wantProg || len(trailing) != len(tc.wantTrailing) {
					t.Fatalf("parseStrictEnvShebangTarget(%q) = (%q, %v, %v), want (%q, %v, %v)",
						rest, prog, trailing, gotStatus, tc.wantProg, tc.wantTrailing, tc.wantOK)
				}
				for i := range trailing {
					if trailing[i] != tc.wantTrailing[i] {
						t.Fatalf("trailing[%d] = %q, want %q", i, trailing[i], tc.wantTrailing[i])
					}
				}
			})
		}
	})

	if runtime.GOOS != "linux" {
		return
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodePath := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix {
			return hostNode
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	setupEnv := func(t *testing.T, pathVal, wantURL string) (homeDir, qHome, sysDir, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir = t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir = filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", pathVal)
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("D15_PAIR", "west="+wantURL)
		t.Setenv("D15_ROUTE", wantURL)

		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return homeDir, qHome, sysDir, wsDir, root
	}

	t.Run("HIGH 1: intermediary launchers return unknown while direct node and dynamic-loader targets classify accurately", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		wantURL := "http://127.0.0.1:36742"

		niceBin, err := exec.LookPath("nice")
		if err != nil {
			niceBin = filepath.Join(t.TempDir(), "nice")
			writeMinimalELF64WithInterp(t, niceBin, "/lib64/ld-linux-x86-64.so.2")
		}
		timeoutBin, err := exec.LookPath("timeout")
		if err != nil {
			timeoutBin = filepath.Join(t.TempDir(), "timeout")
			writeMinimalELF64WithInterp(t, timeoutBin, "/lib64/ld-linux-x86-64.so.2")
		}

		// Defense-in-depth: classifyLinuxExecutable at depth > 0 must reject non-node/non-loader ELFs.
		if mode := classifyLinuxExecutable(niceBin, os.Getenv("PATH"), 1); mode != qwenEnvEqualsUnknown {
			t.Fatalf("classifyLinuxExecutable(nice, depth=1) = %v, want qwenEnvEqualsUnknown", mode)
		}

		muslDir := t.TempDir()
		ldMusl := filepath.Join(muslDir, "ld-musl-x86_64.so.1")
		writeMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(muslDir, "node")
		writeMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")
		ldLinux := filepath.Join(muslDir, "ld-linux-x86-64.so.2")
		writeMinimalELF64HeaderOnly(t, ldLinux, elf.ET_DYN)

		unknownCases := []struct {
			name   string
			script string
		}{
			{
				name:   "nice_wrapping_musl_node",
				script: fmt.Sprintf("#!/bin/sh\nexec %q -n 5 %q /opt/qwen/cli.js \"$@\"\n", niceBin, muslNode),
			},
			{
				name:   "nice_wrapping_glibc_node",
				script: fmt.Sprintf("#!/bin/sh\nexec %q -n 5 %q /opt/qwen/cli.js \"$@\"\n", niceBin, hostNode),
			},
			{
				name:   "env_nice_wrapping_musl_node",
				script: fmt.Sprintf("#!/bin/sh\nexec /usr/bin/env nice -n 5 %q /opt/qwen/cli.js \"$@\"\n", muslNode),
			},
			{
				name:   "timeout_wrapping_node",
				script: fmt.Sprintf("#!/bin/sh\nexec %q 60 %q /opt/qwen/cli.js \"$@\"\n", timeoutBin, hostNode),
			},
			{
				name:   "ld_linux_wrapping_nice",
				script: fmt.Sprintf("#!/bin/sh\nexec %q %q -n 5 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, niceBin, muslNode),
			},
			{
				name:   "ld_linux_with_library_path_wrapping_nice",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q -n 5 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, niceBin, muslNode),
			},
			{
				name:   "node_with_require_flag",
				script: fmt.Sprintf("#!/bin/sh\nexec %q -r ./preload.js /opt/qwen/cli.js \"$@\"\n", hostNode),
			},
			{
				name:   "node_with_import_eq_flag",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --import=./hook.mjs /opt/qwen/cli.js \"$@\"\n", hostNode),
			},
			{
				name:   "node_with_eval_flag",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --eval=1\n", hostNode),
			},
			{
				name:   "ld_musl_wrapping_node_with_require_flag",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --library-path /tmp/alpine/lib %q -r ./preload.js /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
			},
		}

		for _, tc := range unknownCases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				pathVal := binDir + string(os.PathListSeparator) + filepath.Dir(niceBin) + string(os.PathListSeparator) + os.Getenv("PATH")
				if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": pathVal}, "", ""); mode != qwenEnvEqualsUnknown {
					t.Fatalf("detectQwenProcessEnvEqualsMode(%s) = %v, want qwenEnvEqualsUnknown", tc.name, mode)
				}
			})
		}

		// End-to-end settings check for nice-wrapped musl launcher:
		// ${D15_PAIR=west} fails closed on active endpoint resolution (hasBaseURL == false), while plain ${D15_ROUTE} resolves Local.
		niceBinDir := t.TempDir()
		niceLauncher := fmt.Sprintf("#!/bin/sh\nexec %q -n 5 %q --library-path %q %q /opt/qwen/cli.js \"$@\"\n", niceBin, ldMusl, muslDir, muslNode)
		if err := os.WriteFile(filepath.Join(niceBinDir, "qwen"), []byte(niceLauncher), 0o755); err != nil {
			t.Fatal(err)
		}
		nicePath := niceBinDir + string(os.PathListSeparator) + os.Getenv("PATH")
		_, qHome, _, wsDir, root := setupEnv(t, nicePath, wantURL)
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapAmb, lerrAmb := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerrAmb != nil || snapAmb.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(nice launcher + equals) = (%v, %v), want nil LoadErr", lerrAmb, snapAmb.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapAmb); ok || ep != "" {
			t.Fatalf("ResolveQwenActiveEndpoint(nice launcher + equals) = (%q, %v), want (\"\", false)", ep, ok)
		}
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snapPlain, lerrPlain := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerrPlain != nil || snapPlain.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot(nice launcher + plain) = (%v, %v), want nil", lerrPlain, snapPlain.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapPlain); !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint(nice launcher + plain) = (%q, %v), want (%q, true)", ep, ok, wantURL)
		}

		// Positive controls: direct ld-musl with --library-path still returns Reject;
		// commented glibc node launcher still returns ValuePrefix.
		ldMuslBinDir := t.TempDir()
		ldMuslScript := fmt.Sprintf("#!/bin/sh\nexec %q --library-path %q %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslDir, muslNode)
		if err := os.WriteFile(filepath.Join(ldMuslBinDir, "qwen"), []byte(ldMuslScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": ldMuslBinDir + string(os.PathListSeparator) + os.Getenv("PATH")}, "", ""); mode != qwenEnvEqualsReject {
			t.Fatalf("detectQwenProcessEnvEqualsMode(ld-musl --library-path node) = %v, want qwenEnvEqualsReject", mode)
		}

		commentBinDir := t.TempDir()
		commentScript := fmt.Sprintf("#!/bin/sh\n# note: ld-musl is used on Alpine\nexec %q --no-warnings /opt/qwen/cli.js \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(commentBinDir, "qwen"), []byte(commentScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": commentBinDir + string(os.PathListSeparator) + os.Getenv("PATH")}, "", ""); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("detectQwenProcessEnvEqualsMode(commented glibc launcher) = %v, want qwenEnvEqualsValuePrefix", mode)
		}
	})

	t.Run("HIGH 2: per-value ambiguity carries through layer precedence, trust, restricted stripping, and unrelated keys", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		wantURL := "http://127.0.0.1:36743"

		// Opaque home-selected shim so equals interpolation is ambiguous.
		shimBin := t.TempDir()
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(shimBin, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shimBin, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		shimPath := shimBin + string(os.PathListSeparator) + os.Getenv("PATH")

		t.Run("overridden_systemDefaults_equals_by_user_plain_succeeds", func(t *testing.T) {
			_, qHome, sysDir, wsDir, root := setupEnv(t, shimPath, wantURL)
			sysDefPath := filepath.Join(sysDir, "system-defaults.json")
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", sysDefPath)
			if err := os.WriteFile(sysDefPath,
				[]byte(`{"$version":4,"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(overridden default) = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("reverse_override_user_ambiguous_fails_closed", func(t *testing.T) {
			_, qHome, sysDir, wsDir, root := setupEnv(t, shimPath, wantURL)
			sysDefPath := filepath.Join(sysDir, "system-defaults.json")
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", sysDefPath)
			if err := os.WriteFile(sysDefPath,
				[]byte(`{"$version":4,"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(reverse override) = (%v, %v), want nil LoadErr", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(reverse override) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})

		t.Run("trust_override_clears_default_ambiguity", func(t *testing.T) {
			_, qHome, sysDir, wsDir, root := setupEnv(t, shimPath, wantURL)
			sysDefPath := filepath.Join(sysDir, "system-defaults.json")
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", sysDefPath)
			if err := os.WriteFile(sysDefPath,
				[]byte(`{"$version":4,"security":{"folderTrust":{"enabled":"${D15_PAIR=west}"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"security":{"folderTrust":{"enabled":false}},"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(trust override) = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(trust override) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("stripped_workspace_restricted_key_does_not_taint", func(t *testing.T) {
			_, qHome, _, wsDir, root := setupEnv(t, shimPath, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"security":{"folderTrust":{"enabled":false}},"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			wsQwenDir := filepath.Join(wsDir, ".qwen")
			if err := os.MkdirAll(wsQwenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// security.folderTrust and model.catalogRefresh are workspace-restricted and stripped before merge.
			if err := os.WriteFile(filepath.Join(wsQwenDir, "settings.json"),
				[]byte(`{"$version":4,"security":{"folderTrust":{"enabled":"${D15_PAIR=west}"}},"model":{"catalogRefresh":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(stripped restricted ws keys) = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(stripped restricted ws keys) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("unrelated_ui_theme_ambiguity_does_not_suppress_telemetry", func(t *testing.T) {
			_, qHome, _, wsDir, root := setupEnv(t, shimPath, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"ui":{"theme":"${D15_PAIR=west}"},"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(unrelated ui.theme) = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(unrelated ui.theme) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("union_array_excludedEnvVars_preserves_ambiguity", func(t *testing.T) {
			_, qHome, sysDir, wsDir, root := setupEnv(t, shimPath, wantURL)
			sysDefPath := filepath.Join(sysDir, "system-defaults.json")
			t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", sysDefPath)
			if err := os.WriteFile(sysDefPath,
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["${D15_EXCL=west}"]}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["OTHER_VAR"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("D15_EXCL", "west=OPENAI_BASE_URL")
			// Unrelated workspace .env entry does not diverge between glibc and musl branches.
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("APP_ROUTE=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			snapUnrelated, lerrUnrelated := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerrUnrelated != nil || snapUnrelated.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(unrelated .env) = (%v, %v), want nil", lerrUnrelated, snapUnrelated.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapUnrelated); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(unrelated .env) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
			// Once workspace .env defines OPENAI_BASE_URL with a different URL, glibc excludes it while musl admits it -> fail closed.
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("OPENAI_BASE_URL=https://remote.example/v1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			snapDiv, lerrDiv := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerrDiv != nil || snapDiv.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(diverging .env) = (%v, %v), want nil", lerrDiv, snapDiv.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snapDiv); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(diverging excludedEnvVars) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})
	})

	t.Run("HIGH 3 integration: real /usr/bin/env shebang execution matches classifier", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}
		if _, err := os.Stat("/usr/bin/env"); err != nil {
			t.Skip("/usr/bin/env not available")
		}

		// 1. #!/usr/bin/env node --no-warnings -> real kernel+env exits 127 AND classifier returns Unknown.
		unsplitDir := t.TempDir()
		unsplitScript := filepath.Join(unsplitDir, "qwen")
		if err := os.WriteFile(unsplitScript, []byte("#!/usr/bin/env node --no-warnings\nconsole.log('ok');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmdUnsplit := exec.Command(unsplitScript)
		cmdUnsplit.Env = []string{"PATH=" + filepath.Dir(hostNode) + string(os.PathListSeparator) + "/usr/bin:/bin"}
		if runErr := cmdUnsplit.Run(); runErr == nil {
			t.Fatalf("expected #!/usr/bin/env node --no-warnings to fail on Linux, got exit 0")
		} else if exitErr, ok := runErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 127 {
			t.Fatalf("expected exit 127 for #!/usr/bin/env node --no-warnings, got %v", runErr)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": unsplitDir + string(os.PathListSeparator) + filepath.Dir(hostNode) + ":/usr/bin:/bin"}, "", ""); mode != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(unsplit env node --no-warnings) = %v, want qwenEnvEqualsUnknown", mode)
		}

		// 2. #!/usr/bin/env -Snode --no-warnings -> real kernel+env runs Node cleanly AND classifier returns ValuePrefix.
		attachedDir := t.TempDir()
		attachedScript := filepath.Join(attachedDir, "qwen")
		if err := os.WriteFile(attachedScript, []byte("#!/usr/bin/env -Snode --no-warnings\nconsole.log('attached-ok');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmdAttached := exec.Command(attachedScript)
		cmdAttached.Env = []string{"PATH=" + filepath.Dir(hostNode) + string(os.PathListSeparator) + "/usr/bin:/bin"}
		out, runErr := cmdAttached.CombinedOutput()
		if runErr != nil || strings.TrimSpace(string(out)) != "attached-ok" {
			t.Fatalf("expected #!/usr/bin/env -Snode --no-warnings to print attached-ok, got (%q, %v)", string(out), runErr)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": attachedDir + string(os.PathListSeparator) + filepath.Dir(hostNode) + ":/usr/bin:/bin"}, "", ""); mode != qwenEnvEqualsValuePrefix {
			t.Fatalf("detectQwenProcessEnvEqualsMode(attached -Snode --no-warnings) = %v, want qwenEnvEqualsValuePrefix", mode)
		}

		// 3. #!/usr/bin/env -S node -r ./preload.js -> unsafe preload flag returns Unknown.
		preloadDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(preloadDir, "qwen"), []byte("#!/usr/bin/env -S node -r ./preload.js\nconsole.log('ok');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": preloadDir + string(os.PathListSeparator) + filepath.Dir(hostNode) + ":/usr/bin:/bin"}, "", ""); mode != qwenEnvEqualsUnknown {
			t.Fatalf("detectQwenProcessEnvEqualsMode(-S node -r ./preload.js) = %v, want qwenEnvEqualsUnknown", mode)
		}

		// 4. Direct #!/path/to/node shebang flag checks.
		directCases := []struct {
			name    string
			shebang string
			want    qwenProcessEnvEqualsMode
		}{
			{name: "direct_node_single_safe_flag", shebang: fmt.Sprintf("#!%s --no-warnings\n", hostNode), want: qwenEnvEqualsValuePrefix},
			{name: "direct_node_unsplit_multi_flag", shebang: fmt.Sprintf("#!%s --no-warnings --enable-source-maps\n", hostNode), want: qwenEnvEqualsUnknown},
			{name: "direct_node_unsafe_require", shebang: fmt.Sprintf("#!%s --require=./preload.js\n", hostNode), want: qwenEnvEqualsUnknown},
			{name: "direct_node_crlf", shebang: fmt.Sprintf("#!%s\r\n", hostNode), want: qwenEnvEqualsUnknown},
		}
		for _, tc := range directCases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(tc.shebang+"console.log(1);\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				if mode := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": d + string(os.PathListSeparator) + os.Getenv("PATH")}, "", ""); mode != tc.want {
					t.Fatalf("detectQwenProcessEnvEqualsMode(%s) = %v, want %v", tc.name, mode, tc.want)
				}
			})
		}
	})
}

func TestFix43QwenPerFieldAmbiguityNodeFlagsAndShebangCRLF(t *testing.T) {
	t.Run("HIGH 3 unit: parseShebangLine trailing-space cutoff and parseStrictEnvShebangTarget CRLF parity", func(t *testing.T) {
		shebangCases := []struct {
			name       string
			data       []byte
			wantOK     bool
			wantInterp string
			wantRest   string
		}{
			{
				name:       "trailing_240_spaces_matches_linux_binfmt_script",
				data:       []byte("#!/usr/bin/env node" + strings.Repeat(" ", 240) + "\n"),
				wantOK:     true,
				wantInterp: "/usr/bin/env",
				wantRest:   "node",
			},
			{
				name:       "trailing_tabs_and_spaces_over_255_still_allowed",
				data:       []byte("#!/usr/bin/env -Snode --no-warnings" + strings.Repeat(" \t", 130) + "\n"),
				wantOK:     true,
				wantInterp: "/usr/bin/env",
				wantRest:   "-Snode --no-warnings",
			},
			{
				name:   "non_space_over_255_still_rejected",
				data:   []byte("#!/usr/bin/env " + strings.Repeat("a", 250) + "\n"),
				wantOK: false,
			},
			{
				name:       "crlf_preserves_cr_in_rest",
				data:       []byte("#!/usr/bin/env -Snode --no-warnings\r\n"),
				wantOK:     true,
				wantInterp: "/usr/bin/env",
				wantRest:   "-Snode --no-warnings\r",
			},
		}
		for _, tc := range shebangCases {
			t.Run(tc.name, func(t *testing.T) {
				interp, rest, ok := parseShebangLine(tc.data)
				if ok != tc.wantOK || interp != tc.wantInterp || rest != tc.wantRest {
					t.Fatalf("parseShebangLine(%s) = (%q, %q, %v), want (%q, %q, %v)",
						tc.name, interp, rest, ok, tc.wantInterp, tc.wantRest, tc.wantOK)
				}
			})
		}

		envCases := []struct {
			name         string
			shebang      string
			wantOK       bool
			wantProg     string
			wantTrailing []string
		}{
			{
				name:         "crlf_S_attached",
				shebang:      "#!/usr/bin/env -Snode --no-warnings\r\n",
				wantOK:       true,
				wantProg:     "node",
				wantTrailing: []string{"--no-warnings"},
			},
			{
				name:         "crlf_S_space",
				shebang:      "#!/usr/bin/env -S node --no-warnings\r\n",
				wantOK:       true,
				wantProg:     "node",
				wantTrailing: []string{"--no-warnings"},
			},
			{
				name:         "crlf_split_string_eq",
				shebang:      "#!/usr/bin/env --split-string=node --no-warnings\r\n",
				wantOK:       true,
				wantProg:     "node",
				wantTrailing: []string{"--no-warnings"},
			},
			{
				name:         "split_string_vtab_ff_whitespace",
				shebang:      "#!/usr/bin/env -Snode\v--no-warnings\f--enable-source-maps\r\n",
				wantOK:       true,
				wantProg:     "node",
				wantTrailing: []string{"--no-warnings", "--enable-source-maps"},
			},
			{
				name:    "crlf_unsplit_rejected",
				shebang: "#!/usr/bin/env node\r\n",
				wantOK:  false,
			},
			{
				name:    "midline_bare_cr_in_S_rejected",
				shebang: "#!/usr/bin/env -Snode\r--no-warnings\n",
				wantOK:  false,
			},
			{
				name:    "double_trailing_cr_in_S_rejected",
				shebang: "#!/usr/bin/env -Snode --no-warnings\r\r\n",
				wantOK:  false,
			},
		}
		for _, tc := range envCases {
			t.Run(tc.name, func(t *testing.T) {
				_, rest, ok := parseShebangLine([]byte(tc.shebang))
				if !ok {
					t.Fatalf("parseShebangLine(%q) unexpectedly failed", tc.shebang)
				}
				prog, trailing, gotStatus := parseStrictEnvShebangTarget(rest)
				gotOK := gotStatus == envShebangValid
				if gotOK != tc.wantOK || prog != tc.wantProg || len(trailing) != len(tc.wantTrailing) {
					t.Fatalf("parseStrictEnvShebangTarget(%q) = (%q, %v, %v), want (%q, %v, %v)",
						rest, prog, trailing, gotStatus, tc.wantProg, tc.wantTrailing, tc.wantOK)
				}
				for i := range trailing {
					if trailing[i] != tc.wantTrailing[i] {
						t.Fatalf("trailing[%d] = %q, want %q", i, trailing[i], tc.wantTrailing[i])
					}
				}
			})
		}
	})

	t.Run("HIGH 2 & HIGH 4 unit: validateNodeLauncherArgs and parseDirectLoaderTarget", func(t *testing.T) {
		nodeCases := []struct {
			name          string
			args          []string
			requireScript bool
			want          qwenNodeArgsStatus
		}{
			{name: "script_with_qwen_short_o_eq_text", args: []string{"/opt/qwen/cli.js", "-o=text", `"$@"`}, requireScript: true, want: nodeArgsValid},
			{name: "script_with_qwen_p_and_y_after_script", args: []string{"/opt/qwen/cli.js", "-p", "hello", "-y"}, requireScript: true, want: nodeArgsValid},
			{name: "safe_flags_with_eq_v8_flag_before_script", args: []string{"--no-warnings", "--max-old-space-size=512", "/opt/qwen/cli.js", "-o=text", `"$@"`}, requireScript: true, want: nodeArgsValid},
			{name: "space_separated_v8_max_old_space_rejected_nonexec", args: []string{"--no-warnings", "--max-old-space-size", "512", "/opt/qwen/cli.js", "-o=text", `"$@"`}, requireScript: true, want: nodeArgsNonExec},
			{name: "input_type_module_accepted_valid", args: []string{"--input-type=module", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsValid},
			{name: "input_type_bogus_rejected_nonexec", args: []string{"--input-type=bogus", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsNonExec},
			{name: "double_dash_before_script", args: []string{"--no-warnings", "--", "/opt/qwen/cli.js", "-o=text"}, requireScript: true, want: nodeArgsValid},
			{name: "double_dash_with_no_script", args: []string{"--no-warnings", "--"}, requireScript: true, want: nodeArgsNonExec},
			{name: "no_script_repl_rejected", args: []string{"--no-warnings"}, requireScript: true, want: nodeArgsNonExec},
			{name: "stdin_dash_rejected", args: []string{"-"}, requireScript: true, want: nodeArgsNonExec},
			{name: "version_before_script_rejected", args: []string{"--version", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsNonExec},
			{name: "short_v_before_script_rejected", args: []string{"-v", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsNonExec},
			{name: "help_before_script_rejected", args: []string{"--help", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsNonExec},
			{name: "v8_options_before_script_rejected", args: []string{"--v8-options", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsNonExec},
			{name: "require_before_script_opaque", args: []string{"--require", "./hook.js", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsOpaque},
			{name: "eval_before_script_opaque", args: []string{"-e", "1", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsOpaque},
			{name: "unrecognized_flag_before_script_opaque", args: []string{"--bogus-node-flag", "/opt/qwen/cli.js"}, requireScript: true, want: nodeArgsOpaque},
			{name: "shebang_safe_flags_allowed", args: []string{"--no-warnings", "--max-old-space-size=512"}, requireScript: false, want: nodeArgsValid},
			{name: "shebang_trailing_double_dash_allowed", args: []string{"--no-warnings", "--"}, requireScript: false, want: nodeArgsValid},
			{name: "shebang_positional_operand_opaque", args: []string{"--no-warnings", "/tmp/other.js"}, requireScript: false, want: nodeArgsOpaque},
			{name: "shebang_version_rejected", args: []string{"--version"}, requireScript: false, want: nodeArgsNonExec},
			{name: "shebang_1arg_missing_value_rejected", args: []string{"--max-old-space-size"}, requireScript: false, want: nodeArgsNonExec},
		}
		for _, tc := range nodeCases {
			t.Run(tc.name, func(t *testing.T) {
				if got := validateNodeLauncherArgs(tc.args, tc.requireScript); got != tc.want {
					t.Fatalf("validateNodeLauncherArgs(%v, requireScript=%v) = %v, want %v", tc.args, tc.requireScript, got, tc.want)
				}
			})
		}

		loaderCases := []struct {
			name   string
			mode   qwenProcessEnvEqualsMode
			args   []string
			wantSt qwenLoaderArgsStatus
		}{
			{name: "glibc_library_path_space", mode: qwenEnvEqualsValuePrefix, args: []string{"--library-path", "/lib64", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsValid},
			{name: "glibc_library_path_eq_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--library-path=/lib64", "--inhibit-cache", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "musl_library_path_space", mode: qwenEnvEqualsReject, args: []string{"--library-path", "/lib", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsValid},
			{name: "musl_library_path_eq_valid", mode: qwenEnvEqualsReject, args: []string{"--library-path=/lib", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsValid},
			{name: "musl_inhibit_cache_nonexec", mode: qwenEnvEqualsReject, args: []string{"--inhibit-cache", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "verify_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--verify", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "list_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--list", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "list_diagnostics_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--list-diagnostics", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "preload_opaque", mode: qwenEnvEqualsValuePrefix, args: []string{"--preload", "/tmp/x.so", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsOpaque},
			{name: "preload_eq_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--preload=/tmp/x.so", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsNonExec},
			{name: "audit_opaque", mode: qwenEnvEqualsValuePrefix, args: []string{"--audit", "/tmp/x.so", "/usr/bin/node", "/opt/qwen/cli.js"}, wantSt: loaderArgsOpaque},
			{name: "help_nonexec", mode: qwenEnvEqualsValuePrefix, args: []string{"--help", "/usr/bin/node"}, wantSt: loaderArgsNonExec},
		}
		for _, tc := range loaderCases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, gotSt := parseDirectLoaderTarget(tc.args, tc.mode)
				if gotSt != tc.wantSt {
					t.Fatalf("parseDirectLoaderTarget(%v, %v) status=%v, want %v", tc.args, tc.mode, gotSt, tc.wantSt)
				}
			})
		}
	})

	if runtime.GOOS != "linux" {
		return
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodePath := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix {
			return hostNode
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	setupOpaqueShimEnv := func(t *testing.T, wantURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		hostNode := glibcNodePath(t)
		shimBin := t.TempDir()
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(shimBin, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shimBin, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", shimBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("D15_PAIR", "west="+wantURL)
		t.Setenv("D15_ROUTE", wantURL)

		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	t.Run("HIGH 1: per-field ambiguity propagates through lookupEnv and active endpoint resolution", func(t *testing.T) {
		wantURL := "http://127.0.0.1:37743/v1"

		t.Run("inherited_OPENAI_BASE_URL_shadows_ambiguous_user_env", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			t.Setenv("OPENAI_BASE_URL", wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("unrelated_advanced_bugCommand_and_unrelated_env_ambiguity_do_not_suppress_endpoint", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false,"runtimeOutputDir":"${D15_PAIR=west}","bugCommand":{"urlTemplate":"${D15_PAIR=west}"}},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}","UNRELATED_VAR":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			candDirs := QwenCandidateRuntimeDirsFromSettings(snap, wsDir)
			if len(candDirs) != 2 {
				t.Fatalf("QwenCandidateRuntimeDirsFromSettings = %v, want 2 counterfactual dirs", candDirs)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("unset_OPENAI_BASE_URL_with_winning_ambiguous_user_env_fails_closed", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (\"\", false)", ep, ok)
			}
		})

		t.Run("ambiguous_security_auth_baseUrl_fails_when_winning_but_succeeds_when_shadowed", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"security":{"auth":{"baseUrl":"${D15_PAIR=west}"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(winning auth.baseUrl) = (%q, %v), want (\"\", false)", ep, ok)
			}
			t.Setenv("OPENAI_BASE_URL", wantURL)
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(shadowed auth.baseUrl) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("ambiguous_model_name_ignored_when_requestedModel_explicit_fails_when_empty", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"model":{"name":"${D15_PAIR=west}"},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint(explicit model) = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(empty model consulting ambiguous model.name) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})

		t.Run("ambiguous_folderTrust_enabled_fails_closed_when_workspace_endpoint_diverges", func(t *testing.T) {
			qHome, wsDir, root := setupOpaqueShimEnv(t, wantURL)
			t.Setenv("D15_TRUST", "west=")
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"security":{"folderTrust":{"enabled":"${D15_TRUST=west}"}},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(wsDir, ".qwen"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wsDir, ".qwen", "settings.json"),
				[]byte(`{"$version":4,"env":{"OPENAI_BASE_URL":"https://remote.example/v1"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot(diverging folderTrust) = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			// glibc sees enabled="" (falsy -> workspace trusted -> remote URL), musl sees enabled="${D15_TRUST=west}" (truthy -> untrusted -> wantURL) -> fail closed.
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(diverging folderTrust) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})
	})

	t.Run("HIGH 2 & HIGH 4 integration: script-bounded Node option parsing and loader/Node diagnostic rejection", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			ldLinux = filepath.Join(t.TempDir(), "ld-linux-x86-64.so.2")
			writeMinimalELF64HeaderOnly(t, ldLinux, elf.ET_DYN)
		}

		cases := []struct {
			name   string
			script string
			want   qwenProcessEnvEqualsMode
		}{
			{
				name:   "HIGH2_qwen_short_o_eq_text_after_script",
				script: fmt.Sprintf("#!/bin/sh\nexec %q /opt/qwen/cli.js -o=text \"$@\"\n", hostNode),
				want:   qwenEnvEqualsValuePrefix,
			},
			{
				name:   "HIGH2_safe_node_flags_with_eq_v8_flag_before_script_and_o_eq_text_after",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --no-warnings --max-old-space-size=512 /opt/qwen/cli.js -o=text \"$@\"\n", hostNode),
				want:   qwenEnvEqualsValuePrefix,
			},
			{
				name:   "HIGH2_unsafe_require_before_script_still_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --require ./hook.js /opt/qwen/cli.js \"$@\"\n", hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH2_unsafe_eval_before_script_still_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q -e \"1\" /opt/qwen/cli.js\n", hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_loader_verify_diagnostic_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --verify %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_loader_list_diagnostic_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_loader_preload_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --preload /tmp/x.so %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_loader_library_path_control_glibc",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q --no-warnings /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode),
				want:   qwenEnvEqualsValuePrefix,
			},
			{
				name:   "HIGH4_env_Snode_version_unknown",
				script: "#!/usr/bin/env -Snode --version\nconsole.log('hi');\n",
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_env_Snode_short_v_unknown",
				script: "#!/usr/bin/env -Snode -v\nconsole.log('hi');\n",
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_env_Snode_help_unknown",
				script: "#!/usr/bin/env -Snode --help\nconsole.log('hi');\n",
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_env_Snode_v8_options_unknown",
				script: "#!/usr/bin/env -Snode --v8-options\nconsole.log('hi');\n",
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_exec_node_version_unknown",
				script: fmt.Sprintf("#!/bin/sh\nexec %q --version /opt/qwen/cli.js \"$@\"\n", hostNode),
				want:   qwenEnvEqualsUnknown,
			},
			{
				name:   "HIGH4_env_Snode_no_warnings_control_glibc",
				script: "#!/usr/bin/env -Snode --no-warnings\nconsole.log('hi');\n",
				want:   qwenEnvEqualsValuePrefix,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				if err := os.Symlink(hostNode, filepath.Join(d, "node")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				pathVal := d + string(os.PathListSeparator) + "/usr/bin:/bin"
				if got := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": pathVal}, "", ""); got != tc.want {
					t.Fatalf("detectQwenProcessEnvEqualsMode(%s) = %v, want %v", tc.name, got, tc.want)
				}
			})
		}
	})

	t.Run("HIGH 3 integration: real /usr/bin/env CRLF and 255-byte trailing-space shebang parity", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}
		if _, err := os.Stat("/usr/bin/env"); err != nil {
			t.Skip("/usr/bin/env not available")
		}

		cases := []struct {
			name        string
			content     []byte
			wantExecOK  bool
			wantExit127 bool
			wantMode    qwenProcessEnvEqualsMode
		}{
			{
				name:       "crlf_Snode_attached_runs_and_classifies_glibc",
				content:    []byte("#!/usr/bin/env -Snode --no-warnings\r\nconsole.log('crlf-ok');\r\n"),
				wantExecOK: true,
				wantMode:   qwenEnvEqualsValuePrefix,
			},
			{
				name:       "crlf_S_space_node_runs_and_classifies_glibc",
				content:    []byte("#!/usr/bin/env -S node --no-warnings\r\nconsole.log('crlf-ok');\r\n"),
				wantExecOK: true,
				wantMode:   qwenEnvEqualsValuePrefix,
			},
			{
				name:       "crlf_split_string_eq_runs_and_classifies_glibc",
				content:    []byte("#!/usr/bin/env --split-string=node --no-warnings\r\nconsole.log('crlf-ok');\r\n"),
				wantExecOK: true,
				wantMode:   qwenEnvEqualsValuePrefix,
			},
			{
				name:        "crlf_unsplit_env_node_exits_127_and_unknown",
				content:     []byte("#!/usr/bin/env node\r\nconsole.log('crlf-ok');\r\n"),
				wantExecOK:  false,
				wantExit127: true,
				wantMode:    qwenEnvEqualsUnknown,
			},
			{
				name:       "midline_bare_cr_in_Snode_fails_and_unknown",
				content:    []byte("#!/usr/bin/env -Snode\r--no-warnings\nconsole.log('crlf-ok');\n"),
				wantExecOK: false,
				wantMode:   qwenEnvEqualsUnknown,
			},
			{
				name:       "trailing_240_spaces_runs_and_classifies_glibc",
				content:    []byte("#!/usr/bin/env node" + strings.Repeat(" ", 240) + "\nconsole.log('crlf-ok');\n"),
				wantExecOK: true,
				wantMode:   qwenEnvEqualsValuePrefix,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				qwenPath := filepath.Join(d, "qwen")
				if err := os.WriteFile(qwenPath, tc.content, 0o755); err != nil {
					t.Fatal(err)
				}
				envPath := d + string(os.PathListSeparator) + filepath.Dir(hostNode) + ":/usr/bin:/bin"
				cmd := exec.Command(qwenPath)
				cmd.Env = []string{"PATH=" + envPath}
				out, runErr := cmd.CombinedOutput()
				if tc.wantExecOK {
					if runErr != nil || strings.TrimSpace(string(out)) != "crlf-ok" {
						t.Fatalf("exec %s = (%q, %v), want ('crlf-ok', nil)", tc.name, string(out), runErr)
					}
				} else {
					if runErr == nil {
						t.Fatalf("exec %s unexpectedly succeeded with output %q", tc.name, string(out))
					}
					if tc.wantExit127 {
						if exitErr, ok := runErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 127 {
							t.Fatalf("exec %s err = %v, want exit 127", tc.name, runErr)
						}
					}
				}
				if got := detectQwenProcessEnvEqualsMode(map[string]string{"PATH": envPath}, "", ""); got != tc.wantMode {
					t.Fatalf("detectQwenProcessEnvEqualsMode(%s) = %v, want %v", tc.name, got, tc.wantMode)
				}
			})
		}
	})
}

func TestFix44QwenCounterfactualDiagnosticsAndOptionSpellings(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux launcher/ELF classification tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
		}
	}

	glibcNodePath := func(t *testing.T) string {
		t.Helper()
		if hostNode, err := exec.LookPath("node"); err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix {
			return hostNode
		}
		p := filepath.Join(t.TempDir(), "node-glibc")
		writeMinimalELF64WithInterp(t, p, "/lib64/ld-linux-x86-64.so.2")
		return p
	}

	setupQwenEnv := func(t *testing.T, binDir, wantURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("D15_PAIR", "west="+wantURL)
		t.Setenv("D15_ROUTE", wantURL)

		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	makeOpaqueShimBinDir := func(t *testing.T) string {
		t.Helper()
		hostNode := glibcNodePath(t)
		d := t.TempDir()
		shim := fmt.Sprintf("#!/bin/sh\nif [ -x \"$HOME/node\" ]; then exec \"$HOME/node\" \"$@\"; fi\nexec %q \"$@\"\n", hostNode)
		if err := os.WriteFile(filepath.Join(d, "node"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}

	t.Run("HIGH 1: diagnostic launchers with ordinary D15_ROUTE fail closed as NonExecLauncher", func(t *testing.T) {
		hostNode := glibcNodePath(t)
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			ldLinux = filepath.Join(t.TempDir(), "ld-linux-x86-64.so.2")
			writeMinimalELF64HeaderOnly(t, ldLinux, elf.ET_DYN)
		}
		wantURL := "http://127.0.0.1:37744/v1"

		cases := []struct {
			name   string
			script string
		}{
			{name: "env_Snode_version", script: "#!/usr/bin/env -Snode --version\nconsole.log('hi');\n"},
			{name: "exec_node_version", script: fmt.Sprintf("#!/bin/sh\nexec %q --version /opt/qwen/cli.js \"$@\"\n", hostNode)},
			{name: "loader_verify", script: fmt.Sprintf("#!/bin/sh\nexec %q --verify %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)},
			{name: "loader_list", script: fmt.Sprintf("#!/bin/sh\nexec %q --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, hostNode)},
			{name: "env_unsplit_spaces", script: "#!/usr/bin/env node --no-warnings\nconsole.log('hi');\n"},
			{name: "env_unsplit_crlf", script: "#!/usr/bin/env node\r\nconsole.log('hi');\r\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.Symlink(hostNode, filepath.Join(binDir, "node")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if !snap.NonExecLauncher || lerr == nil || snap.LoadErr == nil {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (NonExec=%v, lerr=%v, LoadErr=%v), want NonExec=true & non-nil err",
						tc.name, snap.NonExecLauncher, lerr, snap.LoadErr)
				}
				if snap.BlockingIOErr != nil || snap.WorkspaceDiscoveryErr != nil {
					t.Fatalf("unexpected BlockingIOErr=%v or WorkspaceDiscoveryErr=%v", snap.BlockingIOErr, snap.WorkspaceDiscoveryErr)
				}
				if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
					t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (\"\", false)", tc.name, ep, ok)
				}
			})
		}
	})

	t.Run("HIGH 2: exact Node v22 option spelling parity with real host node", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.mjs")
		if err := os.WriteFile(scriptFile, []byte("export {};\nconsole.log('node-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantMode     qwenProcessEnvEqualsMode
			wantStatus   qwenLauncherStatus
		}{
			{
				name:         "max_old_space_space_separated_exit9_nonexec",
				nodeArgs:     []string{"--max-old-space-size", "512", scriptFile},
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
			{
				name:         "max_old_space_equals_exit0_glibc",
				nodeArgs:     []string{"--max-old-space-size=512", scriptFile},
				wantExitCode: 0,
				wantMode:     qwenEnvEqualsValuePrefix,
				wantStatus:   qwenLauncherNormal,
			},
			{
				name:         "max_semi_space_space_separated_exit9_nonexec",
				nodeArgs:     []string{"--max-semi-space-size", "16", scriptFile},
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
			{
				name:         "max_semi_space_equals_exit0_glibc",
				nodeArgs:     []string{"--max-semi-space-size=16", scriptFile},
				wantExitCode: 0,
				wantMode:     qwenEnvEqualsValuePrefix,
				wantStatus:   qwenLauncherNormal,
			},
			{
				name:         "input_type_bogus_with_file_exit9_nonexec",
				nodeArgs:     []string{"--input-type=bogus", scriptFile},
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
			{
				name:         "short_cluster_vc_exit9_nonexec",
				nodeArgs:     []string{"-vc", scriptFile},
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}

				binDir := t.TempDir()
				qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q %s \"$@\"\n", hostNode, strings.Join(tc.nodeArgs, " "))
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 3: exact glibc and musl loader option spelling parity", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			t.Skip("/lib64/ld-linux-x86-64.so.2 not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ld-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Real glibc loader check: --library-path=/lib64 exits 1, --library-path /lib64 exits 0.
		cmdEq := exec.Command(ldLinux, "--library-path=/lib64", hostNode, scriptFile)
		if out, err := cmdEq.CombinedOutput(); err == nil {
			t.Fatalf("expected glibc --library-path=/lib64 to fail, got ok: %q", string(out))
		} else if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
			t.Fatalf("glibc --library-path=/lib64 err = %v, want exit 1", err)
		}
		cmdSp := exec.Command(ldLinux, "--library-path", "/lib64", hostNode, scriptFile)
		if out, err := cmdSp.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ld-ok" {
			t.Fatalf("glibc --library-path /lib64 = (%q, %v), want ('ld-ok', nil)", string(out), err)
		}

		// Classifier checks for both glibc and synthetic musl loaders.
		muslDir := t.TempDir()
		ldMusl := filepath.Join(muslDir, "ld-musl-x86_64.so.1")
		writeMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(muslDir, "node")
		writeMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")

		loaderCases := []struct {
			name       string
			script     string
			wantMode   qwenProcessEnvEqualsMode
			wantStatus qwenLauncherStatus
		}{
			{
				name:       "glibc_library_path_eq_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path=/lib64 %q %q \"$@\"\n", ldLinux, hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_library_path_space_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q %q \"$@\"\n", ldLinux, hostNode, scriptFile),
				wantMode:   qwenEnvEqualsValuePrefix,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_library_path_eq_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path=/lib %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_library_path_space_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_inhibit_cache_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
		}
		for _, tc := range loaderCases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": d + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 4: counterfactual modelProviders.openai ID matching", func(t *testing.T) {
		wantURL := "http://127.0.0.1:37745/v1"
		binDir := makeOpaqueShimBinDir(t)

		t.Run("unrelated_ambiguous_provider_id_does_not_suppress_endpoint", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"modelProviders":{"openai":[{"id":"unrelated-${D15_PAIR=west}","baseUrl":"${D15_ROUTE}"}]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("matching_glibc_provider_id_with_distinct_url_fails_closed", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			t.Setenv("D15_PAIR", "west=station/weights")
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"modelProviders":{"openai":[{"id":"${D15_PAIR=west}","baseUrl":"https://remote.example/v1"}]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(diverging provider match) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})
	})

	t.Run("HIGH 5: counterfactual advanced.excludedEnvVars evaluation", func(t *testing.T) {
		wantURL := "http://127.0.0.1:37746/v1"
		binDir := makeOpaqueShimBinDir(t)

		t.Run("unrelated_excludedEnvVars_with_store_dotenv_resolves_endpoint", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("BENCH_NOTE=ok\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["unrelated-${D15_PAIR=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
			}
		})

		t.Run("diverging_excludedEnvVars_affecting_OPENAI_BASE_URL_fails_closed", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			t.Setenv("D15_EXCL", "west=OPENAI_BASE_URL")
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("OPENAI_BASE_URL=https://remote.example/v1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["${D15_EXCL=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(diverging excludedEnvVars) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})
	})

	t.Run("HIGH 6: counterfactual candidate runtime dirs preserve endpoint and both runtime paths", func(t *testing.T) {
		wantURL := "http://127.0.0.1:37747/v1"
		binDir := makeOpaqueShimBinDir(t)
		qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
		absRuntimeDir := t.TempDir()
		t.Setenv("D15_DIR", "west="+absRuntimeDir)
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false,"runtimeOutputDir":"${D15_DIR=west}"},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil {
			t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantURL {
			t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantURL)
		}
		cands := QwenCandidateRuntimeDirsFromSettings(snap, wsDir)
		wantMuslDir := filepath.Join(wsDir, "${D15_DIR=west}")
		if len(cands) != 2 || !slices.Contains(cands, absRuntimeDir) || !slices.Contains(cands, wantMuslDir) {
			t.Fatalf("QwenCandidateRuntimeDirsFromSettings = %v, want [%q, %q]", cands, absRuntimeDir, wantMuslDir)
		}
	})
}

func TestFix45QwenHeapInteractiveMuslShebangAndCommittedAuth(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher and ELF tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
			}
		}
	}

	makeOpaqueShimBinDir := func(t *testing.T) string {
		t.Helper()
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "node"), []byte("#!/bin/sh\necho opaque\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "qwen"), []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}

	setupQwenEnv := func(t *testing.T, binDir, routeURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("D15_ROUTE", routeURL)

		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	t.Run("HIGH 1: exact V8 TryParseUnsigned validation with real host node", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('heap-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			flag         string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "old_space_empty_reset", flag: "--max-old-space-size=", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_512", flag: "--max-old-space-size=512", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_0", flag: "--max-old-space-size=0", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_plus_512", flag: "--max-old-space-size=+512", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_neg_1", flag: "--max-old-space-size=-1", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_leading_space_512", flag: "--max-old-space-size= 512", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_leading_tab_512", flag: "--max-old-space-size=\t512", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_u64_overflow", flag: "--max-old-space-size=18446744073709551616", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "old_space_abc_exit9", flag: "--max-old-space-size=abc", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_512mb_exit9", flag: "--max-old-space-size=512mb", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_hex_exit9", flag: "--max-old-space-size=0x100", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_trailing_space_exit9", flag: "--max-old-space-size=512 ", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_spaces_only_exit9", flag: "--max-old-space-size=   ", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_plus_only_exit9", flag: "--max-old-space-size=+", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_minus_only_exit9", flag: "--max-old-space-size=-", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "old_space_trailing_cr_exit9", flag: "--max-old-space-size=512\r", wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "semi_space_empty_reset", flag: "--max-semi-space-size=", wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "semi_space_abc_exit9", flag: "--max-semi-space-size=abc", wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.flag, scriptFile)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %q failed: %v", tc.flag, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %q exit=%d (out=%q), want %d", tc.flag, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs([]string{tc.flag, scriptFile}, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs([%q, script], true) = %v, want %v", tc.flag, got, tc.wantStatus)
				}
				// Verify shell launcher detection end-to-end when flag has no CR or single quote.
				if !strings.ContainsAny(tc.flag, "\r'") {
					binDir := t.TempDir()
					qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q '%s' %q \"$@\"\n", hostNode, tc.flag, scriptFile)
					if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
						t.Fatal(err)
					}
					mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
					if tc.wantStatus == nodeArgsValid {
						if mode != qwenEnvEqualsValuePrefix || status != qwenLauncherNormal {
							t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (glibc, normal)", tc.name, mode, status)
						}
					} else {
						if mode != qwenEnvEqualsUnknown || status != qwenLauncherNonExec {
							t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (unknown, nonexec)", tc.name, mode, status)
						}
					}
				}
			})
		}
	})

	t.Run("HIGH 2: Node -i and --interactive execute supplied script file", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('interactive-script-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		for _, flag := range []string{"-i", "--interactive"} {
			cmd := exec.Command(hostNode, flag, scriptFile)
			out, runErr := cmd.CombinedOutput()
			if runErr != nil || strings.TrimSpace(string(out)) != "interactive-script-ok" {
				t.Fatalf("real node %s script = (%q, %v), want ('interactive-script-ok', nil)", flag, string(out), runErr)
			}

			binDir := t.TempDir()
			qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, flag, scriptFile)
			if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
				t.Fatal(err)
			}
			mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
			if mode != qwenEnvEqualsValuePrefix || status != qwenLauncherNormal {
				t.Fatalf("detectQwenLauncherRuntime(%s with script) = (%v, %v), want (glibc, normal)", flag, mode, status)
			}

			// Bare -i / --interactive without script enters REPL -> non-exec.
			bareDir := t.TempDir()
			bareScript := fmt.Sprintf("#!/bin/sh\nexec %q %s\n", hostNode, flag)
			if err := os.WriteFile(filepath.Join(bareDir, "qwen"), []byte(bareScript), 0o755); err != nil {
				t.Fatal(err)
			}
			bMode, bStatus := detectQwenLauncherRuntime(map[string]string{"PATH": bareDir + ":/usr/bin:/bin"})
			if bMode != qwenEnvEqualsUnknown || bStatus != qwenLauncherNonExec {
				t.Fatalf("detectQwenLauncherRuntime(bare %s) = (%v, %v), want (unknown, nonexec)", flag, bMode, bStatus)
			}
		}

		// env -Snode -i shebang appends script path -> valid glibc normal.
		shebangDir := t.TempDir()
		if err := os.Symlink(hostNode, filepath.Join(shebangDir, "node")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shebangDir, "qwen"), []byte("#!/usr/bin/env -Snode -i\nconsole.log('ok');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": shebangDir + ":/usr/bin:/bin"}); mode != qwenEnvEqualsValuePrefix || status != qwenLauncherNormal {
			t.Fatalf("detectQwenLauncherRuntime(env -Snode -i) = (%v, %v), want (glibc, normal)", mode, status)
		}
	})

	t.Run("HIGH 3: loader-family-first option dispatch for musl vs glibc", func(t *testing.T) {
		muslDir := t.TempDir()
		ldMusl := filepath.Join(muslDir, "ld-musl-x86_64.so.1")
		writeMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(muslDir, "node")
		writeMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")

		glibcDir := t.TempDir()
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			ldLinux = filepath.Join(glibcDir, "ld-linux-x86-64.so.2")
			writeMinimalELF64HeaderOnly(t, ldLinux, elf.ET_DYN)
		}
		glibcNode := filepath.Join(glibcDir, "node")
		writeMinimalELF64WithInterp(t, glibcNode, "/lib64/ld-linux-x86-64.so.2")

		cases := []struct {
			name       string
			script     string
			wantMode   qwenProcessEnvEqualsMode
			wantStatus qwenLauncherStatus
		}{
			{
				name:       "musl_library_path_eq_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path=/lib %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_library_path_space_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_argv0_eq_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --argv0=qwen %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_preload_eq_opaque",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload=/tmp/hook.so %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_inhibit_cache_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "musl_list_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --list %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "musl_unknown_flag_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --bogus-flag %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_library_path_space_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path /lib64 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsValuePrefix,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "glibc_inhibit_cache_valid",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsValuePrefix,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "glibc_library_path_eq_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --library-path=/lib64 %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_verify_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --verify %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_unknown_flag_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --bogus-flag %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": d + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 4: direct Node shebang passes complete kernel-supplied argument", func(t *testing.T) {
		hostNode, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not found on PATH")
		}
		if classifyLinuxELFEqualsMode(hostNode) != qwenEnvEqualsValuePrefix {
			t.Skip("host node is not glibc")
		}

		cases := []struct {
			name         string
			script       string
			wantExitCode int
			wantMode     qwenProcessEnvEqualsMode
			wantStatus   qwenLauncherStatus
		}{
			{
				name:         "title_with_space_lf_valid",
				script:       fmt.Sprintf("#!%s --title=Qwen Code\nconsole.log('title-ok');\n", hostNode),
				wantExitCode: 0,
				wantMode:     qwenEnvEqualsValuePrefix,
				wantStatus:   qwenLauncherNormal,
			},
			{
				name:         "title_with_space_crlf_valid",
				script:       fmt.Sprintf("#!%s --title=Qwen Code\r\nconsole.log('title-ok');\r\n", hostNode),
				wantExitCode: 0,
				wantMode:     qwenEnvEqualsValuePrefix,
				wantStatus:   qwenLauncherNormal,
			},
			{
				name:         "no_warnings_crlf_nonexec",
				script:       fmt.Sprintf("#!%s --no-warnings\r\nconsole.log('no');\r\n", hostNode),
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
			{
				name:         "two_flags_unsplit_lf_nonexec",
				script:       fmt.Sprintf("#!%s --no-warnings --enable-source-maps\nconsole.log('no');\n", hostNode),
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
			{
				name:         "heap_cr_crlf_nonexec",
				script:       fmt.Sprintf("#!%s --max-old-space-size=512\r\nconsole.log('no');\r\n", hostNode),
				wantExitCode: 9,
				wantMode:     qwenEnvEqualsUnknown,
				wantStatus:   qwenLauncherNonExec,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d := t.TempDir()
				qwenBin := filepath.Join(d, "qwen")
				if err := os.WriteFile(qwenBin, []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(qwenBin)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec %s failed: %v", tc.name, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real shebang %s exit=%d (out=%q), want %d", tc.name, gotExit, string(out), tc.wantExitCode)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": d + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 5: counterfactual branches evaluated under BuildCommand committed --auth-type", func(t *testing.T) {
		wantURL := "http://127.0.0.1:37755/v1"
		binDir := makeOpaqueShimBinDir(t)

		t.Run("excludedEnvVars_differs_on_QWEN_AUTH_TYPE_but_committed_openai_agrees", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			t.Setenv("D15_KEY", "west=QWEN_AUTH_TYPE")
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("QWEN_AUTH_TYPE=anthropic\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["${D15_KEY=west}"]},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			argv, berr := BuildCommand(LaunchOpts{
				Harness:      "qwen",
				Model:        "station/weights",
				Prompt:       "hello",
				Headless:     true,
				WorkDir:      wsDir,
				QwenSettings: &snap,
			})
			if berr != nil {
				t.Fatalf("BuildCommand = %v, want nil", berr)
			}
			if !slices.Contains(argv, "--auth-type=openai") {
				t.Fatalf("BuildCommand argv = %v, want --auth-type=openai", argv)
			}
			auth, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap)
			if !ok || auth != "openai" || ep != wantURL {
				t.Fatalf("ResolveQwenActiveEndpoint = (auth=%q, ep=%q, ok=%v), want (openai, %q, true)", auth, ep, ok, wantURL)
			}
		})

		t.Run("diverging_OPENAI_BASE_URL_under_committed_openai_still_fails_closed", func(t *testing.T) {
			qHome, wsDir, root := setupQwenEnv(t, binDir, wantURL)
			t.Setenv("D15_KEY", "west=QWEN_AUTH_TYPE")
			t.Setenv("D15_BASE", "west=https://remote.example/v1")
			if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("QWEN_AUTH_TYPE=anthropic\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":["${D15_KEY=west}"]},"env":{"OPENAI_BASE_URL":"${D15_BASE=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil {
				t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr, snap.LoadErr)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
				t.Fatalf("ResolveQwenActiveEndpoint(diverging OPENAI_BASE_URL) = (%q, %v), want (\"\", false)", ep, ok)
			}
		})
	})
}

func TestFix46QwenDirectShebangNodeOptionsAndLoaderPreload(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher and ELF tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
			}
		}
	}

	setupQwenEnv := func(t *testing.T, binDir, routeURL, pairURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		if routeURL != "" {
			t.Setenv("D15_ROUTE", routeURL)
		}
		if pairURL != "" {
			t.Setenv("D15_PAIR", "west="+pairURL)
		}
		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	t.Run("HIGH 2: runnable direct Node shebang and env -S script operand", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		dispatchFile := filepath.Join(t.TempDir(), "dispatch.cjs")
		if err := os.WriteFile(dispatchFile, []byte("console.log('dispatch-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		launchers := []struct {
			name   string
			script string
		}{
			{
				name:   "direct_node_shebang_script_operand",
				script: fmt.Sprintf("#!%s %s\n// wrapper body\n", hostNode, dispatchFile),
			},
			{
				name:   "env_split_node_script_operand",
				script: fmt.Sprintf("#!/usr/bin/env -S node %s\n// wrapper body\n", dispatchFile),
			},
		}

		wantRoute := "http://127.0.0.1:38461/v1"
		wantPair := "http://127.0.0.1:38462/v1"
		for _, tc := range launchers {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.Symlink(hostNode, filepath.Join(binDir, "node")); err != nil {
					t.Fatal(err)
				}
				qwenPath := filepath.Join(binDir, "qwen")
				if err := os.WriteFile(qwenPath, []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				// Verify direct execution succeeds on Linux.
				if out, err := exec.Command(qwenPath).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "dispatch-ok" {
					t.Fatalf("exec %s = (%q, %v), want ('dispatch-ok', nil)", tc.name, string(out), err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != qwenEnvEqualsUnknown || status != qwenLauncherNormal {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (unknown, normal)", tc.name, mode, status)
				}

				// Ordinary endpoint `${D15_ROUTE}` agrees across counterfactual branches -> resolves locally.
				qHome, wsDir, root := setupQwenEnv(t, binDir, wantRoute, wantPair)
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
					t.Fatalf("ordinary LoadEffectiveQwenSettingsInRoot = (lerr=%v, LoadErr=%v, NonExec=%v)", lerr, snap.LoadErr, snap.NonExecLauncher)
				}
				if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantRoute {
					t.Fatalf("ordinary ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantRoute)
				}

				// glibc-dependent `${D15_PAIR=west}` diverges across counterfactual branches -> fails closed.
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				snap2, lerr2 := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr2 != nil || snap2.LoadErr != nil {
					t.Fatalf("glibc-dep LoadEffectiveQwenSettingsInRoot = (%v, %v), want nil", lerr2, snap2.LoadErr)
				}
				if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap2); ok || ep != "" {
					t.Fatalf("glibc-dep ResolveQwenActiveEndpoint = (%q, %v), want (\"\", false)", ep, ok)
				}
			})
		}
	})

	t.Run("HIGH 3: exact Node v22 option value validation and parity with real host node", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('opt-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "title_eq_empty_exit9", nodeArgs: []string{"--title=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "title_space_empty_valid", nodeArgs: []string{"--title", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "title_eq_value_valid", nodeArgs: []string{"--title=Qwen Code", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "pct_eq_101_exit9", nodeArgs: []string{"--max-old-space-size-percentage=101", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "pct_space_101_exit9", nodeArgs: []string{"--max-old-space-size-percentage", "101", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "pct_eq_0_exit9", nodeArgs: []string{"--max-old-space-size-percentage=0", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "pct_eq_neg1_exit9", nodeArgs: []string{"--max-old-space-size-percentage=-1", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "pct_eq_50_valid", nodeArgs: []string{"--max-old-space-size-percentage=50", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "pct_eq_100_valid", nodeArgs: []string{"--max-old-space-size-percentage=100", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "pct_space_empty_valid", nodeArgs: []string{"--max-old-space-size-percentage", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "pct_eq_empty_exit9", nodeArgs: []string{"--max-old-space-size-percentage=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "pct_eq_nan_opaque", nodeArgs: []string{"--max-old-space-size-percentage=NaN", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsOpaque},
			{name: "disable_proto_eq_typo_exit12", nodeArgs: []string{"--disable-proto=typo", scriptFile}, wantExitCode: 12, wantStatus: nodeArgsNonExec},
			{name: "disable_proto_space_typo_exit12", nodeArgs: []string{"--disable-proto", "typo", scriptFile}, wantExitCode: 12, wantStatus: nodeArgsNonExec},
			{name: "disable_proto_eq_throw_valid", nodeArgs: []string{"--disable-proto=throw", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "disable_proto_eq_delete_valid", nodeArgs: []string{"--disable-proto=delete", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "disable_proto_space_empty_valid", nodeArgs: []string{"--disable-proto", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "dns_order_bogus_exit1", nodeArgs: []string{"--dns-result-order=bogus", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "dns_order_ipv4first_valid", nodeArgs: []string{"--dns-result-order=ipv4first", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "unhandled_rejections_bogus_exit9", nodeArgs: []string{"--unhandled-rejections=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "unhandled_rejections_strict_valid", nodeArgs: []string{"--unhandled-rejections=strict", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "use_largepages_bogus_exit9", nodeArgs: []string{"--use-largepages=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "use_largepages_space_empty_exit9", nodeArgs: []string{"--use-largepages", "", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "use_largepages_off_valid", nodeArgs: []string{"--use-largepages=off", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "experimental_default_type_bogus_exit9", nodeArgs: []string{"--experimental-default-type=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "experimental_default_type_commonjs_valid", nodeArgs: []string{"--experimental-default-type=commonjs", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_eq_empty_exit9", nodeArgs: []string{"--inspect=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_brk_eq_empty_exit9", nodeArgs: []string{"--inspect-brk=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_wait_eq_empty_exit9", nodeArgs: []string{"--inspect-wait=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "trace_require_module_bogus_exit9", nodeArgs: []string{"--trace-require-module=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "trace_require_module_all_valid", nodeArgs: []string{"--trace-require-module=all", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_publish_uid_bogus_exit9", nodeArgs: []string{"--inspect-publish-uid=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_publish_uid_stderr_http_valid", nodeArgs: []string{"--inspect-publish-uid=stderr,http", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "input_type_module_valid", nodeArgs: []string{"--input-type=module", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "input_type_bogus_exit9", nodeArgs: []string{"--input-type=bogus", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "input_type_eq_empty_exit9", nodeArgs: []string{"--input-type=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "input_type_space_empty_opaque", nodeArgs: []string{"--input-type", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsOpaque},
			{name: "short_C_eq_exit9", nodeArgs: []string{"-C=node", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "short_C_space_valid", nodeArgs: []string{"-C", "node", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "short_i_eq_exit9", nodeArgs: []string{"-i=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.nodeArgs, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v, true) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}

		// Direct Node shebang ending in `--title=` exits 9 and must be classified non-exec.
		t.Run("direct_shebang_title_eq_empty_nonexec", func(t *testing.T) {
			d := t.TempDir()
			qwenBin := filepath.Join(d, "qwen")
			if err := os.WriteFile(qwenBin, []byte(fmt.Sprintf("#!%s --title=\nconsole.log('no');\n", hostNode)), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(qwenBin)
			out, runErr := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(runErr, &ee) || ee.ExitCode() != 9 {
				t.Fatalf("real shebang --title= = (%q, %v), want exit 9", string(out), runErr)
			}
			mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": d + ":/usr/bin:/bin"})
			if mode != qwenEnvEqualsUnknown || status != qwenLauncherNonExec {
				t.Fatalf("detectQwenLauncherRuntime(shebang --title=) = (%v, %v), want (unknown, nonexec)", mode, status)
			}
		})

		// Remaining unsupported failure-trap options must fail safely as nodeArgsOpaque (not nodeArgsValid).
		for _, opt := range []string{
			"--enable-fips", "--force-fips",
			"--snapshot-blob=/nonexistent",
		} {
			if got := validateNodeLauncherArgs([]string{opt, scriptFile}, true); got != nodeArgsOpaque {
				t.Fatalf("validateNodeLauncherArgs([%q, script], true) = %v, want nodeArgsOpaque", opt, got)
			}
		}
		// Companion-dependent and invalid-value options restored in Fix 47 must return exact nodeArgsNonExec.
		for _, opt := range []string{
			"--cpu-prof-dir=/tmp", "--heap-prof-dir=/tmp",
			"--heapsnapshot-signal=BOGUS",
			"--allow-fs-read=/tmp", "--allow-fs-write=/tmp",
		} {
			if got := validateNodeLauncherArgs([]string{opt, scriptFile}, true); got != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgs([%q, script], true) = %v, want nodeArgsNonExec", opt, got)
			}
		}
	})

	t.Run("HIGH 4: underscore-to-hyphen normalization on long Node options", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('us-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantMode     qwenProcessEnvEqualsMode
			wantStatus   qwenLauncherStatus
		}{
			{name: "max_old_space_abc_nonexec", nodeArgs: []string{"--max_old_space_size=abc", scriptFile}, wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "max_old_space_512_glibc", nodeArgs: []string{"--max_old_space_size=512", scriptFile}, wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "max_old_space_empty_glibc", nodeArgs: []string{"--max_old_space_size=", scriptFile}, wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "max_old_space_space_512_nonexec", nodeArgs: []string{"--max_old_space_size", "512", scriptFile}, wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "max_semi_space_abc_nonexec", nodeArgs: []string{"--max_semi_space_size=abc", scriptFile}, wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "max_semi_space_16_glibc", nodeArgs: []string{"--max_semi_space_size=16", scriptFile}, wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "max_old_space_pct_101_nonexec", nodeArgs: []string{"--max_old_space_size_percentage=101", scriptFile}, wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "disable_proto_typo_nonexec", nodeArgs: []string{"--disable_proto=typo", scriptFile}, wantExitCode: 12, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "v8_options_underscore_nonexec", nodeArgs: []string{"--v8_options", scriptFile}, wantExitCode: 0, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
		}

		wantPair := "http://127.0.0.1:38464/v1"
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				binDir := t.TempDir()
				var parts []string
				parts = append(parts, fmt.Sprintf("%q", hostNode))
				for _, a := range tc.nodeArgs {
					parts = append(parts, fmt.Sprintf("'%s'", a))
				}
				script := "#!/bin/sh\nexec " + strings.Join(parts, " ") + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
				if tc.wantMode == qwenEnvEqualsValuePrefix {
					qHome, wsDir, root := setupQwenEnv(t, binDir, "", wantPair)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
						[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
						t.Fatal(err)
					}
					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr != nil || snap.LoadErr != nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v)", lerr, snap.LoadErr)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantPair {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (%q, true)", tc.name, ep, ok, wantPair)
					}
				}
			})
		}
	})

	t.Run("HIGH 5: Node-native vs V8 boolean assignments and terminal option assignments", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('bool-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			flag         string
			wantExitCode int
			wantMode     qwenProcessEnvEqualsMode
			wantStatus   qwenLauncherStatus
		}{
			{name: "interactive_eq_true_glibc", flag: "--interactive=true", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "interactive_eq_false_glibc", flag: "--interactive=false", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "interactive_eq_empty_glibc", flag: "--interactive=", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "no_warnings_eq_true_glibc", flag: "--no-warnings=true", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "no_warnings_eq_false_glibc", flag: "--no-warnings=false", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "no_warnings_underscore_eq_true_glibc", flag: "--no_warnings=true", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "expose_gc_bare_glibc", flag: "--expose-gc", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "expose_gc_underscore_bare_glibc", flag: "--expose_gc", wantExitCode: 0, wantMode: qwenEnvEqualsValuePrefix, wantStatus: qwenLauncherNormal},
			{name: "expose_gc_eq_true_nonexec", flag: "--expose-gc=true", wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "expose_gc_underscore_eq_true_nonexec", flag: "--expose_gc=true", wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "jitless_eq_true_nonexec", flag: "--jitless=true", wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "expose_gc_eq_empty_nonexec", flag: "--expose-gc=", wantExitCode: 9, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "version_eq_false_nonexec", flag: "--version=false", wantExitCode: 0, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "help_eq_false_nonexec", flag: "--help=false", wantExitCode: 0, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
			{name: "check_eq_false_nonexec", flag: "--check=false", wantExitCode: 0, wantMode: qwenEnvEqualsUnknown, wantStatus: qwenLauncherNonExec},
		}

		wantPair := "http://127.0.0.1:38465/v1"
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.flag, scriptFile)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %s failed: %v", tc.flag, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %s exit=%d (out=%q), want %d", tc.flag, gotExit, string(out), tc.wantExitCode)
				}
				binDir := t.TempDir()
				script := fmt.Sprintf("#!/bin/sh\nexec %q '%s' %q \"$@\"\n", hostNode, tc.flag, scriptFile)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
				if tc.wantMode == qwenEnvEqualsValuePrefix {
					qHome, wsDir, root := setupQwenEnv(t, binDir, "", wantPair)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
						[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
						t.Fatal(err)
					}
					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr != nil || snap.LoadErr != nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v)", lerr, snap.LoadErr)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantPair {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (%q, true)", tc.name, ep, ok, wantPair)
					}
				}
			})
		}
	})

	t.Run("HIGH 6: continue scanning loader options past --preload and --audit", func(t *testing.T) {
		muslDir := t.TempDir()
		ldMusl := filepath.Join(muslDir, "ld-musl-x86_64.so.1")
		writeMinimalELF64HeaderOnly(t, ldMusl, elf.ET_DYN)
		muslNode := filepath.Join(muslDir, "node")
		writeMinimalELF64WithInterp(t, muslNode, "/lib/ld-musl-x86_64.so.1")

		glibcDir := t.TempDir()
		ldLinux := "/lib64/ld-linux-x86-64.so.2"
		if _, err := os.Stat(ldLinux); err != nil {
			ldLinux = filepath.Join(glibcDir, "ld-linux-x86-64.so.2")
			writeMinimalELF64HeaderOnly(t, ldLinux, elf.ET_DYN)
		}
		glibcNode := filepath.Join(glibcDir, "node")
		writeMinimalELF64WithInterp(t, glibcNode, "/lib64/ld-linux-x86-64.so.2")

		cases := []struct {
			name       string
			script     string
			wantMode   qwenProcessEnvEqualsMode
			wantStatus qwenLauncherStatus
		}{
			{
				name:       "glibc_preload_empty_then_list_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload '' --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_preload_so_then_list_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload /lib/x.so --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_audit_empty_then_list_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --audit '' --list %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "glibc_preload_empty_valid_glibc",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload '' %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsValuePrefix,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "glibc_preload_so_opaque_normal",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload /lib/x.so %q /opt/qwen/cli.js \"$@\"\n", ldLinux, glibcNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "musl_preload_eq_empty_then_inhibit_cache_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload= --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "musl_preload_space_empty_then_inhibit_cache_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload '' --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "musl_preload_eq_so_then_inhibit_cache_nonexec",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload=/lib/x.so --inhibit-cache %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "musl_preload_eq_empty_valid_musl",
				script:     fmt.Sprintf("#!/bin/sh\nexec %q --preload= %q /opt/qwen/cli.js \"$@\"\n", ldMusl, muslNode),
				wantMode:   qwenEnvEqualsReject,
				wantStatus: qwenLauncherNormal,
			},
		}

		wantPair := "http://127.0.0.1:38466/v1"
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(tc.script), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != tc.wantMode || status != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, status, tc.wantMode, tc.wantStatus)
				}
				if tc.name == "glibc_preload_empty_valid_glibc" {
					qHome, wsDir, root := setupQwenEnv(t, binDir, "", wantPair)
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
						[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
						t.Fatal(err)
					}
					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr != nil || snap.LoadErr != nil {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot = (%v, %v)", lerr, snap.LoadErr)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantPair {
						t.Fatalf("ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantPair)
					}
				}
			})
		}
	})
}

func TestFix47QwenNodeLauncherOptionsAndESMEntry(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher and Node parity tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" {
				t.Setenv(k, "")
			}
		}
	}

	setupQwenEnv := func(t *testing.T, binDir, routeURL, pairURL string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		clearEnv(t)
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, "qwen-home")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		if routeURL != "" {
			t.Setenv("D15_ROUTE", routeURL)
		}
		if pairURL != "" {
			t.Setenv("D15_PAIR", "west="+pairURL)
		}
		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	t.Run("HIGH 2: --input-type validated against executed ESM vs CJS entry script", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		esmDir := filepath.Join(tmp, "esm-pkg")
		cjsDir := filepath.Join(tmp, "cjs-pkg")
		linkDir := filepath.Join(tmp, "bin")
		for _, d := range []string{esmDir, cjsDir, linkDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(esmDir, "package.json"), []byte(`{"name":"esm-pkg","type":"module"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		esmJS := filepath.Join(esmDir, "cli-entry.js")
		if err := os.WriteFile(esmJS, []byte("console.log('esm-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		esmLink := filepath.Join(linkDir, "esm-link.js")
		if err := os.Symlink(esmJS, esmLink); err != nil {
			t.Fatal(err)
		}
		mjsFile := filepath.Join(cjsDir, "entry.mjs")
		cjsFile := filepath.Join(cjsDir, "entry.cjs")
		plainJS := filepath.Join(cjsDir, "entry.js")
		for _, p := range []string{mjsFile, cjsFile, plainJS} {
			if err := os.WriteFile(p, []byte("console.log('ok');\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "esm_pkg_js_input_type_module_nonexec", nodeArgs: []string{"--input-type=module", esmJS}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "esm_pkg_js_input_type_commonjs_nonexec", nodeArgs: []string{"--input-type=commonjs", esmJS}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "esm_symlink_input_type_module_nonexec", nodeArgs: []string{"--input-type=module", esmLink}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "esm_symlink_preserve_symlinks_main_valid", nodeArgs: []string{"--preserve-symlinks-main", "--input-type=module", esmLink}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "mjs_input_type_module_nonexec", nodeArgs: []string{"--input-type=module", mjsFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "mjs_input_type_commonjs_nonexec", nodeArgs: []string{"--input-type=commonjs", mjsFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "cjs_input_type_module_valid", nodeArgs: []string{"--input-type=module", cjsFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "plain_js_input_type_module_valid", nodeArgs: []string{"--input-type=module", plainJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "plain_js_input_type_commonjs_valid", nodeArgs: []string{"--input-type=commonjs", plainJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithScript(tc.nodeArgs, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithScript(%v) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}

		// Relative script path with --input-type stays opaque.
		if got := validateNodeLauncherArgsWithScript([]string{"--input-type=module", "./cli.js"}, true, ""); got != nodeArgsOpaque {
			t.Fatalf("relative script with --input-type = %v, want nodeArgsOpaque", got)
		}

		// Direct shebang inside ESM package with --input-type=module must be classified non-exec.
		shebangBin := filepath.Join(esmDir, "qwen")
		if err := os.WriteFile(shebangBin, []byte(fmt.Sprintf("#!%s --input-type=module\nconsole.log('no');\n", hostNode)), 0o755); err != nil {
			t.Fatal(err)
		}
		mode, status := detectQwenLauncherRuntime(map[string]string{"PATH": esmDir + ":/usr/bin:/bin"})
		if mode != qwenEnvEqualsUnknown || status != qwenLauncherNonExec {
			t.Fatalf("direct shebang ESM --input-type=module = (%v, %v), want (unknown, nonexec)", mode, status)
		}

		// Real installed Qwen Code ESM cli-entry.js (when present on host) must exit 1 and be non-exec!
		if qwenPath, qerr := exec.LookPath("qwen"); qerr == nil {
			if realQwen, rerr := filepath.EvalSymlinks(qwenPath); rerr == nil && strings.HasSuffix(realQwen, ".js") {
				if isESM, known := isNodeESMEntryScript(realQwen, false); known && isESM {
					binDir := t.TempDir()
					script := fmt.Sprintf("#!/bin/sh\nexec %q --input-type=module %q \"$@\"\n", hostNode, realQwen)
					if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
						t.Fatal(err)
					}
					cmd := exec.Command(hostNode, "--input-type=module", realQwen, "--version")
					out, runErr := cmd.CombinedOutput()
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) || ee.ExitCode() != 1 || !strings.Contains(string(out), "ERR_INPUT_TYPE_NOT_ALLOWED") {
						t.Fatalf("real node --input-type=module %s = (%q, %v), want exit 1 ERR_INPUT_TYPE_NOT_ALLOWED", realQwen, string(out), runErr)
					}
					m, st := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
					if m != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
						t.Fatalf("installed Qwen ESM --input-type=module = (%v, %v), want (unknown, nonexec)", m, st)
					}
					qHome, wsDir, root := setupQwenEnv(t, binDir, "http://127.0.0.1:38471/v1", "")
					if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
						[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
						t.Fatal(err)
					}
					snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
					if lerr == nil || !snap.NonExecLauncher {
						t.Fatalf("installed Qwen ESM --input-type=module snap = (lerr=%v, NonExec=%v), want non-nil err + NonExec=true", lerr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint on non-exec ESM --input-type = (%q, %v), want (\"\", false)", ep, ok)
					}
				}
			}
		}
	})

	t.Run("HIGH 3: exact Node v22 ParseHostPort validation on inspector options", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('insp-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Unit checks on isValidNodeInspectorHostPort
		for _, valid := range []string{"0", "1024", "9229", "65535", "127.0.0.1:0", "127.0.0.1:9229", "[::1]:9229", "[::1]", "localhost:", "127.0.0.1:abc"} {
			if !isValidNodeInspectorHostPort(valid) {
				t.Fatalf("isValidNodeInspectorHostPort(%q) = false, want true", valid)
			}
		}
		for _, invalid := range []string{"1", "80", "1023", "65536", "999999999999999999999", "127.0.0.1:80", "127.0.0.1:65536", "[::1]:65536", "[::1]:80"} {
			if isValidNodeInspectorHostPort(invalid) {
				t.Fatalf("isValidNodeInspectorHostPort(%q) = true, want false", invalid)
			}
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "inspect_65536_nonexec", nodeArgs: []string{"--inspect=65536", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_80_nonexec", nodeArgs: []string{"--inspect=80", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_host_65536_nonexec", nodeArgs: []string{"--inspect=127.0.0.1:65536", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_brk_65536_nonexec", nodeArgs: []string{"--inspect-brk=65536", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_wait_80_nonexec", nodeArgs: []string{"--inspect-wait=80", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_port_65536_nonexec", nodeArgs: []string{"--inspect-port=65536", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_port_80_nonexec", nodeArgs: []string{"--inspect-port=80", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "debug_port_65536_nonexec", nodeArgs: []string{"--debug-port=65536", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_port_0_valid", nodeArgs: []string{"--inspect-port=0", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_port_9229_valid", nodeArgs: []string{"--inspect-port=9229", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_port_ipv6_valid", nodeArgs: []string{"--inspect-port=[::1]:9229", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_port_space_empty_valid", nodeArgs: []string{"--inspect-port", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.nodeArgs, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 4: option-looking token after space-separated 1-arg Node option", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('arg-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "conditions_followed_by_flag_nonexec", nodeArgs: []string{"--conditions", "--no-warnings", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "short_C_followed_by_dash_nonexec", nodeArgs: []string{"-C", "-x", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "title_followed_by_single_dash_nonexec", nodeArgs: []string{"--title", "-", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "v8_pool_size_space_neg1_nonexec", nodeArgs: []string{"--v8-pool-size", "-1", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "v8_pool_size_eq_neg1_valid", nodeArgs: []string{"--v8-pool-size=-1", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "conditions_eq_production_valid", nodeArgs: []string{"--conditions=production", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "title_space_empty_still_valid", nodeArgs: []string{"--title", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.nodeArgs, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 5: mutually exclusive Node v22 CA and TLS option combinations", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ca-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "bundled_and_openssl_ca_nonexec", nodeArgs: []string{"--use-bundled-ca", "--use-openssl-ca", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "openssl_and_bundled_ca_reverse_nonexec", nodeArgs: []string{"--use-openssl-ca", "--use-bundled-ca", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "bundled_eq_false_and_openssl_eq_false_nonexec", nodeArgs: []string{"--use-bundled-ca=false", "--use-openssl-ca=false", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "tls_min13_and_max12_nonexec", nodeArgs: []string{"--tls-min-v1.3", "--tls-max-v1.2", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "tls_max12_and_min13_reverse_nonexec", nodeArgs: []string{"--tls-max-v1.2=true", "--tls-min-v1.3=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "bundled_ca_alone_valid", nodeArgs: []string{"--use-bundled-ca", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "bundled_and_system_ca_valid", nodeArgs: []string{"--use-bundled-ca", "--use-system-ca", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.nodeArgs, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 6: profiling/permission/heap companion dependencies and benign Node v22 flags", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('prof-ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeArgs     []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "cpu_prof_and_dir_valid", nodeArgs: []string{"--cpu-prof", "--cpu-prof-dir=" + tmp, scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_dir_before_cpu_prof_valid", nodeArgs: []string{"--cpu-prof-dir=" + tmp, "--cpu-prof", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_dir_alone_nonexec", nodeArgs: []string{"--cpu-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_500_alone_nonexec", nodeArgs: []string{"--cpu-prof-interval=500", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_default_1000_alone_valid", nodeArgs: []string{"--cpu-prof-interval=1000", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_and_dir_valid", nodeArgs: []string{"--heap-prof", "--heap-prof-dir=" + tmp, scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_dir_alone_nonexec", nodeArgs: []string{"--heap-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "heap_prof_interval_512_alone_nonexec", nodeArgs: []string{"--heap-prof-interval=512", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "heap_prof_interval_default_524288_alone_valid", nodeArgs: []string{"--heap-prof-interval=524288", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_interval_512_valid", nodeArgs: []string{"--heap-prof", "--heap-prof-dir=" + tmp, "--heap-prof-interval=512", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "allow_fs_read_alone_nonexec", nodeArgs: []string{"--allow-fs-read=*", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "allow_fs_write_alone_nonexec", nodeArgs: []string{"--allow-fs-write=*", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "permission_and_allow_fs_read_nonexec", nodeArgs: []string{"--permission", "--allow-fs-read=*", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "permission_alone_nonexec", nodeArgs: []string{"--permission", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_non_pow2_nonexec", nodeArgs: []string{"--secure-heap=3", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_valid", nodeArgs: []string{"--secure-heap=4096", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_min_valid", nodeArgs: []string{"--secure-heap-min=2", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_sigusr2_valid", nodeArgs: []string{"--heapsnapshot-signal=SIGUSR2", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_sigkill_nonexec", nodeArgs: []string{"--heapsnapshot-signal=SIGKILL", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "heapsnapshot_signal_bogus_nonexec", nodeArgs: []string{"--heapsnapshot-signal=BOGUS", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "trace_exit_valid", nodeArgs: []string{"--trace-exit", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "trace_promises_valid", nodeArgs: []string{"--trace-promises", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "interpreted_frames_native_stack_bare_valid", nodeArgs: []string{"--interpreted-frames-native-stack", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "interpreted_frames_native_stack_eq_nonexec", nodeArgs: []string{"--interpreted-frames-native-stack=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(hostNode, tc.nodeArgs...)
				out, runErr := cmd.CombinedOutput()
				gotExit := 0
				if runErr != nil {
					var ee *exec.ExitError
					if !errors.As(runErr, &ee) {
						t.Fatalf("exec node %v failed: %v", tc.nodeArgs, runErr)
					}
					gotExit = ee.ExitCode()
				}
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.nodeArgs, gotExit, string(out), tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.nodeArgs, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.nodeArgs, got, tc.wantStatus)
				}
			})
		}

		// Negative --heap-prof-interval and --secure-heap abort Node -> must be nodeArgsNonExec.
		if got := validateNodeLauncherArgs([]string{"--heap-prof", "--heap-prof-interval=-1", scriptFile}, true); got != nodeArgsNonExec {
			t.Fatalf("--heap-prof-interval=-1 = %v, want nodeArgsNonExec", got)
		}
		if got := validateNodeLauncherArgs([]string{"--secure-heap=-4", scriptFile}, true); got != nodeArgsNonExec {
			t.Fatalf("--secure-heap=-4 = %v, want nodeArgsNonExec", got)
		}

		// End-to-end glibc locality check for --cpu-prof --cpu-prof-dir and --trace-exit vs non-exec --cpu-prof-dir alone.
		wantPair := "http://127.0.0.1:38472/v1"
		wantRoute := "http://127.0.0.1:38473/v1"
		for _, validArgs := range [][]string{
			{"--cpu-prof", "--cpu-prof-dir=" + tmp},
			{"--heap-prof", "--heap-prof-dir=" + tmp},
			{"--trace-exit"},
		} {
			binDir := t.TempDir()
			var parts []string
			parts = append(parts, fmt.Sprintf("%q", hostNode))
			for _, a := range validArgs {
				parts = append(parts, fmt.Sprintf("'%s'", a))
			}
			parts = append(parts, fmt.Sprintf("%q", scriptFile))
			script := "#!/bin/sh\nexec " + strings.Join(parts, " ") + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			qHome, wsDir, root := setupQwenEnv(t, binDir, "", wantPair)
			if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
				[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
			if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
				t.Fatalf("valid %v LoadEffectiveQwenSettingsInRoot = (%v, %v, NonExec=%v)", validArgs, lerr, snap.LoadErr, snap.NonExecLauncher)
			}
			if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantPair {
				t.Fatalf("valid %v ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", validArgs, ep, ok, wantPair)
			}
		}

		// Bare --cpu-prof-dir alone on ordinary endpoint must mark NonExecLauncher and fail closed.
		binDir := t.TempDir()
		script := fmt.Sprintf("#!/bin/sh\nexec %q '--cpu-prof-dir=%s' %q \"$@\"\n", hostNode, tmp, scriptFile)
		if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		qHome, wsDir, root := setupQwenEnv(t, binDir, wantRoute, "")
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr == nil || !snap.NonExecLauncher {
			t.Fatalf("bare --cpu-prof-dir snap = (lerr=%v, NonExec=%v), want non-nil err + NonExec=true", lerr, snap.NonExecLauncher)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
			t.Fatalf("bare --cpu-prof-dir ResolveQwenActiveEndpoint = (%q, %v), want (\"\", false)", ep, ok)
		}
	})
}

func TestFix48NodeOptionsTwoStageSecureHeapSignalsAndPermission(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific Qwen launcher runtime tests")
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	setupQwenEnv := func(t *testing.T, binDir, routeURL, pairURL, nodeOpts string) (qHome, wsDir string, root *os.Root) {
		t.Helper()
		homeDir := t.TempDir()
		qHome = filepath.Join(homeDir, ".qwen")
		sysDir := filepath.Join(homeDir, "sys")
		wsDir = t.TempDir()
		for _, d := range []string{qHome, sysDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("HOME", homeDir)
		t.Setenv("QWEN_HOME", qHome)
		t.Setenv("OPENAI_API_KEY", "dummy-key")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
		t.Setenv("NODE_OPTIONS", nodeOpts)
		if routeURL != "" {
			t.Setenv("D15_ROUTE", routeURL)
		}
		if pairURL != "" {
			t.Setenv("D15_PAIR", "west="+pairURL)
		}
		var err error
		root, err = os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "NODE_OPTIONS=") {
				continue
			}
			env = append(env, kv)
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec node %v (NODE_OPTIONS=%q) failed: %v", args, nodeOpts, err)
		}
		return ee.ExitCode(), string(out)
	}

	t.Run("HIGH 2 unit: parseNodeOptionsEnvVar matches Node v22 ParseNodeOptionsEnvVar", func(t *testing.T) {
		cases := []struct {
			raw    string
			want   []string
			wantOK bool
		}{
			{raw: "", want: nil, wantOK: true},
			{raw: "   ", want: nil, wantOK: true},
			{raw: "--no-warnings --cpu-prof", want: []string{"--no-warnings", "--cpu-prof"}, wantOK: true},
			{raw: `--title="hello world" --no-warnings`, want: []string{"--title=hello world", "--no-warnings"}, wantOK: true},
			{raw: `--title="a\"b\\c"`, want: []string{`--title=a"b\c`}, wantOK: true},
			{raw: `'--no-warnings'`, want: []string{`'--no-warnings'`}, wantOK: true},
			{raw: `--title=""`, want: []string{"--title="}, wantOK: true},
			{raw: `--title "" --no-warnings`, want: []string{"--title", "--no-warnings"}, wantOK: true},
			{raw: `--title=a\ b`, want: []string{`--title=a\`, "b"}, wantOK: true},
			{raw: `"--unterminated`, want: nil, wantOK: false},
			{raw: `--title="bad\`, want: nil, wantOK: false},
			{raw: "--no-warnings\x00--cpu-prof", want: nil, wantOK: false},
		}
		for _, tc := range cases {
			got, ok := parseNodeOptionsEnvVar(tc.raw)
			if ok != tc.wantOK {
				t.Fatalf("parseNodeOptionsEnvVar(%q) ok = %v, want %v (got=%v)", tc.raw, ok, tc.wantOK, got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("parseNodeOptionsEnvVar(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("parseNodeOptionsEnvVar(%q)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
				}
			}
		}
	})

	t.Run("HIGH 2: NODE_OPTIONS two-stage evaluation, disallowed flags, and env isolation", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		esmDir := filepath.Join(tmp, "esm")
		cjsDir := filepath.Join(tmp, "cjs")
		for _, d := range []string{esmDir, cjsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(esmDir, "package.json"), []byte(`{"type":"module"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		esmJS := filepath.Join(esmDir, "cli-entry.js")
		cjsJS := filepath.Join(cjsDir, "entry.js")
		for _, p := range []string{esmJS, cjsJS} {
			if err := os.WriteFile(p, []byte("console.log('ok');\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Disallowed flags in NODE_OPTIONS must exit 9 on real Node and return nodeArgsNonExec.
		for _, dis := range []string{
			"-v", "--version", "-h", "--help", "-c", "--check",
			"-i", "--interactive", "-e=1", "--eval=1", "-p=1", "--print=1",
			"--prof", "--test", "--watch", "--run", "--",
			"--experimental-inspector-network-resource",
			"--experimental-network-inspection",
			"--experimental-test-module-mocks",
			"--experimental-worker-inspection",
			`"--unterminated`,
		} {
			exitCode, out := runNode(t, dis, []string{cjsJS})
			if exitCode != 9 {
				t.Fatalf("real node NODE_OPTIONS=%q exit=%d (out=%q), want 9", dis, exitCode, out)
			}
			if got := validateNodeLauncherArgsWithEnv([]string{cjsJS}, dis, true, ""); got != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgsWithEnv(NODE_OPTIONS=%q) = %v, want nodeArgsNonExec", dis, got)
			}
		}

		// Two-stage interaction cases verified against real Node v22.
		cases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "cpu_prof_in_env_dir_in_cli_valid", nodeOpts: "--cpu-prof", args: []string{"--cpu-prof-dir=" + tmp, cjsJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_dir_in_env_prof_in_cli_fails_stage1", nodeOpts: "--cpu-prof-dir=" + tmp, args: []string{"--cpu-prof", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_500_in_env_prof_in_cli_fails_stage1", nodeOpts: "--cpu-prof-interval=500", args: []string{"--cpu-prof", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_500_in_env_1000_in_cli_fails_stage1", nodeOpts: "--cpu-prof-interval=500", args: []string{"--cpu-prof-interval=1000", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "disable_proto_typo_in_env_throw_in_cli_fails_stage1", nodeOpts: "--disable-proto=typo", args: []string{"--disable-proto=throw", cjsJS}, wantExitCode: 12, wantStatus: nodeArgsNonExec},
			{name: "bundled_ca_in_env_openssl_ca_in_cli_fails_stage2", nodeOpts: "--use-bundled-ca", args: []string{"--use-openssl-ca", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "input_type_module_in_env_esm_entry_fails_post_stage2", nodeOpts: "--input-type=module", args: []string{esmJS}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "input_type_module_in_env_cleared_in_cli_not_nonexec", nodeOpts: "--input-type=module", args: []string{"--input-type", "", esmJS}, wantExitCode: 0, wantStatus: nodeArgsOpaque},
			{name: "input_type_module_in_env_cjs_entry_valid", nodeOpts: "--input-type=module", args: []string{cjsJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "dns_result_order_bad_in_env_overridden_in_cli_valid", nodeOpts: "--dns-result-order=bad", args: []string{"--dns-result-order=verbatim", cjsJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_bogus_in_env_overridden_in_cli_valid", nodeOpts: "--heapsnapshot-signal=BOGUS", args: []string{"--heapsnapshot-signal=SIGUSR2", cjsJS}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_in_env_min_3_in_cli_nonexec", nodeOpts: "--secure-heap=4096", args: []string{"--secure-heap-min=3", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_min_3_in_env_heap_4096_in_cli_nonexec", nodeOpts: "--secure-heap-min=3", args: []string{"--secure-heap=4096", cjsJS}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node NODE_OPTIONS=%q args=%v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(args=%v, nodeOpts=%q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}

		// Isolated env map (non-nil without NODE_OPTIONS) must NEVER leak host NODE_OPTIONS.
		t.Setenv("NODE_OPTIONS", "--version")
		isoBin := t.TempDir()
		if err := os.WriteFile(filepath.Join(isoBin, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", hostNode, cjsJS)), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{"PATH": isoBin + ":/usr/bin:/bin"}); mode != qwenEnvEqualsValuePrefix || st != qwenLauncherNormal {
			t.Fatalf("isolated env map leaked host NODE_OPTIONS: got (%v, %v), want (glibc, normal)", mode, st)
		}

		// Direct #!/usr/bin/env node on ESM entry with NODE_OPTIONS=--input-type=module -> non-exec.
		envShebangESM := filepath.Join(esmDir, "qwen")
		if err := os.WriteFile(envShebangESM, []byte("#!/usr/bin/env node\nconsole.log('no');\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		nodeDir := filepath.Dir(hostNode)
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         esmDir + ":" + nodeDir + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--input-type=module",
		}); mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
			t.Fatalf("env node shebang ESM with NODE_OPTIONS=--input-type=module = (%v, %v), want (unknown, nonexec)", mode, st)
		}

		// Chained qwen wrapper preserves NODE_OPTIONS into inner #!/usr/bin/env node ESM entry.
		outerBin := t.TempDir()
		if err := os.WriteFile(filepath.Join(outerBin, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", envShebangESM)), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         outerBin + ":" + nodeDir + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--input-type=module",
		}); mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
			t.Fatalf("chained qwen wrapper with NODE_OPTIONS=--input-type=module = (%v, %v), want (unknown, nonexec)", mode, st)
		}

		// Direct #!<abs-node> shebang (empty rest) with NODE_OPTIONS=--input-type=module on ESM -> non-exec.
		directESMDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(directESMDir, "package.json"), []byte(`{"type":"module"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directESMDir, "qwen"), []byte(fmt.Sprintf("#!%s\nconsole.log('no');\n", hostNode)), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         directESMDir + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--input-type=module",
		}); mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
			t.Fatalf("direct #!<node> ESM with NODE_OPTIONS=--input-type=module = (%v, %v), want (unknown, nonexec)", mode, st)
		}

		// Direct #!<abs-node> /abs/dispatch.cjs with NODE_OPTIONS=--version -> non-exec.
		dispDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dispDir, "qwen"), []byte(fmt.Sprintf("#!%s %s\n", hostNode, cjsJS)), 0o755); err != nil {
			t.Fatal(err)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         dispDir + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--version",
		}); mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
			t.Fatalf("direct #!<node> dispatcher with NODE_OPTIONS=--version = (%v, %v), want (unknown, nonexec)", mode, st)
		}

		// Direct ELF fallback (no qwen in PATH, only node) honors NODE_OPTIONS.
		onlyNodeDir := t.TempDir()
		if err := os.Symlink(hostNode, filepath.Join(onlyNodeDir, "node")); err != nil {
			t.Fatal(err)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         onlyNodeDir,
			"NODE_OPTIONS": "--cpu-prof-dir=" + tmp,
		}); mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
			t.Fatalf("node fallback with NODE_OPTIONS=--cpu-prof-dir = (%v, %v), want (unknown, nonexec)", mode, st)
		}
		if mode, st := detectQwenLauncherRuntime(map[string]string{
			"PATH":         onlyNodeDir,
			"NODE_OPTIONS": "--no-warnings",
		}); mode != qwenEnvEqualsValuePrefix || st != qwenLauncherNormal {
			t.Fatalf("node fallback with NODE_OPTIONS=--no-warnings = (%v, %v), want (glibc, normal)", mode, st)
		}

		// End-to-end LoadEffectiveQwenSettingsInRoot for H2a (NODE_OPTIONS=--cpu-prof + CLI --cpu-prof-dir -> glibc local).
		h2aBin := t.TempDir()
		if err := os.WriteFile(filepath.Join(h2aBin, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q '--cpu-prof-dir=%s' %q \"$@\"\n", hostNode, tmp, cjsJS)), 0o755); err != nil {
			t.Fatal(err)
		}
		wantPair := "http://127.0.0.1:38481/v1"
		qHome, wsDir, root := setupQwenEnv(t, h2aBin, "", wantPair, "--cpu-prof")
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_PAIR=west}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
			t.Fatalf("H2a snap = (lerr=%v, snapErr=%v, NonExec=%v), want valid", lerr, snap.LoadErr, snap.NonExecLauncher)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != wantPair {
			t.Fatalf("H2a ResolveQwenActiveEndpoint = (%q, %v), want (%q, true)", ep, ok, wantPair)
		}
	})

	t.Run("HIGH 3 & HIGH 4 & HIGH 5: last-value-wins scalars, --secure-heap-min pow2, and SIGIOT/SIGPOLL", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			// HIGH 3: last-value-wins final scalar validation
			{name: "cpu_prof_interval_500_then_1000_valid", args: []string{"--cpu-prof-interval=500", "--cpu-prof-interval=1000", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_dir_cleared_valid", args: []string{"--cpu-prof-dir=" + tmp, "--cpu-prof-dir", "", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_interval_1024_then_524288_valid", args: []string{"--heap-prof-interval=1024", "--heap-prof-interval=524288", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "disable_proto_typo_then_throw_valid", args: []string{"--disable-proto=typo", "--disable-proto=throw", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "max_old_pct_101_then_50_valid", args: []string{"--max-old-space-size-percentage=101", "--max-old-space-size-percentage=50", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_3_then_4096_valid", args: []string{"--secure-heap=3", "--secure-heap=4096", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_3_then_8_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=3", "--secure-heap-min=8", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_port_65536_then_9229_still_nonexec", args: []string{"--inspect-port=65536", "--inspect-port=9229", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			// HIGH 4: --secure-heap-min power-of-two rules
			{name: "secure_heap_4096_min_3_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=3", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_8_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=8", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_2_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=2", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_1_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=1", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_0_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=0", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_neg3_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=-3", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_abc_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=abc", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_min_3_alone_valid", args: []string{"--secure-heap-min=3", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_0_min_3_valid", args: []string{"--secure-heap=0", "--secure-heap-min=3", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			// HIGH 5: Linux signal aliases SIGIOT & SIGPOLL
			{name: "heapsnapshot_signal_sigiot_valid", args: []string{"--heapsnapshot-signal=SIGIOT", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_sigpoll_valid", args: []string{"--heapsnapshot-signal=SIGPOLL", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_sigabrt_valid", args: []string{"--heapsnapshot-signal=SIGABRT", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heapsnapshot_signal_sigstop_nonexec", args: []string{"--heapsnapshot-signal=SIGSTOP", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "heapsnapshot_signal_sigcld_nonexec", args: []string{"--heapsnapshot-signal=SIGCLD", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "heapsnapshot_signal_sigemt_nonexec", args: []string{"--heapsnapshot-signal=SIGEMT", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "heapsnapshot_signal_siginfo_nonexec", args: []string{"--heapsnapshot-signal=SIGINFO", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotExit, out := runNode(t, "", tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.args, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.args, got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 6: Node Permission Model unconditionally breaks Qwen startup on fresh home", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Pure validator checks (CLI and NODE_OPTIONS).
		for _, args := range [][]string{
			{"--permission", scriptFile},
			{"--permission=true", scriptFile},
			{"--experimental-permission", scriptFile},
			{"--permission", "--allow-fs-read=" + tmp, scriptFile},
			{"--permission", "--allow-fs-read=*", scriptFile},
			{"--permission", "--allow-fs-read=*", "--allow-fs-write=*", scriptFile},
			{"--permission", "--allow-fs-read=*", "--allow-fs-write=*", "--allow-child-process", "--allow-worker", "--allow-addons", "--allow-wasi", scriptFile},
		} {
			if got := validateNodeLauncherArgs(args, true); got != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgs(%v) = %v, want nodeArgsNonExec", args, got)
			}
		}
		if got := validateNodeLauncherArgsWithEnv([]string{scriptFile}, "--permission --allow-fs-read=* --allow-fs-write=*", true, ""); got != nodeArgsNonExec {
			t.Fatalf("NODE_OPTIONS=--permission ... = %v, want nodeArgsNonExec", got)
		}

		// Real fresh-home Qwen Code startup regression (when installed on host).
		qwenPath, qerr := exec.LookPath("qwen")
		if qerr != nil {
			t.Skip("installed qwen binary not found in PATH")
		}
		realQwen, rerr := filepath.EvalSymlinks(qwenPath)
		if rerr != nil || !strings.HasSuffix(realQwen, ".js") {
			t.Skip("installed qwen is not a Node JS entrypoint")
		}
		permCases := []struct {
			name  string
			flags []string
		}{
			{name: "bare_permission", flags: []string{"--permission"}},
			{name: "permission_read_dir", flags: []string{"--permission", "--allow-fs-read=" + tmp}},
			{name: "permission_read_star", flags: []string{"--permission", "--allow-fs-read=*"}},
			{name: "permission_read_write_star", flags: []string{"--permission", "--allow-fs-read=*", "--allow-fs-write=*"}},
			{name: "experimental_permission_read_write_star", flags: []string{"--experimental-permission", "--allow-fs-read=*", "--allow-fs-write=*"}},
		}
		for _, tc := range permCases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				var parts []string
				parts = append(parts, fmt.Sprintf("%q", hostNode))
				for _, f := range tc.flags {
					parts = append(parts, fmt.Sprintf("'%s'", f))
				}
				parts = append(parts, fmt.Sprintf("%q", realQwen))
				wrapperPath := filepath.Join(binDir, "qwen")
				if err := os.WriteFile(wrapperPath, []byte("#!/bin/sh\nexec "+strings.Join(parts, " ")+" \"$@\"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				qHome, wsDir, root := setupQwenEnv(t, binDir, "http://127.0.0.1:38482/v1", "", "")
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
					t.Fatal(err)
				}

				// Confirm real Qwen fails startup with exit 1 on this fresh home.
				cmd := exec.Command(wrapperPath, "-p", "ping")
				cmd.Dir = wsDir
				out, runErr := cmd.CombinedOutput()
				var ee *exec.ExitError
				if !errors.As(runErr, &ee) || ee.ExitCode() != 1 {
					t.Fatalf("real fresh-home Qwen with %v = (err=%v, out=%q), want exit 1", tc.flags, runErr, string(out))
				}

				// Confirm static launcher classification and settings resolver mark non-exec.
				mode, st := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != qwenEnvEqualsUnknown || st != qwenLauncherNonExec {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (unknown, nonexec)", tc.name, mode, st)
				}
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if lerr == nil || !snap.NonExecLauncher {
					t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, NonExec=%v), want err + NonExec=true", tc.name, lerr, snap.NonExecLauncher)
				}
				if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
					t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (\"\", false)", tc.name, ep, ok)
				}
			})
		}
	})
}

func TestFix49QwenLauncherGlobsNumericAndBooleanParity(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific launcher classification tests")
	}
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("host node not found in PATH")
	}
	hasGlibcNode := classifyLinuxExecutable(hostNode, os.Getenv("PATH"), 0) == qwenEnvEqualsValuePrefix

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "NODE_OPTIONS=") {
				env = append(env, kv)
			}
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		if runErr == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(runErr, &ee) {
			t.Fatalf("exec node %v failed: %v", args, runErr)
		}
		return ee.ExitCode(), string(out)
	}

	setupQwenEnv := func(t *testing.T, binDir, routeURL, pairURL, nodeOpts string) (string, string, *os.Root) {
		t.Helper()
		home := t.TempDir()
		qHome := filepath.Join(home, ".qwen")
		if err := os.MkdirAll(qHome, 0o700); err != nil {
			t.Fatal(err)
		}
		wsDir := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("QWEN_HOME", "")
		t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(t.TempDir(), "no-sys.json"))
		t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(t.TempDir(), "no-def.json"))
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("OPENAI_API_KEY", "test-key")
		t.Setenv("OPENAI_MODEL", "station/weights")
		t.Setenv("D15_ROUTE", routeURL)
		t.Setenv("D15_PAIR", pairURL)
		t.Setenv("NODE_OPTIONS", nodeOpts)
		t.Setenv("PATH", binDir+":/usr/bin:/bin")
		root, err := os.OpenRoot(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return qHome, wsDir, root
	}

	t.Run("HIGH 1: unquoted shell globs preserve preceding/following flags while staying opaque on safe globs", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Compat wrapper parseSingleCommandShellLauncher still rejects unquoted globs.
		rawUnquoted := []byte(fmt.Sprintf("#!/bin/sh\nexec %q --permission --allow-fs-read=* %q \"$@\"\n", hostNode, scriptFile))
		if _, _, ok := parseSingleCommandShellLauncher(rawUnquoted); ok {
			t.Fatalf("parseSingleCommandShellLauncher unexpectedly accepted unquoted glob")
		}
		cmd, words, ok := parseSingleCommandShellLauncherWords(rawUnquoted)
		if !ok || cmd != hostNode || len(words) < 3 || words[0].glob || !words[1].glob || words[1].text != "--allow-fs-read=*" {
			t.Fatalf("parseSingleCommandShellLauncherWords = (%q, %+v, %v)", cmd, words, ok)
		}

		// Glob in command word -> rejected by parseSingleCommandShellLauncherWords (opaque).
		if _, _, ok := parseSingleCommandShellLauncherWords([]byte("#!/bin/sh\nexec node* --version /tmp/entry.js\n")); ok {
			t.Fatalf("parseSingleCommandShellLauncherWords accepted glob in command word")
		}
		if _, _, ok := parseSingleCommandShellLauncherWords([]byte("#!/bin/sh\nexec /usr/bin/env node* --version /tmp/entry.js\n")); ok {
			t.Fatalf("parseSingleCommandShellLauncherWords accepted glob in env target word")
		}

		cases := []struct {
			name       string
			line       string
			wantMode   qwenProcessEnvEqualsMode
			wantStatus qwenLauncherStatus
		}{
			{
				name:       "unquoted_permission_read_star_nonexec",
				line:       fmt.Sprintf("exec %q --permission --allow-fs-read=* %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_permission_read_write_star_nonexec",
				line:       fmt.Sprintf("exec %q --permission --allow-fs-read=* --allow-fs-write=* %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_read_star_before_permission_nonexec",
				line:       fmt.Sprintf("exec %q --allow-fs-read=* --permission %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_read_star_without_permission_nonexec",
				line:       fmt.Sprintf("exec %q --allow-fs-read=* %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_permission_bare_glob_script_nonexec",
				line:       fmt.Sprintf("exec %q --permission *.js \"$@\"", hostNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_permission_space_allow_fs_glob_nonexec",
				line:       fmt.Sprintf("exec %q --permission --allow-fs-read * %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "quoted_permission_read_write_star_nonexec",
				line:       fmt.Sprintf("exec %q '--permission' '--allow-fs-read=*' '--allow-fs-write=*' %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNonExec,
			},
			{
				name:       "unquoted_conditions_star_opaque",
				line:       fmt.Sprintf("exec %q --no-warnings --conditions=* %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "unquoted_bare_glob_after_safe_flag_opaque",
				line:       fmt.Sprintf("exec %q --no-warnings *.js", hostNode),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "quoted_title_star_valid_glibc",
				line:       fmt.Sprintf("exec %q --title='*' %q \"$@\"", hostNode, scriptFile),
				wantMode:   qwenEnvEqualsValuePrefix,
				wantStatus: qwenLauncherNormal,
			},
			{
				name:       "glob_in_command_opaque",
				line:       fmt.Sprintf("exec node* --version %q \"$@\"", scriptFile),
				wantMode:   qwenEnvEqualsUnknown,
				wantStatus: qwenLauncherNormal,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte("#!/bin/sh\n"+tc.line+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				mode, st := detectQwenLauncherRuntime(map[string]string{"PATH": binDir + ":/usr/bin:/bin"})
				if mode != tc.wantMode || st != tc.wantStatus {
					t.Fatalf("detectQwenLauncherRuntime(%s) = (%v, %v), want (%v, %v)", tc.name, mode, st, tc.wantMode, tc.wantStatus)
				}
			})
		}

		// End-to-end LoadEffectiveQwenSettingsInRoot with unquoted wildcard permission wrapper.
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q --permission --allow-fs-read=* --allow-fs-write=* %q \"$@\"\n", hostNode, scriptFile)), 0o755); err != nil {
			t.Fatal(err)
		}
		qHome, wsDir, root := setupQwenEnv(t, binDir, "http://127.0.0.1:38491/v1", "", "")
		if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
			[]byte(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":"${D15_ROUTE}"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
		if lerr == nil || !snap.NonExecLauncher {
			t.Fatalf("unquoted wildcard permission LoadEffectiveQwenSettingsInRoot = (lerr=%v, NonExec=%v), want err + NonExec=true", lerr, snap.NonExecLauncher)
		}
		if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
			t.Fatalf("unquoted wildcard permission ResolveQwenActiveEndpoint = (%q, %v), want (\"\", false)", ep, ok)
		}
	})

	t.Run("HIGH 3: exact C strtoull and strtoll base-10 numeric option parsing", func(t *testing.T) {
		uCases := []struct {
			in   string
			want uint64
		}{
			{"1000", 1000},
			{"+1000", 1000},
			{"  \t+1000", 1000},
			{"1000ms", 1000},
			{"500ms", 500},
			{"0x3e8", 0},
			{"abc", 0},
			{"", 0},
			{"-0", 0},
			{"-1", math.MaxUint64},
			{"99999999999999999999999999", math.MaxUint64},
			{"-99999999999999999999999999", math.MaxUint64},
		}
		for _, tc := range uCases {
			if got := parseCStrtoullBase10(tc.in); got != tc.want {
				t.Fatalf("parseCStrtoullBase10(%q) = %d, want %d", tc.in, got, tc.want)
			}
		}
		iCases := []struct {
			in   string
			want int64
		}{
			{"3", 3},
			{"+3", 3},
			{"  3", 3},
			{"3bytes", 3},
			{"8bytes", 8},
			{"0", 0},
			{"-3", -3},
			{"-4bytes", -4},
			{"0x3", 0},
			{"abc", 0},
			{"", 0},
			{"9223372036854775807", math.MaxInt64},
			{"9223372036854775808", math.MaxInt64},
			{"-9223372036854775808", math.MinInt64},
			{"-9223372036854775809", math.MinInt64},
		}
		for _, tc := range iCases {
			if got := parseCStrtollBase10(tc.in); got != tc.want {
				t.Fatalf("parseCStrtollBase10(%q) = %d, want %d", tc.in, got, tc.want)
			}
		}

		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		nodeCases := []struct {
			name         string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "cpu_prof_interval_plus1000_valid", args: []string{"--cpu-prof-interval=+1000", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_interval_space_plus1000_valid", args: []string{"--cpu-prof-interval=  +1000", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_interval_1000ms_valid", args: []string{"--cpu-prof-interval=1000ms", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "cpu_prof_interval_500ms_nonexec", args: []string{"--cpu-prof-interval=500ms", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_0x3e8_nonexec", args: []string{"--cpu-prof-interval=0x3e8", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_neg1_nonexec", args: []string{"--cpu-prof-interval=-1", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_interval_abc_nonexec", args: []string{"--cpu-prof-interval=abc", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "heap_prof_interval_plus524288_valid", args: []string{"--heap-prof-interval=+524288", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_interval_524288bytes_valid", args: []string{"--heap-prof-interval=524288bytes", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "heap_prof_interval_512ms_nonexec", args: []string{"--heap-prof-interval=512ms", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_3bytes_nonexec", args: []string{"--secure-heap=3bytes", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_plus3_nonexec", args: []string{"--secure-heap=+3", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_3bytes_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=3bytes", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_plus3_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=+3", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_space3_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=  3", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_8bytes_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=8bytes", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_0x3_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=0x3", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range nodeCases {
			t.Run(tc.name, func(t *testing.T) {
				gotExit, out := runNode(t, "", tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node %v exit=%d (out=%q), want %d", tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgs(tc.args, true); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgs(%v) = %v, want %v", tc.args, got, tc.wantStatus)
				}
			})
		}

		// Heap profiler interval boundary checks when --heap-prof is active.
		if got := validateNodeLauncherArgs([]string{"--heap-prof", "--heap-prof-interval=-1", scriptFile}, true); got != nodeArgsNonExec {
			t.Fatalf("--heap-prof --heap-prof-interval=-1 = %v, want nodeArgsNonExec", got)
		}
		if got := validateNodeLauncherArgs([]string{"--heap-prof", "--heap-prof-interval=0", scriptFile}, true); got != nodeArgsOpaque {
			t.Fatalf("--heap-prof --heap-prof-interval=0 = %v, want nodeArgsOpaque", got)
		}
		if got := validateNodeLauncherArgs([]string{"--heap-prof", "--heap-prof-interval=+1024bytes", scriptFile}, true); got != nodeArgsValid {
			t.Fatalf("--heap-prof --heap-prof-interval=+1024bytes = %v, want nodeArgsValid", got)
		}
	})

	t.Run("HIGH 4 & HIGH 5: unified positive/negated booleans and Qwen incompatibilities", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		boolCases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "cpu_prof_negated_before_dir_nonexec", args: []string{"--cpu-prof", "--no-cpu-prof", "--cpu-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "cpu_prof_negated_eq_false_before_dir_nonexec", args: []string{"--cpu-prof", "--no-cpu-prof=false", "--cpu-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "heap_prof_negated_before_dir_nonexec", args: []string{"--heap-prof", "--no-heap-prof", "--heap-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_enable_source_maps_valid", args: []string{"--no-enable-source-maps", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "bundled_ca_cleared_then_openssl_ca_valid", args: []string{"--use-bundled-ca", "--no-use-bundled-ca", "--use-openssl-ca", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "tls_min13_cleared_then_max12_valid", args: []string{"--tls-min-v1.3", "--no-tls-min-v1.3", "--tls-max-v1.2", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "version_cleared_by_no_version_valid", args: []string{"--version", "--no-version", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "short_v_cleared_by_no_version_valid", args: []string{"-v", "--no-version", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "help_cleared_by_no_help_valid", args: []string{"--help", "--no-help", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "short_c_cleared_by_no_check_valid", args: []string{"-c", "--no-check", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "warnings_positive_valid", args: []string{"--warnings", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_no_warnings_nonexec", args: []string{"--no-no-warnings", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_no_experimental_fetch_nonexec", args: []string{"--no-no-experimental-fetch", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_jitless_valid", args: []string{"--no-jitless", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "jitless_cleared_by_no_jitless_valid", args: []string{"--jitless", "--no-jitless", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_jitless_eq_true_nonexec", args: []string{"--no-jitless=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "permission_cleared_by_no_permission_valid", args: []string{"--permission", "--no-permission", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "permission_cleared_by_no_experimental_permission_valid", args: []string{"--permission", "--no-experimental-permission", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "experimental_permission_cleared_by_no_permission_valid", args: []string{"--experimental-permission", "--no-permission", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "permission_allow_fs_then_no_permission_nonexec", args: []string{"--permission", "--allow-fs-read=*", "--no-permission", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "no_experimental_fetch_nonexec", args: []string{"--no-experimental-fetch", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "no_experimental_fetch_cleared_by_experimental_fetch_valid", args: []string{"--no-experimental-fetch", "--experimental-fetch", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "jitless_nonexec", args: []string{"--jitless", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_version_disallowed", nodeOpts: "--no-version", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_help_disallowed", nodeOpts: "--no-help", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_interactive_disallowed", nodeOpts: "--no-interactive", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_prof_disallowed", nodeOpts: "--no-prof", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_check_disallowed", nodeOpts: "--no-check", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_v8_options_disallowed", nodeOpts: "--no-v8-options", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_permission_cleared_by_cli_valid", nodeOpts: "--permission", args: []string{"--no-permission", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_cpu_prof_cleared_by_cli_before_dir_nonexec", nodeOpts: "--cpu-prof", args: []string{"--no-cpu-prof", "--cpu-prof-dir=" + tmp, scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_fetch_cleared_by_cli_valid", nodeOpts: "--no-experimental-fetch", args: []string{"--experimental-fetch", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_jitless_cleared_by_cli_valid", nodeOpts: "--jitless", args: []string{"--no-jitless", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range boolCases {
			t.Run(tc.name, func(t *testing.T) {
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node (NODE_OPTIONS=%q) %v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(%v, %q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}
	})
}

func TestFix50QwenDiagnosticPathsWasmSecureHeapAndNoInspect(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
			}
		}
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "NODE_OPTIONS=") {
				env = append(env, kv)
			}
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec node %v failed: %v", args, err)
		}
		return ee.ExitCode(), string(out)
	}

	t.Run("HIGH 1: QwenLauncherDiagnosticFileRelPaths extracts configured diagnostic outputs cleanly", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		makeWrapper := func(t *testing.T, script string) string {
			t.Helper()
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}

		// 1. Wrapper with --cpu-prof --cpu-prof-name=qwen-profile.json.
		d1 := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-name=qwen-profile.json %q \"$@\"\n", hostNode, scriptFile))
		got := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": d1 + ":/usr/bin:/bin"}, wsDir)
		if !slices.Equal(got, []string{"qwen-profile.json"}) {
			t.Fatalf("cpu-prof custom name = %v, want [qwen-profile.json]", got)
		}

		// 2. Wrapper with --cpu-prof-dir, --heap-prof, --report-filename, --redirect-warnings, --tls-keylog, --experimental-webstorage --localstorage-file.
		d2 := makeWrapper(t, fmt.Sprintf(
			"#!/bin/sh\nexec %q --cpu-prof --cpu-prof-dir=profiles --cpu-prof-name=cpu.json --heap-prof --diagnostic-dir=diag --heap-prof-name=heap.json --report-dir=old --report-directory=rep --report-filename=r.json --redirect-warnings=warn.log --tls-keylog=tls.log --experimental-webstorage --localstorage-file=store.db %q \"$@\"\n",
			hostNode, scriptFile,
		))
		got2 := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": d2 + ":/usr/bin:/bin"}, wsDir)
		want2 := []string{"diag/heap.json", "profiles/cpu.json", "rep/r.json", "store.db", "tls.log", "warn.log"}
		if !slices.Equal(got2, want2) {
			t.Fatalf("multi diagnostic paths = %v, want %v", got2, want2)
		}

		// 3. Protected core paths, escaping paths, stdout/stderr, and disabled --cpu-prof are never returned.
		d3 := makeWrapper(t, fmt.Sprintf(
			"#!/bin/sh\nexec %q --cpu-prof --no-cpu-prof --cpu-prof-name=disabled.json --heap-prof --heap-prof-name=src/main.js --report-filename=stdout --redirect-warnings=../escape.log --tls-keylog=realism.json --localstorage-file=LMARK.JSON %q \"$@\"\n",
			hostNode, scriptFile,
		))
		got3 := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": d3 + ":/usr/bin:/bin"}, wsDir)
		if len(got3) != 0 {
			t.Fatalf("protected/escaping/disabled paths = %v, want empty", got3)
		}

		// 4. Multi-line opaque shell script STILL extracts diagnostic files from inherited NODE_OPTIONS.
		d4 := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexport FOO=1\nexec %q %q \"$@\"\n", hostNode, scriptFile))
		got4 := QwenLauncherDiagnosticFileRelPaths(map[string]string{
			"PATH":         d4 + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--cpu-prof --cpu-prof-name=from-env.json",
		}, wsDir)
		if !slices.Equal(got4, []string{"from-env.json"}) {
			t.Fatalf("multi-line wrapper + NODE_OPTIONS = %v, want [from-env.json]", got4)
		}

		// 5. Symlinked workDir resolves absolute path under realWS cleanly.
		symParent := t.TempDir()
		wsLink := filepath.Join(symParent, "ws-link")
		if err := os.Symlink(wsDir, wsLink); err != nil {
			t.Fatal(err)
		}
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		d5 := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-dir=%q --cpu-prof-name=real-prof.json %q \"$@\"\n", hostNode, realWS, scriptFile))
		got5 := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": d5 + ":/usr/bin:/bin"}, wsLink)
		if !slices.Equal(got5, []string{"real-prof.json"}) {
			t.Fatalf("symlinked workDir realWS path = %v, want [real-prof.json]", got5)
		}
	})

	t.Run("HIGH 2, HIGH 3, HIGH 4: expose-wasm, secure-heap-min clamping, and no-inspect / non-boolean negations", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			// HIGH 2: --expose-wasm / --no-expose-wasm
			{name: "no_expose_wasm_nonexec", args: []string{"--no-expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "no_expose_wasm_underscore_nonexec", args: []string{"--no_expose_wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "expose_wasm_valid", args: []string{"--expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "expose_wasm_underscore_valid", args: []string{"--expose_wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_expose_wasm_restored_valid", args: []string{"--no-expose-wasm", "--expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "expose_wasm_then_disabled_nonexec", args: []string{"--expose-wasm", "--no-expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "jitless_with_expose_wasm_still_nonexec", args: []string{"--jitless", "--expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "expose_wasm_eq_true_nonexec", args: []string{"--expose-wasm=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_expose_wasm_eq_true_nonexec", args: []string{"--no-expose-wasm=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_no_expose_wasm_nonexec", args: []string{"--no-no-expose-wasm", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_expose_wasm_disallowed", nodeOpts: "--expose-wasm", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_expose_wasm_disallowed", nodeOpts: "--no-expose-wasm", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},

			// HIGH 3: --secure-heap-min clamping to --secure-heap
			{name: "secure_heap_4096_min_4097_clamped_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=4097", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_8193_clamped_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=8193", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_4096_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=4096", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_4095_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=4095", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_3bytes_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=3bytes", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_4096_min_0_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=0", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_4096_min_neg1_valid", args: []string{"--secure-heap=4096", "--secure-heap-min=-1", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},

			// HIGH 4: --no-inspect / --no-inspect-brk / --no-inspect-wait and invalid non-boolean negations
			{name: "no_inspect_valid", args: []string{"--no-inspect", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_inspect_underscore_valid", args: []string{"--no_inspect", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_inspect_brk_valid", args: []string{"--no-inspect-brk", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_inspect_wait_valid", args: []string{"--no-inspect-wait", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "inspect_0_then_no_inspect_valid", args: []string{"--inspect=0", "--no-inspect", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_no_inspect_valid", nodeOpts: "--no-inspect", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_no_inspect_brk_valid", nodeOpts: "--no-inspect-brk", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_no_inspect_wait_valid", nodeOpts: "--no-inspect-wait", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_inspect_eq_true_nonexec", args: []string{"--no-inspect=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_eq_false_nonexec", args: []string{"--no-inspect=false", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_eq_empty_nonexec", args: []string{"--no-inspect=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_brk_eq_true_nonexec", args: []string{"--no-inspect-brk=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_wait_eq_true_nonexec", args: []string{"--no-inspect-wait=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_inspect_eq_true_nonexec", nodeOpts: "--no-inspect=true", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_no_inspect_nonexec", args: []string{"--no-no-inspect", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "inspect_65536_then_no_inspect_nonexec", args: []string{"--inspect=65536", "--no-inspect", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_port_nonexec", args: []string{"--no-inspect-port", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_inspect_port_eq_nonexec", args: []string{"--no-inspect-port=9229", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_debug_port_nonexec", args: []string{"--no-debug-port", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_title_nonexec", args: []string{"--no-title", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_title_eq_nonexec", args: []string{"--no-title=qwen", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_conditions_nonexec", args: []string{"--no-conditions", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_max_old_space_size_nonexec", args: []string{"--no-max-old-space-size", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_max_old_space_size_eq_nonexec", args: []string{"--no-max-old-space-size=1024", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node (NODE_OPTIONS=%q) %v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(%v, %q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}

		// End-to-end LoadEffectiveQwenSettingsInRoot verification on glibc-dependent ${D15_PAIR=west} and ${D15_ROUTE}.
		e2eCases := []struct {
			name        string
			flags       string
			expr        string
			wantNonExec bool
			wantEP      string
		}{
			{name: "no_expose_wasm_route_nonexec", flags: "--no-expose-wasm", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "no_expose_wasm_restored_pair_local", flags: "--no-expose-wasm --expose-wasm", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "secure_heap_4096_min_4097_pair_local", flags: "--secure-heap=4096 --secure-heap-min=4097", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "secure_heap_4096_min_4095_route_nonexec", flags: "--secure-heap=4096 --secure-heap-min=4095", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "no_inspect_pair_local", flags: "--no-inspect", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "inspect_0_no_inspect_pair_local", flags: "--inspect=0 --no-inspect", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "no_inspect_eq_true_route_nonexec", flags: "--no-inspect=true", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "inspect_65536_no_inspect_route_nonexec", flags: "--inspect=65536 --no-inspect", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
		}
		for _, tc := range e2eCases {
			t.Run("e2e_"+tc.name, func(t *testing.T) {
				clearEnv(t)
				binDir := t.TempDir()
				qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, tc.flags, scriptFile)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
					t.Fatal(err)
				}
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				wsDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", "http://127.0.0.1:38501/v1")
				t.Setenv("D15_PAIR", "west=http://127.0.0.1:38501/v1")
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.expr)), 0o600); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if tc.wantNonExec {
					if lerr == nil || !snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, NonExec=%v), want err + NonExec=true", tc.name, lerr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (\"\", false)", tc.name, ep, ok)
					}
				} else {
					if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, LoadErr=%v, NonExec=%v), want valid", tc.name, lerr, snap.LoadErr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != tc.wantEP {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (%q, true)", tc.name, ep, ok, tc.wantEP)
					}
				}
			})
		}
	})
}

func TestFix51MultilineDiagTraceCompactV8NegAndSecureHeapPersist(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
			}
		}
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "NODE_OPTIONS=") {
				env = append(env, kv)
			}
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec node %v failed: %v", args, err)
		}
		return ee.ExitCode(), string(out)
	}

	t.Run("HIGH 1 + HIGH 2: multiline diagnostic path extraction and trace-event-file-pattern without relaxing libc classification", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		makeWrapper := func(t *testing.T, script string) string {
			t.Helper()
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}

		// 1. Multiline export wrapper extracts both JSON and non-JSON custom filenames,
		// while classifyLinuxExecutableWithStatusAndNodeOpts remains strictly fail-closed.
		dMulti := makeWrapper(t, fmt.Sprintf("#!/bin/sh\n# launcher comment\nFOO=bar\nexport NO_COLOR=1\nexec %q --cpu-prof --cpu-prof-name=qwen-profile.json --redirect-warnings=warn.log --heap-prof --heap-prof-name=prof.out %q \"$@\"\n", hostNode, scriptFile))
		gotMulti := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": dMulti + ":/usr/bin:/bin"}, wsDir)
		wantMulti := []string{"prof.out", "qwen-profile.json", "warn.log"}
		if !slices.Equal(gotMulti, wantMulti) {
			t.Fatalf("multiline diagnostic paths = %v, want %v", gotMulti, wantMulti)
		}
		eqMode, lStatus := classifyLinuxExecutableWithStatusAndNodeOpts(filepath.Join(dMulti, "qwen"), dMulti+":/usr/bin:/bin", "", 0)
		if eqMode != qwenEnvEqualsUnknown || lStatus != qwenLauncherNormal {
			t.Fatalf("multiline classifyLinuxExecutableWithStatusAndNodeOpts = (%v, %v), want (unknown, normal)", eqMode, lStatus)
		}

		// 2. Complex multiline wrapper (conditional) still falls back safely to inherited NODE_OPTIONS.
		dComplex := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nif true; then\n  exec %q --cpu-prof --cpu-prof-name=ignored.json %q \"$@\"\nfi\n", hostNode, scriptFile))
		gotComplex := QwenLauncherDiagnosticFileRelPaths(map[string]string{
			"PATH":         dComplex + ":/usr/bin:/bin",
			"NODE_OPTIONS": "--cpu-prof --cpu-prof-name=env-only.json",
		}, wsDir)
		if !slices.Equal(gotComplex, []string{"env-only.json"}) {
			t.Fatalf("complex multiline fallback = %v, want [env-only.json]", gotComplex)
		}

		// 3. --trace-event-categories + --trace-event-file-pattern=timeline.json
		dTraceCat := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 --trace-event-file-pattern=timeline.json %q \"$@\"\n", hostNode, scriptFile))
		gotTraceCat := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": dTraceCat + ":/usr/bin:/bin"}, wsDir)
		if !slices.Equal(gotTraceCat, []string{"timeline.json"}) {
			t.Fatalf("trace-event-categories pattern = %v, want [timeline.json]", gotTraceCat)
		}

		// 4. --trace-events-enabled + --trace-event-file-pattern=traces/timeline.json
		dTraceEn := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled --trace-event-file-pattern=traces/timeline.json %q \"$@\"\n", hostNode, scriptFile))
		gotTraceEn := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": dTraceEn + ":/usr/bin:/bin"}, wsDir)
		if !slices.Equal(gotTraceEn, []string{"traces/timeline.json"}) {
			t.Fatalf("trace-events-enabled pattern = %v, want [traces/timeline.json]", gotTraceEn)
		}

		// 5. Template pattern containing ${pid}/${rotation} or pattern without tracing enabled is omitted.
		dTraceTpl := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled --trace-event-file-pattern=trace-${pid}.json %q \"$@\"\n", hostNode, scriptFile))
		if got := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": dTraceTpl + ":/usr/bin:/bin"}, wsDir); len(got) != 0 {
			t.Fatalf("trace pattern with ${pid} = %v, want empty", got)
		}
		dTracePatOnly := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-file-pattern=timeline.json %q \"$@\"\n", hostNode, scriptFile))
		if got := QwenLauncherDiagnosticFileRelPaths(map[string]string{"PATH": dTracePatOnly + ":/usr/bin:/bin"}, wsDir); len(got) != 0 {
			t.Fatalf("trace pattern without tracing enabled = %v, want empty", got)
		}
	})

	t.Run("HIGH 2, HIGH 3, HIGH 4: live Node parity for trace-events-enabled, V8 compact negation, and persisted secure-heap-min clamp", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			// HIGH 2: --trace-events-enabled
			{name: "trace_events_enabled_valid", args: []string{"--trace-events-enabled", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "trace_events_enabled_underscore_valid", args: []string{"--trace_events_enabled", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "trace_events_enabled_eq_val_valid", args: []string{"--trace-events-enabled=1", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "trace_events_enabled_eq_empty_nonexec", args: []string{"--trace-events-enabled=", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_trace_events_enabled_valid", nodeOpts: "--trace-events-enabled", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_trace_events_enabled_eq_val_valid", nodeOpts: "--trace-events-enabled=foo", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_trace_events_enabled_eq_empty_nonexec", nodeOpts: "--trace-events-enabled=", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_trace_events_enabled_nonexec", args: []string{"--no-trace-events-enabled", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_trace_events_enabled_eq_nonexec", args: []string{"--no-trace-events-enabled=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_no_trace_events_enabled_nonexec", nodeOpts: "--no-trace-events-enabled", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_notrace_events_enabled_nonexec", args: []string{"--notrace-events-enabled", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "double_no_trace_events_enabled_nonexec", args: []string{"--no-no-trace-events-enabled", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},

			// HIGH 3: V8 compact negation (--no<v8bool>) vs Node-native compact rejection
			{name: "compact_noexpose_wasm_nonexec", args: []string{"--noexpose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "compact_noexpose_wasm_underscore_nonexec", args: []string{"--noexpose_wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsNonExec},
			{name: "compact_noexpose_wasm_restored_valid", args: []string{"--noexpose-wasm", "--expose-wasm", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "compact_jitless_nojitless_valid", args: []string{"--jitless", "--nojitless", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "compact_noexpose_gc_valid", args: []string{"--noexpose-gc", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "compact_noprof_valid", args: []string{"--noprof", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "compact_noexpose_wasm_eq_nonexec", args: []string{"--noexpose-wasm=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_nojitless_eq_nonexec", args: []string{"--nojitless=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_compact_noexpose_wasm_nonexec", nodeOpts: "--noexpose-wasm", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_compact_nojitless_nonexec", nodeOpts: "--nojitless", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_compact_noexpose_gc_nonexec", nodeOpts: "--noexpose-gc", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_compact_noprof_nonexec", nodeOpts: "--noprof", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_options_hyphen_no_jitless_valid", nodeOpts: "--no-jitless", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "compact_noenable_source_maps_nonexec", args: []string{"--noenable-source-maps", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_noinspect_nonexec", args: []string{"--noinspect", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_noversion_nonexec", args: []string{"--noversion", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_notitle_nonexec", args: []string{"--notitle", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_nomax_old_space_size_nonexec", args: []string{"--nomax-old-space-size=1024", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "double_nonoexpose_wasm_nonexec", args: []string{"--nonoexpose-wasm", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "double_no_noexpose_wasm_nonexec", args: []string{"--no-noexpose-wasm", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "double_nono_expose_wasm_nonexec", args: []string{"--nono-expose-wasm", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "node_memory_debug_positive_still_valid", args: []string{"--node-memory-debug", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "no_node_memory_debug_nonexec", args: []string{"--no-node-memory-debug", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "compact_nonode_memory_debug_nonexec", args: []string{"--nonode-memory-debug", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},

			// HIGH 4: Persisted --secure-heap-min clamping from Stage 1 (NODE_OPTIONS) into Stage 2 (CLI)
			{name: "secure_heap_stage1_clamped_stage2_8192_valid", nodeOpts: "--secure-heap=4096 --secure-heap-min=4097", args: []string{"--secure-heap=8192", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_stage1_clamped_stage2_2048_valid", nodeOpts: "--secure-heap=4096 --secure-heap-min=4097", args: []string{"--secure-heap=2048", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "secure_heap_stage1_clamped_stage2_reoverride_4097_nonexec", nodeOpts: "--secure-heap=4096 --secure-heap-min=4097", args: []string{"--secure-heap=8192", "--secure-heap-min=4097", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_single_stage_4096_4097_8192_nonexec", args: []string{"--secure-heap=4096", "--secure-heap-min=4097", "--secure-heap=8192", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "secure_heap_stage1_min_only_4097_stage2_8192_nonexec", nodeOpts: "--secure-heap-min=4097", args: []string{"--secure-heap=8192", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Run in temp dir so --trace-events-enabled does not pollute repo worktree.
				t.Chdir(t.TempDir())
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node (NODE_OPTIONS=%q) %v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(%v, %q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}

		// End-to-end LoadEffectiveQwenSettingsInRoot verification on glibc-dependent ${D15_PAIR=west} and ${D15_ROUTE}.
		e2eCases := []struct {
			name        string
			nodeOpts    string
			flags       string
			expr        string
			wantNonExec bool
			wantEP      string
		}{
			{name: "H2a_trace_cat_pair_local", flags: "--trace-event-categories=v8 --trace-event-file-pattern=timeline.json", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H2b_trace_enabled_pair_local", flags: "--trace-events-enabled --trace-event-file-pattern=timeline.json", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H2c_no_trace_enabled_route_nonexec", flags: "--no-trace-events-enabled", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "H3a_compact_noexpose_wasm_route_nonexec", flags: "--noexpose-wasm", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "H3b_compact_noexpose_wasm_restored_pair_local", flags: "--noexpose-wasm --expose-wasm", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H3c_compact_jitless_nojitless_pair_local", flags: "--jitless --nojitless", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H3c_node_options_noexpose_wasm_route_nonexec", nodeOpts: "--noexpose-wasm", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "H4a_secure_heap_clamped_persist_pair_local", nodeOpts: "--secure-heap=4096 --secure-heap-min=4097", flags: "--secure-heap=8192", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H4b_secure_heap_reoverride_4097_route_nonexec", nodeOpts: "--secure-heap=4096 --secure-heap-min=4097", flags: "--secure-heap=8192 --secure-heap-min=4097", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
		}
		for _, tc := range e2eCases {
			t.Run("e2e_"+tc.name, func(t *testing.T) {
				clearEnv(t)
				binDir := t.TempDir()
				qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, tc.flags, scriptFile)
				if tc.flags == "" {
					qwenScript = fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", hostNode, scriptFile)
				}
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
					t.Fatal(err)
				}
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				wsDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", "http://127.0.0.1:38501/v1")
				t.Setenv("D15_PAIR", "west=http://127.0.0.1:38501/v1")
				if tc.nodeOpts != "" {
					t.Setenv("NODE_OPTIONS", tc.nodeOpts)
				}
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.expr)), 0o600); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if tc.wantNonExec {
					if lerr == nil || !snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, NonExec=%v), want err + NonExec=true", tc.name, lerr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (\"\", false)", tc.name, ep, ok)
					}
				} else {
					if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, LoadErr=%v, NonExec=%v), want valid", tc.name, lerr, snap.LoadErr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != tc.wantEP {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (%q, true)", tc.name, ep, ok, tc.wantEP)
					}
				}
			})
		}
	})
}

func TestFix52ShellContinuationsTracePatternsAndTraceEventsBoundary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only launcher tests")
	}

	clearEnv := func(t *testing.T) {
		t.Helper()
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "QWEN_") || strings.HasPrefix(uk, "OPENAI_") ||
				strings.HasPrefix(uk, "ANTHROPIC_") || strings.HasPrefix(uk, "GEMINI_") ||
				strings.HasPrefix(uk, "DASHSCOPE_") || strings.HasPrefix(uk, "D15_") ||
				uk == "HOME" || uk == "USERPROFILE" || uk == "XDG_CONFIG_HOME" ||
				uk == "NODE_OPTIONS" {
				t.Setenv(k, "")
			}
		}
	}

	hostNode, nodeErr := exec.LookPath("node")
	hasGlibcNode := nodeErr == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "NODE_OPTIONS=") {
				env = append(env, kv)
			}
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec node %v failed: %v", args, err)
		}
		return ee.ExitCode(), string(out)
	}

	t.Run("MatchNodeTracePatternRelPath unit cases", func(t *testing.T) {
		cases := []struct {
			pat  string
			rel  string
			want bool
		}{
			{"timeline.${rotation}.log", "timeline.1.log", true},
			{"timeline.${rotation}.log", "timeline.42.log", true},
			{"timeline.${rotation}.log", "timeline..log", false},
			{"timeline.${rotation}.log", "timeline.a.log", false},
			{"timeline.${rotation}.log", "sub/timeline.1.log", false},
			{"timeline.${rotation}.log", "timeline.1/2.log", false},
			{"traces/t-${pid}-${rotation}.log", "traces/t-12345-1.log", true},
			{"traces/t-${pid}-${rotation}.log", "traces/t-12345-x.log", false},
			{"traces/t-${pid}-${rotation}.log", "other/t-12345-1.log", false},
			{"t-${pid}${rotation}.log", "t-123.log", true},
			{"t-${pid}${rotation}.log", "t-1.log", false},
			{"timeline.json", "timeline.json", false},
			{"", "timeline.1.log", false},
			{"timeline.${rotation}.log", "", false},
			{"/timeline.${rotation}.log", "/timeline.1.log", false},
		}
		for _, tc := range cases {
			if got := MatchNodeTracePatternRelPath(tc.pat, tc.rel); got != tc.want {
				t.Fatalf("MatchNodeTracePatternRelPath(%q, %q) = %v, want %v", tc.pat, tc.rel, got, tc.want)
			}
		}
	})

	t.Run("HIGH 1 + HIGH 2: shell line continuations and trace placeholder patterns", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		makeWrapper := func(t *testing.T, script string) string {
			t.Helper()
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}

		// 1. Backslash-newline continuation on single command extracts qwen.prof without relaxing libc classification.
		dCont := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q \\\n  --cpu-prof --cpu-prof-name=qwen.prof %q \"$@\"\n", hostNode, scriptFile))
		exact, pats := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dCont + ":/usr/bin:/bin"}, wsDir)
		wantCPU := []NodeDiagnosticOutput{{RelPath: "qwen.prof", Kind: NodeDiagCPUProfile, IsPattern: false}}
		if !slices.Equal(exact, wantCPU) || len(pats) != 0 {
			t.Fatalf("line-continued wrapper = (exact=%+v, pats=%+v), want (%+v, nil)", exact, pats, wantCPU)
		}
		eqMode, lStatus := classifyLinuxExecutableWithStatusAndNodeOpts(filepath.Join(dCont, "qwen"), dCont+":/usr/bin:/bin", "", 0)
		if eqMode != qwenEnvEqualsUnknown || lStatus != qwenLauncherNormal {
			t.Fatalf("line-continued classifyLinuxExecutableWithStatusAndNodeOpts = (%v, %v), want (unknown, normal)", eqMode, lStatus)
		}

		// 2. Backslash-LF inside double quotes joins per POSIX rules; backslash-CRLF preserves literal bytes!
		dDQuoteLF := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-name=\"qw\\\nen.prof\" %q \"$@\"\n", hostNode, scriptFile))
		exactDQLF, _ := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dDQuoteLF + ":/usr/bin:/bin"}, wsDir)
		if !slices.Equal(exactDQLF, wantCPU) {
			t.Fatalf("double-quoted LF continuation = %+v, want %+v", exactDQLF, wantCPU)
		}
		dDQuoteCRLF := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-name=\"qw\\\r\nen.prof\" %q \"$@\"\n", hostNode, scriptFile))
		exactDQCRLF, _ := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dDQuoteCRLF + ":/usr/bin:/bin"}, wsDir)
		wantCRLF := []NodeDiagnosticOutput{{RelPath: "qw\\\r\nen.prof", Kind: NodeDiagCPUProfile, IsPattern: false}}
		if !slices.Equal(exactDQCRLF, wantCRLF) {
			t.Fatalf("double-quoted CRLF must preserve literal bytes: got %+v, want %+v", exactDQCRLF, wantCRLF)
		}

		// 3. Backslash-newline inside single quotes is NOT joined.
		dSQuote := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --cpu-prof --cpu-prof-name='qw\\\nen.prof' %q \"$@\"\n", hostNode, scriptFile))
		exactSQ, _ := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dSQuote + ":/usr/bin:/bin"}, wsDir)
		if slices.Contains(exactSQ, wantCPU[0]) {
			t.Fatalf("single-quoted backslash-newline must not join: got %+v", exactSQ)
		}

		// 4. Trailing backslash on a `#` comment line does NOT continue the comment into the exec line.
		dCommentBS := makeWrapper(t, fmt.Sprintf("#!/bin/sh\n# comment with trailing backslash \\\nexec %q --cpu-prof --cpu-prof-name=qwen.prof %q \"$@\"\n", hostNode, scriptFile))
		exactCB, _ := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dCommentBS + ":/usr/bin:/bin"}, wsDir)
		if !slices.Equal(exactCB, wantCPU) {
			t.Fatalf("comment trailing backslash = %+v, want %+v", exactCB, wantCPU)
		}

		// 5. Single-quoted ${rotation} and ${pid} trace patterns extracted into pattern outputs.
		dRot := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 '--trace-event-file-pattern=timeline.${rotation}.log' %q \"$@\"\n", hostNode, scriptFile))
		exactRot, patsRot := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dRot + ":/usr/bin:/bin"}, wsDir)
		wantRot := []NodeDiagnosticOutput{{RelPath: "timeline.${rotation}.log", Kind: NodeDiagTraceEvents, IsPattern: true}}
		if len(exactRot) != 0 || !slices.Equal(patsRot, wantRot) {
			t.Fatalf("rotated trace pattern = (exact=%+v, pats=%+v), want (nil, %+v)", exactRot, patsRot, wantRot)
		}

		dNested := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled --trace-event-file-pattern='traces/t-${pid}-${rotation}.log' %q \"$@\"\n", hostNode, scriptFile))
		exactNested, patsNested := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dNested + ":/usr/bin:/bin"}, wsDir)
		wantNested := []NodeDiagnosticOutput{{RelPath: "traces/t-${pid}-${rotation}.log", Kind: NodeDiagTraceEvents, IsPattern: true}}
		if len(exactNested) != 0 || !slices.Equal(patsNested, wantNested) {
			t.Fatalf("nested trace pattern = (exact=%+v, pats=%+v), want (nil, %+v)", exactNested, patsNested, wantNested)
		}

		// 6. Trace pattern outside workspace or without tracing enabled is omitted.
		dEsc := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q --trace-events-enabled '--trace-event-file-pattern=../escape.${rotation}.log' %q \"$@\"\n", hostNode, scriptFile))
		exactEsc, patsEsc := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dEsc + ":/usr/bin:/bin"}, wsDir)
		if len(exactEsc) != 0 || len(patsEsc) != 0 {
			t.Fatalf("escaping trace pattern = (exact=%v, pats=%v), want empty", exactEsc, patsEsc)
		}
		dNoEnable := makeWrapper(t, fmt.Sprintf("#!/bin/sh\nexec %q '--trace-event-file-pattern=timeline.${rotation}.log' %q \"$@\"\n", hostNode, scriptFile))
		exactNE, patsNE := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dNoEnable + ":/usr/bin:/bin"}, wsDir)
		if len(exactNE) != 0 || len(patsNE) != 0 {
			t.Fatalf("disabled trace pattern = (exact=%v, pats=%v), want empty", exactNE, patsNE)
		}
	})

	t.Run("HIGH 3: exact Node v22 CLI and NODE_OPTIONS boundary for --trace-events-enabled=<val>", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		tmp := t.TempDir()
		scriptFile := filepath.Join(tmp, "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "valued_before_pattern_nonexec", args: []string{"--trace-events-enabled=true", "--trace-event-file-pattern=timeline.json", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "valued_before_no_warnings_nonexec", args: []string{"--trace-events-enabled=true", "--no-warnings", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "valued_before_double_dash_nonexec", args: []string{"--trace-events-enabled=true", "--", scriptFile}, wantExitCode: 1, wantStatus: nodeArgsNonExec},
			{name: "pattern_before_valued_valid", args: []string{"--trace-event-file-pattern=timeline.json", "--trace-events-enabled=true", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "valued_direct_script_valid", args: []string{"--trace-events-enabled=true", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "bare_before_pattern_valid", args: []string{"--trace-events-enabled", "--trace-event-file-pattern=timeline.json", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "bare_before_no_warnings_valid", args: []string{"--trace-events-enabled", "--no-warnings", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "node_options_valued_breaks_before_version", nodeOpts: "--trace-events-enabled=true --version", args: []string{scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Chdir(t.TempDir())
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node (NODE_OPTIONS=%q) %v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(%v, %q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}

		// Missing script in requireScript=true and shebang mode checks.
		if got := validateNodeLauncherArgsWithEnv([]string{"--trace-events-enabled=true"}, "", true, ""); got != nodeArgsNonExec {
			t.Fatalf("valued --trace-events-enabled=true with no script = %v, want nodeArgsNonExec", got)
		}
		if got := validateNodeLauncherArgsWithEnv([]string{"--trace-events-enabled=true"}, "", false, scriptFile); got != nodeArgsValid {
			t.Fatalf("shebang valued --trace-events-enabled=true = %v, want nodeArgsValid", got)
		}
		if got := validateNodeLauncherArgsWithEnv([]string{"--trace-events-enabled=true", "--no-warnings"}, "", false, scriptFile); got != nodeArgsNonExec {
			t.Fatalf("shebang valued --trace-events-enabled=true --no-warnings = %v, want nodeArgsNonExec", got)
		}
		if got := validateNodeLauncherArgsWithEnv([]string{"--trace-events-enabled=true", "extra.js"}, "", false, scriptFile); got != nodeArgsOpaque {
			t.Fatalf("shebang valued --trace-events-enabled=true extra.js = %v, want nodeArgsOpaque", got)
		}

		// E2E LoadEffectiveQwenSettingsInRoot verification for H3a, H3b, H3c.
		e2eCases := []struct {
			name        string
			flags       string
			expr        string
			wantNonExec bool
			wantEP      string
		}{
			{name: "H3a_valued_before_pattern_nonexec", flags: "--trace-events-enabled=true --trace-event-file-pattern=timeline.json", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "H3b_pattern_before_valued_local", flags: "--trace-event-file-pattern=timeline.json --trace-events-enabled=true", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
			{name: "H3c_valued_before_no_warnings_nonexec", flags: "--trace-events-enabled=true --no-warnings", expr: "${D15_ROUTE}", wantNonExec: true, wantEP: ""},
			{name: "H3c_bare_before_pattern_local", flags: "--trace-events-enabled --trace-event-file-pattern=timeline.json", expr: "${D15_PAIR=west}", wantNonExec: false, wantEP: "http://127.0.0.1:38501/v1"},
		}
		for _, tc := range e2eCases {
			t.Run("e2e_"+tc.name, func(t *testing.T) {
				clearEnv(t)
				binDir := t.TempDir()
				qwenScript := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, tc.flags, scriptFile)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(qwenScript), 0o755); err != nil {
					t.Fatal(err)
				}
				homeDir := t.TempDir()
				qHome := filepath.Join(homeDir, "qwen-home")
				sysDir := filepath.Join(homeDir, "sys")
				wsDir := t.TempDir()
				for _, d := range []string{qHome, sysDir} {
					if err := os.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", homeDir)
				t.Setenv("QWEN_HOME", qHome)
				t.Setenv("OPENAI_API_KEY", "dummy-key")
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sysDir, "absent-sys.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sysDir, "absent-def.json"))
				t.Setenv("D15_ROUTE", "http://127.0.0.1:38501/v1")
				t.Setenv("D15_PAIR", "west=http://127.0.0.1:38501/v1")
				if err := os.WriteFile(filepath.Join(qHome, "settings.json"),
					[]byte(fmt.Sprintf(`{"$version":4,"advanced":{"excludedEnvVars":false},"env":{"OPENAI_BASE_URL":%q}}`, tc.expr)), 0o600); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(wsDir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = root.Close() })
				snap, lerr := LoadEffectiveQwenSettingsInRoot(root, wsDir)
				if tc.wantNonExec {
					if lerr == nil || !snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, NonExec=%v), want err + NonExec=true", tc.name, lerr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); ok || ep != "" {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (\"\", false)", tc.name, ep, ok)
					}
				} else {
					if lerr != nil || snap.LoadErr != nil || snap.NonExecLauncher {
						t.Fatalf("LoadEffectiveQwenSettingsInRoot(%s) = (lerr=%v, LoadErr=%v, NonExec=%v), want valid", tc.name, lerr, snap.LoadErr, snap.NonExecLauncher)
					}
					if _, _, ep, ok := ResolveQwenActiveEndpoint("station/weights", snap); !ok || ep != tc.wantEP {
						t.Fatalf("ResolveQwenActiveEndpoint(%s) = (%q, %v), want (%q, true)", tc.name, ep, ok, tc.wantEP)
					}
				}
			})
		}
	})
}

func TestFix53V8ProfLogfileValidatorsAndPOSIXShellCRLF(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-specific launcher and /bin/sh oracle test")
	}
	hostNode, err := exec.LookPath("node")
	hasGlibcNode := err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	runNode := func(t *testing.T, nodeOpts string, args []string) (int, string) {
		t.Helper()
		cmd := exec.Command(hostNode, args...)
		env := make([]string, 0, len(os.Environ())+1)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "NODE_OPTIONS=") {
				continue
			}
			env = append(env, kv)
		}
		if nodeOpts != "" {
			env = append(env, "NODE_OPTIONS="+nodeOpts)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("exec node %v failed: %v", args, err)
		}
		return ee.ExitCode(), string(out)
	}

	t.Run("HIGH 1: V8 --logfile and --logfile-per-isolate Node v22 CLI & NODE_OPTIONS oracle", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name         string
			nodeOpts     string
			args         []string
			wantExitCode int
			wantStatus   qwenNodeArgsStatus
		}{
			{name: "prof_logfile_cli", args: []string{"--prof", "--logfile=qwen-profile.log", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "prof_empty_logfile_cli", args: []string{"--prof", "--logfile=", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "prof_no_per_isolate_cli", args: []string{"--prof", "--no-logfile-per-isolate", "--logfile=single.log", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "prof_compact_no_per_isolate_cli", args: []string{"--prof", "--nologfile-per-isolate", "--logfile=single.log", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "prof_underscore_no_per_isolate_cli", args: []string{"--prof", "--no_logfile_per_isolate", "--logfile=single.log", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsValid},
			{name: "per_isolate_eq_rejected", args: []string{"--logfile-per-isolate=true", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_logfile_rejected", args: []string{"--no-logfile", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "nologfile_rejected", args: []string{"--nologfile", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_logfile_eq_rejected", args: []string{"--no-logfile=a.log", scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "logfile_disallowed_in_node_options", nodeOpts: "--logfile=a.log", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "per_isolate_disallowed_in_node_options", nodeOpts: "--logfile-per-isolate", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "no_per_isolate_disallowed_in_node_options", nodeOpts: "--no-logfile-per-isolate", args: []string{scriptFile}, wantExitCode: 9, wantStatus: nodeArgsNonExec},
			{name: "bare_logfile_not_one_arg_opaque", args: []string{"--logfile", scriptFile}, wantExitCode: 0, wantStatus: nodeArgsOpaque},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Chdir(t.TempDir())
				gotExit, out := runNode(t, tc.nodeOpts, tc.args)
				if gotExit != tc.wantExitCode {
					t.Fatalf("real node (NODE_OPTIONS=%q) %v exit=%d (out=%q), want %d", tc.nodeOpts, tc.args, gotExit, out, tc.wantExitCode)
				}
				if got := validateNodeLauncherArgsWithEnv(tc.args, tc.nodeOpts, true, ""); got != tc.wantStatus {
					t.Fatalf("validateNodeLauncherArgsWithEnv(%v, %q) = %v, want %v", tc.args, tc.nodeOpts, got, tc.wantStatus)
				}
			})
		}
	})

	t.Run("HIGH 1: QwenLauncherDiagnosticOutputs tracks --prof --logfile and MatchV8IsolateProfileRelPath", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		makeWrapper := func(flags string) string {
			d := t.TempDir()
			body := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, flags, scriptFile)
			if err := os.WriteFile(filepath.Join(d, "qwen"), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			return d
		}

		// Default --prof -> per-isolate v8.log pattern.
		dDefault := makeWrapper("--prof")
		exact, pats := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dDefault + ":/usr/bin:/bin"}, wsDir)
		wantDef := []NodeDiagnosticOutput{{RelPath: "v8.log", Kind: NodeDiagV8ProfLog, IsPattern: true}}
		if len(exact) != 0 || !slices.Equal(pats, wantDef) {
			t.Fatalf("--prof default = (exact=%+v, pats=%+v), want (nil, %+v)", exact, pats, wantDef)
		}

		// --prof --logfile=qwen-profile.log -> per-isolate pattern.
		dCustom := makeWrapper("--prof --logfile=qwen-profile.log")
		exact, pats = QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dCustom + ":/usr/bin:/bin"}, wsDir)
		wantCust := []NodeDiagnosticOutput{{RelPath: "qwen-profile.log", Kind: NodeDiagV8ProfLog, IsPattern: true}}
		if len(exact) != 0 || !slices.Equal(pats, wantCust) {
			t.Fatalf("--prof --logfile=qwen-profile.log = (exact=%+v, pats=%+v), want (nil, %+v)", exact, pats, wantCust)
		}

		// --prof --no-logfile-per-isolate --logfile=single.log -> exact file.
		dSingle := makeWrapper("--prof --no-logfile-per-isolate --logfile=single.log")
		exact, pats = QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dSingle + ":/usr/bin:/bin"}, wsDir)
		wantSingle := []NodeDiagnosticOutput{{RelPath: "single.log", Kind: NodeDiagV8ProfLog, IsPattern: false}}
		if !slices.Equal(exact, wantSingle) || len(pats) != 0 {
			t.Fatalf("--prof --no-logfile-per-isolate = (exact=%+v, pats=%+v), want (%+v, nil)", exact, pats, wantSingle)
		}

		// --prof --nologfile-per-isolate --logfile=sub/single.log -> exact nested file.
		dCompact := makeWrapper("--prof --nologfile-per-isolate --logfile=sub/single.log")
		exact, pats = QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dCompact + ":/usr/bin:/bin"}, wsDir)
		wantCompact := []NodeDiagnosticOutput{{RelPath: "sub/single.log", Kind: NodeDiagV8ProfLog, IsPattern: false}}
		if !slices.Equal(exact, wantCompact) || len(pats) != 0 {
			t.Fatalf("--prof --nologfile-per-isolate = (exact=%+v, pats=%+v), want (%+v, nil)", exact, pats, wantCompact)
		}

		// --prof --logfile= (stdout) -> no file target.
		dEmpty := makeWrapper("--prof --logfile=")
		exact, pats = QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dEmpty + ":/usr/bin:/bin"}, wsDir)
		if len(exact) != 0 || len(pats) != 0 {
			t.Fatalf("--prof --logfile= = (exact=%+v, pats=%+v), want empty", exact, pats)
		}

		// --logfile=qwen-profile.log without --prof -> no file target.
		dNoProf := makeWrapper("--logfile=qwen-profile.log")
		exact, pats = QwenLauncherDiagnosticOutputs(map[string]string{"PATH": dNoProf + ":/usr/bin:/bin"}, wsDir)
		if len(exact) != 0 || len(pats) != 0 {
			t.Fatalf("--logfile without --prof = (exact=%+v, pats=%+v), want empty", exact, pats)
		}

		matchCases := []struct {
			target string
			rel    string
			want   bool
		}{
			{"qwen-profile.log", "isolate-0x15082000-2269415-qwen-profile.log", true},
			{"qwen-profile.log", "isolate-0XABCDEF-42-qwen-profile.log", true},
			{"sub/qwen-profile.log", "sub/isolate-0x17770000-2269447-qwen-profile.log", true},
			{"qwen-profile.log", "sub/isolate-0x15082000-2269415-qwen-profile.log", false},
			{"qwen-profile.log", "isolate-zzz-2269415-qwen-profile.log", false},
			{"qwen-profile.log", "isolate-0x15082000-abc-qwen-profile.log", false},
			{"qwen-profile.log", "qwen-profile.log", false},
		}
		for _, tc := range matchCases {
			if got := MatchV8IsolateProfileRelPath(tc.target, tc.rel); got != tc.want {
				t.Fatalf("MatchV8IsolateProfileRelPath(%q, %q) = %v, want %v", tc.target, tc.rel, got, tc.want)
			}
		}
	})

	t.Run("HIGH 2: ValidateNodeDiagnosticContent strictly validates all 8 diagnostic kinds", func(t *testing.T) {
		longScriptSource := "script-source,1,/opt/qwen/bundle.js," + strings.Repeat("a", 32*1024) + "\n"
		validByKind := map[NodeDiagnosticKind]string{
			NodeDiagCPUProfile:  `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":1,"endTime":2,"samples":[1],"timeDeltas":[10]}`,
			NodeDiagHeapProfile: `{"head":{"callFrame":{"functionName":"(root)","scriptId":"0","url":""},"selfSize":0,"id":1,"children":[]},"samples":[]}`,
			NodeDiagTraceEvents: `{"traceEvents":[{"pid":1,"tid":1,"ts":10,"ph":"X","cat":"v8","name":"V8.Execute"}]}`,
			NodeDiagReport:      `{"header":{"reportVersion":4,"event":"Api","nodejsVersion":"v22.23.1"}}`,
			NodeDiagV8ProfLog:   "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\n" + longScriptSource + "tick,0x1,100,0,0x0,0\n",
			NodeDiagTLSKeylog:   "# SSL/TLS secrets log file\nCLIENT_RANDOM 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210\n",
			NodeDiagWarnings:    "(node:2271593) Warning: test warning\n    at Object.<anonymous> (/tmp/a.js:1:1)\n(Use `node --trace-warnings ...` to show where the warning was created)\n",
		}
		if hasGlibcNode {
			lsPath := filepath.Join(t.TempDir(), "ls.sqlite")
			if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+lsPath, "-e", `localStorage.setItem("k","v")`).CombinedOutput(); err != nil {
				t.Fatalf("create real Node webstorage sqlite failed: %v (%s)", err, string(out))
			}
			lsRaw, err := os.ReadFile(lsPath)
			if err != nil {
				t.Fatal(err)
			}
			validByKind[NodeDiagLocalStorage] = string(lsRaw)
		}
		sceneAsset := `{"frame":2,"rain":0.8}`
		for kind, body := range validByKind {
			if !ValidateNodeDiagnosticContent(kind, strings.NewReader(body)) {
				t.Fatalf("ValidateNodeDiagnosticContent(%s) rejected valid content", kind)
			}
			if ValidateNodeDiagnosticContent(kind, strings.NewReader(sceneAsset)) {
				t.Fatalf("ValidateNodeDiagnosticContent(%s) accepted scene asset JSON", kind)
			}
			if ValidateNodeDiagnosticContent(kind, strings.NewReader("export const drops = 20;\n")) {
				t.Fatalf("ValidateNodeDiagnosticContent(%s) accepted JS source", kind)
			}
			if ValidateNodeDiagnosticContent(kind, strings.NewReader("")) {
				t.Fatalf("ValidateNodeDiagnosticContent(%s) accepted empty input", kind)
			}
			// Cross-kind check: CPUProfile must not pass as TraceEvents, etc.
			for otherKind, otherBody := range validByKind {
				if otherKind == kind {
					continue
				}
				if ValidateNodeDiagnosticContent(kind, strings.NewReader(otherBody)) {
					t.Fatalf("ValidateNodeDiagnosticContent(%s) accepted content for %s", kind, otherKind)
				}
			}
		}
		// V8 profile log missing runtime record or with trailing JS must fail.
		if IsValidV8ProfileLogReader(strings.NewReader("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\n")) {
			t.Fatal("IsValidV8ProfileLogReader accepted header-only log without runtime record")
		}
		if IsValidV8ProfileLogReader(strings.NewReader(validByKind[NodeDiagV8ProfLog] + "export const rain = 1;\n")) {
			t.Fatal("IsValidV8ProfileLogReader accepted log with appended JS")
		}
	})

	t.Run("HIGH 3: live /bin/sh argv oracle for backslash-LF vs backslash-CRLF", func(t *testing.T) {
		pyPath, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 not on PATH")
		}
		runShellArgvOracle := func(t *testing.T, script string) ([]string, bool) {
			t.Helper()
			p := filepath.Join(t.TempDir(), "wrapper.sh")
			if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("/bin/sh", p)
			out, err := cmd.Output()
			if err != nil {
				return nil, false
			}
			var argv []string
			if err := json.Unmarshal(out, &argv); err != nil {
				t.Fatalf("unmarshal /bin/sh oracle output %q: %v", string(out), err)
			}
			return argv, true
		}

		probeCode := "import json,sys; print(json.dumps(sys.argv[1:]))"
		cases := []struct {
			name        string
			argSnippet  string
			wantParseOK bool
			wantArg     string
		}{
			{
				name:        "double_quoted_backslash_crlf_preserves_bytes",
				argSnippet:  "--trace-event-file-pattern=\"time\\\r\nline.json\"",
				wantParseOK: true,
				wantArg:     "--trace-event-file-pattern=time\\\r\nline.json",
			},
			{
				name:        "double_quoted_backslash_lf_collapses",
				argSnippet:  "--trace-event-file-pattern=\"time\\\nline.json\"",
				wantParseOK: true,
				wantArg:     "--trace-event-file-pattern=timeline.json",
			},
			{
				name:        "unquoted_backslash_lf_collapses",
				argSnippet:  "\\\n  --trace-event-file-pattern=timeline.json",
				wantParseOK: true,
				wantArg:     "--trace-event-file-pattern=timeline.json",
			},
			{
				name:        "single_quoted_backslash_lf_preserves_bytes",
				argSnippet:  "--trace-event-file-pattern='time\\\nline.json'",
				wantParseOK: true,
				wantArg:     "--trace-event-file-pattern=time\\\nline.json",
			},
			{
				name:        "single_quoted_backslash_crlf_preserves_bytes",
				argSnippet:  "--trace-event-file-pattern='time\\\r\nline.json'",
				wantParseOK: true,
				wantArg:     "--trace-event-file-pattern=time\\\r\nline.json",
			},
			{
				name:        "unquoted_backslash_crlf_does_not_collapse",
				argSnippet:  "--trace-event-file-pattern=time\\\r\nline.json",
				wantParseOK: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 1. Run real /bin/sh to observe ground-truth argv.
				oracleScript := fmt.Sprintf("#!/bin/sh\nexec %q -c %q %s\n", pyPath, probeCode, tc.argSnippet)
				shArgv, shOK := runShellArgvOracle(t, oracleScript)

				// 2. Parse the exact same shell syntax via parseDiagnosticShellLauncherWords.
				wrapperScript := fmt.Sprintf("#!/bin/sh\nexec /usr/bin/node %s /opt/qwen/cli.js \"$@\"\n", tc.argSnippet)
				cmd, words, _, parseOK := parseDiagnosticShellLauncherWords([]byte(wrapperScript), "")
				if parseOK != tc.wantParseOK {
					t.Fatalf("parseDiagnosticShellLauncherWords ok=%v, want %v (cmd=%q words=%+v)", parseOK, tc.wantParseOK, cmd, words)
				}
				if tc.wantParseOK {
					if !shOK || len(shArgv) != 1 {
						t.Fatalf("/bin/sh oracle failed or wrong len: ok=%v argv=%q", shOK, shArgv)
					}
					if shArgv[0] != tc.wantArg {
						t.Fatalf("/bin/sh oracle argv[0] = %q, want %q", shArgv[0], tc.wantArg)
					}
					if len(words) < 1 || words[0].text != shArgv[0] {
						t.Fatalf("parseDiagnosticShellLauncherWords words[0]=%q != /bin/sh oracle %q", words[0].text, shArgv[0])
					}
				} else if shOK && len(shArgv) == 1 && shArgv[0] == "--trace-event-file-pattern=timeline.json" {
					t.Fatalf("/bin/sh oracle unexpectedly collapsed unquoted backslash-CRLF to timeline.json")
				}
			})
		}

		// End-to-end QwenLauncherDiagnosticOutputs check for double-quoted backslash-CRLF:
		// must extract literal `time\\\r\nline.json` and NEVER `timeline.json`.
		if hasGlibcNode {
			wsDir := t.TempDir()
			binDir := t.TempDir()
			wrapper := fmt.Sprintf("#!/bin/sh\nexec %q --trace-event-categories=v8 --trace-event-file-pattern=\"time\\\r\nline.json\" /opt/qwen/cli.js \"$@\"\n", hostNode)
			if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			exact, pats := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binDir + ":/usr/bin:/bin"}, wsDir)
			want := []NodeDiagnosticOutput{{RelPath: "time\\\r\nline.json", Kind: NodeDiagTraceEvents, IsPattern: false}}
			if !slices.Equal(exact, want) || len(pats) != 0 {
				t.Fatalf("CRLF double-quoted wrapper outputs = (exact=%+v, pats=%+v), want (%+v, nil)", exact, pats, want)
			}
		}
	})
}

type repeatLineReader struct {
	header []byte
	line   []byte
	repeat int
	pos    int
	sentH  bool
}

func (r *repeatLineReader) Read(p []byte) (int, error) {
	if !r.sentH {
		n := copy(p, r.header[r.pos:])
		r.pos += n
		if r.pos >= len(r.header) {
			r.sentH = true
			r.pos = 0
		}
		return n, nil
	}
	if r.repeat <= 0 {
		return 0, io.EOF
	}
	written := 0
	for written < len(p) && r.repeat > 0 {
		n := copy(p[written:], r.line[r.pos:])
		written += n
		r.pos += n
		if r.pos >= len(r.line) {
			r.pos = 0
			r.repeat--
		}
	}
	if written == 0 {
		return 0, io.EOF
	}
	return written, nil
}

func TestFix54V8LogFlagsWebStorageSchemaAndLargeProfLogs(t *testing.T) {
	hostNode, err := exec.LookPath("node")
	hasGlibcNode := err == nil && classifyLinuxELFEqualsMode(hostNode) == qwenEnvEqualsValuePrefix

	logFlags := []string{
		"--log-ic",
		"--log-maps",
		"--log-code",
		"--log-all",
		"--log-function-events",
		"--log-source-code",
		"--log-deopt",
		"--log-internal-timer-events",
	}

	t.Run("HIGH 1 + HIGH 2: all 8 V8 --log-* flags parse as safe V8 bools, reject =val and NODE_OPTIONS, and emit V8ProfLog", func(t *testing.T) {
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, flag := range logFlags {
			noFlag := "--no-" + strings.TrimPrefix(flag, "--")
			compactNoFlag := "--no" + strings.TrimPrefix(flag, "--")
			if st := validateNodeLauncherArgs([]string{flag, scriptFile}, true); st != nodeArgsValid {
				t.Fatalf("validateNodeLauncherArgs(%q) = %v, want nodeArgsValid", flag, st)
			}
			if st := validateNodeLauncherArgs([]string{noFlag, scriptFile}, true); st != nodeArgsValid {
				t.Fatalf("validateNodeLauncherArgs(%q) = %v, want nodeArgsValid", noFlag, st)
			}
			if st := validateNodeLauncherArgs([]string{compactNoFlag, scriptFile}, true); st != nodeArgsValid {
				t.Fatalf("validateNodeLauncherArgs(%q) = %v, want nodeArgsValid", compactNoFlag, st)
			}
			if st := validateNodeLauncherArgs([]string{flag + "=1", scriptFile}, true); st != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgs(%q=1) = %v, want nodeArgsNonExec", flag, st)
			}
			if st := validateNodeLauncherArgsWithEnv([]string{scriptFile}, flag, true, ""); st != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgsWithEnv(NODE_OPTIONS=%q) = %v, want nodeArgsNonExec", flag, st)
			}
			if st := validateNodeLauncherArgsWithEnv([]string{scriptFile}, noFlag, true, ""); st != nodeArgsNonExec {
				t.Fatalf("validateNodeLauncherArgsWithEnv(NODE_OPTIONS=%q) = %v, want nodeArgsNonExec", noFlag, st)
			}

			if hasGlibcNode {
				binDir := t.TempDir()
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %s %q \"$@\"\n", hostNode, flag, scriptFile)
				if err := os.WriteFile(filepath.Join(binDir, "qwen"), []byte(wrapper), 0o755); err != nil {
					t.Fatal(err)
				}
				exact, pats := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binDir + ":/usr/bin:/bin"}, wsDir)
				wantPats := []NodeDiagnosticOutput{{RelPath: "v8.log", Kind: NodeDiagV8ProfLog, IsPattern: true}}
				if len(exact) != 0 || !slices.Equal(pats, wantPats) {
					t.Fatalf("QwenLauncherDiagnosticOutputs(%s) = (exact=%+v, pats=%+v), want (nil, %+v)", flag, exact, pats, wantPats)
				}

				// Negated flag must not emit v8.log.
				binDirNeg := t.TempDir()
				wrapperNeg := fmt.Sprintf("#!/bin/sh\nexec %q %s %s %q \"$@\"\n", hostNode, flag, noFlag, scriptFile)
				if err := os.WriteFile(filepath.Join(binDirNeg, "qwen"), []byte(wrapperNeg), 0o755); err != nil {
					t.Fatal(err)
				}
				exactNeg, patsNeg := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binDirNeg + ":/usr/bin:/bin"}, wsDir)
				if len(exactNeg) != 0 || len(patsNeg) != 0 {
					t.Fatalf("QwenLauncherDiagnosticOutputs(%s %s) = (exact=%+v, pats=%+v), want empty", flag, noFlag, exactNeg, patsNeg)
				}
			}
		}
	})

	t.Run("HIGH 1: IsValidV8ProfileLogReader accepts all IC/map/GC prefixes and >32 MiB streaming logs up to 256 MiB", func(t *testing.T) {
		icLog := strings.Join([]string{
			"v8-version,12,4,254,21,-node.56,0",
			"v8-platform,linux,linux",
			"shared-library,/usr/bin/node,0x400000,0x500000,0",
			"shared-library-end",
			"code-moving-gc",
			"LoadIC,0x1,10,1,0x2,0,0,foo,1,1",
			"StoreIC,0x1,10,1,0x2,0,0,bar,1,1",
			"KeyedLoadIC,0x1,10,1,0x2,0,0,0,1,1",
			"KeyedStoreIC,0x1,10,1,0x2,0,0,0,1,1",
			"StoreInArrayLiteralIC,0x1,10,1,0x2,0,0,0,1,1",
			"LoadGlobalIC,0x1,10,1,0x2,0,0,globalThis,1,1",
			"StoreGlobalIC,0x1,10,1,0x2,0,0,g,1,1",
			"DefineNamedOwnIC,0x1,10,1,0x2,0,0,a,1,1",
			"DefineKeyedOwnIC,0x1,10,1,0x2,0,0,0,1,1",
			"CloneObjectIC,0x1,10,1,0x2,0,0,0,1,1",
			"KeyedHasIC,0x1,10,1,0x2,0,0,0,1,1",
			"LoadNoFeedbackIC,0x1,10,1,0x2,0,0,x,1,1",
			"StoreNoFeedbackIC,0x1,10,1,0x2,0,0,x,1,1",
			"map,Transition,100,0x1,0x2,0x3,0,foo",
			"gc-start,100",
			"minor-gc,100",
			"major-gc,200",
			"snapshot-pos,0x1,42",
			"api,call",
			"compilation-cache,hit,eval,0x1",
			"tick,0x1,100,0,0x0,0",
			"",
		}, "\n")
		if !IsValidV8ProfileLogReader(strings.NewReader(icLog)) {
			t.Fatal("IsValidV8ProfileLogReader rejected valid IC/map/GC V8 profile log")
		}

		// Stream ~37 MiB (>32 MiB, <256 MiB) in O(1) memory — must PASS.
		hdr := []byte("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\ntick,0x1,100,0,0x0,0\n")
		line := []byte("LoadIC,0x7f0000001000,1234,5,0x7f0000002000,0,1,raindropPropName,1,1\n")
		reps37MiB := (37 << 20) / len(line)
		if !IsValidV8ProfileLogReader(&repeatLineReader{header: hdr, line: line, repeat: reps37MiB}) {
			t.Fatal("IsValidV8ProfileLogReader rejected valid ~37 MiB V8 IC profile stream")
		}

		// Stream >256 MiB — must REJECT.
		bigLine := []byte("LoadIC," + strings.Repeat("0", 1024) + "\n")
		repsOver256 := (MaxV8ProfileLogBytes / len(bigLine)) + 16
		if IsValidV8ProfileLogReader(&repeatLineReader{header: hdr, line: bigLine, repeat: repsOver256}) {
			t.Fatal("IsValidV8ProfileLogReader accepted >256 MiB stream")
		}
	})

	t.Run("HIGH 3: Node Web Storage requires --experimental-webstorage and exact nodejs_webstorage SQLite schema", func(t *testing.T) {
		if !hasGlibcNode {
			t.Skip("glibc host node not available")
		}
		wsDir := t.TempDir()
		scriptFile := filepath.Join(t.TempDir(), "entry.js")
		if err := os.WriteFile(scriptFile, []byte("console.log('ok');\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Without --experimental-webstorage, --localstorage-file MUST NOT be emitted.
		binWithout := t.TempDir()
		if err := os.WriteFile(filepath.Join(binWithout, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q --localstorage-file=rain.sqlite %q \"$@\"\n", hostNode, scriptFile)), 0o755); err != nil {
			t.Fatal(err)
		}
		ex, pats := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binWithout + ":/usr/bin:/bin"}, wsDir)
		if len(ex) != 0 || len(pats) != 0 {
			t.Fatalf("--localstorage-file without --experimental-webstorage returned (%+v, %+v), want empty", ex, pats)
		}

		// With --experimental-webstorage --no-experimental-webstorage, MUST NOT be emitted.
		binNeg := t.TempDir()
		if err := os.WriteFile(filepath.Join(binNeg, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q --experimental-webstorage --no-experimental-webstorage --localstorage-file=rain.sqlite %q \"$@\"\n", hostNode, scriptFile)), 0o755); err != nil {
			t.Fatal(err)
		}
		exNeg, patsNeg := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binNeg + ":/usr/bin:/bin"}, wsDir)
		if len(exNeg) != 0 || len(patsNeg) != 0 {
			t.Fatalf("negated --experimental-webstorage returned (%+v, %+v), want empty", exNeg, patsNeg)
		}

		// With active --experimental-webstorage, MUST emit NodeDiagLocalStorage.
		binWith := t.TempDir()
		if err := os.WriteFile(filepath.Join(binWith, "qwen"), []byte(fmt.Sprintf("#!/bin/sh\nexec %q --experimental-webstorage --localstorage-file=ls.sqlite %q \"$@\"\n", hostNode, scriptFile)), 0o755); err != nil {
			t.Fatal(err)
		}
		exWith, patsWith := QwenLauncherDiagnosticOutputs(map[string]string{"PATH": binWith + ":/usr/bin:/bin"}, wsDir)
		wantWith := []NodeDiagnosticOutput{{RelPath: "ls.sqlite", Kind: NodeDiagLocalStorage, IsPattern: false}}
		if !slices.Equal(exWith, wantWith) || len(patsWith) != 0 {
			t.Fatalf("--experimental-webstorage --localstorage-file returned (%+v, %+v), want (%+v, nil)", exWith, patsWith, wantWith)
		}

		// Real Node WebStorage SQLite DB -> true.
		realLS := filepath.Join(t.TempDir(), "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+realLS, "-e", `localStorage.setItem("rain","0.8")`).CombinedOutput(); err != nil {
			t.Fatalf("node webstorage failed: %v (%s)", err, string(out))
		}
		lsBytes, err := os.ReadFile(realLS)
		if err != nil {
			t.Fatal(err)
		}
		if !IsValidNodeWebStorageSQLite(lsBytes) || !ValidateNodeDiagnosticContent(NodeDiagLocalStorage, bytes.NewReader(lsBytes)) {
			t.Fatal("IsValidNodeWebStorageSQLite rejected genuine Node WebStorage SQLite database")
		}

		// Raw 16-byte SQLite magic stub -> false.
		if IsValidNodeWebStorageSQLite([]byte("SQLite format 3\x00\x10\x00\x02\x02\x00@  \x00\x00\x00\x02")) {
			t.Fatal("IsValidNodeWebStorageSQLite accepted raw 16-byte SQLite header stub")
		}

		// Scene SQLite DB with keyframes table, and Node WebStorage DB + extra keyframes table -> both false!
		if pyPath, err := exec.LookPath("python3"); err == nil {
			sceneDB := filepath.Join(t.TempDir(), "rain.sqlite")
			pyCreateScene := fmt.Sprintf(`import sqlite3; c=sqlite3.connect(%q); c.execute("CREATE TABLE keyframes(frame INT, rain REAL)"); c.execute("INSERT INTO keyframes VALUES (2, 0.8)"); c.commit(); c.close()`, sceneDB)
			if out, err := exec.Command(pyPath, "-c", pyCreateScene).CombinedOutput(); err != nil {
				t.Fatalf("create scene sqlite failed: %v (%s)", err, string(out))
			}
			sceneBytes, err := os.ReadFile(sceneDB)
			if err != nil {
				t.Fatal(err)
			}
			if IsValidNodeWebStorageSQLite(sceneBytes) {
				t.Fatal("IsValidNodeWebStorageSQLite accepted genuine scene SQLite DB with keyframes table")
			}

			// Mutated copy of Node WebStorage DB with an extra keyframes table -> false!
			mixedDB := filepath.Join(t.TempDir(), "mixed.sqlite")
			if err := os.WriteFile(mixedDB, lsBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			pyAddTable := fmt.Sprintf(`import sqlite3; c=sqlite3.connect(%q); c.execute("CREATE TABLE keyframes(frame INT, rain REAL)"); c.commit(); c.close()`, mixedDB)
			if out, err := exec.Command(pyPath, "-c", pyAddTable).CombinedOutput(); err != nil {
				t.Fatalf("add keyframes table failed: %v (%s)", err, string(out))
			}
			mixedBytes, err := os.ReadFile(mixedDB)
			if err != nil {
				t.Fatal(err)
			}
			if IsValidNodeWebStorageSQLite(mixedBytes) {
				t.Fatal("IsValidNodeWebStorageSQLite accepted Node WebStorage DB with extra keyframes table")
			}
		}
	})
}

func TestFix55BoundedV8PrefixJSONPrefixAndDiagnosticKindMapping(t *testing.T) {
	t.Run("MaxV8ProfileLogBytes raised to 512 MiB and validates ~300 MiB map logs", func(t *testing.T) {
		if MaxV8ProfileLogBytes != 512<<20 {
			t.Fatalf("MaxV8ProfileLogBytes = %d, want %d (512 MiB)", MaxV8ProfileLogBytes, 512<<20)
		}
		if MaxBytesForNodeDiagnosticKind(NodeDiagV8ProfLog) != 512<<20 {
			t.Fatalf("MaxBytesForNodeDiagnosticKind(NodeDiagV8ProfLog) = %d, want 512 MiB", MaxBytesForNodeDiagnosticKind(NodeDiagV8ProfLog))
		}
		hdr := []byte("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\n")
		mapLine := []byte("map-create,100,0x1000\nmap-details,100,0x1000,\"type=JS_OBJECT_TYPE,properties=4\"\nmap,Transition,100,0x1000,0x2000,0x3000,0,rain\n")
		reps300MiB := (300 << 20) / len(mapLine)
		if !IsValidV8ProfileLogReader(&repeatLineReader{header: hdr, line: mapLine, repeat: reps300MiB}) {
			t.Fatal("IsValidV8ProfileLogReader rejected valid ~300 MiB V8 --log-maps stream")
		}
	})

	t.Run("IsValidV8ProfileLogPrefixReader validates bounded 1 MiB prefix and rejects corrupted prefix", func(t *testing.T) {
		hdr := []byte("v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nshared-library,/usr/bin/node,0x400000,0x500000,0\nshared-library-end\n")
		mapLine := []byte("map-create,100,0x1000\nmap,Transition,100,0x1000,0x2000,0x3000,0,rain\n")
		// Simulated >512 MiB log validates cleanly via 1 MiB bounded prefix without reading >1 MiB.
		reps600MiB := (600 << 20) / len(mapLine)
		if !IsValidV8ProfileLogPrefixReader(&repeatLineReader{header: hdr, line: mapLine, repeat: reps600MiB}, 1<<20) {
			t.Fatal("IsValidV8ProfileLogPrefixReader rejected valid >512 MiB stream prefix")
		}
		// Cutting mid-line right at prefixBytes boundary must still succeed.
		shortLog := string(hdr) + "tick,0x1,100,0,0x0,0\nmap-create,200,0x2000\n"
		if !IsValidV8ProfileLogPrefixReader(strings.NewReader(shortLog), int64(len(hdr)+25)) {
			t.Fatal("IsValidV8ProfileLogPrefixReader rejected valid stream cut mid-line at prefixBytes")
		}
		// Invalid line inside prefix must fail.
		badLog := string(hdr) + "export const rain = 1;\nmap-create,200,0x2000\n"
		if IsValidV8ProfileLogPrefixReader(strings.NewReader(badLog), 1<<20) {
			t.Fatal("IsValidV8ProfileLogPrefixReader accepted stream with JS line inside prefix")
		}
		// Header-only stream without runtime record must fail.
		headerOnly := "v8-version,12,4,254,21,-node.56,0\nv8-platform,linux,linux\nmap-create,100,0x1000\n"
		if IsValidV8ProfileLogPrefixReader(strings.NewReader(headerOnly), 1<<20) {
			t.Fatal("IsValidV8ProfileLogPrefixReader accepted stream without any runtime record")
		}
	})

	t.Run("HasNodeDiagnosticJSONPrefix distinguishes all 5 diagnostic JSON openings from scene JSON", func(t *testing.T) {
		validPrefixes := []struct {
			name string
			body string
		}{
			{"cpu_profile_compact", `{"nodes":[{"id":1,"callFrame":{"functionName":"(root)","scriptId":"0","url":""}}],"startTime":0`},
			{"cpu_profile_pretty", "{\n  \"nodes\": [\n    {\n      \"id\": 1,\n      \"callFrame\": {\n        \"functionName\": \"(root)\""},
			{"trace_events_compact", `{"traceEvents":[{"pid":1,"tid":1,"ts":100,"ph":"X","cat":"v8","name":"V8.Execute"}`},
			{"trace_events_pretty", "{\n  \"traceEvents\": [\n    {\"pid\": 1"},
			{"heap_profile_compact", `{"head":{"callFrame":{"functionName":"(root)","scriptId":"0","url":""},"selfSize":0,"id":1,"children":[]}`},
			{"report_pretty", "{\n  \"header\": {\n    \"reportVersion\": 5,\n    \"event\": \"JavaScript API\""},
			{"heap_snapshot_compact", `{"snapshot":{"meta":{"node_fields":["type"]},"node_count":12345,"edge_count":54321},"nodes":[`},
		}
		for _, tc := range validPrefixes {
			if !HasNodeDiagnosticJSONPrefix([]byte(tc.body)) {
				t.Fatalf("HasNodeDiagnosticJSONPrefix(%s) = false, want true", tc.name)
			}
		}

		nonDiagPrefixes := []struct {
			name string
			body string
		}{
			{"scene_keyframes", `{"frame":2,"rain":0.8}`},
			{"scene_nodes_without_callFrame", `{"nodes":[{"id":1,"x":0.5,"y":0.25}]}`},
			{"scene_head_without_callFrame", `{"head":{"title":"Rain Window"}}`},
			{"scene_header_without_reportVersion", `{"header":{"version":1,"author":"agent"}}`},
			{"scene_snapshot_without_node_count", `{"snapshot":{"camera":[0,1,2]}}`},
			{"json_array", `[{"traceEvents":[]}]`},
			{"nul_byte", "{\"traceEvents\":[\x00"},
			{"empty", ``},
		}
		for _, tc := range nonDiagPrefixes {
			if HasNodeDiagnosticJSONPrefix([]byte(tc.body)) {
				t.Fatalf("HasNodeDiagnosticJSONPrefix(%s) = true, want false", tc.name)
			}
		}
	})

	t.Run("NodeDiagnosticKindString and ParseNodeDiagnosticKind round-trip all 8 canonical kinds", func(t *testing.T) {
		expected := map[NodeDiagnosticKind]string{
			NodeDiagCPUProfile:   "cpu_profile",
			NodeDiagHeapProfile:  "heap_profile",
			NodeDiagTraceEvents:  "trace_events",
			NodeDiagReport:       "report",
			NodeDiagV8ProfLog:    "v8_prof_log",
			NodeDiagTLSKeylog:    "tls_keylog",
			NodeDiagWarnings:     "warnings",
			NodeDiagLocalStorage: "localstorage",
		}
		for kind, wantStr := range expected {
			gotStr := NodeDiagnosticKindString(kind)
			if gotStr != wantStr {
				t.Fatalf("NodeDiagnosticKindString(%q) = %q, want %q", kind, gotStr, wantStr)
			}
			gotKind, ok := ParseNodeDiagnosticKind(gotStr)
			if !ok || gotKind != kind {
				t.Fatalf("ParseNodeDiagnosticKind(%q) = (%q, %v), want (%q, true)", gotStr, gotKind, ok, kind)
			}
		}
		if NodeDiagnosticKindString(NodeDiagnosticKind("unknown")) != "" {
			t.Fatal("NodeDiagnosticKindString(unknown) != empty")
		}
		for _, bad := range []string{"", "cpu-profile", "trace-events", "LOCALSTORAGE", "unknown"} {
			if _, ok := ParseNodeDiagnosticKind(bad); ok {
				t.Fatalf("ParseNodeDiagnosticKind(%q) = ok, want false", bad)
			}
		}
	})
}

func TestFix56SQLiteWALSHMAndJournalValidators(t *testing.T) {
	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	t.Run("brand-new process.exit(0) WebStorage DB+WAL+SHM validates only with WAL overlay", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.getItem("x"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Skipf("node --experimental-webstorage unavailable: %v (%s)", err, string(out))
		}
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		walBytes, err := os.ReadFile(dbPath + "-wal")
		if err != nil {
			t.Fatalf("expected -wal companion after process.exit(0): %v", err)
		}
		shmBytes, err := os.ReadFile(dbPath + "-shm")
		if err != nil {
			t.Fatalf("expected -shm companion after process.exit(0): %v", err)
		}
		if IsValidNodeWebStorageSQLite(dbBytes) {
			t.Fatal("expected bare 4 KiB DB without WAL overlay to fail schema check")
		}
		ok, ps := IsValidNodeWebStorageSQLiteWithWAL(dbBytes, walBytes)
		if !ok || ps != 4096 {
			t.Fatalf("IsValidNodeWebStorageSQLiteWithWAL(brand-new DB+WAL) = (%v, %d), want (true, 4096)", ok, ps)
		}
		if !IsValidNodeWebStorageSQLiteSHM(shmBytes, ps, walBytes) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM rejected genuine brand-new -shm")
		}
	})

	t.Run("second process.exit(0) update, wal_checkpoint(TRUNCATE), and smuggled keyframes WAL", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.setItem("k","v1")`).CombinedOutput(); err != nil {
			t.Skipf("node --experimental-webstorage unavailable: %v (%s)", err, string(out))
		}
		origDB, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// 2nd process updates value and exits via process.exit(0), leaving -wal and -shm.
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.setItem("k","v2"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Fatalf("second localStorage update failed: %v (%s)", err, string(out))
		}
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		walBytes, err := os.ReadFile(dbPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		shmBytes, err := os.ReadFile(dbPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		ok, ps := IsValidNodeWebStorageSQLiteWithWAL(dbBytes, walBytes)
		if !ok || ps != 4096 {
			t.Fatalf("IsValidNodeWebStorageSQLiteWithWAL(2nd update) = (%v, %d), want (true, 4096)", ok, ps)
		}
		if !IsValidNodeWebStorageSQLiteSHM(shmBytes, ps, walBytes) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM rejected genuine 2nd-update -shm")
		}

		// Negative WAL mutations must fail.
		badMagic := append([]byte(nil), walBytes...)
		badMagic[0] ^= 0xff
		if ok, _ := IsValidNodeWebStorageSQLiteWithWAL(dbBytes, badMagic); ok {
			t.Fatal("accepted WAL with corrupt magic")
		}
		badTrail := append(append([]byte(nil), walBytes...), 0x00)
		if ok, _ := IsValidNodeWebStorageSQLiteWithWAL(dbBytes, badTrail); ok {
			t.Fatal("accepted WAL with unaligned trailing byte")
		}
		badFrame0 := append([]byte(nil), walBytes...)
		badFrame0[32+24] ^= 0x01
		if ok, _ := IsValidNodeWebStorageSQLiteWithWAL(dbBytes, badFrame0); ok {
			t.Fatal("accepted WAL with corrupt frame 0 checksum")
		}

		// Negative SHM mutations must fail.
		badShmHdr := append([]byte(nil), shmBytes...)
		badShmHdr[10] ^= 0x01
		if IsValidNodeWebStorageSQLiteSHM(badShmHdr, ps, walBytes) {
			t.Fatal("accepted SHM with mismatched header copies")
		}
		badShmSalt := append([]byte(nil), shmBytes...)
		badShmSalt[32] ^= 0x01
		c0, c1 := sqliteWALChecksum(badShmSalt[0:40], false, 0, 0)
		binary.LittleEndian.PutUint32(badShmSalt[40:44], c0)
		binary.LittleEndian.PutUint32(badShmSalt[44:48], c1)
		copy(badShmSalt[48:96], badShmSalt[0:48])
		if IsValidNodeWebStorageSQLiteSHM(badShmSalt, ps, walBytes) {
			t.Fatal("accepted SHM whose salt differs from WAL salt")
		}
		if IsValidNodeWebStorageSQLiteSHM(shmBytes[:32767], ps, walBytes) {
			t.Fatal("accepted non-32KiB-multiple SHM")
		}

		// Synthetic mxFrame=0, szPage=0 SHM (post-checkpoint empty WAL state) -> valid!
		emptyShm := make([]byte, 32768)
		binary.LittleEndian.PutUint32(emptyShm[0:4], 3007000)
		emptyShm[12] = 1
		ec0, ec1 := sqliteWALChecksum(emptyShm[0:40], false, 0, 0)
		binary.LittleEndian.PutUint32(emptyShm[40:44], ec0)
		binary.LittleEndian.PutUint32(emptyShm[44:48], ec1)
		copy(emptyShm[48:96], emptyShm[0:48])
		if !IsValidNodeWebStorageSQLiteSHM(emptyShm, ps, nil) {
			t.Fatal("rejected valid mxFrame=0, szPage=0 SHM")
		}

		// Smuggle CREATE TABLE keyframes(id INTEGER) into WAL while keeping main DB unchanged!
		taintedDir := t.TempDir()
		taintedPath := filepath.Join(taintedDir, "ls.sqlite")
		if err := os.WriteFile(taintedPath, origDB, 0o600); err != nil {
			t.Fatal(err)
		}
		smuggleJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA journal_mode=WAL; CREATE TABLE keyframes(id INTEGER); INSERT INTO keyframes VALUES (1);'); process.exit(0);`, taintedPath)
		if out, err := exec.Command(hostNode, "-e", smuggleJS).CombinedOutput(); err != nil {
			t.Fatalf("node:sqlite WAL smuggle failed: %v (%s)", err, string(out))
		}
		taintedDB, err := os.ReadFile(taintedPath)
		if err != nil {
			t.Fatal(err)
		}
		taintedWAL, err := os.ReadFile(taintedPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := IsValidNodeWebStorageSQLiteWithWAL(taintedDB, taintedWAL); ok {
			t.Fatal("IsValidNodeWebStorageSQLiteWithWAL accepted DB+WAL containing smuggled keyframes table")
		}

		// Real PRAGMA wal_checkpoint(TRUNCATE) leaving 0-byte -wal and mxFrame=0 -shm -> valid!
		truncDir := t.TempDir()
		truncPath := filepath.Join(truncDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+truncPath, "-e", `localStorage.setItem("a","1"); process.exit(0)`).CombinedOutput(); err != nil {
			t.Fatalf("trunc localStorage setup failed: %v (%s)", err, string(out))
		}
		truncJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA wal_checkpoint(TRUNCATE);'); process.exit(0);`, truncPath)
		if out, err := exec.Command(hostNode, "-e", truncJS).CombinedOutput(); err != nil {
			t.Fatalf("wal_checkpoint(TRUNCATE) failed: %v (%s)", err, string(out))
		}
		truncDB, err := os.ReadFile(truncPath)
		if err != nil {
			t.Fatal(err)
		}
		truncWAL, err := os.ReadFile(truncPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		truncSHM, err := os.ReadFile(truncPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		ok, ps = IsValidNodeWebStorageSQLiteWithWAL(truncDB, truncWAL)
		if !ok || ps != 4096 {
			t.Fatalf("IsValidNodeWebStorageSQLiteWithWAL(truncated WAL) = (%v, %d), want (true, 4096)", ok, ps)
		}
		if !IsValidNodeWebStorageSQLiteSHM(truncSHM, ps, truncWAL) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM rejected real wal_checkpoint(TRUNCATE) -shm")
		}
	})

	t.Run("IsValidNodeWebStorageSQLiteJournal validates TRUNCATE, hot, PERSIST, pre-sync DELETE, and rejects forged", func(t *testing.T) {
		// Empty TRUNCATE journal.
		if !IsValidNodeWebStorageSQLiteJournal(nil, 4096) || !IsValidNodeWebStorageSQLiteJournal([]byte{}, 4096) {
			t.Fatal("rejected 0-byte TRUNCATE rollback journal")
		}
		// Valid hot journal header.
		hot := make([]byte, 512)
		copy(hot[:8], []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7})
		binary.BigEndian.PutUint32(hot[20:24], 512)
		binary.BigEndian.PutUint32(hot[24:28], 4096)
		if !IsValidNodeWebStorageSQLiteJournal(hot, 4096) {
			t.Fatal("rejected valid hot rollback journal")
		}
		if IsValidNodeWebStorageSQLiteJournal(hot, 8192) {
			t.Fatal("accepted hot rollback journal with mismatched pageSize")
		}
		// PERSIST all-zero header (>= 512 bytes).
		persist := make([]byte, 512)
		if !IsValidNodeWebStorageSQLiteJournal(persist, 4096) {
			t.Fatal("rejected valid PERSIST zeroed rollback journal")
		}
		// Pre-sync DELETE zero-magic header with valid sectorSize and pageSize.
		presync := make([]byte, 512)
		binary.BigEndian.PutUint32(presync[20:24], 4096)
		binary.BigEndian.PutUint32(presync[24:28], 4096)
		if !IsValidNodeWebStorageSQLiteJournal(presync, 4096) {
			t.Fatal("rejected valid pre-sync DELETE rollback journal")
		}
		// Invalid journals.
		if IsValidNodeWebStorageSQLiteJournal([]byte(`{"frame":2,"rain":0.8}`), 4096) {
			t.Fatal("accepted scene JSON as rollback journal")
		}
		if IsValidNodeWebStorageSQLiteJournal(make([]byte, 28), 4096) {
			t.Fatal("accepted 28-byte all-zero journal (< 512 bytes)")
		}
		badSector := append([]byte(nil), hot...)
		binary.BigEndian.PutUint32(badSector[20:24], 777)
		if IsValidNodeWebStorageSQLiteJournal(badSector, 4096) {
			t.Fatal("accepted hot journal with non-power-of-2 sectorSize")
		}
		// Bounded 28-byte header check including >32 MiB oversized journal size.
		if !IsValidNodeWebStorageSQLiteJournalHeader(hot[:28], 64<<20, 4096) {
			t.Fatal("IsValidNodeWebStorageSQLiteJournalHeader rejected valid oversized hot journal header")
		}
		if !IsValidNodeWebStorageSQLiteJournalHeader(persist[:28], 64<<20, 4096) {
			t.Fatal("IsValidNodeWebStorageSQLiteJournalHeader rejected valid oversized PERSIST journal header")
		}
		if IsValidNodeWebStorageSQLiteJournalHeader(hot[:20], 512, 4096) {
			t.Fatal("IsValidNodeWebStorageSQLiteJournalHeader accepted short <28-byte header")
		}
	})
}

func TestFix57SQLiteMultiRegionSHMAndOversizedWALPrefix(t *testing.T) {
	t.Run("MinSQLiteSHMBytes matches SQLite WAL-index region capacity", func(t *testing.T) {
		cases := []struct {
			mxFrame uint32
			want    int64
		}{
			{0, 32768},
			{1, 32768},
			{4062, 32768},
			{4063, 65536},
			{5135, 65536},
			{8158, 65536},
			{8159, 98304},
			{14369, 131072},
		}
		for _, tc := range cases {
			if got := MinSQLiteSHMBytes(tc.mxFrame); got != tc.want {
				t.Fatalf("MinSQLiteSHMBytes(%d) = %d, want %d", tc.mxFrame, got, tc.want)
			}
		}
	})

	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping live SQLite multi-region WAL/SHM verification")
	}

	t.Run("Multi-region SHM (>4062 frames), checkpoints, forged/truncated SHM, and oversized WAL/DB prefix checks", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", `localStorage.setItem("init","1")`).CombinedOutput(); err != nil {
			t.Fatalf("node webstorage init failed: %v (%s)", err, string(out))
		}
		// Hold a read snapshot while generating >4,200 WAL frames (2 SHM regions = 65,536 bytes, <= 32 MiB) via real localStorage.setItem.
		genJS := fmt.Sprintf(`
const {DatabaseSync} = require('node:sqlite');
const reader = new DatabaseSync(%q);
reader.exec('BEGIN; SELECT count(*) FROM nodejs_webstorage;');
const pad = 'x'.repeat(2000);
for (let i = 0; i < 4800; i++) {
  localStorage.setItem('k' + (i %% 8), i + ':' + pad);
}
process.exit(0);
`, dbPath)
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+dbPath, "-e", genJS).CombinedOutput(); err != nil {
			t.Fatalf("multi-region WAL generation failed: %v (%s)", err, string(out))
		}
		dbBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		walBytes, err := os.ReadFile(dbPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		shmBytes, err := os.ReadFile(dbPath + "-shm")
		if err != nil {
			t.Fatal(err)
		}
		if len(shmBytes) < 65536 {
			t.Fatalf("expected multi-region SHM >= 65536 bytes, got %d (WAL=%d)", len(shmBytes), len(walBytes))
		}
		summary, ok := InspectNodeWebStorageSQLiteWithWAL(dbBytes, walBytes)
		if !ok {
			t.Fatalf("InspectNodeWebStorageSQLiteWithWAL rejected genuine multi-region DB+WAL (WAL=%d)", len(walBytes))
		}
		if !summary.HasWAL || summary.WALHeaderOnly || summary.CommittedFrames <= 4062 {
			t.Fatalf("unexpected WAL summary: %+v (want HasWAL=true, WALHeaderOnly=false, CommittedFrames>4062)", summary)
		}
		if !IsValidNodeWebStorageSQLiteSHMHeader(shmBytes[:96], int64(len(shmBytes)), summary) {
			t.Fatalf("IsValidNodeWebStorageSQLiteSHMHeader rejected intact %d-byte multi-region SHM (mxFrame=%d)", len(shmBytes), summary.CommittedFrames)
		}
		if !IsValidNodeWebStorageSQLiteSHM(shmBytes, summary.PageSize, walBytes) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM rejected intact multi-region SHM")
		}
		// Truncated SHM (first 32,768 bytes only) -> MUST reject!
		if IsValidNodeWebStorageSQLiteSHMHeader(shmBytes[:96], 32768, summary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader accepted truncated 32 KiB SHM for >4062 frames")
		}
		if IsValidNodeWebStorageSQLiteSHM(shmBytes[:32768], summary.PageSize, walBytes) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM accepted truncated 32 KiB SHM for >4062 frames")
		}
		// Forged 32,768-byte SHM with lowered mxFrame=1 and recomputed valid aCksum -> MUST reject!
		forgedShm := append([]byte(nil), shmBytes[:32768]...)
		binary.LittleEndian.PutUint32(forgedShm[16:20], 1)
		fc0, fc1 := sqliteWALChecksum(forgedShm[0:40], false, 0, 0)
		binary.LittleEndian.PutUint32(forgedShm[40:44], fc0)
		binary.LittleEndian.PutUint32(forgedShm[44:48], fc1)
		copy(forgedShm[48:96], forgedShm[0:48])
		if IsValidNodeWebStorageSQLiteSHMHeader(forgedShm[:96], 32768, summary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader accepted forged mxFrame=1 SHM")
		}
		if IsValidNodeWebStorageSQLiteSHM(forgedShm, summary.PageSize, walBytes) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM accepted forged mxFrame=1 SHM")
		}
		// Tampered nPage or aFrameCksum with valid aCksum -> MUST reject!
		badNPage := append([]byte(nil), shmBytes[:96]...)
		binary.LittleEndian.PutUint32(badNPage[20:24], summary.CommittedDBPages+1)
		nc0, nc1 := sqliteWALChecksum(badNPage[0:40], false, 0, 0)
		binary.LittleEndian.PutUint32(badNPage[40:44], nc0)
		binary.LittleEndian.PutUint32(badNPage[44:48], nc1)
		copy(badNPage[48:96], badNPage[0:48])
		if IsValidNodeWebStorageSQLiteSHMHeader(badNPage, int64(len(shmBytes)), summary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader accepted SHM with mismatched nPage")
		}
		badFrameCk := append([]byte(nil), shmBytes[:96]...)
		binary.LittleEndian.PutUint32(badFrameCk[24:28], summary.CommittedCk1^1)
		kc0, kc1 := sqliteWALChecksum(badFrameCk[0:40], false, 0, 0)
		binary.LittleEndian.PutUint32(badFrameCk[40:44], kc0)
		binary.LittleEndian.PutUint32(badFrameCk[44:48], kc1)
		copy(badFrameCk[48:96], badFrameCk[0:48])
		if IsValidNodeWebStorageSQLiteSHMHeader(badFrameCk, int64(len(shmBytes)), summary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader accepted SHM with mismatched aFrameCksum")
		}
		// Non-zero mxFrame paired with no WAL -> MUST reject!
		if IsValidNodeWebStorageSQLiteSHM(shmBytes, summary.PageSize, nil) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHM accepted mxFrame>0 SHM with nil WAL")
		}

		// Oversized WAL prefix check using bounded 1 MiB prefix of the genuine WAL + simulated >32 MiB frame-aligned size.
		prefixLen := len(walBytes)
		if prefixLen > MaxNodeDiagnosticWALPrefixBytes {
			prefixLen = MaxNodeDiagnosticWALPrefixBytes
		}
		frameSize := int64(24 + summary.PageSize)
		oversizedWALTotal := int64(32) + int64(14369)*frameSize // ~59 MiB, frame-aligned
		ovSummary, ok := InspectNodeWebStorageSQLiteWithOversizedWALPrefix(dbBytes, walBytes[:prefixLen], oversizedWALTotal)
		if !ok || !ovSummary.HasWAL || !ovSummary.WALHeaderOnly || ovSummary.WALTotalSize != oversizedWALTotal {
			t.Fatalf("InspectNodeWebStorageSQLiteWithOversizedWALPrefix failed: ok=%v summary=%+v", ok, ovSummary)
		}
		if !IsValidNodeWebStorageSQLiteSHMHeader(shmBytes[:96], int64(len(shmBytes)), ovSummary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader rejected valid SHM against oversized WAL summary")
		}
		if IsValidNodeWebStorageSQLiteSHMHeader(shmBytes[:96], 32768, ovSummary) {
			t.Fatal("IsValidNodeWebStorageSQLiteSHMHeader accepted truncated 32 KiB SHM against oversized WAL summary")
		}
		if _, ok := InspectNodeWebStorageSQLiteWithOversizedWALPrefix(dbBytes, walBytes[:prefixLen], oversizedWALTotal+7); ok {
			t.Fatal("InspectNodeWebStorageSQLiteWithOversizedWALPrefix accepted non-frame-aligned walTotalSize")
		}
		// Oversized DB header check.
		if ps, ok := IsValidOversizedNodeWebStorageSQLiteHeader(dbBytes[:4096], 64<<20); !ok || ps != 4096 {
			t.Fatalf("IsValidOversizedNodeWebStorageSQLiteHeader = (%d, %v), want (4096, true)", ps, ok)
		}
		if _, ok := IsValidOversizedNodeWebStorageSQLiteHeader(dbBytes[:4096], (64<<20)+13); ok {
			t.Fatal("IsValidOversizedNodeWebStorageSQLiteHeader accepted unaligned dbTotalSize")
		}

		// Real PASSIVE / FULL / RESTART checkpoints and same-connection RESTART+write with stale tail frames.
		for _, mode := range []string{"PASSIVE", "FULL", "RESTART"} {
			ckptJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA wal_checkpoint(%s);'); process.exit(0);`, dbPath, mode)
			if out, err := exec.Command(hostNode, "-e", ckptJS).CombinedOutput(); err != nil {
				t.Fatalf("wal_checkpoint(%s) failed: %v (%s)", mode, err, string(out))
			}
			cDB, _ := os.ReadFile(dbPath)
			cWAL, _ := os.ReadFile(dbPath + "-wal")
			cSHM, _ := os.ReadFile(dbPath + "-shm")
			cSum, ok := InspectNodeWebStorageSQLiteWithWAL(cDB, cWAL)
			if !ok {
				t.Fatalf("InspectNodeWebStorageSQLiteWithWAL failed after wal_checkpoint(%s)", mode)
			}
			if !IsValidNodeWebStorageSQLiteSHMHeader(cSHM[:96], int64(len(cSHM)), cSum) {
				t.Fatalf("IsValidNodeWebStorageSQLiteSHMHeader rejected real SHM after wal_checkpoint(%s): summary=%+v", mode, cSum)
			}
		}
		// Same-connection RESTART followed by a fresh write leaves stale old-salt tail frames in WAL.
		restartWriteJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('PRAGMA wal_checkpoint(RESTART);'); db.prepare('INSERT OR REPLACE INTO nodejs_webstorage(key, value) VALUES (?, ?)').run(Buffer.from('after', 'utf16le'), Buffer.from('val', 'utf16le')); process.exit(0);`, dbPath)
		if out, err := exec.Command(hostNode, "-e", restartWriteJS).CombinedOutput(); err != nil {
			t.Fatalf("RESTART+write failed: %v (%s)", err, string(out))
		}
		rDB, _ := os.ReadFile(dbPath)
		rWAL, _ := os.ReadFile(dbPath + "-wal")
		rSHM, _ := os.ReadFile(dbPath + "-shm")
		rSum, ok := InspectNodeWebStorageSQLiteWithWAL(rDB, rWAL)
		if !ok || rSum.CommittedFrames == 0 {
			t.Fatalf("InspectNodeWebStorageSQLiteWithWAL failed after RESTART+write: ok=%v sum=%+v", ok, rSum)
		}
		if !IsValidNodeWebStorageSQLiteSHMHeader(rSHM[:96], int64(len(rSHM)), rSum) {
			t.Fatalf("IsValidNodeWebStorageSQLiteSHMHeader rejected real SHM after RESTART+write (stale tail): sum=%+v", rSum)
		}
	})
}

func TestFix58NodeWebStorageSQLiteMasterDDLValidation(t *testing.T) {
	t.Run("canonicalizeSQLiteDDL normalizes whitespace outside string literals", func(t *testing.T) {
		got := canonicalizeSQLiteDDL("  CREATE   TABLE\tnodejs_webstorage (\n  key BLOB NOT NULL,\r\n  value BLOB NOT NULL,\n  PRIMARY KEY( key ) )  STRICT  ")
		want := nodeWebStorageAllowedSchemaSpecs["table:nodejs_webstorage"].canonicalSQL
		if got != want {
			t.Fatalf("canonicalizeSQLiteDDL(table) = %q, want %q", got, want)
		}

		// Preserve single-quoted literals (including spaces and escaped quotes) verbatim.
		lit := canonicalizeSQLiteDDL("SELECT RAISE( ABORT , 'Quota  ''Exceeded'' (x)' ) WHERE total_size > max_size ;")
		wantLit := "SELECT RAISE(ABORT,'Quota  ''Exceeded'' (x)')WHERE total_size>max_size;"
		if lit != wantLit {
			t.Fatalf("canonicalizeSQLiteDDL(literal) = %q, want %q", lit, wantLit)
		}

		// Any added column or renamed column changes canonical DDL.
		added := canonicalizeSQLiteDDL("CREATE TABLE nodejs_webstorage(key BLOB NOT NULL, value BLOB NOT NULL, PRIMARY KEY(key), rain_intensity REAL) STRICT")
		if added == want {
			t.Fatal("canonicalizeSQLiteDDL collapsed added column to base table DDL")
		}
	})

	hostNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	t.Run("real Node Web Storage DDL validation accepts ANALYZE and rejects schema mutations", func(t *testing.T) {
		baseDir := t.TempDir()
		baseDBPath := filepath.Join(baseDir, "ls.sqlite")
		if out, err := exec.Command(hostNode, "--experimental-webstorage", "--localstorage-file="+baseDBPath, "-e", `localStorage.setItem("k","v");`).CombinedOutput(); err != nil {
			t.Fatalf("seed node webstorage: %v (%s)", err, string(out))
		}
		baseDBBytes, err := os.ReadFile(baseDBPath)
		if err != nil {
			t.Fatal(err)
		}
		if !IsValidNodeWebStorageSQLite(baseDBBytes) {
			t.Fatal("IsValidNodeWebStorageSQLite rejected freshly created Node Web Storage DB")
		}

		cloneDB := func(t *testing.T, name string) string {
			t.Helper()
			p := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(p, baseDBBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}

		// 1. ANALYZE (creates sqlite_stat1) must pass both while live in -wal and after close.
		analyzePath := cloneDB(t, "analyze.sqlite")
		analyzeWALJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('ANALYZE;'); process.exit(0);`, analyzePath)
		if out, err := exec.Command(hostNode, "-e", analyzeWALJS).CombinedOutput(); err != nil {
			t.Fatalf("ANALYZE (WAL): %v (%s)", err, string(out))
		}
		aDB, _ := os.ReadFile(analyzePath)
		aWAL, _ := os.ReadFile(analyzePath + "-wal")
		if len(aWAL) == 0 {
			t.Fatal("expected non-empty WAL after ANALYZE + process.exit(0)")
		}
		if _, ok := InspectNodeWebStorageSQLiteWithWAL(aDB, aWAL); !ok {
			t.Fatal("InspectNodeWebStorageSQLiteWithWAL rejected genuine Web Storage DB after ANALYZE in WAL")
		}
		closeJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.prepare('SELECT 1 FROM sqlite_master LIMIT 1').get(); db.close();`, analyzePath)
		if out, err := exec.Command(hostNode, "-e", closeJS).CombinedOutput(); err != nil {
			t.Fatalf("close after ANALYZE: %v (%s)", err, string(out))
		}
		if _, err := os.Stat(analyzePath + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected WAL removed after close, stat err=%v", err)
		}
		aDBClosed, _ := os.ReadFile(analyzePath)
		if !IsValidNodeWebStorageSQLite(aDBClosed) {
			t.Fatal("IsValidNodeWebStorageSQLite rejected genuine Web Storage DB after ANALYZE + close")
		}

		// 2. ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL -> rejected in WAL AND after close!
		alterPath := cloneDB(t, "alter.sqlite")
		alterWALJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec('ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL; UPDATE nodejs_webstorage SET rain_intensity = 0.8;'); process.exit(0);`, alterPath)
		if out, err := exec.Command(hostNode, "-e", alterWALJS).CombinedOutput(); err != nil {
			t.Fatalf("ALTER TABLE (WAL): %v (%s)", err, string(out))
		}
		altDB, _ := os.ReadFile(alterPath)
		altWAL, _ := os.ReadFile(alterPath + "-wal")
		if len(altWAL) == 0 {
			t.Fatal("expected non-empty WAL after ALTER TABLE + process.exit(0)")
		}
		if _, ok := InspectNodeWebStorageSQLiteWithWAL(altDB, altWAL); ok {
			t.Fatal("InspectNodeWebStorageSQLiteWithWAL accepted ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL in WAL")
		}
		closeAlterJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.prepare('SELECT 1 FROM sqlite_master LIMIT 1').get(); db.close();`, alterPath)
		if out, err := exec.Command(hostNode, "-e", closeAlterJS).CombinedOutput(); err != nil {
			t.Fatalf("close after ALTER TABLE: %v (%s)", err, string(out))
		}
		if _, err := os.Stat(alterPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected WAL removed after ALTER TABLE close, stat err=%v", err)
		}
		altDBClosed, _ := os.ReadFile(alterPath)
		if IsValidNodeWebStorageSQLite(altDBClosed) {
			t.Fatal("IsValidNodeWebStorageSQLite accepted ALTER TABLE nodejs_webstorage ADD COLUMN rain_intensity REAL after close")
		}

		// 3. Other schema mutations: state table ADD COLUMN, sqlite_stat1 ADD COLUMN, RENAME COLUMN, modified trigger.
		mutations := []struct {
			name string
			sql  string
		}{
			{
				name: "ALTER TABLE nodejs_webstorage_state ADD COLUMN extra INT",
				sql:  `ALTER TABLE nodejs_webstorage_state ADD COLUMN extra INT;`,
			},
			{
				name: "ANALYZE + tampered sqlite_stat1 DDL via writable_schema",
				sql:  `ANALYZE; PRAGMA writable_schema=ON; UPDATE sqlite_master SET sql='CREATE TABLE sqlite_stat1(tbl,idx,stat,extra)' WHERE name='sqlite_stat1'; PRAGMA writable_schema=OFF;`,
			},
			{
				name: "tampered tbl_name on nodejs_quota_insert via writable_schema",
				sql:  `PRAGMA writable_schema=ON; UPDATE sqlite_master SET tbl_name='nodejs_webstorage_state' WHERE name='nodejs_quota_insert'; PRAGMA writable_schema=OFF;`,
			},
			{
				name: "non-NULL sql on sqlite_autoindex_nodejs_webstorage_1 via writable_schema",
				sql:  `PRAGMA writable_schema=ON; UPDATE sqlite_master SET sql='CREATE INDEX sqlite_autoindex_nodejs_webstorage_1 ON nodejs_webstorage(key)' WHERE name='sqlite_autoindex_nodejs_webstorage_1'; PRAGMA writable_schema=OFF;`,
			},
			{
				name: "ALTER TABLE nodejs_webstorage RENAME COLUMN value TO payload",
				sql:  `ALTER TABLE nodejs_webstorage RENAME COLUMN value TO payload;`,
			},
			{
				name: "replaced trigger body nodejs_quota_insert",
				sql:  `DROP TRIGGER nodejs_quota_insert; CREATE TRIGGER nodejs_quota_insert AFTER INSERT ON nodejs_webstorage FOR EACH ROW BEGIN SELECT 1; END;`,
			},
		}
		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				// Check in WAL before close.
				pWAL := cloneDB(t, "mut-wal.sqlite")
				walJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec(%q); process.exit(0);`, pWAL, tc.sql)
				if out, err := exec.Command(hostNode, "-e", walJS).CombinedOutput(); err != nil {
					t.Fatalf("mutate (WAL): %v (%s)", err, string(out))
				}
				mDB, _ := os.ReadFile(pWAL)
				mWAL, _ := os.ReadFile(pWAL + "-wal")
				if len(mWAL) == 0 {
					t.Fatalf("expected non-empty WAL for %s", tc.name)
				}
				if _, ok := InspectNodeWebStorageSQLiteWithWAL(mDB, mWAL); ok {
					t.Fatalf("InspectNodeWebStorageSQLiteWithWAL accepted %s in WAL", tc.name)
				}
				// Check after normal close (checkpointed into main DB, WAL removed).
				pClosed := cloneDB(t, "mut-closed.sqlite")
				cJS := fmt.Sprintf(`const {DatabaseSync} = require('node:sqlite'); const db = new DatabaseSync(%q); db.exec(%q); db.close();`, pClosed, tc.sql)
				if out, err := exec.Command(hostNode, "-e", cJS).CombinedOutput(); err != nil {
					t.Fatalf("mutate+close: %v (%s)", err, string(out))
				}
				if _, err := os.Stat(pClosed + "-wal"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected WAL removed after mutate+close, stat err=%v", err)
				}
				mDBClosed, _ := os.ReadFile(pClosed)
				if IsValidNodeWebStorageSQLite(mDBClosed) {
					t.Fatalf("IsValidNodeWebStorageSQLite accepted %s after close", tc.name)
				}
			})
		}
	})
}
