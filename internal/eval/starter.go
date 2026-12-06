package eval

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"automagik.si/lmark/internal/tasks"
)

const (
	starterUnmodifiedFailureReason = "starter scene unmodified (src/main.js matches starter template)"
	maxStarterFileBytes            = 4 << 20 // 4 MiB cap for starter/workspace reads
)

// starterRuntimeFiles are the starter runtime modules loaded by src/main.js plus Vite build config.
// Editing any of these alters active scene execution and defers to full evaluation.
var starterRuntimeFiles = []string{
	"src/main.js",
	"src/realism/contract.js",
	"src/realism/prng.js",
	"src/realism/rail.js",
	"vite.config.js",
}

func isStarterHarness(harness string) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "starter")
}

func normalizeCRLF(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

func readRegularFileInRoot(root *os.Root, relPath string, maxBytes int64) ([]byte, error) {
	fi, err := root.Lstat(relPath)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", relPath)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", relPath, maxBytes, fi.Size())
	}
	f, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi2, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		return nil, fmt.Errorf("file %q changed or is not a regular file", relPath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", relPath, maxBytes)
	}
	return data, nil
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

// checkStarterSceneUnmodified reports whether workDir still contains the untouched starter runtime
// files, uses the default index.html entry, and has not redirected index.html to a different entry
// script, importmap, or executable inline script. Non-ErrNotExist I/O, symlink, non-regular-file,
// and size-limit errors are returned explicitly so callers fail closed.
func checkStarterSceneUnmodified(workDir string, task tasks.Task, entry string) (bool, error) {
	if strings.TrimSpace(task.StarterDir) == "" {
		return false, nil
	}
	if !isDefaultIndexEntry(entry) {
		return false, nil
	}

	starterMain, err := task.ReadStarterFile("src/main.js")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read starter src/main.js: %w", err)
	}

	workRoot, err := os.OpenRoot(workDir)
	if err != nil {
		return false, fmt.Errorf("open workspace root: %w", err)
	}
	defer workRoot.Close()

	workMain, err := readRegularFileInRoot(workRoot, filepath.FromSlash("src/main.js"), maxStarterFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read workspace src/main.js: %w", err)
	}
	if sha256.Sum256(normalizeCRLF(starterMain)) != sha256.Sum256(normalizeCRLF(workMain)) {
		return false, nil
	}

	for _, rel := range starterRuntimeFiles[1:] {
		starterBytes, err := task.ReadStarterFile(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false, fmt.Errorf("read starter %s: %w", rel, err)
		}
		workBytes, err := readRegularFileInRoot(workRoot, filepath.FromSlash(rel), maxStarterFileBytes)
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

	starterIdx, sErr := task.ReadStarterFile("index.html")
	if sErr != nil {
		if !errors.Is(sErr, os.ErrNotExist) {
			return false, fmt.Errorf("read starter index.html: %w", sErr)
		}
		return true, nil
	}
	workIdx, wErr := readRegularFileInRoot(workRoot, "index.html", maxStarterFileBytes)
	if wErr != nil {
		if errors.Is(wErr, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read workspace index.html: %w", wErr)
	}
	normStarterIdx := normalizeCRLF(starterIdx)
	normWorkIdx := normalizeCRLF(workIdx)
	if !bytes.Equal(normWorkIdx, normStarterIdx) {
		if indexRedirectsOrHasInlineScript(string(normWorkIdx)) {
			return false, nil
		}
	}
	return true, nil
}

type parsedScriptTag struct {
	hasSrc   bool
	src      string
	hasType  bool
	typeAttr string
	body     string
}

// indexRedirectsOrHasInlineScript inspects <base href> and <script> tags in htmlDoc using
// ASCII-only case-folding (preserving exact byte offsets across arbitrary UTF-8 content)
// and returns true if any executable <script> redirects away from /src/main.js, contains a
// non-whitespace inline body, or if a non-empty <script type="importmap"> is present.
func indexRedirectsOrHasInlineScript(htmlDoc string) bool {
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

		// Capture first <base href="...">
		if asciiHasPrefixFold(htmlDoc[i:], "<base") {
			after := i + len("<base")
			if after < n && isHTMLTagBoundary(htmlDoc[after]) {
				openEnd := findHTMLTagEnd(htmlDoc, after)
				if openEnd < 0 {
					break
				}
				if !hasBase {
					if href, ok := extractHTMLAttr(htmlDoc[after:openEnd], "href"); ok {
						hasBase = true
						baseHref = strings.TrimSpace(href)
					}
				}
				pos = openEnd + 1
				continue
			}
		}

		// Capture <script ...>...</script>
		if asciiHasPrefixFold(htmlDoc[i:], "<script") {
			after := i + len("<script")
			if after < n && isHTMLTagBoundary(htmlDoc[after]) {
				openEnd := findHTMLTagEnd(htmlDoc, after)
				if openEnd < 0 {
					break
				}
				attrs := htmlDoc[after:openEnd]
				selfClosing := strings.HasSuffix(strings.TrimSpace(attrs), "/")
				srcVal, hasSrc := extractHTMLAttr(attrs, "src")
				typeVal, hasType := extractHTMLAttr(attrs, "type")

				body := ""
				nextPos := openEnd + 1
				if !selfClosing {
					var bodyEnd int
					bodyEnd, nextPos = findScriptCloseEnd(htmlDoc, openEnd+1)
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
			}
		}

		pos = i + 1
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

	for _, sc := range scripts {
		mimeType := normalizeScriptMIMEType(sc.typeAttr, sc.hasType)
		if mimeType == "importmap" {
			if strings.TrimSpace(sc.body) != "" {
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
		} else if strings.TrimSpace(sc.body) != "" {
			return true
		}
	}
	return false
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

func findScriptCloseEnd(s string, from int) (bodyEnd int, nextPos int) {
	i := from
	for i < len(s) {
		idx := asciiIndexFold(s[i:], "</script")
		if idx < 0 {
			return len(s), len(s)
		}
		cand := i + idx
		after := cand + len("</script")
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

// extractHTMLAttr extracts an HTML attribute value (ASCII case-insensitive) from an attribute slice.
func extractHTMLAttr(attrs, name string) (string, bool) {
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
		}
		if asciiEqualFold(attrName, name) {
			if hasVal {
				return val, true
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

func isExecutableScriptMIME(mt string) bool {
	switch mt {
	case "", "module",
		"text/javascript", "application/javascript",
		"text/ecmascript", "application/ecmascript",
		"application/x-javascript", "text/x-javascript",
		"text/javascript1.0", "text/javascript1.1", "text/javascript1.2",
		"text/javascript1.3", "text/javascript1.4", "text/javascript1.5",
		"text/jscript", "text/livescript", "text/x-ecmascript":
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
