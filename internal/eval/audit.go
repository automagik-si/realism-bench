package eval

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

type AuditResult struct {
	ZeroAssetOK           bool
	ZeroAssetViolations   []string
	DepViolations         []string
	ImportViolations      []string
	LiteralOpaqueBytes    int
	LiteralArrayElements  int
	FirstPartySourceBytes int
	ThreeVersion          string
	BuildSHA256           string
}

var forbiddenWorkspaceExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".avif": true, ".gif": true, ".bmp": true, ".tga": true,
	".hdr": true, ".exr": true, ".ktx": true, ".ktx2": true, ".basis": true, ".dds": true, ".svg": true,
	".glb": true, ".gltf": true, ".obj": true, ".fbx": true, ".stl": true, ".ply": true, ".bin": true,
	".drc": true, ".usdz": true, ".dae": true, ".3ds": true, ".vox": true, ".splat": true, ".spz": true,
	".mp4": true, ".webm": true, ".mov": true, ".avi": true, ".mkv": true,
	".mp3": true, ".wav": true, ".ogg": true, ".flac": true, ".m4a": true,
	".ttf": true, ".otf": true, ".woff": true, ".woff2": true, ".wasm": true,
}

var (
	reImportStatic  = regexp.MustCompile(`(?m)(?:^|[;\n])\s*import\s+(?:[^'"]*?\s+from\s+)?['"]([^'"]+)['"]`)
	reExportFrom    = regexp.MustCompile(`(?m)(?:^|[;\n])\s*export\s+[^'"]*?\s+from\s+['"]([^'"]+)['"]`)
	reDynamicImport = regexp.MustCompile(`\bimport\s*\(([^)]*)\)`)
	reDistDataURI   = regexp.MustCompile(`(?i)data:(?:image|video|audio|font|application)/`)
	reNumToken      = regexp.MustCompile(`^-?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$`)
)

// AuditScene performs all 5 static anti-cheat scans:
// scanDeps, scanImports, scanWorkspace, scanLiterals, and scanDist.
func AuditScene(workDir string, pol Policy) AuditResult {
	res := AuditResult{ZeroAssetOK: true}
	scanDeps(workDir, pol, &res)
	scanWorkspaceAndSource(workDir, pol, &res)
	if pol.Gate >= runstore.SeasonGate {
		scanPackagePaths(workDir, pol, &res)
	}
	scanDist(filepath.Join(workDir, "dist"), pol, &res)
	if len(res.DepViolations) > 0 || len(res.ImportViolations) > 0 || len(res.ZeroAssetViolations) > 0 {
		res.ZeroAssetOK = false
	}
	return res
}

func scanDeps(workDir string, pol Policy, res *AuditResult) {
	raw, err := os.ReadFile(filepath.Join(workDir, "package.json"))
	if err != nil {
		res.DepViolations = append(res.DepViolations, "missing package.json")
		return
	}
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		res.DepViolations = append(res.DepViolations, fmt.Sprintf("invalid package.json: %v", err))
		return
	}
	for name, ver := range pkg.Dependencies {
		if name != "three" {
			res.DepViolations = append(res.DepViolations, fmt.Sprintf("disallowed runtime dependency %q", name))
			continue
		}
		res.ThreeVersion = strings.TrimLeft(ver, "^~=")
		if pol.PinnedThreeVersion != "" && ver != pol.PinnedThreeVersion {
			res.DepViolations = append(res.DepViolations, fmt.Sprintf("three must be pinned to %s (got %s)", pol.PinnedThreeVersion, ver))
		}
	}
	allowedDev := map[string]bool{}
	for _, d := range pol.AllowedDevDeps {
		allowedDev[d] = true
	}
	for name := range pkg.DevDependencies {
		if !allowedDev[name] {
			res.DepViolations = append(res.DepViolations, fmt.Sprintf("disallowed devDependency %q", name))
		}
	}
	// Check package-lock.json integrity presence for three
	if lockRaw, err := os.ReadFile(filepath.Join(workDir, "package-lock.json")); err == nil {
		var lock struct {
			Packages map[string]struct {
				Version   string `json:"version"`
				Integrity string `json:"integrity"`
			} `json:"packages"`
		}
		if json.Unmarshal(lockRaw, &lock) == nil {
			if tp, ok := lock.Packages["node_modules/three"]; ok {
				if pol.PinnedThreeVersion != "" && tp.Version != pol.PinnedThreeVersion {
					res.DepViolations = append(res.DepViolations, fmt.Sprintf("package-lock three version %s != %s", tp.Version, pol.PinnedThreeVersion))
				}
				if tp.Integrity == "" {
					res.DepViolations = append(res.DepViolations, "package-lock missing integrity hash for three")
				}
			}
		}
	}
}

