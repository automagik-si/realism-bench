package runstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// StarterExcludedFile is the runner-owned, local-only sidecar written inside a run directory
// after agent quarantine and workspace scrubbing. It records only opaque SHA-256 digests of
// workspace-local Qwen config paths excluded at launch/scrub so saved-run starter evaluation
// is independent of the evaluating shell's environment variables. It is never uploaded by
// client.Submit.
const (
	StarterExcludedFile                  = "starter_excluded.json"
	StarterExcludedManifestVersion       = 2
	StarterExcludedLegacyManifestVersion = 1
	MaxStarterExcludedManifestSize       = 1 << 20 // 1 MiB
)

// StarterExcludedDiagnostic binds an excluded Node/V8 diagnostic artifact's opaque
// workspace-relative path hash to the exact SHA-256 content digest verified at run finish
// and (optionally) its canonical diagnostic kind for live schema revalidation.
type StarterExcludedDiagnostic struct {
	PathHash    string `json:"path_hash"`
	ContentHash string `json:"content_hash"`
	Kind        string `json:"kind,omitempty"`
}

// StarterExcludedManifest stores versioned opaque SHA-256 digests of excluded relative paths
// (sensitive config paths in PathHashes) and optional content-bound verified diagnostic entries.
type StarterExcludedManifest struct {
	Version           int                         `json:"version"`
	PathHashes        []string                    `json:"path_hashes"`
	DiagnosticEntries []StarterExcludedDiagnostic `json:"diagnostic_entries,omitempty"`
}

// ParsedStarterExcludedManifest holds the strictly validated contents and schema version
// decoded from starter_excluded.json.
type ParsedStarterExcludedManifest struct {
	Version           int
	PathHashes        map[string]bool
	DiagnosticEntries map[string][]StarterExcludedDiagnostic // keyed by PathHash
}

var validStarterDiagnosticKinds = map[string]bool{
	"cpu_profile":  true,
	"heap_profile": true,
	"trace_events": true,
	"report":       true,
	"v8_prof_log":  true,
	"tls_keylog":   true,
	"warnings":     true,
	"localstorage": true,
}

func isValidStarterDiagnosticKind(kind string) bool {
	return validStarterDiagnosticKinds[kind]
}

var protectedCoreStarterPaths = []string{
	"src/main.js",
	"realism.json",
	"lmark.json",
}

// IsProtectedCoreStarterPath reports whether rel names a core scene file
// (src/main.js, realism.json, or lmark.json) that must never be excluded from Git,
// scrubbed as runtime config, or omitted from starter-modification verification.
// Comparison is case-insensitive so alternate spellings (e.g. SRC/MAIN.JS or Realism.json)
// cannot bypass protection on case-insensitive volumes.
func IsProtectedCoreStarterPath(rel string) bool {
	if rel == "" {
		return false
	}
	clean := strings.ToLower(filepath.ToSlash(filepath.Clean(rel)))
	for _, core := range protectedCoreStarterPaths {
		if clean == core {
			return true
		}
	}
	return false
}

// CoversProtectedCoreStarterPath reports whether rel names a protected core starter file
// (src/main.js, realism.json, or lmark.json) OR an ancestor directory prefix of one
// (for example, "src" or "SRC" covers "src/main.js"). Comparison is case-insensitive.
func CoversProtectedCoreStarterPath(rel string) bool {
	if rel == "" {
		return false
	}
	clean := strings.ToLower(filepath.ToSlash(filepath.Clean(rel)))
	if clean == "" || clean == "." {
		return false
	}
	for _, core := range protectedCoreStarterPaths {
		if clean == core || strings.HasPrefix(core, clean+"/") {
			return true
		}
	}
	return false
}

// IsProtectedStarterCoreRelPath is an alias for IsProtectedCoreStarterPath.
func IsProtectedStarterCoreRelPath(rel string) bool {
	return IsProtectedCoreStarterPath(rel)
}

