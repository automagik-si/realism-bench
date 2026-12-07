package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	maxGitFileBytes                = 8192    // 8 KiB cap for root .git gitfile metadata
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

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isNodeDefaultDiagnosticReportName matches Node's default diagnostic report filename:
// report.<YYYYMMDD>.<HHMMSS>.<pid>.<tid>.<seq>.json (never matching ordinary report.json).
func isNodeDefaultDiagnosticReportName(base string) bool {
	if len(base) <= len("report.")+len(".json") || !strings.HasPrefix(base, "report.") || !strings.HasSuffix(base, ".json") {
		return false
	}
	mid := base[len("report.") : len(base)-len(".json")]
	parts := strings.Split(mid, ".")
	if len(parts) != 5 {
		return false
	}
	return len(parts[0]) == 8 && isASCIIDigits(parts[0]) &&
		len(parts[1]) == 6 && isASCIIDigits(parts[1]) &&
		isASCIIDigits(parts[2]) &&
		isASCIIDigits(parts[3]) &&
		isASCIIDigits(parts[4])
}

// isNodeV8CoverageFileName matches Node's V8 coverage output filename:
// coverage-<pid>-<timestamp>-<seq>.json (never matching coverage.json or coverage-scene.json).
func isNodeV8CoverageFileName(base string) bool {
	if len(base) <= len("coverage-")+len(".json") || !strings.HasPrefix(base, "coverage-") || !strings.HasSuffix(base, ".json") {
		return false
	}
	mid := base[len("coverage-") : len(base)-len(".json")]
	parts := strings.Split(mid, "-")
	if len(parts) != 3 {
		return false
	}
	return isASCIIDigits(parts[0]) && isASCIIDigits(parts[1]) && isASCIIDigits(parts[2])
}

func isLowerASCIIHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isLowerASCIIAlnumUnderscore(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || c == '_') {
			return false
		}
	}
	return true
}

// isNodeCompileCacheTagDir matches Node v22's compile_cache.cc tag directory name:
// v<major>.<minor>.<patch>-<arch>-<lower-hex>[-<uid>] (e.g. "v22.23.1-x64-9ac5647c-1000").
func isNodeCompileCacheTagDir(dir string) bool {
	parts := strings.Split(dir, "-")
	if len(parts) != 3 && len(parts) != 4 {
		return false
	}
	ver := parts[0]
	if len(ver) < 6 || ver[0] != 'v' {
		return false
	}
	verParts := strings.Split(ver[1:], ".")
	if len(verParts) != 3 || !isASCIIDigits(verParts[0]) || !isASCIIDigits(verParts[1]) || !isASCIIDigits(verParts[2]) {
		return false
	}
	if !isLowerASCIIAlnumUnderscore(parts[1]) {
		return false
	}
	if !isLowerASCIIHex(parts[2]) {
		return false
	}
	if len(parts) == 4 && !isASCIIDigits(parts[3]) {
		return false
	}
	return true
}

// isNodeCompileCacheRelPath matches Node v22 NODE_COMPILE_CACHE entries:
// <...>/v<major>.<minor>.<patch>-<arch>-<lower-hex>[-<uid>]/<1..16 lower-hex>
// without ever matching user source files in the same directory.
func isNodeCompileCacheRelPath(rel, base string) bool {
	idx := strings.LastIndexByte(rel, '/')
	if idx <= 0 {
		return false
	}
	if len(base) < 1 || len(base) > 16 || !isLowerASCIIHex(base) {
		return false
	}
	prevSlash := strings.LastIndexByte(rel[:idx], '/')
	parent := rel[prevSlash+1 : idx]
	return isNodeCompileCacheTagDir(parent)
}

// isStarterGeneratedDiagnosticFile reports whether a workspace file is a Node/V8 profiling,
// V8 coverage, compile-cache, or runtime/package-manager diagnostic artifact that must not
// count as a newly added scene file.
func isStarterGeneratedDiagnosticFile(rel, base string) bool {
	lowerBase := strings.ToLower(base)
	if strings.HasSuffix(lowerBase, ".cpuprofile") ||
		strings.HasSuffix(lowerBase, ".heapprofile") ||
		strings.HasSuffix(lowerBase, ".heapsnapshot") {
		return true
	}
	if isNodeV8CoverageFileName(base) {
		return true
	}
	if isNodeCompileCacheRelPath(rel, base) {
		return true
	}
	if isNodeDefaultDiagnosticReportName(base) {
		return true
	}
	if strings.Contains(rel, "/") {
		return false
	}
	return strings.HasPrefix(base, "npm-debug.log") ||
		strings.HasPrefix(base, "yarn-debug.log") ||
		strings.HasPrefix(base, "yarn-error.log") ||
		strings.HasPrefix(base, "pnpm-debug.log")
}

