package runstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestStarterExcludedManifestSchemaAndSizeLimits(t *testing.T) {
	t.Run("ParseStarterExcludedHashes rejects missing or null path_hashes and accepts empty array", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{name: "missing path_hashes", raw: `{"version":1}`},
			{name: "null path_hashes", raw: `{"version":1,"path_hashes":null}`},
			{name: "non-array path_hashes", raw: `{"version":1,"path_hashes":"sha256:0000000000000000000000000000000000000000000000000000000000000000"}`},
			{name: "missing version", raw: `{"path_hashes":[]}`},
			{name: "wrong version", raw: `{"version":2,"path_hashes":[]}`},
			{name: "unknown field", raw: `{"version":1,"path_hashes":[],"extra":1}`},
			{name: "invalid hash entry", raw: `{"version":1,"path_hashes":["not-a-hash"]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ParseStarterExcludedHashes([]byte(tc.raw)); err == nil {
					t.Fatalf("ParseStarterExcludedHashes(%s) = nil error, want rejection", tc.raw)
				}
			})
		}

		hashes, err := ParseStarterExcludedHashes([]byte(`{"version":1,"path_hashes":[]}`))
		if err != nil {
			t.Fatalf("ParseStarterExcludedHashes(empty array): %v", err)
		}
		if len(hashes) != 0 {
			t.Fatalf("len(hashes) = %d, want 0", len(hashes))
		}
	})

	t.Run("WriteStarterExcludedManifest enforces 1 MiB limit before writing any file", func(t *testing.T) {
		runDir := t.TempDir()
		paths := make([]string, 15000)
		for i := range paths {
			paths[i] = fmt.Sprintf("cfg/file-%05d.json", i)
		}
		if err := WriteStarterExcludedManifest(runDir, paths); err == nil {
			t.Fatal("WriteStarterExcludedManifest(15000 paths) = nil error, want >1 MiB error")
		}
		if _, err := os.Stat(filepath.Join(runDir, StarterExcludedFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversize WriteStarterExcludedManifest wrote %s (stat err=%v)", StarterExcludedFile, err)
		}
		entries, err := os.ReadDir(runDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected no temp or manifest files in %s, found %d entries", runDir, len(entries))
		}
	})

	t.Run("WriteStarterExcludedManifest writes explicit empty JSON array when empty", func(t *testing.T) {
		runDir := t.TempDir()
		if err := WriteStarterExcludedManifest(runDir, nil); err != nil {
			t.Fatalf("WriteStarterExcludedManifest(nil): %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(runDir, StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != "{\"version\":1,\"path_hashes\":[]}\n" {
			t.Fatalf("raw manifest = %q, want explicit empty array", string(raw))
		}
		hashes, err := ParseStarterExcludedHashes(raw)
		if err != nil || len(hashes) != 0 {
			t.Fatalf("ParseStarterExcludedHashes(%q) = (%v, %v), want empty map", string(raw), hashes, err)
		}
	})

	t.Run("IsProtectedCoreStarterPath identifies core scene files cleanly", func(t *testing.T) {
		for _, core := range []string{"src/main.js", "./src/main.js", "realism.json", "./realism.json", "lmark.json", "./lmark.json"} {
			if !IsProtectedCoreStarterPath(core) {
				t.Fatalf("IsProtectedCoreStarterPath(%q) = false, want true", core)
			}
		}
		for _, nonCore := range []string{"", "src/other.js", "cfg/sys.json", "src/main.js ", "oauth_creds.md"} {
			if IsProtectedCoreStarterPath(nonCore) {
				t.Fatalf("IsProtectedCoreStarterPath(%q) = true, want false", nonCore)
			}
		}
	})
}