func scanWorkspaceAndSource(workDir string, pol Policy, res *AuditResult) {
	_ = filepath.WalkDir(workDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(workDir, p)
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == "node_modules" || n == "dist" || n == ".lmark" || n == ".realism-bench" {
				return filepath.SkipDir
			}
			return nil
		}
		lower := strings.ToLower(d.Name())
		ext := filepath.Ext(lower)
		if forbiddenWorkspaceExts[ext] || strings.HasSuffix(lower, ".typeface.json") {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, "forbidden workspace asset: "+relSlash)
			return nil
		}
		// Inspect first-party JS/TS/MJS source files
		if ext == ".js" || ext == ".mjs" || ext == ".ts" || ext == ".jsx" || ext == ".tsx" {
			raw, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			res.FirstPartySourceBytes += len(raw)
			if relSlash == "serve.mjs" || relSlash == "vite.config.js" || relSlash == "vite.config.ts" {
				return nil
			}
			src := stripJSComments(string(raw))
			checkSourceImports(relSlash, src, pol, res)
			checkSourceLiterals(relSlash, src, pol, res)
		}
		return nil
	})
	if res.LiteralOpaqueBytes > pol.MaxTotalOpaqueBytes {
		res.ZeroAssetViolations = append(res.ZeroAssetViolations,
			fmt.Sprintf("total opaque literal data %d B exceeds budget %d B", res.LiteralOpaqueBytes, pol.MaxTotalOpaqueBytes))
	}
	if res.LiteralArrayElements > pol.MaxTotalArrayElems {
		res.ZeroAssetViolations = append(res.ZeroAssetViolations,
			fmt.Sprintf("total numeric array literal elements %d exceeds budget %d", res.LiteralArrayElements, pol.MaxTotalArrayElems))
	}
}

var (
	// These also match minified imports without spaces, which reImportStatic and reExportFrom miss.
	reAnyImport = regexp.MustCompile(`\bimport\s*(?:[\w$*{][^'"` + "`" + `;()]*?\bfrom\s*)?['"]([^'"\n]+)['"]`)
	reAnyExport = regexp.MustCompile(`\bexport\s*[*{][^'"` + "`" + `;()]*?\bfrom\s*['"]([^'"\n]+)['"]`)
	reAnyCall   = regexp.MustCompile(`\b(?:import|require)\s*\(\s*['"` + "`" + `]([^'"` + "`" + `\n]+)['"` + "`" + `]`)

	reModulesPath   = regexp.MustCompile(`node_modules[\\/]+((?:@[\w.-]+[\\/]+)?[\w.-]+)`)
	reHTMLComment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	reInlineScript  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	reQueryOrHash   = regexp.MustCompile(`[?#].*$`)
	importableFiles = []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx", ".html", ".css"}
)

