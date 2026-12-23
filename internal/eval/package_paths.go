package eval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
	"golang.org/x/net/html"
)

var (
	reModulesPath = regexp.MustCompile(`(?i)node_modules[\\/]+((?:@[\w.-]+[\\/]+)?[\w.-]+)([^?#]*)`)
	reQueryOrHash = regexp.MustCompile(`[?#].*$`)
	reScheme      = regexp.MustCompile(`^(?:[A-Za-z][\w+.-]+:|//)`)

	// Files that Vite does not run as code when a script imports them. Any other ending is JavaScript for it.
	reAsset = regexp.MustCompile(`(?i)\.(?:apng|bmp|png|jpe?g|jfif|pjpeg|pjp|gif|svg|ico|webp|avif|cur|jxl|mp4|webm|ogg|mp3|wav|flac|aac|opus|mov|m4a|vtt|woff2?|eot|ttf|otf|webmanifest|pdf|txt|wasm|json5?|html?|less|s[ac]ss|styl(?:us)?)$`)
	reText  = regexp.MustCompile(`[?&](?:raw|url|inline)\b`)

	excludedFolders = []string{".git", "node_modules", "dist", ".lmark", ".realism-bench"}

	sourceLoaders = map[string]api.Loader{
		".js": api.LoaderJS, ".mjs": api.LoaderJS, ".cjs": api.LoaderJS, ".jsx": api.LoaderJSX,
		".ts": api.LoaderTS, ".mts": api.LoaderTS, ".cts": api.LoaderTS, ".tsx": api.LoaderTSX,
		".css": api.LoaderCSS, ".pcss": api.LoaderCSS, ".postcss": api.LoaderCSS,
	}
)

// The settings files of the scene must not change what the check sees, so esbuild gets its own. With
// verbatimModuleSyntax it keeps imports that only look like types.
const (
	ownTSConfig = `{"compilerOptions":{"verbatimModuleSyntax":true}}`
	noJSXSource = "no-jsx-source" // Vite would take react, and fail without it
)

// scanPackagePaths finds code from npm packages that the import check by name does not see, since the season
// gate. The parser and the resolver of esbuild find every import of every source file, and the file that it leads
// to must belong to the scene. Nothing of the scene runs here, and nothing is written or fetched.
func scanPackagePaths(workDir string, pol Policy, res *AuditResult) {
	root, err := filepath.Abs(workDir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		res.ImportViolations = append(res.ImportViolations, "the folder of the scene cannot be read")
		return
	}
	s := &packageScan{root: root, pol: pol, aliases: map[string]string{}, seen: map[string]bool{}, found: map[string]bool{}, unread: map[string]bool{}, jsxSource: noJSXSource}
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if raw, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		_ = json.Unmarshal(raw, &pkg) // scanDeps reports a broken file
	}
	_, s.hasThree = pkg.Dependencies["three"]
	s.three, _ = filepath.EvalSymlinks(filepath.Join(root, "node_modules", "three"))

	otherPages := s.viteSettings()
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if slices.Contains(excludedFolders, d.Name()) && p != root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := s.rel(p)
		if d.Type()&os.ModeSymlink != 0 {
			s.links = append(s.links, rel)
		}
		if !d.Type().IsRegular() || rel == "serve.mjs" || strings.TrimSuffix(rel, path.Ext(rel)) == "vite.config" {
			return nil
		}
		switch ext := strings.ToLower(path.Ext(rel)); ext {
		case ".cjs", ".cts": // tools of the author; a scene cannot import them, see judge
		case ".html":
			if rel == "index.html" || otherPages { // any other page is a test of the author
				s.readPage(rel)
			}
		default:
			if _, ok := sourceLoaders[ext]; ok {
				s.queue(sourceFile{rel: rel})
			}
		}
		return nil
	})
	for len(s.waiting) > 0 {
		s.resolveImports()
	}

	for _, v := range res.ImportViolations { // found by name already
		delete(s.found, v)
	}
	for v := range s.found {
		res.ImportViolations = append(res.ImportViolations, v)
	}
	slices.Sort(res.ImportViolations[len(res.ImportViolations)-len(s.found):])
	for rel := range s.unread {
		res.Warnings = append(res.Warnings, rel+": the check for paths into node_modules could not read this file")
	}
	slices.Sort(res.Warnings)
}

