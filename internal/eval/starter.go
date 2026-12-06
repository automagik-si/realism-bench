package eval

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"path"
	"strings"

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

// checkStarterSceneUnmodified reports whether workDir still contains the untouched starter
// template files, has no workspace lmark.json override, uses the default index.html entry, and
// has not made non-inert changes to index.html. Non-ErrNotExist I/O, symlink, FIFO/non-regular,
// and size-limit errors are returned explicitly so callers fail closed.
func checkStarterSceneUnmodified(workDir string, task tasks.Task, entry string) (bool, error) {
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

	// If the workspace introduced lmark.json when the starter template does not contain one,
	// it may override build/serve/entry config — defer to normal evaluation.
	if !hasStarterFile["lmark.json"] {
		if _, err := tasks.ReadBoundedRegularFileInDir(workDir, "lmark.json", maxStarterFileBytes); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("read workspace lmark.json: %w", err)
		}
	}

	for _, rel := range starterFiles {
		if rel == "index.html" {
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
		workBytes, err := tasks.ReadBoundedRegularFileInDir(workDir, rel, maxStarterFileBytes)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("read workspace %s: %w", rel, err)
		}
		if sha256.Sum256(normalizeCRLF(starterBytes)) != sha256.Sum256(normalizeCRLF(workBytes)) {
			return false, nil
		}
	}

	if !hasStarterFile["index.html"] {
		return true, nil
	}
	starterIdx, sErr := task.ReadStarterFile("index.html")
	if sErr != nil {
		if !errors.Is(sErr, os.ErrNotExist) {
			return false, fmt.Errorf("read starter index.html: %w", sErr)
		}
		return true, nil
	}
	workIdx, wErr := tasks.ReadBoundedRegularFileInDir(workDir, "index.html", maxStarterFileBytes)
	if wErr != nil {
		if errors.Is(wErr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read workspace index.html: %w", wErr)
	}
	normStarterIdx := normalizeCRLF(starterIdx)
	normWorkIdx := normalizeCRLF(workIdx)
	if !bytes.Equal(normWorkIdx, normStarterIdx) {
		if indexHasNonInertChange(string(normWorkIdx)) {
			return false, nil
		}
	}
	return true, nil
}

type parsedHTMLAttr struct {
	nameLower string
	val       string
	hasVal    bool
}

type parsedScriptTag struct {
	hasSrc   bool
	src      string
	hasType  bool
	typeAttr string
	body     string
}