// HashStarterExcludedRelPath returns the canonical opaque digest ("sha256:<hex>") for a
// slash-normalized workspace-relative path.
func HashStarterExcludedRelPath(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func isValidStarterExcludedHash(h string) bool {
	if !strings.HasPrefix(h, "sha256:") || len(h) != len("sha256:")+64 {
		return false
	}
	for i := len("sha256:"); i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// WriteStarterExcludedManifest atomically writes runDir/starter_excluded.json (mode 0600)
// containing sorted, deduplicated opaque SHA-256 hashes of every non-core excluded path.
func WriteStarterExcludedManifest(runDir string, relPaths []string) error {
	return WriteStarterExcludedManifestWithDiagnostics(runDir, relPaths, nil)
}

// WriteStarterExcludedManifestWithDiagnostics atomically writes runDir/starter_excluded.json
// (mode 0600) containing sorted, deduplicated opaque SHA-256 hashes of sensitive config paths
// in path_hashes and sorted, deduplicated content-bound diagnostic exclusions in
// diagnostic_entries. Every diagnostic PathHash and ContentHash is validated strictly.
func WriteStarterExcludedManifestWithDiagnostics(runDir string, relPaths []string, diagnostics []StarterExcludedDiagnostic) error {
	if runDir == "" {
		return fmt.Errorf("run directory is empty")
	}
	seen := make(map[string]bool, len(relPaths))
	hashes := make([]string, 0, len(relPaths))
	for _, rel := range relPaths {
		if rel == "" || IsProtectedStarterCoreRelPath(rel) {
			continue
		}
		h := HashStarterExcludedRelPath(rel)
		if !seen[h] {
			seen[h] = true
			hashes = append(hashes, h)
		}
	}
	sort.Strings(hashes)

	var diagEntries []StarterExcludedDiagnostic
	if len(diagnostics) > 0 {
		type diagKey struct {
			pathHash    string
			contentHash string
			kind        string
		}
		seenDiag := make(map[diagKey]bool, len(diagnostics))
		diagEntries = make([]StarterExcludedDiagnostic, 0, len(diagnostics))
		for _, d := range diagnostics {
			if !isValidStarterExcludedHash(d.PathHash) || !isValidStarterExcludedHash(d.ContentHash) {
				return fmt.Errorf("invalid diagnostic entry in %s", StarterExcludedFile)
			}
			if d.Kind != "" && !isValidStarterDiagnosticKind(d.Kind) {
				return fmt.Errorf("invalid diagnostic kind %q in %s", d.Kind, StarterExcludedFile)
			}
			k := diagKey{pathHash: d.PathHash, contentHash: d.ContentHash, kind: d.Kind}
			if !seenDiag[k] {
				seenDiag[k] = true
				diagEntries = append(diagEntries, d)
			}
		}
		sort.Slice(diagEntries, func(i, j int) bool {
			if diagEntries[i].PathHash != diagEntries[j].PathHash {
				return diagEntries[i].PathHash < diagEntries[j].PathHash
			}
			if diagEntries[i].ContentHash != diagEntries[j].ContentHash {
				return diagEntries[i].ContentHash < diagEntries[j].ContentHash
			}
			return diagEntries[i].Kind < diagEntries[j].Kind
		})
	}

	manifest := StarterExcludedManifest{
		Version:           StarterExcludedManifestVersion,
		PathHashes:        hashes,
		DiagnosticEntries: diagEntries,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > MaxStarterExcludedManifestSize {
		return fmt.Errorf("%s exceeds %d byte limit (%d bytes)", StarterExcludedFile, MaxStarterExcludedManifestSize, len(raw))
	}

	tmp, err := os.CreateTemp(runDir, ".starter_excluded-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(runDir, StarterExcludedFile)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ParseStarterExcludedManifestWithVersion strictly decodes and validates starter_excluded.json
// bytes using a case-sensitive, duplicate-rejecting streaming JSON token parser.
// Version 1 (legacy) requires exact keys "version" (integer 1) and "path_hashes" (non-null
// array of sha256:<64 lower hex>) once each and rejects "diagnostic_entries".
// Version 2 (current) requires exact keys "version" (integer 2) and "path_hashes" once each,
// and optionally accepts "diagnostic_entries" (non-null array of strict objects containing
// exact keys "path_hash", "content_hash", and optional canonical "kind" once each).
// Unknown keys, duplicate keys, nulls, unsupported versions, invalid hashes/kinds, and
// trailing tokens are rejected, and MaxStarterExcludedManifestSize is enforced.
func ParseStarterExcludedManifestWithVersion(raw []byte) (ParsedStarterExcludedManifest, error) {
	if len(raw) > MaxStarterExcludedManifestSize {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("%s exceeds %d byte limit (%d bytes)", StarterExcludedFile, MaxStarterExcludedManifestSize, len(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: expected JSON object", StarterExcludedFile)
	}

	var (
		seenVersion           bool
		manifestVersion       int
		seenPathHashes        bool
		seenDiagnosticEntries bool
		out                   map[string]bool
		diagOut               map[string][]StarterExcludedDiagnostic
	)

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: expected string key", StarterExcludedFile)
		}
		switch key {
		case "version":
			if seenVersion {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate version field in %s", StarterExcludedFile)
			}
			seenVersion = true
			valTok, err := dec.Token()
			if err != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s version: %w", StarterExcludedFile, err)
			}
			num, ok := valTok.(json.Number)
			if !ok {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid version type in %s", StarterExcludedFile)
			}
			numStr := num.String()
			ver, perr := strconv.ParseInt(numStr, 10, 64)
			if perr != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid version %q in %s", numStr, StarterExcludedFile)
			}
			if ver != StarterExcludedLegacyManifestVersion && ver != StarterExcludedManifestVersion {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("unsupported %s version %d", StarterExcludedFile, ver)
			}
			manifestVersion = int(ver)
		case "path_hashes":
			if seenPathHashes {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate path_hashes field in %s", StarterExcludedFile)
			}
			seenPathHashes = true
			arrStart, err := dec.Token()
			if err != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s path_hashes: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrStart.(json.Delim); !ok || delim != '[' {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("missing or null path_hashes in %s", StarterExcludedFile)
			}
			out = make(map[string]bool)
			for dec.More() {
				elemTok, err := dec.Token()
				if err != nil {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s path_hashes element: %w", StarterExcludedFile, err)
				}
				h, ok := elemTok.(string)
				if !ok || !isValidStarterExcludedHash(h) {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid hash entry in %s", StarterExcludedFile)
				}
				out[h] = true
			}
			arrEnd, err := dec.Token()
			if err != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s path_hashes end: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrEnd.(json.Delim); !ok || delim != ']' {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: expected closing ']'", StarterExcludedFile)
			}
		case "diagnostic_entries":
			if seenDiagnosticEntries {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate diagnostic_entries field in %s", StarterExcludedFile)
			}
			seenDiagnosticEntries = true
			arrStart, err := dec.Token()
			if err != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic_entries: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrStart.(json.Delim); !ok || delim != '[' {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid or null diagnostic_entries in %s", StarterExcludedFile)
			}
			diagOut = make(map[string][]StarterExcludedDiagnostic)
			for dec.More() {
				objStart, err := dec.Token()
				if err != nil {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic_entries element: %w", StarterExcludedFile, err)
				}
				if delim, ok := objStart.(json.Delim); !ok || delim != '{' {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid diagnostic_entries element in %s", StarterExcludedFile)
				}
				var (
					seenPathHash    bool
					seenContentHash bool
					seenKind        bool
					pathHash        string
					contentHash     string
					kind            string
				)
				for dec.More() {
					dkTok, err := dec.Token()
					if err != nil {
						return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic entry key: %w", StarterExcludedFile, err)
					}
					dk, ok := dkTok.(string)
					if !ok {
						return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic entry: expected string key", StarterExcludedFile)
					}
					switch dk {
					case "path_hash":
						if seenPathHash {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate path_hash in %s diagnostic_entries", StarterExcludedFile)
						}
						seenPathHash = true
						vTok, err := dec.Token()
						if err != nil {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic path_hash: %w", StarterExcludedFile, err)
						}
						s, ok := vTok.(string)
						if !ok || !isValidStarterExcludedHash(s) {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid diagnostic path_hash in %s", StarterExcludedFile)
						}
						pathHash = s
					case "content_hash":
						if seenContentHash {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate content_hash in %s diagnostic_entries", StarterExcludedFile)
						}
						seenContentHash = true
						vTok, err := dec.Token()
						if err != nil {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic content_hash: %w", StarterExcludedFile, err)
						}
						s, ok := vTok.(string)
						if !ok || !isValidStarterExcludedHash(s) {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid diagnostic content_hash in %s", StarterExcludedFile)
						}
						contentHash = s
					case "kind":
						if seenKind {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("duplicate kind in %s diagnostic_entries", StarterExcludedFile)
						}
						seenKind = true
						vTok, err := dec.Token()
						if err != nil {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic kind: %w", StarterExcludedFile, err)
						}
						s, ok := vTok.(string)
						if !ok || !isValidStarterDiagnosticKind(s) {
							return ParsedStarterExcludedManifest{}, fmt.Errorf("invalid diagnostic kind in %s", StarterExcludedFile)
						}
						kind = s
					default:
						return ParsedStarterExcludedManifest{}, fmt.Errorf("unknown field %q in %s diagnostic_entries", dk, StarterExcludedFile)
					}
				}
				objEnd, err := dec.Token()
				if err != nil {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic entry end: %w", StarterExcludedFile, err)
				}
				if delim, ok := objEnd.(json.Delim); !ok || delim != '}' {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic entry: expected closing '}'", StarterExcludedFile)
				}
				if !seenPathHash || !seenContentHash {
					return ParsedStarterExcludedManifest{}, fmt.Errorf("incomplete diagnostic entry in %s", StarterExcludedFile)
				}
				diagOut[pathHash] = append(diagOut[pathHash], StarterExcludedDiagnostic{
					PathHash:    pathHash,
					ContentHash: contentHash,
					Kind:        kind,
				})
			}
			arrEnd, err := dec.Token()
			if err != nil {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic_entries end: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrEnd.(json.Delim); !ok || delim != ']' {
				return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s diagnostic_entries: expected closing ']'", StarterExcludedFile)
			}
		default:
			return ParsedStarterExcludedManifest{}, fmt.Errorf("unknown field %q in %s", key, StarterExcludedFile)
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("decode %s: expected closing '}'", StarterExcludedFile)
	}
	if _, err := dec.Token(); err != io.EOF {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("trailing data in %s", StarterExcludedFile)
	}
	if !seenVersion {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("missing version in %s", StarterExcludedFile)
	}
	if !seenPathHashes {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("missing or null path_hashes in %s", StarterExcludedFile)
	}
	if manifestVersion == StarterExcludedLegacyManifestVersion && seenDiagnosticEntries {
		return ParsedStarterExcludedManifest{}, fmt.Errorf("diagnostic_entries is not allowed in version %d %s", StarterExcludedLegacyManifestVersion, StarterExcludedFile)
	}
	return ParsedStarterExcludedManifest{
		Version:           manifestVersion,
		PathHashes:        out,
		DiagnosticEntries: diagOut,
	}, nil
}

// ParseStarterExcludedManifest strictly decodes and validates starter_excluded.json bytes and
// returns the path_hashes set and content-hash lookup map for backward compatibility.
func ParseStarterExcludedManifest(raw []byte) (map[string]bool, map[string]map[string]bool, error) {
	parsed, err := ParseStarterExcludedManifestWithVersion(raw)
	if err != nil {
		return nil, nil, err
	}
	var diagOut map[string]map[string]bool
	if parsed.DiagnosticEntries != nil {
		diagOut = make(map[string]map[string]bool, len(parsed.DiagnosticEntries))
		for pathHash, entries := range parsed.DiagnosticEntries {
			set := make(map[string]bool, len(entries))
			for _, e := range entries {
				set[e.ContentHash] = true
			}
			diagOut[pathHash] = set
		}
	}
	return parsed.PathHashes, diagOut, nil
}

// ParseStarterExcludedHashes strictly decodes and validates starter_excluded.json bytes and
// returns the path_hashes set for callers that only need sensitive config path hashes.
func ParseStarterExcludedHashes(raw []byte) (map[string]bool, error) {
	parsed, err := ParseStarterExcludedManifestWithVersion(raw)
	if err != nil {
		return nil, err
	}
	return parsed.PathHashes, nil
}