type packageScan struct {
	root, three string // real folders
	hasThree    bool   // package.json declares it
	pol         Policy
	aliases     map[string]string // to a path from the folder of the scene, which begins with ./, or to a package
	jsxSource   string            // the package that JSX imports by itself
	endings     []string          // that the settings let an import leave out
	links       []string          // every link in the source of the scene

	mu      sync.Mutex // esbuild resolves imports side by side
	waiting []sourceFile
	seen    map[string]bool // files that were in waiting
	found   map[string]bool // violations
	unread  map[string]bool
}

// sourceFile is a file of the scene, or a piece of code that belongs to one.
type sourceFile struct {
	rel     string
	code    string // of a piece
	loader  api.Loader
	address bool // the code is one import of an address from a page or from new URL()
}

func (s *packageScan) rel(p string) string {
	rel, err := filepath.Rel(s.root, p)
	if err != nil {
		return ".."
	}
	return filepath.ToSlash(rel)
}

func (s *packageScan) violation(rel, format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.found[rel+": "+fmt.Sprintf(format, args...)] = true
}

func (s *packageScan) queue(f sourceFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.code == "" && s.seen[f.rel] {
		return
	}
	if f.code == "" {
		s.seen[f.rel] = true
	}
	s.waiting = append(s.waiting, f)
}

// address queues what a page or new URL() names. Its characters can be encoded.
func (s *packageScan) address(rel, to string) {
	to = strings.TrimSpace(to)
	if plain, err := url.PathUnescape(to); err == nil {
		to = plain
	}
	if to == "" || reScheme.MatchString(to) || strings.HasPrefix(to, "#") {
		return
	}
	code, _ := json.Marshal(to)
	s.queue(sourceFile{rel: rel, code: "import " + string(code), loader: api.LoaderJS, address: true})
}

// readPage queues the scripts and styles of an HTML file.
func (s *packageScan) readPage(rel string) {
	raw, err := os.ReadFile(filepath.Join(s.root, rel))
	if err != nil {
		return
	}
	page, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		s.unread[rel] = true
		return
	}
	for n := range page.Descendants() {
		if n.Type != html.ElementNode || n.Data != "script" && n.Data != "link" && n.Data != "style" {
			continue
		}
		loader := api.LoaderCSS
		if n.Data == "script" {
			loader = api.LoaderJS
		}
		for _, a := range n.Attr {
			switch {
			case n.Data == "script" && a.Key == "src", n.Data == "link" && a.Key == "href":
				s.address(rel, a.Val)
			case n.Data == "script" && a.Key == "type" && a.Val != "" && !strings.EqualFold(a.Val, "module") && !strings.Contains(strings.ToLower(a.Val), "javascript"):
				loader = api.LoaderNone // data, such as a shader
			}
		}
		if n.FirstChild != nil && loader != api.LoaderNone {
			s.queue(sourceFile{rel: rel, code: n.FirstChild.Data, loader: loader})
		}
	}
}

// load returns the code of a file in the form that esbuild can read, and finds what esbuild does not follow.
//
// A file that esbuild cannot parse does not fail the scene: Vite could still build it, or not need it. Then the
// report has a warning, and the import check by name stays as it is in the first gate.
func (s *packageScan) load(f sourceFile) (string, api.Loader) {
	code, loaders, unusual := f.code, []api.Loader{f.loader}, false
	if f.code == "" {
		raw, err := os.ReadFile(filepath.Join(s.root, f.rel))
		if err != nil {
			return "", api.LoaderEmpty
		}
		code = string(raw)
		loader, known := sourceLoaders[strings.ToLower(path.Ext(f.rel))]
		if !known {
			loader, unusual = api.LoaderJS, true
		}
		loaders = []api.Loader{loader, api.LoaderJSX, api.LoaderTS, api.LoaderTSX}
	}
	if loaders[0] == api.LoaderCSS {
		return code, api.LoaderCSS // its parser goes on after an error
	}
	for _, loader := range loaders {
		tree, ok := sourceTree(code, loader)
		if !ok {
			continue
		}
		if !f.address {
			s.readAddresses(f.rel, tree)
		}
		return code, loader
	}
	if !unusual { // else it is something else, such as a shader
		s.mu.Lock()
		defer s.mu.Unlock()
		s.unread[f.rel] = true
	}
	return "", api.LoaderEmpty
}

