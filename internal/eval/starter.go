package eval

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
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
// template files, uses the starter config file and default index.html entry, and has not made
// any non-inert changes to index.html. Non-ErrNotExist I/O, symlink, FIFO/non-regular, and
// size-limit errors are returned explicitly so callers fail closed.
func checkStarterSceneUnmodified(workDir string, task tasks.Task, entry, cfgFile string) (bool, error) {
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

	// If the starter template provides realism.json and the evaluator selected a different
	// config file (e.g., lmark.json because realism.json was removed), defer to normal eval.
	// An inactive stray lmark.json sitting alongside an intact realism.json is ignored.
	if hasStarterFile["realism.json"] && cfgFile != "realism.json" {
		return false, nil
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
		if canonicalInertHTML(string(normWorkIdx)) != canonicalInertHTML(string(normStarterIdx)) {
			return false, nil
		}
	}
	return true, nil
}

// canonicalInertHTML canonicalizes an HTML document using ASCII-only byte-index scanning,
// normalizing ONLY four explicitly permitted inert edits:
//  1. Strip HTML comments (<!-- ... -->) outside <style>, <script>, and <title> bodies.
//  2. Normalize <title>...</title> inner text to <title></title> ONLY when <title> has zero
//     attributes and is properly closed with </title>.
//  3. Strip <script ...>...</script> ONLY when it has strictly one attribute ("type", decoded
//     via html.UnescapeString, trimmed, MIME params stripped, ASCII-lowercased) with an
//     explicitly non-executable data type (application/json, application/ld+json, text/plain)
//     and is properly closed with </script>.
//  4. Collapse pure ASCII whitespace strictly between tags (">" + ws + "<" -> "><") and trim
//     leading/trailing ASCII whitespace, without altering <style>, <script>, visible text,
//     attributes, or DOM elements.
func canonicalInertHTML(doc string) string {
	var (
		out        strings.Builder
		textBuf    strings.Builder
		prevWasTag bool
	)
	out.Grow(len(doc))

	flushText := func(nextIsTag bool) {
		if textBuf.Len() == 0 {
			return
		}
		s := textBuf.String()
		textBuf.Reset()
		if isAllASCIISpace(s) {
			// Leading whitespace, trailing whitespace, or whitespace strictly between tags.
			return
		}
		if !prevWasTag {
			s = trimLeadingASCIISpace(s)
		}
		if !nextIsTag {
			s = trimTrailingASCIISpace(s)
		}
		out.WriteString(s)
		if len(s) > 0 {
			prevWasTag = false
		}
	}

	pos := 0
	n := len(doc)
	for pos < n {
		relLT := strings.IndexByte(doc[pos:], '<')
		if relLT < 0 {
			textBuf.WriteString(doc[pos:])
			break
		}
		if relLT > 0 {
			textBuf.WriteString(doc[pos : pos+relLT])
		}
		i := pos + relLT

		// 1. HTML comments outside <style>/<script>/<title>: strip only if properly closed.
		if strings.HasPrefix(doc[i:], "<!--") {
			if end := strings.Index(doc[i+4:], "-->"); end >= 0 {
				pos = i + 4 + end + 3
				continue
			}
			textBuf.WriteString(doc[i:])
			pos = n
			break
		}

		if i+1 >= n {
			textBuf.WriteByte('<')
			pos = n
			break
		}

		next := doc[i+1]

		// Start tag: <tagname ...>
		if isASCIIAlpha(next) {
			nameEnd := i + 1
			for nameEnd < n && !isHTMLTagBoundary(doc[nameEnd]) {
				nameEnd++
			}
			openEnd := findHTMLTagEnd(doc, nameEnd)
			if openEnd < 0 {
				textBuf.WriteString(doc[i:])
				pos = n
				break
			}
			tagLower := asciiLowerString(doc[i+1 : nameEnd])
			attrsSlice := doc[nameEnd:openEnd]

			switch tagLower {
			case "style":
				_, nextPos, _ := findRawTextCloseEnd(doc, openEnd+1, "style")
				flushText(true)
				out.WriteString(doc[i:nextPos])
				prevWasTag = true
				pos = nextPos
				continue

			case "script":
				_, nextPos, closed := findRawTextCloseEnd(doc, openEnd+1, "script")
				if closed && isInertDataScriptAttrs(attrsSlice) {
					pos = nextPos
					continue
				}
				flushText(true)
				out.WriteString(doc[i:nextPos])
				prevWasTag = true
				pos = nextPos
				continue

			case "title":
				_, nextPos, closed := findRawTextCloseEnd(doc, openEnd+1, "title")
				flushText(true)
				if closed && trimASCIISpace(attrsSlice) == "" {
					out.WriteString("<title></title>")
				} else {
					out.WriteString(doc[i:nextPos])
				}
				prevWasTag = true
				pos = nextPos
				continue

			default:
				flushText(true)
				out.WriteString(doc[i : openEnd+1])
				prevWasTag = true
				pos = openEnd + 1
				continue
			}
		}

		// Closing tag: </tagname...>
		if next == '/' && i+2 < n && isASCIIAlpha(doc[i+2]) {
			if closeRel := strings.IndexByte(doc[i+2:], '>'); closeRel >= 0 {
				endIdx := i + 2 + closeRel
				flushText(true)
				out.WriteString(doc[i : endIdx+1])
				prevWasTag = true
				pos = endIdx + 1
				continue
			}
		}

		// Declaration tag such as <!doctype html> (comments already handled above).
		if next == '!' {
			if tagEnd := findHTMLTagEnd(doc, i+2); tagEnd >= 0 {
				flushText(true)
				out.WriteString(doc[i : tagEnd+1])
				prevWasTag = true
				pos = tagEnd + 1
				continue
			}
		}

		// Any other '<' is preserved verbatim as text.
		textBuf.WriteByte('<')
		pos = i + 1
	}

	flushText(false)
	return out.String()
}

