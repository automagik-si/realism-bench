package eval

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/tdewolff/parse/v2/js"
)

// viteSettings reads the settings of Vite that decide where an import leads, without running them. It also says
// whether they can name other pages than index.html.
func (s *packageScan) viteSettings() (otherPages bool) {
	s.readTSConfig(false)
	files, _ := filepath.Glob(filepath.Join(s.root, "vite.config.*"))
	for _, file := range files {
		rel := s.rel(file)
		if _, ok := sourceLoaders[path.Ext(rel)]; !ok || strings.TrimSuffix(rel, path.Ext(rel)) != "vite.config" {
			continue // such as a backup
		}
		if raw, err := os.ReadFile(file); err == nil {
			otherPages = otherPages || strings.Contains(string(raw), "htm")
		}
		// With the files of the scene that it imports.
		all := api.Build(api.BuildOptions{
			EntryPoints: []string{file}, Bundle: true, Write: false, Outdir: filepath.Join(s.root, "dist"), AbsWorkingDir: s.root,
			Format: api.FormatESModule, Platform: api.PlatformNode, Packages: api.PackagesExternal, MinifySyntax: true,
			TsconfigRaw: ownTSConfig, LogLevel: api.LogLevelSilent,
		})
		if len(all.OutputFiles) == 0 {
			s.unread[rel] = true
			continue
		}
		tree, ok := sourceTree(string(all.OutputFiles[0].Contents), api.LoaderJS)
		if !ok {
			s.unread[rel] = true
			continue
		}
		otherPages = s.readSettings(rel, tree) || otherPages
	}
	return otherPages
}

func (s *packageScan) readSettings(rel string, tree *js.AST) (otherRoot bool) {
	values := map[string]js.IExpr{} // of the variables
	js.Walk(visitor(func(n js.INode) {
		if v, ok := n.(*js.VarDecl); ok {
			for _, b := range v.List {
				if name, ok := b.Binding.(*js.Var); ok && b.Default != nil {
					values[name.String()] = b.Default
				}
			}
		}
	}), tree)
	js.Walk(visitor(func(n js.INode) {
		switch n := n.(type) {
		case *js.ObjectExpr:
			for _, p := range n.List {
				switch name := propertyName(p); {
				case name == "alias":
					s.readAliasList(rel, p.Value, values)
				case name == "tsconfigPaths" && p.Value.String() != "!1" && p.Value.String() != "false":
					s.readTSConfig(true)
				case name == "root":
					otherRoot = true
				case name == "input" || name == "entry":
					for _, to := range textsOf(p.Value, values) {
						s.address(rel, strings.TrimPrefix(to, unknownText+"/"))
					}
				case name == "extensions":
					for _, ending := range textsOf(p.Value, values) {
						if strings.HasPrefix(ending, ".") {
							s.endings = append(s.endings, ending)
						}
					}
				case name == "jsxImportSource" || name == "importSource":
					if source := staticText(p.Value, values); !strings.Contains(source, unknownText) {
						s.jsxSource = source
					}
				case name == "jsxInject": // code for every JSX file
					if code := staticText(p.Value, values); !strings.Contains(code, unknownText) {
						s.queue(sourceFile{rel: rel, code: code, loader: api.LoaderJS})
					}
				}
			}
		case *js.BinaryExpr:
			if dot, ok := n.X.(*js.DotExpr); ok && n.Op == js.EqToken && dot.Y.String() == "alias" {
				s.readAliasList(rel, n.Y, values)
			}
		}
	}), tree)
	return otherRoot
}

// textsOf gives the known texts in a value, a list or an object.
func textsOf(e js.IExpr, values map[string]js.IExpr) (all []string) {
	switch list := valueOf(e, values).(type) {
	case *js.ObjectExpr:
		for _, p := range list.List {
			all = append(all, textsOf(p.Value, values)...)
		}
	case *js.ArrayExpr:
		for _, e := range list.List {
			if e.Value != nil {
				all = append(all, textsOf(e.Value, values)...)
			}
		}
	default:
		if text := staticText(e, values); !strings.Contains(strings.TrimPrefix(text, unknownText+"/"), unknownText) {
			all = append(all, text)
		}
	}
	return all
}