// sourceTree parses JavaScript or TypeScript. esbuild has no public syntax tree. So it first writes the code as
// plain JavaScript, without types, comments and JSX and with constant strings put together, and a second parser
// reads that.
func sourceTree(code string, loader api.Loader) (*js.AST, bool) {
	for _, target := range []api.Target{api.ES2022, api.ES2017} { // the older one, if the second parser lags behind
		plain := api.Transform(code, api.TransformOptions{Loader: loader, Target: target, MinifySyntax: true, Charset: api.CharsetUTF8,
			LegalComments: api.LegalCommentsNone, TsconfigRaw: ownTSConfig, LogLevel: api.LogLevelSilent})
		if len(plain.Errors) > 0 {
			continue
		}
		if tree, err := js.Parse(parse.NewInputBytes(plain.Code), js.Options{}); err == nil {
			return tree, true
		}
	}
	return nil, false
}

// visitor calls itself for every node of a tree.
type visitor func(js.INode)

func (v visitor) Enter(n js.INode) js.IVisitor { v(n); return v }
func (v visitor) Exit(js.INode)                {}

// readAddresses finds import.meta.glob(), new URL(..., import.meta.url), and import() of a template.
func (s *packageScan) readAddresses(rel string, tree *js.AST) {
	js.Walk(visitor(func(n js.INode) {
		switch n := n.(type) {
		case *js.NewExpr:
			if n.X.String() == "URL" && n.Args != nil && len(n.Args.List) > 1 && strings.Contains(n.Args.List[1].Value.String(), "import.meta") {
				if to := staticText(n.Args.List[0].Value, nil); strings.Contains(to, unknownText) {
					s.pattern(rel, "", strings.ReplaceAll(to, unknownText, "*"), true)
				} else {
					s.address(rel, to)
				}
			}
		case *js.CallExpr:
			if len(n.Args.List) == 0 {
				return
			}
			first := n.Args.List[0].Value
			if n.X.String() == "import" {
				if to := staticText(first, nil); strings.Contains(to, unknownText) {
					s.pattern(rel, "", strings.ReplaceAll(to, unknownText, "*"), true)
				}
				return
			}
			dot, ok := n.X.(*js.DotExpr)
			if !ok || !strings.HasPrefix(dot.Y.String(), "glob") || !strings.Contains(dot.X.String(), "import.meta") {
				return
			}
			base, code := "", true
			if len(n.Args.List) > 1 {
				if options, ok := n.Args.List[1].Value.(*js.ObjectExpr); ok {
					for _, p := range options.List {
						switch propertyName(p) {
						case "base":
							base = staticText(p.Value, nil)
						case "query", "as":
							code = false // as text or as an address
						}
					}
				}
			}
			patterns := []js.IExpr{first}
			if list, ok := first.(*js.ArrayExpr); ok {
				patterns = nil
				for _, e := range list.List {
					patterns = append(patterns, e.Value)
				}
			}
			for _, p := range patterns {
				if to := staticText(p, nil); !strings.HasPrefix(to, "!") {
					s.pattern(rel, base, to, code)
				}
			}
		}
	}), tree)
}

