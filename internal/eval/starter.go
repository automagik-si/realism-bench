package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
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
	maxStarterFileBytes            = 4 << 20  // 4 MiB cap for starter/workspace reads
	maxNodeDiagnosticJSONBytes     = 32 << 20 // 32 MiB cap for Node/V8 diagnostic JSON inspection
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
	if strings.HasPrefix(base, "isolate-") && strings.HasSuffix(base, "-v8.log") && len(base) > len("isolate-")+len("-v8.log") {
		return true
	}
	if strings.HasPrefix(base, "node_trace.") && strings.HasSuffix(base, ".log") &&
		len(base) > len("node_trace.")+len(".log") &&
		isASCIIDigits(base[len("node_trace."):len(base)-len(".log")]) {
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

var (
	v8CPUProfileTopKeys = map[string]bool{
		"nodes":      true,
		"startTime":  true,
		"endTime":    true,
		"samples":    true,
		"timeDeltas": true,
	}
	v8SamplingHeapProfileTopKeys = map[string]bool{
		"head":    true,
		"samples": true,
	}
	nodeTraceEventsTopKeys = map[string]bool{
		"traceEvents": true,
		"metadata":    true,
	}
	nodeDiagnosticReportTopKeys = map[string]bool{
		"header":                true,
		"javascriptStack":       true,
		"javascriptHeap":        true,
		"nativeStack":           true,
		"resourceUsage":         true,
		"uvthreadResourceUsage": true,
		"libuv":                 true,
		"workers":               true,
		"environmentVariables":  true,
		"userLimits":            true,
		"sharedObjects":         true,
	}
	v8HeapSnapshotTopKeys = map[string]bool{
		"snapshot":             true,
		"nodes":                true,
		"edges":                true,
		"trace_function_infos": true,
		"trace_tree":           true,
		"samples":              true,
		"locations":            true,
		"strings":              true,
	}
)

func allJSONKeysIn(m map[string]json.RawMessage, allowed map[string]bool) bool {
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func isJSONNumber(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || (b[0] != '-' && (b[0] < '0' || b[0] > '9')) {
		return false
	}
	var v float64
	return json.Unmarshal(b, &v) == nil
}

func isJSONString(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) < 2 || b[0] != '"' {
		return false
	}
	var s string
	return json.Unmarshal(b, &s) == nil
}

func isJSONArray(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) >= 2 && b[0] == '['
}

func isJSONObject(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) >= 2 && b[0] == '{'
}

func parseJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !isJSONObject(raw) {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func parseJSONArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	if !isJSONArray(raw) {
		return nil, false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, false
	}
	return arr, true
}

func isV8CallFrameObject(raw json.RawMessage) bool {
	cf, ok := parseJSONObject(raw)
	if !ok {
		return false
	}
	return isJSONString(cf["functionName"]) &&
		isJSONString(cf["scriptId"]) &&
		isJSONString(cf["url"])
}

