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
	StarterExcludedFile            = "starter_excluded.json"
	StarterExcludedManifestVersion = 1
	MaxStarterExcludedManifestSize = 1 << 20 // 1 MiB
)

// StarterExcludedManifest stores versioned opaque SHA-256 digests of excluded relative paths.
type StarterExcludedManifest struct {
	Version    int      `json:"version"`
	PathHashes []string `json:"path_hashes"`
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

	manifest := StarterExcludedManifest{
		Version:    StarterExcludedManifestVersion,
		PathHashes: hashes,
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

// ParseStarterExcludedHashes strictly decodes and validates starter_excluded.json bytes using
// a case-sensitive, duplicate-rejecting streaming JSON token parser.
// Version 1 requires exact keys "version" (integer 1) and "path_hashes" (non-null array of
// sha256:<64 lower hex>) once each, no unknown keys, no trailing tokens, and enforces
// MaxStarterExcludedManifestSize.
func ParseStarterExcludedHashes(raw []byte) (map[string]bool, error) {
	if len(raw) > MaxStarterExcludedManifestSize {
		return nil, fmt.Errorf("%s exceeds %d byte limit (%d bytes)", StarterExcludedFile, MaxStarterExcludedManifestSize, len(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("decode %s: expected JSON object", StarterExcludedFile)
	}

	var (
		seenVersion    bool
		seenPathHashes bool
		out            map[string]bool
	)

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("decode %s: expected string key", StarterExcludedFile)
		}
		switch key {
		case "version":
			if seenVersion {
				return nil, fmt.Errorf("duplicate version field in %s", StarterExcludedFile)
			}
			seenVersion = true
			valTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("decode %s version: %w", StarterExcludedFile, err)
			}
			num, ok := valTok.(json.Number)
			if !ok {
				return nil, fmt.Errorf("invalid version type in %s", StarterExcludedFile)
			}
			numStr := num.String()
			ver, perr := strconv.ParseInt(numStr, 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("invalid version %q in %s", numStr, StarterExcludedFile)
			}
			if ver != StarterExcludedManifestVersion {
				return nil, fmt.Errorf("unsupported %s version %d", StarterExcludedFile, ver)
			}
		case "path_hashes":
			if seenPathHashes {
				return nil, fmt.Errorf("duplicate path_hashes field in %s", StarterExcludedFile)
			}
			seenPathHashes = true
			arrStart, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("decode %s path_hashes: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrStart.(json.Delim); !ok || delim != '[' {
				return nil, fmt.Errorf("missing or null path_hashes in %s", StarterExcludedFile)
			}
			out = make(map[string]bool)
			for dec.More() {
				elemTok, err := dec.Token()
				if err != nil {
					return nil, fmt.Errorf("decode %s path_hashes element: %w", StarterExcludedFile, err)
				}
				h, ok := elemTok.(string)
				if !ok || !isValidStarterExcludedHash(h) {
					return nil, fmt.Errorf("invalid hash entry in %s", StarterExcludedFile)
				}
				out[h] = true
			}
			arrEnd, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("decode %s path_hashes end: %w", StarterExcludedFile, err)
			}
			if delim, ok := arrEnd.(json.Delim); !ok || delim != ']' {
				return nil, fmt.Errorf("decode %s: expected closing ']'", StarterExcludedFile)
			}
		default:
			return nil, fmt.Errorf("unknown field %q in %s", key, StarterExcludedFile)
		}
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("decode %s: expected closing '}'", StarterExcludedFile)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data in %s", StarterExcludedFile)
	}
	if !seenVersion {
		return nil, fmt.Errorf("missing version in %s", StarterExcludedFile)
	}
	if !seenPathHashes {
		return nil, fmt.Errorf("missing or null path_hashes in %s", StarterExcludedFile)
	}
	return out, nil
}
