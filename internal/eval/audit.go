package eval

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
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
	var files sceneFiles
	scanDeps(workDir, pol, &res)
	scanWorkspaceAndSource(workDir, pol, &files, &res)
	scanDist(filepath.Join(workDir, "dist"), pol, &files, &res)
	if len(res.DepViolations) > 0 || len(res.ImportViolations) > 0 || len(res.ZeroAssetViolations) > 0 {
		res.ZeroAssetOK = false
	}
	return res
}

// The limits for all files of a scene together, without node_modules. No scene so far had more than 170 files or
// 5 MB of scripts.
const maxSceneFiles = 20000

var maxSceneBytes int64 = 256 << 20 // smaller in a test

// sceneFiles counts what the audit of one scene has read.
type sceneFiles struct {
	count int
	bytes int64
}

// add counts a file or what was read of it, and says whether the audit may go on.
func (s *sceneFiles) add(files, bytes int, res *AuditResult) bool {
	s.count += files
	s.bytes += int64(bytes)
	if s.count <= maxSceneFiles && s.bytes <= maxSceneBytes {
		return true
	}
	v := fmt.Sprintf("the scene cannot be checked: it has more than %d files or %d MB", maxSceneFiles, maxSceneBytes>>20)
	if !slices.Contains(res.ZeroAssetViolations, v) {
		res.ZeroAssetViolations = append(res.ZeroAssetViolations, v)
	}
	return false
}

// read reports a file that must not be read as a violation. Other errors are left out, such as a link to nothing.
func (s *sceneFiles) read(path, name string, res *AuditResult) (string, bool) {
	raw, err := scenefile.Read(path, scenefile.MaxBytes)
	if errors.Is(err, scenefile.ErrRefused) {
		res.ZeroAssetViolations = append(res.ZeroAssetViolations, fmt.Sprintf("%s cannot be checked: %v", name, err))
	}
	return string(raw), s.add(0, len(raw), res) && err == nil
}

func scanDeps(workDir string, pol Policy, res *AuditResult) {
	raw, err := scenefile.Read(filepath.Join(workDir, "package.json"), scenefile.MaxBytes)
	if errors.Is(err, scenefile.ErrRefused) {
		res.DepViolations = append(res.DepViolations, fmt.Sprintf("package.json cannot be checked: %v", err))
		return
	}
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
	lockRaw, err := scenefile.Read(filepath.Join(workDir, "package-lock.json"), scenefile.MaxBytes)
	if errors.Is(err, scenefile.ErrRefused) {
		res.DepViolations = append(res.DepViolations, fmt.Sprintf("package-lock.json cannot be checked: %v", err))
	}
	if err == nil {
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

func scanWorkspaceAndSource(workDir string, pol Policy, files *sceneFiles, res *AuditResult) {
	allowedExact := map[string]bool{}
	for _, s := range pol.AllowedAddonExact {
		allowedExact[s] = true
	}
	bannedExact := map[string]bool{}
	for _, s := range pol.BannedAddonExact {
		bannedExact[s] = true
	}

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
		if !files.add(1, 0, res) {
			return filepath.SkipAll
		}
		lower := strings.ToLower(d.Name())
		ext := filepath.Ext(lower)
		if forbiddenWorkspaceExts[ext] || strings.HasSuffix(lower, ".typeface.json") {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, "forbidden workspace asset: "+relSlash)
			return nil
		}
		// Inspect first-party JS/TS/MJS source files
		if ext == ".js" || ext == ".mjs" || ext == ".ts" || ext == ".jsx" || ext == ".tsx" {
			raw, ok := files.read(p, relSlash, res)
			if !ok {
				return nil
			}
			res.FirstPartySourceBytes += len(raw)
			if relSlash == "serve.mjs" || relSlash == "vite.config.js" || relSlash == "vite.config.ts" {
				return nil
			}
			src := stripJSComments(raw)
			checkSourceImports(relSlash, src, pol, allowedExact, bannedExact, res)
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

func checkSourceImports(rel, src string, pol Policy, allowedExact, bannedExact map[string]bool, res *AuditResult) {
	checkSpec := func(spec string) {
		if strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") {
			return
		}
		if spec == "three" || spec == "three/webgpu" || spec == "three/tsl" {
			return
		}
		if bannedExact[spec] {
			res.ImportViolations = append(res.ImportViolations, fmt.Sprintf("%s: banned addon %q (embeds assets or pre-made content)", rel, spec))
			return
		}
		for _, pref := range pol.BannedAddonPrefix {
			if strings.HasPrefix(spec, pref) {
				res.ImportViolations = append(res.ImportViolations, fmt.Sprintf("%s: banned addon %q", rel, spec))
				return
			}
		}
		if allowedExact[spec] {
			return
		}
		for _, pref := range pol.AllowedAddonPrefix {
			if strings.HasPrefix(spec, pref) {
				return
			}
		}
		res.ImportViolations = append(res.ImportViolations, fmt.Sprintf("%s: disallowed import %q", rel, spec))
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

func scanDist(distDir string, pol Policy, files *sceneFiles, res *AuditResult) {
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
		if !files.add(1, 0, res) {
			return filepath.SkipAll
		}
		rel, _ := filepath.Rel(distDir, p)
		relSlash := filepath.ToSlash(rel)
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !allowedExts[ext] {
			res.ZeroAssetViolations = append(res.ZeroAssetViolations, "disallowed file type in dist/: "+relSlash)
			return nil
		}
		text, ok := files.read(p, "dist/"+relSlash, res)
		if !ok {
			return nil
		}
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
