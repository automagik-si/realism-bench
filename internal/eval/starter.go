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
	"automagik.si/lmark/internal/runstore"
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

func isDefaultStarterExcludedRelPath(rel string) bool {
	return rel == ".qwen" || strings.HasPrefix(rel, ".qwen/") || rel == ".env" || strings.HasPrefix(rel, ".env.")
}

// starterWorkspaceSkipDirs lists build, VCS, dependency, benchmark, cache, harness, and IDE
// directories that must never be descended into when checking whether a workspace contains
// newly added first-party scene inputs.
var starterWorkspaceSkipDirs = map[string]bool{
	// Build/VCS/dependency/benchmark dirs (matching audit.go + bundler caches)
	".git":           true,
	"node_modules":   true,
	"dist":           true,
	".lmark":         true,
	".realism-bench": true,
	".vite":          true,
	".cache":         true,
	".parcel-cache":  true,
	".turbo":         true,
	".next":          true,
	// Harness & IDE state dirs
	".qwen":     true,
	".claude":   true,
	".codex":    true,
	".gemini":   true,
	".opencode": true,
	".cursor":   true,
	".agents":   true,
	".agent":    true,
	".aider":    true,
	".vscode":   true,
	".idea":     true,
}

// starterWorkspaceSkipRootFiles lists root-level runner, install, VCS, and harness files
// that do not count as newly added scene inputs.
var starterWorkspaceSkipRootFiles = map[string]bool{
	"PROMPT.md":           true,
	"rail.json":           true,
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"yarn.lock":           true,
	"pnpm-lock.yaml":      true,
	"bun.lock":            true,
	"bun.lockb":           true,
	".gitignore":          true,
	".gitattributes":      true,
	".npmrc":              true,
	"CLAUDE.md":           true,
	"AGENTS.md":           true,
	"GEMINI.md":           true,
	"QWEN.md":             true,
}

// workspaceHasAddedSceneFile walks cur using pure directory listings and Lstat (never following
// symlinks and never opening non-directory files, so FIFOs cannot block) to report whether any
// non-excluded file or special entry exists outside hasStarterFile.
func workspaceHasAddedSceneFile(cur *os.Root, relDir string, isExcluded func(rel, base string) bool) (bool, error) {
	df, err := cur.Open(".")
	if err != nil {
		return false, err
	}
	entries, rerr := df.ReadDir(-1)
	_ = df.Close()
	if rerr != nil {
		return false, rerr
	}
	for _, entry := range entries {
		name := entry.Name()
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		st, err := cur.Lstat(name)
		if err != nil {
			return false, err
		}
		if st.Mode()&os.ModeSymlink == 0 && st.IsDir() {
			if starterWorkspaceSkipDirs[name] {
				continue
			}
			subRoot, err := cur.OpenRoot(name)
			if err != nil {
				return false, err
			}
			subSt, serr := subRoot.Stat(".")
			if serr != nil {
				_ = subRoot.Close()
				return false, serr
			}
			if !os.SameFile(st, subSt) {
				_ = subRoot.Close()
				return false, fmt.Errorf("workspace directory %q changed during scan", rel)
			}
			added, werr := workspaceHasAddedSceneFile(subRoot, rel, isExcluded)
			_ = subRoot.Close()
			if werr != nil {
				return false, werr
			}
			if added {
				return true, nil
			}
			continue
		}
		if isExcluded(rel, name) {
			continue
		}
		return true, nil
	}
	return false, nil
}

// checkStarterSceneUnmodified reports whether workDir still matches every active starter template
// file (strictly by CRLF-normalized SHA-256 equality, including index.html), uses the starter's
// active config file and default index.html entry. When workDir is a saved run's workspace/
// directory, it automatically loads the runner-owned starter_excluded.json baseline from its
// parent run directory. Active config bytes already read by loadSceneConfigBounded are reused
// directly via cfgRaw to avoid a second open. Non-ErrNotExist I/O, symlink, FIFO/non-regular,
// corrupt manifest, and size-limit errors are returned explicitly so callers fail closed.
func checkStarterSceneUnmodified(workDir string, task tasks.Task, entry, cfgFile string, cfgRaw []byte) (bool, error) {
	runDir := ""
	cleanWorkDir := filepath.Clean(workDir)
	if filepath.Base(cleanWorkDir) == "workspace" {
		runDir = filepath.Dir(cleanWorkDir)
	}
	return checkStarterSceneUnmodifiedInRun(runDir, workDir, task, entry, cfgFile, cfgRaw)
}

