package eval

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"automagik.si/lmark/internal/harness"
	"automagik.si/lmark/internal/tasks"
)

const (
	starterUnmodifiedFailureReason = "starter scene unmodified (src/main.js matches starter template)"
	maxStarterFileBytes            = 4 << 20 // 4 MiB cap for starter/workspace reads
)

func isStarterHarness(harness string) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "starter")
}

func normalizeCRLF(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

func isDefaultIndexEntry(entry string) bool {
	s := strings.TrimSpace(entry)
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if s == "" {
		return true
	}
	if strings.Contains(s, "://") || strings.HasPrefix(s, "//") {
		return false
	}
	cleaned := path.Clean("/" + s)
	return cleaned == "/" || cleaned == "/index.html"
}

// checkStarterSceneUnmodified reports whether workDir still matches every active starter template
// file (strictly by CRLF-normalized SHA-256 equality, including index.html), uses the starter's
// active config file and default index.html entry. Active config bytes already read by
// loadSceneConfigBounded are reused directly via cfgRaw to avoid a second open. Non-ErrNotExist
// I/O, symlink, FIFO/non-regular, and size-limit errors are returned explicitly so callers fail
// closed.
func checkStarterSceneUnmodified(workDir string, task tasks.Task, entry, cfgFile string, cfgRaw []byte) (bool, error) {
	if strings.TrimSpace(task.StarterDir) == "" {
		return false, nil
	}
	if !isDefaultIndexEntry(entry) {
		return false, nil
	}

	starterFiles, err := task.ListStarterFiles()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("list starter files: %w", err)
	}
	hasStarterFile := make(map[string]bool, len(starterFiles))
	for _, rel := range starterFiles {
		hasStarterFile[rel] = true
	}
	if !hasStarterFile["src/main.js"] {
		return false, nil
	}

	// Match workspace config precedence: realism.json beats legacy lmark.json.
	templateCfgFile := ""
	if hasStarterFile["realism.json"] {
		templateCfgFile = "realism.json"
	} else if hasStarterFile["lmark.json"] {
		templateCfgFile = "lmark.json"
	}
	if templateCfgFile != "" && cfgFile != templateCfgFile {
		return false, nil
	}

	ignoredQwenPaths := make(map[string]bool)
	for _, rel := range harness.QwenWorkspaceLocalConfigRelPaths(workDir) {
		ignoredQwenPaths[rel] = true
	}
	if task.Dir != "" {
		starterRoot := filepath.Clean(filepath.Join(task.Dir, task.StarterDir))
		for _, rel := range harness.QwenWorkspaceLocalConfigRelPaths(starterRoot) {
			ignoredQwenPaths[rel] = true
		}
	}

	for _, rel := range starterFiles {
		// Ignore any inactive config file that the starter shipped alongside the active one,
		// as well as scrubbed workspace-local Qwen config files (e.g. QWEN_HOME=./.qwen-ws).
		if (rel == "realism.json" || rel == "lmark.json") && rel != templateCfgFile {
			continue
		}
		if ignoredQwenPaths[rel] {
			continue
		}
		starterBytes, err := task.ReadStarterFile(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if rel == "src/main.js" {
					return false, nil
				}
				continue
			}
			return false, fmt.Errorf("read starter %s: %w", rel, err)
		}
		var workBytes []byte
		if rel == cfgFile && cfgRaw != nil {
			workBytes = cfgRaw
		} else {
			workBytes, err = tasks.ReadBoundedRegularFileInDir(workDir, rel, maxStarterFileBytes)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return false, nil
				}
				return false, fmt.Errorf("read workspace %s: %w", rel, err)
			}
		}
		if sha256.Sum256(normalizeCRLF(starterBytes)) != sha256.Sum256(normalizeCRLF(workBytes)) {
			return false, nil
		}
	}

	return true, nil
}
