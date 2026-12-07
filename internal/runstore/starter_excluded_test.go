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
			{name: "wrong version 0", raw: `{"version":0,"path_hashes":[]}`},
			{name: "wrong version 3", raw: `{"version":3,"path_hashes":[]}`},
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
		if string(raw) != "{\"version\":2,\"path_hashes\":[]}\n" {
			t.Fatalf("raw manifest = %q, want explicit v2 empty array", string(raw))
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

	t.Run("WriteStarterExcludedManifestWithDiagnostics and ParseStarterExcludedManifestWithVersion strict validation", func(t *testing.T) {
		runDir := t.TempDir()
		pHash1 := HashStarterExcludedRelPath("frame.1.json")
		cHash1 := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pHash2 := HashStarterExcludedRelPath("isolate-0x1-2-v8.log")
		cHash2 := "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		pHash3 := HashStarterExcludedRelPath("ls.sqlite")
		cHash3 := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

		// Reject invalid hashes and invalid kind before writing.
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
		for _, badKind := range []string{"cpu-profile", "unknown", "LOCALSTORAGE", "trace-events"} {
			if err := WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []StarterExcludedDiagnostic{
				{PathHash: pHash1, ContentHash: cHash1, Kind: badKind},
			}); err == nil {
				t.Fatalf("WriteStarterExcludedManifestWithDiagnostics accepted invalid kind %q", badKind)
			}
		}

		// Valid write deduplicates and sorts deterministically, writes version 2, preserves kind,
		// and keeps path_hashes strictly sensitive paths.
		err := WriteStarterExcludedManifestWithDiagnostics(runDir, []string{".qwen/settings.json"}, []StarterExcludedDiagnostic{
			{PathHash: pHash2, ContentHash: cHash2, Kind: "v8_prof_log"},
			{PathHash: pHash1, ContentHash: cHash1, Kind: "trace_events"},
			{PathHash: pHash1, ContentHash: cHash1, Kind: "trace_events"},
			{PathHash: pHash3, ContentHash: cHash3, Kind: "localstorage"},
		})
		if err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(runDir, StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		parsedV2, err := ParseStarterExcludedManifestWithVersion(raw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifestWithVersion: %v", err)
		}
		if parsedV2.Version != StarterExcludedManifestVersion {
			t.Fatalf("parsedV2.Version = %d, want %d", parsedV2.Version, StarterExcludedManifestVersion)
		}
		if !parsedV2.PathHashes[HashStarterExcludedRelPath(".qwen/settings.json")] || len(parsedV2.PathHashes) != 1 {
			t.Fatalf("unexpected v2 pathHashes = %v", parsedV2.PathHashes)
		}
		if parsedV2.PathHashes[pHash1] || parsedV2.PathHashes[pHash2] || parsedV2.PathHashes[pHash3] {
			t.Fatalf("diagnostic path hashes leaked into path_hashes: %v", parsedV2.PathHashes)
		}
		if len(parsedV2.DiagnosticEntries[pHash1]) != 1 || parsedV2.DiagnosticEntries[pHash1][0].Kind != "trace_events" || parsedV2.DiagnosticEntries[pHash1][0].ContentHash != cHash1 {
			t.Fatalf("unexpected v2 diag entry for frame.1.json: %+v", parsedV2.DiagnosticEntries[pHash1])
		}
		if len(parsedV2.DiagnosticEntries[pHash2]) != 1 || parsedV2.DiagnosticEntries[pHash2][0].Kind != "v8_prof_log" {
			t.Fatalf("unexpected v2 diag entry for v8 log: %+v", parsedV2.DiagnosticEntries[pHash2])
		}
		if len(parsedV2.DiagnosticEntries[pHash3]) != 1 || parsedV2.DiagnosticEntries[pHash3][0].Kind != "localstorage" {
			t.Fatalf("unexpected v2 diag entry for ls.sqlite: %+v", parsedV2.DiagnosticEntries[pHash3])
		}

		// All 8 canonical kinds round-trip cleanly.
		allKinds := []string{"cpu_profile", "heap_profile", "trace_events", "report", "v8_prof_log", "tls_keylog", "warnings", "localstorage"}
		allDiags := make([]StarterExcludedDiagnostic, 0, len(allKinds))
		for i, k := range allKinds {
			allDiags = append(allDiags, StarterExcludedDiagnostic{
				PathHash:    HashStarterExcludedRelPath(fmt.Sprintf("diag-%d.dat", i)),
				ContentHash: cHash1,
				Kind:        k,
			})
		}
		kindDir := t.TempDir()
		if err := WriteStarterExcludedManifestWithDiagnostics(kindDir, nil, allDiags); err != nil {
			t.Fatalf("WriteStarterExcludedManifestWithDiagnostics(all 8 kinds): %v", err)
		}
		kindRaw, err := os.ReadFile(filepath.Join(kindDir, StarterExcludedFile))
		if err != nil {
			t.Fatal(err)
		}
		parsedKinds, err := ParseStarterExcludedManifestWithVersion(kindRaw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifestWithVersion(all 8 kinds): %v", err)
		}
		for i, k := range allKinds {
			ph := HashStarterExcludedRelPath(fmt.Sprintf("diag-%d.dat", i))
			if len(parsedKinds.DiagnosticEntries[ph]) != 1 || parsedKinds.DiagnosticEntries[ph][0].Kind != k {
				t.Fatalf("round-trip kind %q got %+v", k, parsedKinds.DiagnosticEntries[ph])
			}
		}

		// Backward-compatible wrappers still work.
		pathHashes, diagHashes, err := ParseStarterExcludedManifest(raw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifest: %v", err)
		}
		if !pathHashes[HashStarterExcludedRelPath(".qwen/settings.json")] || len(pathHashes) != 1 {
			t.Fatalf("unexpected pathHashes = %v", pathHashes)
		}
		if !diagHashes[pHash1][cHash1] || !diagHashes[pHash2][cHash2] || !diagHashes[pHash3][cHash3] || len(diagHashes) != 3 {
			t.Fatalf("unexpected diagHashes = %v", diagHashes)
		}
		compatHashes, err := ParseStarterExcludedHashes(raw)
		if err != nil || len(compatHashes) != 1 || !compatHashes[HashStarterExcludedRelPath(".qwen/settings.json")] {
			t.Fatalf("ParseStarterExcludedHashes compat = (%v, %v)", compatHashes, err)
		}

		// Legacy v1 manifest compatibility (path-only AND historical d55aecdb diagnostic_entries)
		// succeeds with Version == 1.
		legacyRaw := []byte(fmt.Sprintf(`{"version":1,"path_hashes":[%q]}`, pHash1))
		parsedV1, err := ParseStarterExcludedManifestWithVersion(legacyRaw)
		if err != nil {
			t.Fatalf("ParseStarterExcludedManifestWithVersion(v1): %v", err)
		}
		if parsedV1.Version != StarterExcludedLegacyManifestVersion || !parsedV1.PathHashes[pHash1] || parsedV1.DiagnosticEntries != nil {
			t.Fatalf("unexpected parsedV1 = %+v", parsedV1)
		}

		// Historical d55aecdb v1 manifests with diagnostic_entries (with/without kind, empty, any key order).
		validV1DiagManifests := []struct {
			name     string
			raw      string
			wantDiag int
			wantKind string
		}{
			{
				name:     "v1 with empty diagnostic_entries",
				raw:      `{"version":1,"path_hashes":[],"diagnostic_entries":[]}`,
				wantDiag: 0,
			},
			{
				name:     "v1 with diagnostic_entries before version",
				raw:      `{"diagnostic_entries":[],"path_hashes":[],"version":1}`,
				wantDiag: 0,
			},
			{
				name:     "v1 d55aecdb populated diagnostic_entries without kind",
				raw:      `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `"}]}`,
				wantDiag: 1,
				wantKind: "",
			},
			{
				name:     "v1 populated diagnostic_entries with kind",
				raw:      `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":"trace_events"}]}`,
				wantDiag: 1,
				wantKind: "trace_events",
			},
		}
		for _, tc := range validV1DiagManifests {
			t.Run(tc.name, func(t *testing.T) {
				parsed, err := ParseStarterExcludedManifestWithVersion([]byte(tc.raw))
				if err != nil {
					t.Fatalf("ParseStarterExcludedManifestWithVersion(%s): %v", tc.raw, err)
				}
				if parsed.Version != StarterExcludedLegacyManifestVersion {
					t.Fatalf("parsed.Version = %d, want 1", parsed.Version)
				}
				if len(parsed.DiagnosticEntries) != tc.wantDiag {
					t.Fatalf("len(parsed.DiagnosticEntries) = %d, want %d", len(parsed.DiagnosticEntries), tc.wantDiag)
				}
				if tc.wantDiag == 1 {
					entries := parsed.DiagnosticEntries[pHash1]
					if len(entries) != 1 || entries[0].ContentHash != cHash1 || entries[0].Kind != tc.wantKind {
						t.Fatalf("parsed.DiagnosticEntries[%s] = %+v, want content=%s kind=%q", pHash1, entries, cHash1, tc.wantKind)
					}
				}
			})
		}

		// Reject malformed v1 & v2 diagnostic_entries variants.
		badManifests := []struct {
			name string
			raw  string
		}{
			{"v1 null diagnostic_entries", `{"version":1,"path_hashes":[],"diagnostic_entries":null}`},
			{"v1 duplicate diagnostic_entries", `{"version":1,"path_hashes":[],"diagnostic_entries":[],"diagnostic_entries":[]}`},
			{"v1 unknown diagnostic key", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","extra":1}]}`},
			{"v1 invalid kind", `{"version":1,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":"bogus"}]}`},
			{"null diagnostic_entries", `{"version":2,"path_hashes":[],"diagnostic_entries":null}`},
			{"duplicate diagnostic_entries", `{"version":2,"path_hashes":[],"diagnostic_entries":[],"diagnostic_entries":[]}`},
			{"non-object element", `{"version":2,"path_hashes":[],"diagnostic_entries":["` + pHash1 + `"]}`},
			{"missing content_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `"}]}`},
			{"missing path_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"content_hash":"` + cHash1 + `"}]}`},
			{"duplicate path_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"duplicate content_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"unknown diagnostic key", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","extra":1}]}`},
			{"case-folded diagnostic key", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"Path_Hash":"` + pHash1 + `","content_hash":"` + cHash1 + `"}]}`},
			{"invalid content_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"bad"}]}`},
			{"null content_hash", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":null}]}`},
			{"null kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":null}]}`},
			{"empty kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":""}]}`},
			{"non-string kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":123}]}`},
			{"unknown kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":"cpu-profile"}]}`},
			{"duplicate kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","kind":"localstorage","kind":"localstorage"}]}`},
			{"case-folded Kind", `{"version":2,"path_hashes":[],"diagnostic_entries":[{"path_hash":"` + pHash1 + `","content_hash":"` + cHash1 + `","Kind":"localstorage"}]}`},
		}
		for _, tc := range badManifests {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ParseStarterExcludedManifestWithVersion([]byte(tc.raw)); err == nil {
					t.Fatalf("ParseStarterExcludedManifestWithVersion(%s) = nil error, want rejection", tc.raw)
				}
			})
		}
	})
}