func checkStarterSceneUnmodifiedInRun(runDir, workDir string, task tasks.Task, entry, cfgFile string, cfgRaw []byte) (bool, error) {
	if task.StarterDir == "" {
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

	var (
		manifestHashes map[string]bool
		hasManifest    bool
		legacyExcluded map[string]bool
	)
	if runDir != "" {
		raw, rerr := tasks.ReadBoundedRegularFileInDir(runDir, runstore.StarterExcludedFile, runstore.MaxStarterExcludedManifestSize)
		if rerr != nil {
			if !errors.Is(rerr, os.ErrNotExist) {
				return false, fmt.Errorf("read %s: %w", runstore.StarterExcludedFile, rerr)
			}
		} else {
			parsed, perr := runstore.ParseStarterExcludedHashes(raw)
			if perr != nil {
				return false, perr
			}
			manifestHashes = parsed
			hasManifest = true
		}
	}
	if !hasManifest {
		legacyExcluded = make(map[string]bool)
		workPaths, derr := harness.DiscoverWorkspaceLocalQwenConfigRelPaths(workDir)
		if derr != nil {
			return false, fmt.Errorf("discover legacy workspace excluded paths: %w", derr)
		}
		for _, p := range workPaths {
			legacyExcluded[p] = true
		}
		starterRoot, hasDiskStarter, serr := task.DiskStarterDir()
		if serr != nil {
			return false, fmt.Errorf("resolve legacy starter directory: %w", serr)
		}
		if hasDiskStarter {
			starterPaths, derr := harness.DiscoverWorkspaceLocalQwenConfigRelPaths(starterRoot)
			if derr != nil {
				return false, fmt.Errorf("discover legacy starter excluded paths: %w", derr)
			}
			for _, p := range starterPaths {
				legacyExcluded[p] = true
			}
		}
	}

	for _, rel := range starterFiles {
		// Ignore any inactive config file that the starter shipped alongside the active one,
		// default .qwen/ and root .env* config files, and either the runner-owned
		// starter_excluded.json hashes (for all new runs — zero shell env dependence) or,
		// when absent on a legacy saved run / standalone check, the current environment's
		// workspace-local Qwen config paths resolved against both workDir and starterRoot.
		// Core scene files (src/main.js, active realism.json/lmark.json) are NEVER skipped.
		if (rel == "realism.json" || rel == "lmark.json") && rel != templateCfgFile {
			continue
		}
		if !runstore.IsProtectedCoreStarterPath(rel) {
			if isDefaultStarterExcludedRelPath(rel) {
				continue
			}
			if hasManifest {
				if manifestHashes[runstore.HashStarterExcludedRelPath(rel)] {
					continue
				}
			} else if legacyExcluded[rel] {
				continue
			}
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

	root, err := os.OpenRoot(workDir)
	if err != nil {
		return false, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()

	hasAdded, err := workspaceHasAddedSceneFile(root, "", func(rel, base string) bool {
		if hasStarterFile[rel] {
			return true
		}
		if isDefaultStarterExcludedRelPath(rel) {
			return true
		}
		if templateCfgFile != "" && (rel == "realism.json" || rel == "lmark.json") && rel != templateCfgFile {
			return true
		}
		if hasManifest {
			if manifestHashes[runstore.HashStarterExcludedRelPath(rel)] {
				return true
			}
		} else if legacyExcluded[rel] {
			return true
		}
		if !strings.Contains(rel, "/") && starterWorkspaceSkipRootFiles[rel] {
			return true
		}
		if base == ".DS_Store" || base == "Thumbs.db" {
			return true
		}
		return false
	})
	if err != nil {
		return false, fmt.Errorf("scan workspace for added files: %w", err)
	}
	if hasAdded {
		return false, nil
	}

	return true, nil
}