// pattern judges the files that a pattern stands for. They can be in a folder that the walk left out, or have an
// ending that is unusual for code.
func (s *packageScan) pattern(rel, base, to string, code bool) {
	if strings.Contains(to, unknownText) || reScheme.MatchString(to) || strings.Trim(to, "*") == "" {
		return
	}
	file := path.Join(path.Dir(rel), base, to)
	if strings.HasPrefix(to, "/") {
		file = path.Clean(to)[1:]
	} else if strings.HasPrefix(base, "/") {
		file = path.Join(base, to)[1:]
	}
	for key, target := range s.aliases {
		if rest, ok := aliased(to, key); ok {
			file = path.Join(target, rest)
		}
	}
	if s.namesModules(rel, file) {
		return
	}
	var expr strings.Builder
	for i := 0; i < len(file); i++ {
		switch c := file[i]; {
		case strings.HasPrefix(file[i:], "**/"):
			expr.WriteString(`(?:.*/)?`)
			i += 2
		case c == '*' && strings.HasPrefix(file[i:], "**"):
			expr.WriteString(`.*`)
			i++
		case c == '*':
			expr.WriteString(`[^/]*`)
		case c == '?':
			expr.WriteString(`[^/]`)
		case c == '{':
			expr.WriteString(`(?:`)
		case c == '}':
			expr.WriteString(`)`)
		case c == ',':
			expr.WriteString(`|`)
		case c == '[', c == ']', c == '(', c == ')', c == '|', c == '!':
			expr.WriteString(`.*`) // rare; more than it finds
		default:
			expr.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	matches, err := regexp.Compile(`^(?:` + expr.String() + `)$`)
	if err != nil {
		return
	}
	_ = filepath.WalkDir(s.root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		found := s.rel(p)
		if _, source := sourceLoaders[strings.ToLower(path.Ext(found))]; d.Type().IsRegular() && matches.MatchString(found) && (source || code && !reAsset.MatchString(found)) {
			s.queue(sourceFile{rel: found})
		}
		return nil
	})
	for _, link := range s.links {
		target, err := filepath.EvalSymlinks(filepath.Join(s.root, link))
		if err != nil || s.inside(target) {
			continue
		}
		_ = filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
			below, _ := filepath.Rel(target, p)
			if err == nil && !d.IsDir() && matches.MatchString(path.Join(link, filepath.ToSlash(below))) {
				s.leaves(rel, to, target)
				return filepath.SkipAll
			}
			return nil
		})
	}
}

// inside says whether a real path belongs to the source of the scene.
func (s *packageScan) inside(real string) bool {
	rel, err := filepath.Rel(s.root, real)
	return err == nil && filepath.IsLocal(rel) && !slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(folder string) bool {
		return strings.EqualFold(folder, "node_modules")
	})
}

// namesModules finds a path that itself goes into node_modules.
func (s *packageScan) namesModules(rel, to string) bool {
	folders := strings.FieldsFunc(strings.ToLower(to), func(r rune) bool { return r == '/' || r == '\\' })
	if !slices.Contains(folders, "node_modules") {
		return false
	}
	name := to
	if m := reModulesPath.FindStringSubmatch(to); m != nil {
		name = m[1]
	}
	s.violation(rel, "path into node_modules (%s): import packages by their name", name)
	return true
}

// leaves reports an import that ends at a file of somebody else. The message has no path outside of the scene.
func (s *packageScan) leaves(rel, to, real string) {
	where := "a file outside of the scene"
	if all := reModulesPath.FindAllStringSubmatch(filepath.ToSlash(real), -1); len(all) > 0 {
		where = "node_modules (" + all[len(all)-1][1] + ")"
	}
	s.violation(rel, "import of %q leads to %s, through a link or a setting", to, where)
}

// resolveImports lets esbuild find the imports of the waiting files, and where they lead. It bundles nothing,
// because every import ends there. Files of the scene that the walk left out join the queue.
func (s *packageScan) resolveImports() {
	files := s.waiting
	s.waiting = nil
	entries := make([]string, len(files))
	for i := range files {
		entries[i] = "scene:" + strconv.Itoa(i)
	}
	const asked = "asked by the check"
	find := func(build api.PluginBuild) {
		build.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			if a.PluginData == asked {
				return api.OnResolveResult{}, nil
			}
			if strings.HasPrefix(a.Path, noJSXSource) {
				return api.OnResolveResult{Path: a.Path, External: true}, nil
			}
			if a.Kind == api.ResolveEntryPoint {
				return api.OnResolveResult{Path: strings.TrimPrefix(a.Path, "scene:"), Namespace: "scene"}, nil
			}
			if i, err := strconv.Atoi(a.Importer); err == nil && a.Kind != api.ResolveJSRequireResolve {
				f := files[i]
				s.judge(f, a.Path, a.Kind, func(to, dir string) (string, bool) {
					// The name of the file tells esbuild whether it is TypeScript.
					r := build.Resolve(to, api.ResolveOptions{Importer: filepath.Join(s.root, f.rel), ResolveDir: dir, Kind: a.Kind, PluginData: asked})
					return r.Path, len(r.Errors) == 0 && !r.External && r.Namespace == "file"
				})
			}
			return api.OnResolveResult{Path: a.Path, External: true}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: "scene"}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			i, err := strconv.Atoi(a.Path)
			if err != nil {
				return api.OnLoadResult{}, err
			}
			code, loader := s.load(files[i])
			return api.OnLoadResult{Contents: &code, Loader: loader, ResolveDir: filepath.Dir(filepath.Join(s.root, files[i].rel))}, nil
		})
	}
	// Its errors do not matter: judge has seen every import, and load every file that cannot be read.
	api.Build(api.BuildOptions{
		EntryPoints: entries, Bundle: true, Write: false, Outdir: filepath.Join(s.root, "dist"), AbsWorkingDir: s.root,
		Format: api.FormatESModule, Platform: api.PlatformBrowser, Target: api.ESNext, TsconfigRaw: ownTSConfig, LogLevel: api.LogLevelSilent,
		ResolveExtensions: append(slices.Clone(s.endings), ".mjs", ".js", ".mts", ".ts", ".jsx", ".tsx", ".json"), // as in Vite
		JSX:               api.JSXAutomatic, JSXImportSource: s.jsxSource,
		Plugins: []api.Plugin{{Name: "imports", Setup: find}},
	})
}