// isInertDataScriptAttrs returns true ONLY when attrsSlice contains strictly one attribute,
// named "type" (ASCII case-insensitive), with a value whose HTML-entity-decoded, trimmed,
// MIME-parameter-stripped, ASCII-lowercased value is an explicitly non-executable data type
// (application/json, application/ld+json, or text/plain), and zero other tokens or trailing "/".
func isInertDataScriptAttrs(attrsSlice string) bool {
	i := 0
	n := len(attrsSlice)
	for i < n && isHTMLSpace(attrsSlice[i]) {
		i++
	}
	if i >= n {
		return false
	}
	nameStart := i
	for i < n && attrsSlice[i] != '=' && !isHTMLSpace(attrsSlice[i]) && attrsSlice[i] != '/' {
		i++
	}
	if asciiLowerString(attrsSlice[nameStart:i]) != "type" {
		return false
	}
	for i < n && isHTMLSpace(attrsSlice[i]) {
		i++
	}
	if i >= n || attrsSlice[i] != '=' {
		return false
	}
	i++
	for i < n && isHTMLSpace(attrsSlice[i]) {
		i++
	}
	if i >= n {
		return false
	}

	var rawVal string
	if attrsSlice[i] == '"' || attrsSlice[i] == '\'' {
		q := attrsSlice[i]
		i++
		valStart := i
		for i < n && attrsSlice[i] != q {
			i++
		}
		if i >= n {
			// Unclosed quote
			return false
		}
		rawVal = attrsSlice[valStart:i]
		i++ // consume closing quote
	} else {
		valStart := i
		for i < n && !isHTMLSpace(attrsSlice[i]) {
			i++
		}
		rawVal = attrsSlice[valStart:i]
	}

	// Ensure zero additional attributes, tokens, or trailing "/" remain.
	for i < n && isHTMLSpace(attrsSlice[i]) {
		i++
	}
	if i != n {
		return false
	}

	decoded := html.UnescapeString(rawVal)
	mimeType := normalizeScriptMIMEType(decoded, true)
	return isInertScriptDataMIME(mimeType)
}

func isInertScriptDataMIME(mt string) bool {
	switch mt {
	case "application/json", "application/ld+json", "text/plain":
		return true
	default:
		return false
	}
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

func isAllASCIISpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isHTMLSpace(s[i]) {
			return false
		}
	}
	return true
}

func trimLeadingASCIISpace(s string) string {
	i := 0
	for i < len(s) && isHTMLSpace(s[i]) {
		i++
	}
	return s[i:]
}

func trimTrailingASCIISpace(s string) string {
	j := len(s)
	for j > 0 && isHTMLSpace(s[j-1]) {
		j--
	}
	return s[:j]
}

func trimASCIISpace(s string) string {
	return trimTrailingASCIISpace(trimLeadingASCIISpace(s))
}

func isHTMLTagBoundary(c byte) bool {
	return c == '>' || c == '/' || isHTMLSpace(c)
}

func findRawTextCloseEnd(s string, from int, tagLower string) (bodyEnd int, nextPos int, closed bool) {
	closeTag := "</" + tagLower
	i := from
	for i < len(s) {
		idx := asciiIndexFold(s[i:], closeTag)
		if idx < 0 {
			return len(s), len(s), false
		}
		cand := i + idx
		after := cand + len(closeTag)
		if after == len(s) {
			return cand, len(s), false
		}
		if isHTMLTagBoundary(s[after]) {
			if gt := strings.IndexByte(s[after:], '>'); gt >= 0 {
				return cand, after + gt + 1, true
			}
			return cand, len(s), false
		}
		i = after
	}
	return len(s), len(s), false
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

func normalizeScriptMIMEType(rawType string, hasType bool) string {
	if !hasType {
		return ""
	}
	s := rawType
	if semi := strings.IndexByte(s, ';'); semi >= 0 {
		s = s[:semi]
	}
	return asciiLowerString(trimASCIISpace(s))
}