// isSceneSourceOrAssetExt reports whether name has a known first-party scene code, markup,
// shader, asset, or documentation extension that must never be discounted as a Node diagnostic.
func isSceneSourceOrAssetExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".js", ".mjs", ".cjs", ".ts", ".jsx", ".tsx",
		".html", ".htm", ".css", ".scss", ".less",
		".svg", ".glsl", ".vert", ".frag", ".wgsl", ".wasm", ".md":
		return true
	default:
		return false
	}
}

// hashRegularFileInRootBounded nonblockingly opens name inside cur (refusing symlinks and
// FIFOs), verifies regular-file + inode identity against st, and returns its canonical
// "sha256:<lower-hex>" content digest when the file size is within maxBytes.
func hashRegularFileInRootBounded(cur *os.Root, name string, st os.FileInfo, maxBytes int64) (string, bool) {
	if cur == nil || st == nil || st.Size() < 0 || st.Size() > maxBytes {
		return "", false
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return "", false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() < 0 || fst.Size() > maxBytes {
		return "", false
	}
	h := sha256.New()
	lr := &io.LimitedReader{R: f, N: maxBytes + 1}
	if _, err := io.Copy(h, lr); err != nil {
		return "", false
	}
	if lr.N <= 0 {
		return "", false
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), true
}

type diagnosticArtifactStatus int

const (
	diagnosticNo diagnosticArtifactStatus = iota
	diagnosticMatch
	diagnosticOversized
)

const (
	maxV8ProfileLogPrefixBytes     = 1 << 20 // 1 MiB bounded prefix check for oversized V8 logs
	maxNodeDiagnosticJSONPrefixLen = 4096    // 4 KiB bounded prefix check for oversized diagnostic JSON
)

// Package-level bounds defaulting to harness constants; overridable in package tests to
// exercise oversized diagnostic verification without writing >512 MiB fixtures.
var (
	maxV8ProfileLogBytesCheck   int64 = harness.MaxV8ProfileLogBytes
	maxNodeDiagnosticBytesCheck int64 = harness.MaxNodeDiagnosticBytes
)

// isKnownQwenConfigRelPath reports whether rel names a known Qwen config filename directly
// inside a Qwen-specific hidden config directory (`.../.qwen/<file>`, or a top-level
// `.qwen-*/<file>` / `.qwen_*/<file>`). Nested subdirectories such as
// `.qwen-ws/frames/settings.json` or `.qwen-ws/.qwen-frames/settings.json`, root-level
// `settings.json`, and ordinary scene directories such as `assets/settings.json` never match.
func isKnownQwenConfigRelPath(rel string) bool {
	if strings.HasPrefix(rel, "/") {
		return false
	}
	idx := strings.LastIndexByte(rel, '/')
	if idx <= 0 {
		return false
	}
	switch rel[idx+1:] {
	case "settings.json",
		"oauth_creds.json",
		"mcp-oauth-tokens.json",
		"subscription_credentials.json",
		"google_accounts.json",
		"installation_id",
		".env":
	default:
		return false
	}
	parentDir := rel[:idx]
	lastParent := parentDir
	if pIdx := strings.LastIndexByte(parentDir, '/'); pIdx >= 0 {
		lastParent = parentDir[pIdx+1:]
	}
	if lastParent == ".qwen" {
		return true
	}
	return !strings.Contains(parentDir, "/") &&
		(strings.HasPrefix(parentDir, ".qwen-") || strings.HasPrefix(parentDir, ".qwen_"))
}

// readRegularFilePrefixInRoot nonblockingly opens name inside cur (refusing symlinks and
// FIFOs), verifies regular-file + inode identity against st, and reads up to maxPrefix
// leading bytes along with the verified file size on disk.
func readRegularFilePrefixInRoot(cur *os.Root, name string, st os.FileInfo, maxPrefix int64) (prefix []byte, totalSize int64, ok bool) {
	if cur == nil || name == "" || st == nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Size() < 0 || maxPrefix < 0 {
		return nil, 0, false
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return nil, 0, false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() < 0 {
		return nil, 0, false
	}
	totalSize = fst.Size()
	readLimit := maxPrefix
	if totalSize < readLimit {
		readLimit = totalSize
	}
	data, rerr := io.ReadAll(io.LimitReader(f, readLimit))
	if rerr != nil || int64(len(data)) != readLimit {
		return nil, 0, false
	}
	return data, totalSize, true
}

// readRegularFileBoundedInRoot nonblockingly opens name inside cur (refusing symlinks and
// FIFOs), verifies regular-file + inode identity against st, and returns its contents when
// size is within [0, maxBytes].
func readRegularFileBoundedInRoot(cur *os.Root, name string, st os.FileInfo, maxBytes int64) ([]byte, bool) {
	if cur == nil || name == "" || st == nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > maxBytes {
		return nil, false
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() < 0 || fst.Size() > maxBytes {
		return nil, false
	}
	lr := &io.LimitedReader{R: f, N: maxBytes + 1}
	data, err := io.ReadAll(lr)
	if err != nil || lr.N <= 0 || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

// isRootGitMetadataFileInRoot nonblockingly validates Git's regular-file root `.git`
// gitfile form (`gitdir: <path>`) used by `git init --separate-git-dir` and `git worktree`
// layouts without ever opening, stating, or following the target path named inside `.git`.
func isRootGitMetadataFileInRoot(cur *os.Root, name string, st os.FileInfo) bool {
	data, ok := readRegularFileBoundedInRoot(cur, name, st, maxGitFileBytes)
	if !ok {
		return false
	}
	const prefix = "gitdir: "
	if !bytes.HasPrefix(data, []byte(prefix)) {
		return false
	}
	rest := bytes.TrimRight(data[len(prefix):], "\r\n")
	if len(rest) == 0 || bytes.IndexByte(rest, 0) >= 0 || bytes.IndexAny(rest, "\r\n") >= 0 {
		return false
	}
	return strings.TrimSpace(string(rest)) != ""
}

// validateNodeWebStorageDBInRoot reads dbName (and sibling dbName+"-wal" when present)
// nonblockingly inside cur and validates the effective DB+WAL schema against Node v22 Web Storage.
// When either the main database or sibling WAL exceeds maxNodeDiagnosticBytesCheck yet strictly
// matches a bounded Web Storage header/prefix check, it returns (diagnosticOversized, summary)
// so callers fail closed rather than treating an untouched oversized diagnostic as a scene edit.
func validateNodeWebStorageDBInRoot(cur *os.Root, dbName string, dbSt os.FileInfo) (diagnosticArtifactStatus, harness.SQLiteWALSummary) {
	if cur == nil || dbName == "" || dbSt == nil || dbSt.Mode()&os.ModeSymlink != 0 || !dbSt.Mode().IsRegular() {
		return diagnosticNo, harness.SQLiteWALSummary{}
	}
	if dbSt.Size() > maxNodeDiagnosticBytesCheck {
		dbPrefix, dbTotalSize, ok := readRegularFilePrefixInRoot(cur, dbName, dbSt, 65536)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		pageSize, ok := harness.IsValidOversizedNodeWebStorageSQLiteHeader(dbPrefix, dbTotalSize)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		page1 := dbPrefix[:pageSize]
		walSt, err := cur.Lstat(dbName + "-wal")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return diagnosticOversized, harness.SQLiteWALSummary{PageSize: pageSize}
			}
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		if walSt.Mode()&os.ModeSymlink != 0 || !walSt.Mode().IsRegular() {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		if walSt.Size() <= maxNodeDiagnosticBytesCheck {
			walData, ok := readRegularFileBoundedInRoot(cur, dbName+"-wal", walSt, maxNodeDiagnosticBytesCheck)
			if !ok {
				return diagnosticNo, harness.SQLiteWALSummary{}
			}
			summary, ok := harness.InspectNodeWebStorageSQLiteWithWAL(page1, walData)
			if !ok {
				return diagnosticNo, harness.SQLiteWALSummary{}
			}
			return diagnosticOversized, summary
		}
		walPrefix, walTotalSize, ok := readRegularFilePrefixInRoot(cur, dbName+"-wal", walSt, harness.MaxNodeDiagnosticWALPrefixBytes)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		summary, ok := harness.InspectNodeWebStorageSQLiteWithOversizedWALPrefix(page1, walPrefix, walTotalSize)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		return diagnosticOversized, summary
	}

	dbData, ok := readRegularFileBoundedInRoot(cur, dbName, dbSt, maxNodeDiagnosticBytesCheck)
	if !ok {
		return diagnosticNo, harness.SQLiteWALSummary{}
	}
	walSt, err := cur.Lstat(dbName + "-wal")
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		summary, ok := harness.InspectNodeWebStorageSQLiteWithWAL(dbData, nil)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		return diagnosticMatch, summary
	}
	if walSt.Mode()&os.ModeSymlink != 0 || !walSt.Mode().IsRegular() {
		return diagnosticNo, harness.SQLiteWALSummary{}
	}
	if walSt.Size() <= maxNodeDiagnosticBytesCheck {
		walData, ok := readRegularFileBoundedInRoot(cur, dbName+"-wal", walSt, maxNodeDiagnosticBytesCheck)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		summary, ok := harness.InspectNodeWebStorageSQLiteWithWAL(dbData, walData)
		if !ok {
			return diagnosticNo, harness.SQLiteWALSummary{}
		}
		return diagnosticMatch, summary
	}
	walPrefix, walTotalSize, ok := readRegularFilePrefixInRoot(cur, dbName+"-wal", walSt, harness.MaxNodeDiagnosticWALPrefixBytes)
	if !ok {
		return diagnosticNo, harness.SQLiteWALSummary{}
	}
	summary, ok := harness.InspectNodeWebStorageSQLiteWithOversizedWALPrefix(dbData, walPrefix, walTotalSize)
	if !ok {
		return diagnosticNo, harness.SQLiteWALSummary{}
	}
	return diagnosticOversized, summary
}

// classifySQLiteCompanionInRoot validates SQLite `-wal`, `-shm`, and `-journal` companion
// files strictly in the context of their sibling verified Node Web Storage database inside cur.
func classifySQLiteCompanionInRoot(cur *os.Root, relDir, name string, st os.FileInfo) diagnosticArtifactStatus {
	if cur == nil || st == nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return diagnosticNo
	}
	var suffix string
	switch {
	case strings.HasSuffix(name, "-wal"):
		suffix = "-wal"
	case strings.HasSuffix(name, "-shm"):
		suffix = "-shm"
	case strings.HasSuffix(name, "-journal"):
		suffix = "-journal"
	default:
		return diagnosticNo
	}
	base := strings.TrimSuffix(name, suffix)
	if base == "" || isSceneSourceOrAssetExt(base) {
		return diagnosticNo
	}
	baseRel := base
	if relDir != "" {
		baseRel = relDir + "/" + base
	}
	if runstore.IsProtectedCoreStarterPath(baseRel) {
		return diagnosticNo
	}
	baseSt, err := cur.Lstat(base)
	if err != nil || baseSt.Mode()&os.ModeSymlink != 0 || !baseSt.Mode().IsRegular() {
		return diagnosticNo
	}
	switch suffix {
	case "-wal":
		if baseSt.Size() > maxNodeDiagnosticBytesCheck {
			dbPrefix, dbTotalSize, ok := readRegularFilePrefixInRoot(cur, base, baseSt, 65536)
			if !ok {
				return diagnosticNo
			}
			pageSize, ok := harness.IsValidOversizedNodeWebStorageSQLiteHeader(dbPrefix, dbTotalSize)
			if !ok {
				return diagnosticNo
			}
			page1 := dbPrefix[:pageSize]
			if st.Size() <= maxNodeDiagnosticBytesCheck {
				walData, ok := readRegularFileBoundedInRoot(cur, name, st, maxNodeDiagnosticBytesCheck)
				if !ok {
					return diagnosticNo
				}
				if _, ok := harness.InspectNodeWebStorageSQLiteWithWAL(page1, walData); ok {
					return diagnosticOversized
				}
				return diagnosticNo
			}
			walPrefix, walTotalSize, ok := readRegularFilePrefixInRoot(cur, name, st, harness.MaxNodeDiagnosticWALPrefixBytes)
			if !ok {
				return diagnosticNo
			}
			if _, ok := harness.InspectNodeWebStorageSQLiteWithOversizedWALPrefix(page1, walPrefix, walTotalSize); ok {
				return diagnosticOversized
			}
			return diagnosticNo
		}
		dbData, ok := readRegularFileBoundedInRoot(cur, base, baseSt, maxNodeDiagnosticBytesCheck)
		if !ok {
			return diagnosticNo
		}
		if st.Size() <= maxNodeDiagnosticBytesCheck {
			walData, ok := readRegularFileBoundedInRoot(cur, name, st, maxNodeDiagnosticBytesCheck)
			if !ok {
				return diagnosticNo
			}
			if _, ok := harness.InspectNodeWebStorageSQLiteWithWAL(dbData, walData); ok {
				return diagnosticMatch
			}
			return diagnosticNo
		}
		walPrefix, walTotalSize, ok := readRegularFilePrefixInRoot(cur, name, st, harness.MaxNodeDiagnosticWALPrefixBytes)
		if !ok {
			return diagnosticNo
		}
		if _, ok := harness.InspectNodeWebStorageSQLiteWithOversizedWALPrefix(dbData, walPrefix, walTotalSize); ok {
			return diagnosticOversized
		}
		return diagnosticNo
	case "-shm":
		dbStatus, summary := validateNodeWebStorageDBInRoot(cur, base, baseSt)
		if dbStatus == diagnosticNo {
			return diagnosticNo
		}
		shmHdr, totalSize, ok := readRegularFilePrefixInRoot(cur, name, st, 96)
		if !ok {
			return diagnosticNo
		}
		if !harness.IsValidNodeWebStorageSQLiteSHMHeader(shmHdr, totalSize, summary) {
			return diagnosticNo
		}
		if totalSize > maxNodeDiagnosticBytesCheck || dbStatus == diagnosticOversized {
			return diagnosticOversized
		}
		return diagnosticMatch
	case "-journal":
		dbStatus, summary := validateNodeWebStorageDBInRoot(cur, base, baseSt)
		if dbStatus == diagnosticNo {
			return diagnosticNo
		}
		jHdr, totalSize, ok := readRegularFilePrefixInRoot(cur, name, st, 28)
		if !ok {
			return diagnosticNo
		}
		if !harness.IsValidNodeWebStorageSQLiteJournalHeader(jHdr, totalSize, summary.PageSize) {
			return diagnosticNo
		}
		if totalSize > maxNodeDiagnosticBytesCheck || dbStatus == diagnosticOversized {
			return diagnosticOversized
		}
		return diagnosticMatch
	default:
		return diagnosticNo
	}
}

// classifyNodeDiagnosticArtifactInRoot safely opens a regular non-symlink file inside cur
// using a nonblocking no-follow open, re-validates regular-file + inode identity to prevent
// TOCTOU swaps, first checks verified Node Web Storage SQLite `-wal`/`-shm`/`-journal`
// companions, then peeks the first 64 bytes to classify a V8 `--prof` / `--log-*` log header
// (`v8-version,`, streaming up to maxV8ProfileLogBytesCheck = 512 MiB in O(1) memory), a
// Node Web Storage SQLite database (`SQLite format 3\x00`, bounded to 32 MiB, overlaid with
// sibling `-wal` when present), or a JSON object prefix (bounded to 32 MiB), and returns
// diagnosticMatch, diagnosticOversized (when a V8 log or diagnostic JSON exceeds its full
// verification cap yet matches a strict bounded diagnostic prefix), or diagnosticNo.
func classifyNodeDiagnosticArtifactInRoot(cur *os.Root, relDir, name string, st os.FileInfo) diagnosticArtifactStatus {
	if cur == nil || st == nil {
		return diagnosticNo
	}
	if compStatus := classifySQLiteCompanionInRoot(cur, relDir, name, st); compStatus != diagnosticNo {
		return compStatus
	}
	if st.Size() <= 2 {
		return diagnosticNo
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return diagnosticNo
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() <= 2 {
		return diagnosticNo
	}

	var peek [64]byte
	n, rerr := io.ReadFull(f, peek[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return diagnosticNo
	}
	head := peek[:n]
	if bytes.HasPrefix(head, []byte("v8-version,")) {
		if fst.Size() > maxV8ProfileLogBytesCheck {
			var r io.Reader = bytes.NewReader(head)
			if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
				r = io.MultiReader(bytes.NewReader(head), f)
			}
			if harness.IsValidV8ProfileLogPrefixReader(r, maxV8ProfileLogPrefixBytes) {
				return diagnosticOversized
			}
			return diagnosticNo
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			if harness.IsValidV8ProfileLogReader(bytes.NewReader(head)) {
				return diagnosticMatch
			}
			return diagnosticNo
		}
		remainingLimit := maxV8ProfileLogBytesCheck - int64(len(head)) + 1
		if harness.IsValidV8ProfileLogReader(io.MultiReader(bytes.NewReader(head), io.LimitReader(f, remainingLimit))) {
			return diagnosticMatch
		}
		return diagnosticNo
	}

	if bytes.HasPrefix(head, []byte("SQLite format 3\x00")) {
		status, _ := validateNodeWebStorageDBInRoot(cur, name, st)
		return status
	}

	firstNonWS := byte(0)
	for _, b := range head {
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		firstNonWS = b
		break
	}
	if firstNonWS != '{' {
		return diagnosticNo
	}
	if fst.Size() > maxNodeDiagnosticBytesCheck {
		prefix := make([]byte, 0, maxNodeDiagnosticJSONPrefixLen)
		prefix = append(prefix, head...)
		if len(prefix) < maxNodeDiagnosticJSONPrefixLen && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			more, merr := io.ReadAll(io.LimitReader(f, int64(maxNodeDiagnosticJSONPrefixLen-len(prefix))))
			if merr != nil {
				return diagnosticNo
			}
			prefix = append(prefix, more...)
		}
		if harness.HasNodeDiagnosticJSONPrefix(prefix) {
			return diagnosticOversized
		}
		return diagnosticNo
	}
	if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
		if harness.IsAnyNodeDiagnosticJSON(head) {
			return diagnosticMatch
		}
		return diagnosticNo
	}

	remainingLimit := maxNodeDiagnosticBytesCheck - int64(n) + 1
	rest, rerr := io.ReadAll(io.LimitReader(f, remainingLimit))
	if rerr != nil {
		return diagnosticNo
	}
	if int64(n+len(rest)) > maxNodeDiagnosticBytesCheck {
		prefix := make([]byte, 0, maxNodeDiagnosticJSONPrefixLen)
		prefix = append(prefix, head...)
		if len(prefix) < maxNodeDiagnosticJSONPrefixLen {
			take := maxNodeDiagnosticJSONPrefixLen - len(prefix)
			if take > len(rest) {
				take = len(rest)
			}
			prefix = append(prefix, rest[:take]...)
		}
		if harness.HasNodeDiagnosticJSONPrefix(prefix) {
			return diagnosticOversized
		}
		return diagnosticNo
	}
	data := make([]byte, 0, n+len(rest))
	data = append(data, head...)
	data = append(data, rest...)
	if harness.IsAnyNodeDiagnosticJSON(data) {
		return diagnosticMatch
	}
	return diagnosticNo
}

// isNodeDiagnosticArtifactInRoot reports whether name inside cur strictly matches a
// bounded Node v22 / V8 diagnostic artifact.
func isNodeDiagnosticArtifactInRoot(cur *os.Root, name string, st os.FileInfo) bool {
	return classifyNodeDiagnosticArtifactInRoot(cur, "", name, st) == diagnosticMatch
}

func validateNodeDiagnosticKindInRoot(cur *os.Root, name string, st os.FileInfo, kind harness.NodeDiagnosticKind) diagnosticArtifactStatus {
	if cur == nil || st == nil || st.Size() <= 0 {
		return diagnosticNo
	}
	if kind == harness.NodeDiagLocalStorage {
		status, _ := validateNodeWebStorageDBInRoot(cur, name, st)
		return status
	}
	maxBytes := harness.MaxBytesForNodeDiagnosticKind(kind)
	if kind == harness.NodeDiagV8ProfLog {
		maxBytes = maxV8ProfileLogBytesCheck
	} else if maxBytes > maxNodeDiagnosticBytesCheck {
		maxBytes = maxNodeDiagnosticBytesCheck
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return diagnosticNo
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() <= 0 {
		return diagnosticNo
	}
	if fst.Size() > maxBytes {
		switch kind {
		case harness.NodeDiagV8ProfLog:
			if harness.IsValidV8ProfileLogPrefixReader(f, maxV8ProfileLogPrefixBytes) {
				return diagnosticOversized
			}
		case harness.NodeDiagCPUProfile, harness.NodeDiagHeapProfile, harness.NodeDiagTraceEvents, harness.NodeDiagReport:
			prefix, rerr := io.ReadAll(io.LimitReader(f, maxNodeDiagnosticJSONPrefixLen))
			if rerr == nil && harness.HasNodeDiagnosticJSONPrefix(prefix) {
				return diagnosticOversized
			}
		}
		return diagnosticNo
	}
	lr := &io.LimitedReader{R: f, N: maxBytes + 1}
	if !harness.ValidateNodeDiagnosticContent(kind, lr) {
		return diagnosticNo
	}
	if lr.N <= 0 {
		return diagnosticNo
	}
	return diagnosticMatch
}

func matchManifestDiagnosticEntryInRoot(cur *os.Root, name string, st os.FileInfo, entries []runstore.StarterExcludedDiagnostic) diagnosticArtifactStatus {
	if len(entries) == 0 {
		return diagnosticNo
	}
	hashLimit := maxNodeDiagnosticBytesCheck
	for _, e := range entries {
		if e.Kind == "" || e.Kind == "v8_prof_log" {
			hashLimit = maxV8ProfileLogBytesCheck
			break
		}
	}
	if liveHash, ok := hashRegularFileInRootBounded(cur, name, st, hashLimit); ok {
		for _, e := range entries {
			if e.ContentHash == liveHash {
				if e.Kind == "localstorage" || e.Kind == "" {
					if _, werr := cur.Lstat(name + "-wal"); !errors.Is(werr, os.ErrNotExist) {
						switch status, _ := validateNodeWebStorageDBInRoot(cur, name, st); status {
						case diagnosticMatch:
							return diagnosticMatch
						case diagnosticOversized:
							return diagnosticOversized
						default:
							continue
						}
					}
				}
				return diagnosticMatch
			}
		}
	}
	seenKind := make(map[string]bool, len(entries))
	sawOversized := false
	for _, e := range entries {
		if e.Kind == "" || seenKind[e.Kind] {
			continue
		}
		seenKind[e.Kind] = true
		kind, ok := harness.ParseNodeDiagnosticKind(e.Kind)
		if !ok {
			continue
		}
		switch validateNodeDiagnosticKindInRoot(cur, name, st, kind) {
		case diagnosticMatch:
			return diagnosticMatch
		case diagnosticOversized:
			sawOversized = true
		}
	}
	if sawOversized {
		return diagnosticOversized
	}
	return diagnosticNo
}

type workspaceScanState struct {
	oversizedDiagRel   string
	ambiguousLegacyRel string
}

type workspaceScanConfig struct {
	isAlwaysExcluded func(rel, base string) bool
	hasManifest      bool
	manifestVersion  int
	manifestHashes   map[string]bool
	manifestDiags    map[string][]runstore.StarterExcludedDiagnostic
	legacyExcluded   map[string]bool
}

// workspaceHasAddedSceneFile walks cur using pure directory listings and Lstat (never following
// symlinks and never opening non-regular files, so FIFOs cannot block) to report whether any
// non-excluded file or special entry exists outside hasStarterFile. Regular non-symlink
// non-protected files are discounted only if either (a) their live streaming SHA-256 matches
// or their persisted diagnostic kind revalidates against a diagnostic entry recorded in v2
// starter_excluded.json, or (b) they lack a first-party scene source/asset extension and their
// live contents strictly match a Node v22 / V8 diagnostic JSON schema, Node Web Storage SQLite
// schema, or V8 `--prof`/`--log-*` log format. Oversized diagnostics and ambiguous legacy v1
// manifest hashes are recorded in state while continuing the walk so any genuine added scene
// file elsewhere in workDir still clears starter_unmodified, while untouched workspaces fail
// closed instead of awarding a passing score.
func workspaceHasAddedSceneFile(cur *os.Root, relDir string, cfg workspaceScanConfig, state *workspaceScanState) (bool, error) {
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
			added, werr := workspaceHasAddedSceneFile(subRoot, rel, cfg, state)
			_ = subRoot.Close()
			if werr != nil {
				return false, werr
			}
			if added {
				return true, nil
			}
			continue
		}
		if cfg.isAlwaysExcluded(rel, name) {
			continue
		}
		isRegular := st.Mode()&os.ModeSymlink == 0 && st.Mode().IsRegular()
		if isRegular && rel == ".git" && isRootGitMetadataFileInRoot(cur, name, st) {
			continue
		}
		isProtected := runstore.IsProtectedCoreStarterPath(rel)
		if cfg.hasManifest && !isProtected {
			pathHash := runstore.HashStarterExcludedRelPath(rel)
			isAmbiguousLegacyV1 := cfg.manifestVersion == runstore.StarterExcludedLegacyManifestVersion && len(cfg.manifestDiags) == 0
			if isAmbiguousLegacyV1 {
				if cfg.manifestHashes[pathHash] {
					if cfg.legacyExcluded[rel] || isKnownQwenConfigRelPath(rel) {
						continue
					}
					if isRegular && !isSceneSourceOrAssetExt(name) {
						switch classifyNodeDiagnosticArtifactInRoot(cur, relDir, name, st) {
						case diagnosticMatch:
							continue
						case diagnosticOversized:
							if state.oversizedDiagRel == "" {
								state.oversizedDiagRel = rel
							}
							continue
						}
					}
					if state.ambiguousLegacyRel == "" {
						state.ambiguousLegacyRel = rel
					}
					continue
				}
			} else {
				if cfg.manifestHashes[pathHash] {
					continue
				}
				if isRegular && len(cfg.manifestDiags) > 0 {
					if diagEntries := cfg.manifestDiags[pathHash]; len(diagEntries) > 0 {
						switch matchManifestDiagnosticEntryInRoot(cur, name, st, diagEntries) {
						case diagnosticMatch:
							continue
						case diagnosticOversized:
							if state.oversizedDiagRel == "" {
								state.oversizedDiagRel = rel
							}
							continue
						}
					}
				}
			}
		} else if !cfg.hasManifest && !isProtected && cfg.legacyExcluded[rel] {
			continue
		}
		if isRegular && !isProtected && !isSceneSourceOrAssetExt(name) {
			switch classifyNodeDiagnosticArtifactInRoot(cur, relDir, name, st) {
			case diagnosticMatch:
				continue
			case diagnosticOversized:
				if state.oversizedDiagRel == "" {
					state.oversizedDiagRel = rel
				}
				continue
			}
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
		parsedManifest runstore.ParsedStarterExcludedManifest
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
			parsed, perr := runstore.ParseStarterExcludedManifestWithVersion(raw)
			if perr != nil {
				return false, perr
			}
			parsedManifest = parsed
			hasManifest = true
		}
	}
	if !hasManifest || (parsedManifest.Version == runstore.StarterExcludedLegacyManifestVersion && len(parsedManifest.DiagnosticEntries) == 0) {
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
				if parsedManifest.PathHashes[runstore.HashStarterExcludedRelPath(rel)] {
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

	var scanState workspaceScanState
	hasAdded, err := workspaceHasAddedSceneFile(root, "", workspaceScanConfig{
		isAlwaysExcluded: func(rel, base string) bool {
			if hasStarterFile[rel] {
				return true
			}
			if isDefaultStarterExcludedRelPath(rel) {
				return true
			}
			if templateCfgFile != "" && (rel == "realism.json" || rel == "lmark.json") && rel != templateCfgFile {
				return true
			}
			if !strings.Contains(rel, "/") && starterWorkspaceSkipRootFiles[rel] {
				return true
			}
			if isStarterGeneratedDiagnosticFile(rel, base) {
				return true
			}
			if base == ".DS_Store" || base == "Thumbs.db" {
				return true
			}
			return false
		},
		hasManifest:     hasManifest,
		manifestVersion: parsedManifest.Version,
		manifestHashes:  parsedManifest.PathHashes,
		manifestDiags:   parsedManifest.DiagnosticEntries,
		legacyExcluded:  legacyExcluded,
	}, &scanState)
	if err != nil {
		return false, fmt.Errorf("scan workspace for added files: %w", err)
	}
	if hasAdded {
		return false, nil
	}
	if scanState.oversizedDiagRel != "" {
		return false, fmt.Errorf("starter diagnostic %q exceeds bounded verification limit", scanState.oversizedDiagRel)
	}
	if scanState.ambiguousLegacyRel != "" {
		return false, fmt.Errorf("legacy v1 %s contains ambiguous path hash for %q whose provenance cannot be verified", runstore.StarterExcludedFile, scanState.ambiguousLegacyRel)
	}

	return true, nil
}
