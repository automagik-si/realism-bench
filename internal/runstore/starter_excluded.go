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

// IsProtectedCoreStarterPath reports whether rel names a core scene file
// (src/main.js, realism.json, or lmark.json) that must never be excluded from Git,
// scrubbed as runtime config, or omitted from starter-modification verification.
func IsProtectedCoreStarterPath(rel string) bool {
	if rel == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	switch clean {
	case "src/main.js", "realism.json", "lmark.json":
		return true
	default:
		return false
	}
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

// ParseStarterExcludedHashes strictly decodes and validates starter_excluded.json bytes.
// Version 1 requires an explicit, non-null JSON array for "path_hashes" and enforces
// MaxStarterExcludedManifestSize.
func ParseStarterExcludedHashes(raw []byte) (map[string]bool, error) {
	if len(raw) > MaxStarterExcludedManifestSize {
		return nil, fmt.Errorf("%s exceeds %d byte limit (%d bytes)", StarterExcludedFile, MaxStarterExcludedManifestSize, len(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m struct {
		Version    *int      `json:"version"`
		PathHashes *[]string `json:"path_hashes"`
	}
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", StarterExcludedFile, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("trailing data in %s", StarterExcludedFile)
	}
	if m.Version == nil {
		return nil, fmt.Errorf("missing version in %s", StarterExcludedFile)
	}
	if *m.Version != StarterExcludedManifestVersion {
		return nil, fmt.Errorf("unsupported %s version %d", StarterExcludedFile, *m.Version)
	}
	if m.PathHashes == nil {
		return nil, fmt.Errorf("missing or null path_hashes in %s", StarterExcludedFile)
	}
	out := make(map[string]bool, len(*m.PathHashes))
	for _, h := range *m.PathHashes {
		if !isValidStarterExcludedHash(h) {
			return nil, fmt.Errorf("invalid hash entry in %s", StarterExcludedFile)
		}
		out[h] = true
	}
	return out, nil
}