// indexHasNonInertChange inspects a modified index.html using ASCII-only case-folding
// (preserving exact byte offsets across arbitrary UTF-8 content) and HTML entity decoding
// on all attribute values. It returns true if the document introduces any inline on* event
// handler, active/embedded structural element (iframe, object, embed, applet, frame, frameset,
// svg, meta refresh, link stylesheet/preload/modulepreload), non-starter executable script,
// non-empty inline executable script or importmap, or removes the starter /src/main.js script.
func indexHasNonInertChange(htmlDoc string) bool {
	var (
		hasBase  bool
		baseHref string
		scripts  []parsedScriptTag
	)

	pos := 0
	n := len(htmlDoc)
	for pos < n {
		relLT := strings.IndexByte(htmlDoc[pos:], '<')
		if relLT < 0 {
			break
		}
		i := pos + relLT

		// Skip HTML comments <!-- ... -->
		if strings.HasPrefix(htmlDoc[i:], "<!--") {
			if end := strings.Index(htmlDoc[i+4:], "-->"); end >= 0 {
				pos = i + 4 + end + 3
				continue
			}
			break
		}

		if i+1 >= n {
			break
		}
		next := htmlDoc[i+1]
		if !isASCIIAlpha(next) {
			pos = i + 1
			continue
		}

		nameEnd := i + 1
		for nameEnd < n && !isHTMLTagBoundary(htmlDoc[nameEnd]) {
			nameEnd++
		}
		if nameEnd >= n {
			break
		}
		tagLower := asciiLowerString(htmlDoc[i+1 : nameEnd])
		openEnd := findHTMLTagEnd(htmlDoc, nameEnd)
		if openEnd < 0 {
			return true
		}

		attrsSlice := htmlDoc[nameEnd:openEnd]
		attrs := parseHTMLAttrs(attrsSlice)

		for _, a := range attrs {
			if strings.HasPrefix(a.nameLower, "on") {
				return true
			}
		}

		switch tagLower {
		case "iframe", "object", "embed", "applet", "frame", "frameset", "svg":
			return true

		case "meta":
			if httpEquiv, ok := findParsedAttr(attrs, "http-equiv"); ok {
				if asciiEqualFold(strings.TrimSpace(httpEquiv), "refresh") {
					return true
				}
			}

		case "link":
			if relVal, ok := findParsedAttr(attrs, "rel"); ok {
				for _, tok := range strings.Fields(asciiLowerString(relVal)) {
					if tok == "stylesheet" || tok == "modulepreload" || tok == "preload" {
						return true
					}
				}
			}

		case "base":
			if !hasBase {
				if href, ok := findParsedAttr(attrs, "href"); ok {
					hasBase = true
					baseHref = strings.TrimSpace(href)
				}
			}

		case "script":
			selfClosing := strings.HasSuffix(strings.TrimSpace(attrsSlice), "/")
			srcVal, hasSrc := findParsedAttr(attrs, "src")
			typeVal, hasType := findParsedAttr(attrs, "type")

			body := ""
			nextPos := openEnd + 1
			if !selfClosing {
				var bodyEnd int
				bodyEnd, nextPos = findRawTextCloseEnd(htmlDoc, openEnd+1, "script")
				body = htmlDoc[openEnd+1 : bodyEnd]
			}
			scripts = append(scripts, parsedScriptTag{
				hasSrc:   hasSrc,
				src:      srcVal,
				hasType:  hasType,
				typeAttr: typeVal,
				body:     body,
			})
			pos = nextPos
			continue

		case "style", "textarea", "title":
			_, nextPos := findRawTextCloseEnd(htmlDoc, openEnd+1, tagLower)
			pos = nextPos
			continue
		}

		pos = openEnd + 1
	}

	baseURL := &url.URL{Path: "/"}
	invalidBase := false
	if hasBase && baseHref != "" {
		if parsed, err := url.Parse(baseHref); err != nil {
			invalidBase = true
		} else {
			baseURL = baseURL.ResolveReference(parsed)
		}
	}

	sawStarterMain := false
	for _, sc := range scripts {
		mimeType := normalizeScriptMIMEType(sc.typeAttr, sc.hasType)
		if mimeType == "importmap" {
			if strings.TrimSpace(sc.body) != "" || sc.hasSrc {
				return true
			}
			continue
		}
		if !isExecutableScriptMIME(mimeType) {
			continue
		}
		if sc.hasSrc {
			if invalidBase || !isStarterMainScriptSrc(sc.src, baseURL) {
				return true
			}
			sawStarterMain = true
		} else if strings.TrimSpace(sc.body) != "" {
			return true
		}
	}
	return !sawStarterMain
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func asciiLowerString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		b.WriteByte(asciiLowerByte(s[i]))
	}
	return b.String()
}

func asciiHasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if asciiLowerByte(s[i]) != asciiLowerByte(prefix[i]) {
			return false
		}
	}
	return true
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if asciiLowerByte(a[i]) != asciiLowerByte(b[i]) {
			return false
		}
	}
	return true
}

func asciiIndexFold(s, sub string) int {
	if len(sub) == 0 {
		return 0
	}
	if len(sub) > len(s) {
		return -1
	}
	first := asciiLowerByte(sub[0])
	limit := len(s) - len(sub)
	for i := 0; i <= limit; i++ {
		if asciiLowerByte(s[i]) == first && asciiHasPrefixFold(s[i:], sub) {
			return i
		}
	}
	return -1
}

func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isHTMLTagBoundary(c byte) bool {
	return c == '>' || c == '/' || isHTMLSpace(c)
}

