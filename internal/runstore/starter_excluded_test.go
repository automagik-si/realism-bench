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
			{name: "float version", raw: `{"version":1.0,"path_hashes":[]}`},
			{name: "string version", raw: `{"version":"1","path_hashes":[]}`},
			{name: "case-folded keys", raw: `{"Version":1,"PATH_HASHES":[]}`},
			{name: "duplicate path_hashes null then array", raw: `{"version":1,"path_hashes":null,"path_hashes":[]}`},
			{name: "duplicate path_hashes arrays", raw: `{"version":1,"path_hashes":[],"path_hashes":[]}`},
			{name: "duplicate version", raw: `{"version":1,"version":1,"path_hashes":[]}`},
			{name: "unknown field", raw: `{"version":1,"path_hashes":[],"extra":1}`},
			{name: "invalid hash entry", raw: `{"version":1,"path_hashes":["not-a-hash"]}`},
			{name: "non-string hash entry", raw: `{"version":1,"path_hashes":[123]}`},
			{name: "trailing JSON value", raw: `{"version":1,"path_hashes":[]} {}`},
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
		for _, core := range []string{
			"src/main.js", "./src/main.js", "SRC/MAIN.JS", "./SRC/MAIN.JS", "Src/Main.Js",
			"realism.json", "./realism.json", "Realism.json", "./Realism.json", "REALISM.JSON",
			"lmark.json", "./lmark.json", "LMARK.JSON", "./Lmark.Json",
		} {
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

	t.Run("CoversProtectedCoreStarterPath catches both core files and ancestor directories", func(t *testing.T) {
		for _, covered := range []string{
			"src", "./src", "src/", "SRC", "./SRC", "SRC/", "Src",
			"src/main.js", "./src/main.js", "SRC/MAIN.JS", "./SRC/MAIN.JS",
			"realism.json", "Realism.json", "./Realism.json",
			"lmark.json", "LMARK.JSON",
		} {
			if !CoversProtectedCoreStarterPath(covered) {
				t.Fatalf("CoversProtectedCoreStarterPath(%q) = false, want true", covered)
			}
		}
		for _, uncovered := range []string{"", ".", "./", "src2", "SRC2", "src/other.js", "cfg", "cfg/sys.json", "oauth_creds.md"} {
			if CoversProtectedCoreStarterPath(uncovered) {
				t.Fatalf("CoversProtectedCoreStarterPath(%q) = true, want false", uncovered)
			}
		}
	})

	t.Run("WriteStarterExcludedManifestWithDiagnostics and ParseStarterExcludedManifest strict validation", func(t *testing.T) {
		runDir := t.TempDir()
		pHash1 := HashStarterExcludedRelPath("frame.1.json")
		cHash1 := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pHash2 := HashStarterExcludedRelPath("isolate-0x1-2-v8.log")
		cHash2 := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

		// Reject invalid hashes before writing.
		if err := WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []StarterExcludedDiagnostic{
			{PathHash: "not-a-hash", ContentHash: cHash1},
		}); err == nil {
			t.Fatal("WriteStarterExcludedManifestWithDiagnostics accepted invalid path_hash")
		}
		if err := WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []StarterExcludedDiagnostic{
			{PathHash: pHash1, ContentHash: "sha256:UPPERCASE"},
		}); err == nil {
			t.Fatal("WriteStarterExcludedManifestWithDiagnostics accepted invalid content_hash")
		}

		// Valid write deduplicates and sorts deterministically; path_hashes stays strictly sensitive paths.
		err := WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []StarterExcludedDiagnostic{
			{PathHash: pHash2, ContentHash: cHash2},
			{PathHash: pHash1, ContentHash: cHash1},
			{PathHash: pHash1, ContentHash: cHash1},
		})
		if err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(runDir, StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		pathHashes, diagHashes, err := ParseStarterExcludedManifest(raw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifest: %v", err)
		}
		if !pathHashes[HashStarterExcludedRelPath(".qwen/settings.json")] || len(pathHashes) != 1 {
			t.Fatalf("unexpected pathHashes = %v", pathHashes)
		}
		if pathHashes[pHash1] || pathHashes[pHash2] {
			t.Fatalf("diagnostic path hashes leaked into path_hashes: %v", pathHashes)
		}
		if !diagHashes[pHash1][cHash1] || !diagHashes[pHash2][cHash2] || len(diagHashes) != 2 {
			t.Fatalf("unexpected diagHashes = %v", diagHashes)
		}
		// Backward-compatible ParseStarterExcludedHashes returns only pathHashes.
		compatHashes, err := ParseStarterExcludedHashes(raw)
		if err != nil || len(compatHashes) != 1 || !compatHashes[HashStarterExcludedRelPath(".qwen/settings.json")] {
			t.Fatalf("ParseStarterExcludedHashes compat = (%v, %v)", compatHashes, err)
		}

		// Reject malformed diagnostic_entries variants.
		badManifests := []struct {
			name string
			raw  string
		}{
			{"null diagnostic_entries", `{"version":1,"path_hashes":[],"diagnostic_entries":null}`},
			{"duplicate diagnostic_entries", `{"version":1,"path_hashes":[],"diagnostic_entries":[],"diagnostic_entries":[]}`},
			{"non-object element", `{"version":1,"path_hashes":[],"diagnostic_entries":["` + pHash1 + `"]}`},
			{"missing content_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `"}]}`},
			{"missing path_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"content_hash":"` + cHash1 + `"}]}`},
			{"duplicate path_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"duplicate content_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"unknown diagnostic key", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","extra":1}]}`},
			{"case-folded diagnostic key", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"Path_Hash":"` + pHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"invalid content_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"bad"}]}`},
			{"null content_hash", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":null}]}`},
		}
		for _, tc := range badManifests {
			t.Run(tc.name, func(t *testing.T) {
				if _, _, err := ParseStarterExcludedManifest([]byte(tc.raw)); err == nil {
					t.Fatalf("ParseStarterExcludedManifest(%s) = nil error, want rejection", tc.raw)
				}
			})
		}
	})
}