// judge decides about one import. resolve gives the real path of the file that it leads to from a folder.
func (s *packageScan) judge(f sourceFile, spec string, kind api.ResolveKind, resolve func(to, dir string) (string, bool)) {
	to := reQueryOrHash.ReplaceAllString(spec, "")
	style := kind == api.ResolveCSSImportRule || kind == api.ResolveCSSURLToken || kind == api.ResolveCSSComposesFrom
	switch {
	case to == "" || (style || f.address) && reScheme.MatchString(to):
		return
	case s.namesModules(f.rel, to):
		return
	}
	isPath := strings.HasPrefix(to, ".") || strings.HasPrefix(to, "/")
	if !isPath && !style && !f.address {
		if broken := packageRule(to, s.pol); broken != "" {
			s.violation(f.rel, "%s", broken)
			return
		}
		if !s.hasThree {
			s.violation(f.rel, "import of three, which package.json does not list in dependencies")
			return
		}
		// A setting in package.json can lead the name of three to another package.
		if real, ok := resolve(to, s.root); ok && s.three != "" && !s.inside(real) {
			if rel, err := filepath.Rel(s.three, real); err != nil || !filepath.IsLocal(rel) {
				s.leaves(f.rel, spec, real)
			}
		}
		return
	}

	dir := filepath.Dir(filepath.Join(s.root, f.rel))
	type place struct{ to, dir string }
	places := []place{{to, dir}}
	if strings.HasPrefix(to, "/") {
		places = []place{{"." + to, s.root}, {to, dir}} // the folder of the scene comes first
	} else if !isPath {
		places = []place{{"./" + to, dir}, {to, dir}}
	}
	for key, target := range s.aliases {
		if rest, ok := aliased(to, key); ok {
			next := path.Join(target, rest)
			if strings.HasPrefix(target, "./") {
				next = "./" + next
			}
			places = slices.Insert(places, 0, place{next, s.root})
		}
	}
	if ext := path.Ext(to); ext == ".js" || ext == ".mjs" || ext == ".jsx" { // the source of it can be TypeScript
		for _, ts := range []string{".ts", ".mts", ".tsx"} {
			places = append(places, place{strings.TrimSuffix(places[0].to, ext) + ts, places[0].dir})
		}
	}
	for _, p := range places {
		real, ok := resolve(p.to, p.dir)
		if !ok {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(real); err == nil {
			real = resolved
		}
		ext := strings.ToLower(filepath.Ext(real))
		_, code := sourceLoaders[ext]
		switch {
		case !s.inside(real):
			s.leaves(f.rel, spec, real)
		case ext == ".cjs" || ext == ".cts":
			s.violation(f.rel, "import of a CommonJS file (%s)", to)
		case code, !style && !reAsset.MatchString(real) && !reText.MatchString(spec):
			s.queue(sourceFile{rel: s.rel(real)})
		}
		return
	}
	// No such file: a plugin or a rule of Vite makes it, or the build fails.
	if ext := path.Ext(to); ext == ".cjs" || ext == ".cts" {
		s.violation(f.rel, "import of a CommonJS file (%s)", to)
	}
}

// aliased says whether an alias stands for the beginning of a path, and gives the rest of it.
func aliased(to, key string) (string, bool) {
	rest, ok := strings.CutPrefix(to, key)
	return rest, ok && (rest == "" || rest[0] == '/' || strings.HasSuffix(key, "/"))
}