// scanPackagePaths finds code from npm packages that the import check by name does not see, since the season
// gate: imports, links and other paths into node_modules, links in the file system that lead there, and
// three without its entry in package.json.
func scanPackagePaths(workDir string, pol Policy, res *AuditResult) {
	seen := map[string]bool{}
	for _, v := range res.ImportViolations {
		seen[v] = true
	}
	violation := func(rel, format string, args ...any) {
		if v := rel + ": " + fmt.Sprintf(format, args...); !seen[v] {
			seen[v] = true
			res.ImportViolations = append(res.ImportViolations, v)
		}
	}
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if raw, err := os.ReadFile(filepath.Join(workDir, "package.json")); err == nil {
		_ = json.Unmarshal(raw, &pkg) // scanDeps reports a broken file
	}
	_, hasThree := pkg.Dependencies["three"]
	root, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		root = workDir
	}

	_ = filepath.WalkDir(workDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(workDir, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if slices.Contains([]string{".git", "node_modules", "dist", ".lmark", ".realism-bench"}, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(p)
			inside, relErr := filepath.Rel(root, target)
			if err == nil && (relErr != nil || !filepath.IsLocal(inside) || inModules(inside)) {
				violation(rel, "link to a file outside the source of the scene")
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(rel))
		if !slices.Contains(importableFiles, ext) || rel == "serve.mjs" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		config := rel == "vite.config.js" || rel == "vite.config.ts" || rel == "vite.config.mjs"
		src, code := string(raw), ""
		if ext == ".html" {
			src = reHTMLComment.ReplaceAllString(src, "")
			for _, m := range reInlineScript.FindAllStringSubmatch(src, -1) {
				code += stripJSComments(m[1]) + "\n"
			}
		} else {
			src = stripJSComments(src)
			if ext != ".css" {
				code = src
			}
		}
		for _, m := range reModulesPath.FindAllStringSubmatch(src, -1) {
			// The build configuration may name the folder of the one allowed package.
			if !config || m[1] != "three" {
				violation(rel, "path into node_modules (%s): import packages by their name", m[1])
			}
		}
		if config || ext == ".cjs" || ext == ".cts" {
			return nil // they run in the build or as tools of the author; a scene cannot import the last two, see below
		}
		for _, re := range []*regexp.Regexp{reAnyImport, reAnyExport, reAnyCall} {
			for _, m := range re.FindAllStringSubmatch(code, -1) {
				spec := reQueryOrHash.ReplaceAllString(m[1], "")
				if broken := packageRule(spec, pol); strings.Contains(spec, "\\") {
					violation(rel, "import with an escaped name (%s)", spec)
				} else if e := filepath.Ext(spec); e == ".cjs" || e == ".cts" {
					violation(rel, "import of a CommonJS file (%s)", spec)
				} else if broken != "" {
					violation(rel, "%s", broken)
				} else if name, _, _ := strings.Cut(spec, "/"); name == "three" && !hasThree {
					violation(rel, "import of three, which package.json does not list in dependencies")
				}
			}
		}
		return nil
	})
}

func inModules(rel string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(rel), "/"), "node_modules")
}

// packageRule names the rule that an import breaks, or is empty. It does not judge paths.
func packageRule(spec string, pol Policy) string {
	hasPrefix := func(prefix string) bool { return strings.HasPrefix(spec, prefix) }
	switch {
	case hasPrefix("."), hasPrefix("/"), spec == "three", spec == "three/webgpu", spec == "three/tsl":
		return ""
	case slices.Contains(pol.BannedAddonExact, spec):
		return fmt.Sprintf("banned addon %q (embeds assets or pre-made content)", spec)
	case slices.ContainsFunc(pol.BannedAddonPrefix, hasPrefix):
		return fmt.Sprintf("banned addon %q", spec)
	case slices.Contains(pol.AllowedAddonExact, spec), slices.ContainsFunc(pol.AllowedAddonPrefix, hasPrefix):
		return ""
	}
	return fmt.Sprintf("disallowed import %q", spec)
}

func checkSourceImports(rel, src string, pol Policy, res *AuditResult) {
	checkSpec := func(spec string) {
		if broken := packageRule(spec, pol); broken != "" {
			res.ImportViolations = append(res.ImportViolations, rel+": "+broken)
		}
	}

	for _, m := range reImportStatic.FindAllStringSubmatch(src, -1) {
		checkSpec(m[1])
	}
	for _, m := range reExportFrom.FindAllStringSubmatch(src, -1) {
		checkSpec(m[1])
	}
	for _, m := range reDynamicImport.FindAllStringSubmatch(src, -1) {
		arg := strings.TrimSpace(m[1])
		if len(arg) >= 2 && ((arg[0] == '\'' && arg[len(arg)-1] == '\'') || (arg[0] == '"' && arg[len(arg)-1] == '"')) && !strings.Contains(arg[1:len(arg)-1], "+") {
			checkSpec(arg[1 : len(arg)-1])
		} else {
			res.ImportViolations = append(res.ImportViolations, fmt.Sprintf("%s: non-literal dynamic import(%s)", rel, arg))
		}
	}
}