// readAliasList reads { find: replacement } or [{ find, replacement }].
func (s *packageScan) readAliasList(rel string, list js.IExpr, values map[string]js.IExpr) {
	switch list := valueOf(list, values).(type) {
	case *js.ObjectExpr:
		for _, p := range list.List {
			if p.Spread {
				s.readAliasList(rel, p.Value, values)
				continue
			}
			s.judgeAlias(rel, propertyName(p), staticText(p.Value, values))
		}
	case *js.ArrayExpr:
		for _, e := range list.List {
			if e.Spread {
				s.readAliasList(rel, e.Value, values)
				continue
			}
			entry, ok := valueOf(e.Value, values).(*js.ObjectExpr)
			if !ok {
				continue
			}
			find, replacement := "", unknownText
			for _, p := range entry.List {
				switch propertyName(p) {
				case "find":
					if to := staticText(p.Value, values); !strings.Contains(to, unknownText) {
						find = to
					}
				case "replacement":
					replacement = staticText(p.Value, values)
				}
			}
			s.judgeAlias(rel, find, replacement)
		}
	}
}

// readTSConfig reads the package for JSX in tsconfig.json, or its paths, which Vite uses only if its settings
// say so.
func (s *packageScan) readTSConfig(paths bool) {
	const rel = "tsconfig.json"
	raw, err := os.ReadFile(filepath.Join(s.root, rel))
	if err != nil {
		return
	}
	tree, ok := sourceTree("export default "+string(raw), api.LoaderJS) // it can have comments
	if !ok {
		s.unread[rel] = true
		return
	}
	js.Walk(visitor(func(n js.INode) {
		object, ok := n.(*js.ObjectExpr)
		if !ok {
			return
		}
		for _, p := range object.List {
			if source := staticText(p.Value, nil); !paths && propertyName(p) == "jsxImportSource" && source != unknownText {
				s.jsxSource = source
			}
			list, ok := p.Value.(*js.ObjectExpr)
			if !ok || !paths || propertyName(p) != "paths" {
				continue
			}
			for _, p := range list.List {
				targets, ok := p.Value.(*js.ArrayExpr)
				if !ok {
					continue
				}
				for _, to := range targets.List {
					to := strings.TrimSuffix(staticText(to.Value, nil), "/*")
					if !strings.HasPrefix(to, ".") && !strings.HasPrefix(to, "/") {
						to = "./" + to
					}
					s.judgeAlias(rel, strings.TrimSuffix(propertyName(p), "/*"), to)
				}
			}
		}
	}), tree)
}