func findRawTextCloseEnd(s string, from int, tagLower string) (bodyEnd int, nextPos int) {
	closeTag := "</" + tagLower
	i := from
	for i < len(s) {
		idx := asciiIndexFold(s[i:], closeTag)
		if idx < 0 {
			return len(s), len(s)
		}
		cand := i + idx
		after := cand + len(closeTag)
		if after == len(s) {
			return cand, len(s)
		}
		if isHTMLTagBoundary(s[after]) {
			if gt := strings.IndexByte(s[after:], '>'); gt >= 0 {
				return cand, after + gt + 1
			}
			return cand, len(s)
		}
		i = after
	}
	return len(s), len(s)
}

func findHTMLTagEnd(s string, from int) int {
	var quote byte
	for i := from; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

// parseHTMLAttrs parses all HTML attributes from an attribute slice, lowercasing attribute names
// with ASCII-only folding and decoding every attribute value via html.UnescapeString.
func parseHTMLAttrs(attrs string) []parsedHTMLAttr {
	var out []parsedHTMLAttr
	i := 0
	n := len(attrs)
	for i < n {
		for i < n && (isHTMLSpace(attrs[i]) || attrs[i] == '/') {
			i++
		}
		if i >= n {
			break
		}
		nameStart := i
		for i < n && attrs[i] != '=' && !isHTMLSpace(attrs[i]) && attrs[i] != '/' {
			i++
		}
		attrName := attrs[nameStart:i]
		for i < n && isHTMLSpace(attrs[i]) {
			i++
		}
		var val string
		hasVal := false
		if i < n && attrs[i] == '=' {
			hasVal = true
			i++
			for i < n && isHTMLSpace(attrs[i]) {
				i++
			}
			if i < n && (attrs[i] == '"' || attrs[i] == '\'') {
				q := attrs[i]
				i++
				valStart := i
				for i < n && attrs[i] != q {
					i++
				}
				val = attrs[valStart:i]
				if i < n {
					i++
				}
			} else {
				valStart := i
				for i < n && !isHTMLSpace(attrs[i]) {
					i++
				}
				val = attrs[valStart:i]
			}
			val = html.UnescapeString(val)
		}
		if attrName != "" {
			out = append(out, parsedHTMLAttr{
				nameLower: asciiLowerString(attrName),
				val:       val,
				hasVal:    hasVal,
			})
		}
	}
	return out
}

func findParsedAttr(attrs []parsedHTMLAttr, nameLower string) (string, bool) {
	for _, a := range attrs {
		if a.nameLower == nameLower {
			if a.hasVal {
				return a.val, true
			}
			return "", true
		}
	}
	return "", false
}

func normalizeScriptMIMEType(rawType string, hasType bool) string {
	if !hasType {
		return ""
	}
	s := rawType
	if semi := strings.IndexByte(s, ';'); semi >= 0 {
		s = s[:semi]
	}
	return asciiLowerString(strings.TrimSpace(s))
}

// isExecutableScriptMIME matches all 16 WHATWG JavaScript MIME types
// (https://mimesniff.spec.whatwg.org/#javascript-mime-type) plus omitted/empty and "module".
func isExecutableScriptMIME(mt string) bool {
	switch mt {
	case "", "module",
		"application/ecmascript",
		"application/javascript",
		"application/x-ecmascript",
		"application/x-javascript",
		"text/ecmascript",
		"text/javascript",
		"text/javascript1.0",
		"text/javascript1.1",
		"text/javascript1.2",
		"text/javascript1.3",
		"text/javascript1.4",
		"text/javascript1.5",
		"text/jscript",
		"text/livescript",
		"text/x-ecmascript",
		"text/x-javascript":
		return true
	default:
		return false
	}
}

func isStarterMainScriptSrc(src string, baseURL *url.URL) bool {
	s := strings.TrimSpace(src)
	if s == "" || strings.ContainsRune(s, '\\') {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return false
	}
	if baseURL == nil {
		baseURL = &url.URL{Path: "/"}
	}
	resolved := baseURL.ResolveReference(u)
	if resolved.Scheme != "" || resolved.Host != "" || resolved.Opaque != "" {
		return false
	}
	return path.Clean(resolved.Path) == "/src/main.js"
}