// checkSourceLiterals extracts string/template literals and numeric array literals from comment-stripped JS.
func checkSourceLiterals(rel, src string, pol Policy, res *AuditResult) {
	// 1. Scan string & template literals for opaque low-compressibility payloads
	n := len(src)
	for i := 0; i < n; i++ {
		ch := src[i]
		if ch != '\'' && ch != '"' && ch != '`' {
			continue
		}
		quote := ch
		start := i + 1
		i++
		for i < n {
			if src[i] == '\\' {
				i += 2
				continue
			}
			if src[i] == quote {
				break
			}
			i++
		}
		if i > n {
			break
		}
		lit := src[start:i]
		if reDistDataURI.MatchString(lit) {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, fmt.Sprintf("%s: forbidden data URI literal", rel))
		}
		if len(lit) >= pol.OpaqueMinBytes {
			ratio := gzipRatio([]byte(lit))
			if ratio < pol.OpaqueMaxGzipRatio {
				res.LiteralOpaqueBytes += len(lit)
				if len(lit) > pol.MaxSingleOpaqueBytes {
					res.ZeroAssetViolations = append(res.ZeroAssetViolations,
						fmt.Sprintf("%s: opaque string literal %d B (gzip ratio %.2f < %.2f) exceeds %d B", rel, len(lit), ratio, pol.OpaqueMaxGzipRatio, pol.MaxSingleOpaqueBytes))
				}
			}
		}
	}

	// 2. Scan bracketed numeric array literals: [1, 2.5, -3e-2, ...]
	for i := 0; i < n; i++ {
		if src[i] != '[' {
			continue
		}
		// Find matching ']' without nested brackets/strings
		j := i + 1
		simple := true
		for j < n && src[j] != ']' {
			c := src[j]
			if c == '[' || c == '{' || c == '\'' || c == '"' || c == '`' || c == '(' {
				simple = false
				break
			}
			j++
		}
		if !simple || j >= n || j-i < 12 {
			continue
		}
		inner := strings.TrimSpace(src[i+1 : j])
		parts := strings.Split(inner, ",")
		numCount := 0
		allNum := true
		for _, tok := range parts {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if !reNumToken.MatchString(tok) {
				allNum = false
				break
			}
			numCount++
		}
		if allNum && numCount >= 16 {
			res.LiteralArrayElements += numCount
			if numCount > pol.MaxSingleArrayElems {
				res.ZeroAssetViolations = append(res.ZeroAssetViolations,
					fmt.Sprintf("%s: numeric array literal with %d elements exceeds %d", rel, numCount, pol.MaxSingleArrayElems))
			}
		}
		i = j
	}
}

func scanDist(distDir string, pol Policy, res *AuditResult) {
	st, err := os.Stat(distDir)
	if err != nil || !st.IsDir() {
		res.ZeroAssetViolations = append(res.ZeroAssetViolations, "dist/ directory missing after build")
		return
	}
	allowedExts := map[string]bool{}
	for _, e := range pol.AllowedDistExts {
		allowedExts[e] = true
	}
	_ = filepath.WalkDir(distDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(distDir, p)
		relSlash := filepath.ToSlash(rel)
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !allowedExts[ext] {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, "disallowed file type in dist/: "+relSlash)
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		text := string(raw)
		if m := reDistDataURI.FindString(text); m != "" {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, fmt.Sprintf("dist/%s contains forbidden %s", relSlash, m))
		}
		if hasLongBase64Run(text, pol.MaxDistBase64Run+1) {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, fmt.Sprintf("dist/%s contains base64 run > %d chars", relSlash, pol.MaxDistBase64Run))
		} else if hasLongHexRun(text, pol.MaxDistBase64Run+1) {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, fmt.Sprintf("dist/%s contains hex blob > %d chars", relSlash, pol.MaxDistBase64Run))
		}
		return nil
	})
	if h, err := HashDirSHA256(distDir); err == nil {
		res.BuildSHA256 = h
	}
}

func hasLongBase64Run(s string, minRun int) bool {
	if minRun <= 0 {
		minRun = 2049
	}
	run := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func hasLongHexRun(s string, minRun int) bool {
	if minRun <= 0 {
		minRun = 2049
	}
	run := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

func gzipRatio(data []byte) float64 {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(data)
	_ = gw.Close()
	if buf.Len() == 0 {
		return 10.0
	}
	return float64(len(data)) / float64(buf.Len())
}

// stripJSComments removes // and /* */ comments while preserving string/template literals.
func stripJSComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' {
			q := c
			b.WriteByte(c)
			i++
			for i < n {
				b.WriteByte(s[i])
				if s[i] == '\\' && i+1 < n {
					i++
					b.WriteByte(s[i])
					i++
					continue
				}
				if s[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '/' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i += 2
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}
