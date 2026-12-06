package eval

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"automagik.si/lmark/internal/tasks"
)

const starterUnmodifiedFailureReason = "starter scene unmodified (src/main.js matches starter template)"

var htmlCommentPattern = regexp.MustCompile(`(?s)<!--.*?-->`)

func isStarterHarness(harness string) bool {
	return strings.EqualFold(strings.TrimSpace(harness), "starter")
}

func normalizeCRLF(b []byte) []byte {
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

// isStarterSceneUnmodified reports whether workDir still contains the untouched starter src/main.js
// and has not redirected index.html to a different entry script or inline script.
func isStarterSceneUnmodified(workDir string, task tasks.Task) bool {
	starterMain, err := task.ReadStarterFile("src/main.js")
	if err != nil {
		return false
	}
	workMain, err := os.ReadFile(filepath.Join(workDir, "src", "main.js"))
	if err != nil {
		return false
	}
	if sha256.Sum256(normalizeCRLF(starterMain)) != sha256.Sum256(normalizeCRLF(workMain)) {
		return false
	}

	starterIdx, sErr := task.ReadStarterFile("index.html")
	workIdx, wErr := os.ReadFile(filepath.Join(workDir, "index.html"))
	if sErr == nil && wErr == nil {
		normStarterIdx := normalizeCRLF(starterIdx)
		normWorkIdx := normalizeCRLF(workIdx)
		if !bytes.Equal(normWorkIdx, normStarterIdx) {
			if indexRedirectsOrHasInlineScript(string(normWorkIdx)) {
				return false
			}
		}
	}
	return true
}

// indexRedirectsOrHasInlineScript inspects all <script> tags in htmlDoc (case-insensitive)
// and returns true if any <script> has a src that does not resolve to src/main.js OR has a
// non-whitespace inline script body (when no src attribute is present).
func indexRedirectsOrHasInlineScript(htmlDoc string) bool {
	cleaned := htmlCommentPattern.ReplaceAllString(htmlDoc, "")
	lower := strings.ToLower(cleaned)
	pos := 0
	for pos < len(lower) {
		idx := strings.Index(lower[pos:], "<script")
		if idx < 0 {
			break
		}
		start := pos + idx
		afterTag := start + len("<script")
		if afterTag >= len(cleaned) {
			break
		}
		nextCh := cleaned[afterTag]
		if nextCh != '>' && nextCh != '/' && nextCh != ' ' && nextCh != '\t' && nextCh != '\n' && nextCh != '\r' && nextCh != '\f' {
			pos = afterTag
			continue
		}

		openEnd := findHTMLTagEnd(cleaned, afterTag)
		if openEnd < 0 {
			break
		}
		attrs := cleaned[afterTag:openEnd]
		selfClosing := strings.HasSuffix(strings.TrimSpace(attrs), "/")
		srcVal, hasSrc := extractHTMLAttr(attrs, "src")

		bodyEnd := openEnd + 1
		body := ""
		if !selfClosing {
			closeIdx := strings.Index(lower[openEnd+1:], "</script")
			if closeIdx >= 0 {
				body = cleaned[openEnd+1 : openEnd+1+closeIdx]
				closeTagEnd := strings.IndexByte(lower[openEnd+1+closeIdx:], '>')
				if closeTagEnd >= 0 {
					bodyEnd = openEnd + 1 + closeIdx + closeTagEnd + 1
				} else {
					bodyEnd = openEnd + 1 + closeIdx + len("</script")
				}
			} else {
				body = cleaned[openEnd+1:]
				bodyEnd = len(cleaned)
			}
		}

		if hasSrc {
			if !isStarterMainScriptSrc(srcVal) {
				return true
			}
		} else if strings.TrimSpace(body) != "" {
			return true
		}

		pos = bodyEnd
	}
	return false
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

// extractHTMLAttr extracts an HTML attribute value (case-insensitive) from an attribute slice.
func extractHTMLAttr(attrs, name string) (string, bool) {
	target := strings.ToLower(name)
	i := 0
	n := len(attrs)
	for i < n {
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r' || attrs[i] == '\f' || attrs[i] == '/') {
			i++
		}
		if i >= n {
			break
		}
		nameStart := i
		for i < n && attrs[i] != '=' && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' && attrs[i] != '\f' && attrs[i] != '/' {
			i++
		}
		attrName := strings.ToLower(attrs[nameStart:i])
		for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r' || attrs[i] == '\f') {
			i++
		}
		var val string
		hasVal := false
		if i < n && attrs[i] == '=' {
			hasVal = true
			i++
			for i < n && (attrs[i] == ' ' || attrs[i] == '\t' || attrs[i] == '\n' || attrs[i] == '\r' || attrs[i] == '\f') {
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
				for i < n && attrs[i] != ' ' && attrs[i] != '\t' && attrs[i] != '\n' && attrs[i] != '\r' && attrs[i] != '\f' {
					i++
				}
				val = attrs[valStart:i]
			}
		}
		if attrName == target {
			if hasVal {
				return val, true
			}
			return "", true
		}
	}
	return "", false
}

func isStarterMainScriptSrc(src string) bool {
	s := strings.TrimSpace(src)
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "://") || strings.HasPrefix(s, "//") {
		return false
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+s), "/")
	return cleaned == "src/main.js"
}
