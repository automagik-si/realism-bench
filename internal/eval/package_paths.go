package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	reModulesPath  = regexp.MustCompile(`node_modules[\\/]+((?:@[\w.-]+[\\/]+)?[\w.-]+)([^?#]*)`)
	reQueryOrHash  = regexp.MustCompile(`[?#].*$`)
	reHTMLComment  = regexp.MustCompile(`(?s)<!--.*?-->`)
	reInlineScript = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	reInlineStyle  = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style>`)
	reHTMLAddress  = regexp.MustCompile(`(?is)<(?:script|link)\b[^>]*?\s(?:src|href)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>"']+))`)
	reCSSComment   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	reCSSAddress   = regexp.MustCompile(`(?i)(?:@import\s+|\burl\(\s*)(?:url\(\s*)?(?:"([^"\n]*)"|'([^'\n]*)'|([^\s'"();]+))`)

	importableFiles = []string{".js", ".mjs", ".cjs", ".ts", ".mts", ".cts", ".jsx", ".tsx", ".html", ".css"}
	excludedFolders = []string{".git", "node_modules", "dist", ".lmark", ".realism-bench"}
)

// scanPackagePaths finds code from npm packages that the import check by name does not see, since the season
// gate. It judges only what the bundler loads: imports, links of a page or a style, and aliases of Vite. A text
// that only looks like one is no violation, and neither is a link in the file system that nothing goes through.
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

	// Vite builds index.html, and other pages only if its settings name them.
	otherPages := false
	if settings, _ := filepath.Glob(filepath.Join(workDir, "vite.config.*")); len(settings) > 0 {
		for _, p := range settings {
			raw, _ := os.ReadFile(p)
			otherPages = otherPages || strings.Contains(string(raw), "htm")
		}
	}

	type address struct {
		rel string
		jsImport
	}
	var addresses []address // that can go through a link
	var links []string      // to files outside of the source of the scene

	// load judges the address of a file, and returns whether it is one.
	load := func(rel string, found jsImport) bool {
		spec := reQueryOrHash.ReplaceAllString(found.spec, "")
		if strings.Contains(spec, `\`) {
			violation(rel, "import with an escaped name (%s)", spec)
		} else if strings.Contains(spec, "node_modules") {
			name := spec
			if m := reModulesPath.FindStringSubmatch(spec); m != nil {
				name = m[1]
			}
			violation(rel, "path into node_modules (%s): import packages by their name", name)
		} else if e := path.Ext(spec); e == ".cjs" || e == ".cts" {
			violation(rel, "import of a CommonJS file (%s)", spec)
		} else {
			addresses = append(addresses, address{rel, jsImport{spec, found.pattern}})
			return true
		}
		return false
	}
	code := func(rel, src string) {
		for _, found := range jsImports(jsTokens(src)) {
			if !load(rel, found) || found.pattern {
				continue
			}
			spec := reQueryOrHash.ReplaceAllString(found.spec, "")
			if broken := packageRule(spec, pol); broken != "" {
				violation(rel, "%s", broken)
			} else if name, _, _ := strings.Cut(spec, "/"); name == "three" && !hasThree {
				violation(rel, "import of three, which package.json does not list in dependencies")
			}
		}
	}
	style := func(rel, src string) {
		for _, m := range reCSSAddress.FindAllStringSubmatch(reCSSComment.ReplaceAllString(src, " "), -1) {
			load(rel, jsImport{spec: m[1] + m[2] + m[3]})
		}
	}

	_ = filepath.WalkDir(workDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(workDir, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if slices.Contains(excludedFolders, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(p)
			inside, relErr := filepath.Rel(root, target)
			if err == nil && (relErr != nil || !filepath.IsLocal(inside) || slices.Contains(strings.Split(filepath.ToSlash(inside), "/"), "node_modules")) {
				links = append(links, rel)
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
		src := string(raw)
		switch {
		case strings.TrimSuffix(rel, path.Ext(rel)) == "vite.config":
			for _, broken := range brokenAliases(jsTokens(src), pol) {
				violation(rel, "%s", broken)
			}
		case ext == ".cjs", ext == ".cts": // tools of the author; a scene cannot import them, see load
		case ext == ".css":
			style(rel, src)
		case ext == ".html" && rel != "index.html" && !otherPages: // a test page of the author
		case ext == ".html":
			src = reHTMLComment.ReplaceAllString(src, "")
			for _, m := range reHTMLAddress.FindAllStringSubmatch(src, -1) {
				load(rel, jsImport{spec: m[1] + m[2] + m[3]})
			}
			for _, m := range reInlineScript.FindAllStringSubmatch(src, -1) {
				code(rel, m[1])
			}
			for _, m := range reInlineStyle.FindAllStringSubmatch(src, -1) {
				style(rel, m[1])
			}
		default:
			code(rel, src)
		}
		return nil
	})
	for _, a := range addresses {
		file := path.Join(path.Dir(a.rel), a.spec)
		if strings.HasPrefix(a.spec, "/") {
			file = strings.TrimPrefix(path.Clean(a.spec), "/")
		}
		if a.pattern {
			before, _, _ := strings.Cut(file, "*")
			file = strings.TrimSuffix(before, "/")
		}
		for _, link := range links {
			if file == link || file == strings.TrimSuffix(link, path.Ext(link)) || strings.HasPrefix(file, link+"/") || a.pattern && strings.HasPrefix(link, file) {
				violation(a.rel, "import through %s, a link to a file outside the source of the scene", link)
			}
		}
	}
}

// brokenAliases judges the aliases in the settings of Vite. An import by the name of the alias is judged where it
// stands, so only an alias for a name that is allowed there can hide something: a path, or three.
func brokenAliases(tokens []jsToken, pol Policy) (broken []string) {
	// entries splits the object or the list whose bracket is at i. A key is empty if it is not a plain name.
	type entry struct {
		key   string
		value []jsToken
	}
	entries := func(i int) (list []entry) {
		var now []jsToken
		end := func() {
			e := entry{value: now}
			if len(now) > 1 && now[1].is(":") {
				if e.value = now[2:]; now[0].kind == jsWord || now[0].kind == jsString {
					e.key = now[0].text
				}
			}
			if len(now) > 0 {
				list = append(list, e)
			}
			now = nil
		}
		inside := tokens[i].depth + 1
		for j := i + 1; j < len(tokens) && tokens[j].depth >= inside; j++ {
			if tokens[j].depth == inside && tokens[j].is(",") {
				end()
			} else {
				now = append(now, tokens[j])
			}
		}
		end()
		return list
	}
	addon := func(name string) string {
		return strings.TrimSuffix(strings.Replace(name, "three/examples/jsm", "three/addons", 1), "/")
	}

	judge := func(key string, value []jsToken) {
		if key != "" && !strings.HasPrefix(key, ".") && !strings.HasPrefix(key, "/") && key != "three" && !strings.HasPrefix(key, "three/") {
			return
		}
		for _, t := range value {
			if t.kind != jsString && t.kind != jsTemplate && t.kind != jsTemplateHead {
				continue
			}
			name := t.text
			if m := reModulesPath.FindStringSubmatch(t.text); m != nil {
				if m[1] != "three" {
					broken = append(broken, fmt.Sprintf("alias to a path into node_modules (%s)", m[1]))
					continue
				}
				name = m[1] + strings.ReplaceAll(m[2], `\`, "/")
			} else if len(value) > 1 || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") {
				continue // a file of the scene, or a part of its path
			}
			name = addon(name)
			ownFile := strings.HasPrefix(name, "three/build/") || strings.HasPrefix(name, "three/src/")
			if name == addon(key) || ownFile {
				continue
			}
			if rule := packageRule(name, pol); rule != "" {
				if folder := packageRule(name+"/", pol); folder != "" {
					broken = append(broken, "alias to a "+rule)
				}
			}
		}
	}
	for i := 0; i+2 < len(tokens); i++ {
		if t := tokens[i]; t.kind != jsWord && t.kind != jsString || t.text != "alias" || !tokens[i+1].is(":") && !tokens[i+1].is("=") {
			continue
		}
		switch start := tokens[i+2]; {
		case start.is("{"):
			for _, e := range entries(i + 2) {
				judge(e.key, e.value)
			}
		case start.is("["):
			for j := i + 3; j < len(tokens) && tokens[j].depth > start.depth; j++ {
				if !tokens[j].is("{") || tokens[j].depth != start.depth+1 {
					continue
				}
				var key string
				var value []jsToken
				for _, e := range entries(j) {
					switch {
					case e.key == "find" && len(e.value) == 1 && e.value[0].kind == jsString:
						key = e.value[0].text
					case e.key == "replacement":
						value = e.value
					}
				}
				judge(key, value)
			}
		}
	}
	return broken
}