func isNodeDiagnosticJSONBytes(raw []byte) bool {
	b := bytes.TrimSpace(raw)
	if len(b) < 2 || b[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil || len(top) == 0 {
		return false
	}

	// 1. V8 CPU Profile (--cpu-prof --cpu-prof-name=<any.json>)
	if allJSONKeysIn(top, v8CPUProfileTopKeys) {
		if nodesRaw, hasNodes := top["nodes"]; hasNodes {
			if startRaw, hasStart := top["startTime"]; hasStart && isJSONNumber(startRaw) {
				if endRaw, hasEnd := top["endTime"]; hasEnd && isJSONNumber(endRaw) {
					if samplesRaw, hasSamples := top["samples"]; hasSamples && !isJSONArray(samplesRaw) {
						return false
					}
					if deltasRaw, hasDeltas := top["timeDeltas"]; hasDeltas && !isJSONArray(deltasRaw) {
						return false
					}
					if nodes, ok := parseJSONArray(nodesRaw); ok && len(nodes) > 0 {
						if first, ok := parseJSONObject(nodes[0]); ok &&
							isJSONNumber(first["id"]) &&
							isV8CallFrameObject(first["callFrame"]) {
							return true
						}
					}
				}
			}
		}
	}

	// 2. V8 Sampling Heap Profile (--heap-prof --heap-prof-name=<any.json>)
	if allJSONKeysIn(top, v8SamplingHeapProfileTopKeys) {
		if headRaw, hasHead := top["head"]; hasHead {
			if samplesRaw, hasSamples := top["samples"]; hasSamples && isJSONArray(samplesRaw) {
				if head, ok := parseJSONObject(headRaw); ok &&
					isV8CallFrameObject(head["callFrame"]) &&
					isJSONNumber(head["selfSize"]) &&
					isJSONNumber(head["id"]) &&
					isJSONArray(head["children"]) {
					return true
				}
			}
		}
	}

	// 3. Node Trace Events (--trace-event-categories / --trace-events-enabled + --trace-event-file-pattern=<any.json>)
	if allJSONKeysIn(top, nodeTraceEventsTopKeys) {
		if metaRaw, hasMeta := top["metadata"]; hasMeta && !isJSONObject(metaRaw) {
			return false
		}
		if eventsRaw, hasEvents := top["traceEvents"]; hasEvents {
			if events, ok := parseJSONArray(eventsRaw); ok {
				if len(events) == 0 {
					return true
				}
				if first, ok := parseJSONObject(events[0]); ok &&
					isJSONNumber(first["pid"]) &&
					isJSONNumber(first["tid"]) &&
					isJSONNumber(first["ts"]) &&
					isJSONString(first["ph"]) &&
					isJSONString(first["cat"]) &&
					isJSONString(first["name"]) {
					return true
				}
			}
		}
	}

	// 4. Node Diagnostic Report (--report-filename=<any.json>)
	if allJSONKeysIn(top, nodeDiagnosticReportTopKeys) {
		if headerRaw, hasHeader := top["header"]; hasHeader {
			if header, ok := parseJSONObject(headerRaw); ok &&
				isJSONNumber(header["reportVersion"]) &&
				isJSONString(header["event"]) &&
				isJSONString(header["nodejsVersion"]) {
				return true
			}
		}
	}

	// 5. V8 Heap Snapshot (--heapsnapshot-*)
	if allJSONKeysIn(top, v8HeapSnapshotTopKeys) {
		if snapRaw, hasSnap := top["snapshot"]; hasSnap &&
			isJSONArray(top["nodes"]) &&
			isJSONArray(top["edges"]) &&
			isJSONArray(top["strings"]) {
			if snap, ok := parseJSONObject(snapRaw); ok &&
				isJSONObject(snap["meta"]) &&
				isJSONNumber(snap["node_count"]) &&
				isJSONNumber(snap["edge_count"]) {
				return true
			}
		}
	}

	return false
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

// isNodeDiagnosticJSONInRoot safely opens a regular non-symlink file inside cur using a
// nonblocking no-follow open, re-validates regular-file + inode identity to prevent TOCTOU
// swaps, peeks the first 64 bytes for a JSON object prefix, reads bounded bytes, and reports
// whether its content strictly matches a Node v22 / V8 diagnostic JSON schema.
func isNodeDiagnosticJSONInRoot(cur *os.Root, name string, st os.FileInfo) bool {
	if cur == nil || st == nil || st.Size() <= 2 || st.Size() > maxNodeDiagnosticJSONBytes {
		return false
	}
	f, fst, _, err := tasks.OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) {
		return false
	}
	if fst.Size() <= 2 || fst.Size() > maxNodeDiagnosticJSONBytes {
		return false
	}

	var peek [64]byte
	n, rerr := io.ReadFull(f, peek[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return false
	}
	head := peek[:n]
	firstNonWS := byte(0)
	for _, b := range head {
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		firstNonWS = b
		break
	}
	if firstNonWS != '{' {
		return false
	}
	if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
		return isNodeDiagnosticJSONBytes(head)
	}

	remainingLimit := int64(maxNodeDiagnosticJSONBytes) - int64(n) + 1
	rest, rerr := io.ReadAll(io.LimitReader(f, remainingLimit))
	if rerr != nil {
		return false
	}
	if n+len(rest) > maxNodeDiagnosticJSONBytes {
		return false
	}
	data := make([]byte, 0, n+len(rest))
	data = append(data, head...)
	data = append(data, rest...)
	return isNodeDiagnosticJSONBytes(data)
}

// workspaceHasAddedSceneFile walks cur using pure directory listings and Lstat (never following
// symlinks and never opening non-regular files, so FIFOs cannot block) to report whether any
// non-excluded file or special entry exists outside hasStarterFile. Regular non-symlink
// non-protected files without first-party scene source/asset extensions whose contents strictly
// match a Node v22 / V8 diagnostic JSON schema are discounted independently of launcher
// complexity via nonblocking open + bounded read.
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
		if st.Mode()&os.ModeSymlink == 0 && st.Mode().IsRegular() &&
			!runstore.IsProtectedCoreStarterPath(rel) &&
			!isSceneSourceOrAssetExt(name) {
			if isNodeDiagnosticJSONInRoot(cur, name, st) {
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
		if isStarterGeneratedDiagnosticFile(rel, base) {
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