// judgeAlias judges what stands for a name or a path. find is empty if it is a pattern.
func (s *packageScan) judgeAlias(rel, find, replacement string) {
	isPath := func(name string) bool { return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") }
	// path.resolve(__dirname, 'src') begins with something unknown, which stands for the folder of the scene.
	replacement, folder := strings.CutPrefix(replacement, unknownText+"/")
	fromRoot := len(replacement) > 0 && !strings.HasPrefix(replacement, unknownText)
	if find != "" && !isPath(find) && find != "three" && !strings.HasPrefix(find, "three/") {
		// Imports in scripts are judged by this name. Only a style, a pattern or an address gets further with it.
		if fromRoot && !strings.Contains(replacement, unknownText) {
			if folder || isPath(replacement) {
				replacement = "./" + path.Join(".", replacement)
			}
			s.aliases[find] = replacement
		}
		return
	}
	name := replacement
	if m := reModulesPath.FindStringSubmatch(replacement); m != nil {
		if m[1] != "three" {
			s.violation(rel, "alias to a path into node_modules (%s)", m[1])
			return
		}
		name = m[1] + strings.ReplaceAll(m[2], `\`, "/")
	} else if !fromRoot || strings.Contains(replacement, unknownText) {
		return // put together while Vite runs
	} else if file := filepath.Join(s.root, replacement); isPath(replacement) || !strings.HasPrefix(replacement, "three") && exists(file) {
		if real, err := filepath.EvalSymlinks(file); err == nil && !s.inside(real) {
			s.leaves(rel, replacement, real)
		} else if find != "" {
			s.aliases[find] = "./" + path.Join(".", replacement)
		}
		return
	}

	addon := func(name string) string {
		return strings.TrimSuffix(strings.Replace(name, "three/examples/jsm", "three/addons", 1), "/")
	}
	name = addon(name)
	if name == addon(find) || strings.HasPrefix(name, "three/build/") || strings.HasPrefix(name, "three/src/") {
		return
	}
	if rule := packageRule(name, s.pol); rule != "" && packageRule(name+"/", s.pol) != "" {
		s.violation(rel, "alias to a %s", rule)
	}
}

func exists(file string) bool {
	_, err := os.Lstat(file)
	return err == nil
}

// unknownText stands for a part of a text that only the running program knows.
const unknownText = "\x00"

func propertyName(p js.Property) string {
	if p.Name == nil {
		if v, ok := p.Value.(*js.Var); ok && !p.Spread {
			return v.String() // { alias }
		}
		return ""
	}
	if p.Name.IsComputed() {
		return strings.ReplaceAll(staticText(p.Name.Computed, nil), unknownText, "")
	}
	return literalText(p.Name.Literal)
}

func literalText(l js.LiteralExpr) string {
	if l.TokenType != js.StringToken {
		return string(l.Data)
	}
	// esbuild has decoded every escape that it does not need itself.
	var text strings.Builder
	for i := 1; i < len(l.Data)-1; i++ {
		if l.Data[i] == '\\' {
			i++
		}
		text.WriteByte(l.Data[i])
	}
	return text.String()
}

// valueOf looks up a variable.
func valueOf(e js.IExpr, values map[string]js.IExpr) js.IExpr {
	for range 8 {
		switch at := e.(type) {
		case *js.GroupExpr:
			e = at.X
		case *js.Var:
			if values[at.String()] == nil {
				return e
			}
			e = values[at.String()]
		default:
			return e
		}
	}
	return e
}

// staticText is the text that an expression stands for, with unknownText for each part that is not known.
func staticText(e js.IExpr, values map[string]js.IExpr) string {
	switch e := valueOf(e, values).(type) {
	case *js.LiteralExpr:
		if e.TokenType == js.StringToken {
			return literalText(*e)
		}
	case *js.TemplateExpr:
		if e.Tag != nil {
			return unknownText
		}
		var text strings.Builder
		for _, part := range e.List {
			text.WriteString(strings.TrimSuffix(strings.TrimLeft(string(part.Value), "`}"), "${"))
			text.WriteString(staticText(part.Expr, values))
		}
		text.WriteString(strings.Trim(string(e.Tail), "`}"))
		return text.String()
	case *js.BinaryExpr:
		if e.Op == js.AddToken {
			return staticText(e.X, values) + staticText(e.Y, values)
		}
	case *js.DotExpr: // new URL(...).pathname
		if _, ok := e.X.(*js.NewExpr); ok {
			return staticText(e.X, values)
		}
	case *js.NewExpr:
		if e.X.String() == "URL" && e.Args != nil && len(e.Args.List) > 0 {
			return staticText(e.Args.List[0].Value, values)
		}
	case *js.CallExpr:
		name := e.X.String()
		if dot, ok := e.X.(*js.DotExpr); ok {
			name = dot.Y.String()
			if owner := dot.X.String(); name == "resolve" && len(e.Args.List) > 0 && (strings.HasSuffix(owner, "require") || strings.Contains(owner, "import.meta")) {
				return staticText(e.Args.List[0].Value, values)
			}
		}
		if name == "fileURLToPath" && len(e.Args.List) == 1 {
			return staticText(e.Args.List[0].Value, values)
		}
		if strings.HasPrefix(name, "resolve") || strings.HasPrefix(name, "join") || name == "normalizePath" { // of node:path
			var parts []string
			for _, a := range e.Args.List {
				parts = append(parts, staticText(a.Value, values))
			}
			if all := strings.Join(parts, "/"); strings.HasPrefix(all, unknownText) || strings.HasPrefix(all, ".") {
				return all
			} else {
				return "./" + all
			}
		}
	}
	return unknownText
}
