package eval

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// jsToken is one token of a JavaScript or TypeScript file. Comments are no tokens.
type jsToken struct {
	kind  jsKind
	text  string // of a string or a template: what is between the quotes, up to the first ${ of a template
	depth int    // how many brackets are open around it
}

type jsKind byte

const (
	jsWord jsKind = iota
	jsString
	jsTemplate     // without ${
	jsTemplateHead // with ${; the tokens of its expressions follow, and then a jsTemplateEnd
	jsTemplateEnd
	jsNumber
	jsRegex
	jsPunct // one character, or => ++ -- ?.
)

func (t jsToken) is(text string) bool {
	return (t.kind == jsWord || t.kind == jsPunct) && t.text == text
}

// jsTokens splits a source file. It knows what the search for imports needs: strings, templates, regular
// expressions and comments, so that nothing inside of them looks like code. It never fails; a quote that is not
// closed on its line is taken as a single character, for example in the text of a JSX element.
func jsTokens(src string) []jsToken {
	type bracket struct {
		char       byte
		regexAfter bool // a slash after the closing one starts a regular expression
	}
	var (
		tokens []jsToken
		open   []bracket // '`' stands for ${ in a template
	)
	add := func(kind jsKind, text string) { tokens = append(tokens, jsToken{kind, text, len(open)}) }
	last := func(n int) jsToken { // the n-th last token
		if len(tokens) < n {
			return jsToken{kind: jsPunct, text: ";"}
		}
		return tokens[len(tokens)-n]
	}
	keyword := func(words ...string) bool { // the last token is one of these words, and not the name of a property
		return last(1).kind == jsWord && slices.Contains(words, last(1).text) && !last(2).is(".") && !last(2).is("?.")
	}
	regexAfter := false // the last token was a bracket that closed, see bracket
	regexAllowed := func() bool {
		switch t := last(1); t.kind {
		case jsWord:
			return keyword("return", "typeof", "instanceof", "in", "of", "new", "delete", "void", "throw", "case", "do", "else", "yield", "await")
		case jsPunct:
			if t.text == ")" || t.text == "}" {
				return regexAfter
			}
			return t.text != "]" && t.text != "++" && t.text != "--"
		}
		return false
	}
	// template goes on from i, inside of a template, to its end or its next ${.
	template := func(i int) (text string, next int, ended bool) {
		for start := i; ; i++ {
			switch {
			case i >= len(src):
				return src[start:], i, true
			case src[i] == '\\':
				i++
			case src[i] == '`':
				return src[start:i], i + 1, true
			case strings.HasPrefix(src[i:], "${"):
				return src[start:i], i + 2, false
			}
		}
	}

	if strings.HasPrefix(src, "#!") {
		src = "//" + src
	}
	for i := 0; i < len(src); {
		c := src[i]
		char, size := utf8.DecodeRuneInString(src[i:])
		switch {
		case unicode.IsSpace(char):
			i += size
		case strings.HasPrefix(src[i:], "//"):
			if end := strings.IndexByte(src[i:], '\n'); end >= 0 {
				i += end
			} else {
				i = len(src)
			}
		case strings.HasPrefix(src[i:], "/*"):
			if end := strings.Index(src[i+2:], "*/"); end >= 0 {
				i += end + 4
			} else {
				i = len(src)
			}
		case c == '\'' || c == '"':
			end := i + 1
			for end < len(src) && src[end] != c && src[end] != '\n' {
				if src[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(src) || src[end] != c {
				add(jsPunct, string(c))
				i++
				continue
			}
			add(jsString, src[i+1:end])
			i = end + 1
		case c == '`':
			text, next, ended := template(i + 1)
			if ended {
				add(jsTemplate, text)
			} else {
				add(jsTemplateHead, text)
				open = append(open, bracket{char: '`'})
			}
			i = next
		case c == '/' && regexAllowed():
			end, class := i+1, false
			for ; end < len(src) && src[end] != '\n' && (class || src[end] != '/'); end++ {
				switch src[end] {
				case '\\':
					end++
				case '[':
					class = true
				case ']':
					class = false
				}
			}
			if end >= len(src) || src[end] != '/' {
				add(jsPunct, "/")
				i++
				continue
			}
			add(jsRegex, src[i+1:end])
			for i = end + 1; i < len(src) && src[i] >= 'a' && src[i] <= 'z'; i++ {
			}
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9':
			start := i
			for i++; i < len(src) && (src[i] == '.' || src[i] == '_' || src[i] >= '0' && src[i] <= '9' || src[i]|0x20 >= 'a' && src[i]|0x20 <= 'z' ||
				(src[i] == '-' || src[i] == '+') && src[i-1]|0x20 == 'e' && !strings.HasPrefix(src[start:], "0x")); i++ {
			}
			add(jsNumber, src[start:i])
		case c == '_' || c == '$' || c == '#' || c == '\\' || unicode.IsLetter(char):
			start := i
			for i += size; i < len(src); i += size {
				char, size = utf8.DecodeRuneInString(src[i:])
				if char != '_' && char != '$' && char != '\\' && !unicode.IsLetter(char) && !unicode.IsDigit(char) && !unicode.IsMark(char) {
					break
				}
			}
			add(jsWord, src[start:i])
		case c == '(' || c == '[' || c == '{':
			b := bracket{char: c}
			switch c {
			case '(':
				b.regexAfter = keyword("if", "while", "for", "with") || keyword("await") && last(2).is("for")
			case '{': // a block, and not an object
				t := last(1)
				b.regexAfter = t.kind == jsWord && !keyword("return", "typeof", "in", "of", "new", "delete", "void", "throw", "case", "yield", "await", "default") ||
					t.kind == jsPunct && slices.Contains([]string{";", "{", "}", ")", "=>"}, t.text)
			}
			add(jsPunct, string(c))
			open = append(open, b)
			i++
		case c == ')' || c == ']' || c == '}':
			i++
			regexAfter = false
			if len(open) > 0 {
				b := open[len(open)-1]
				open = open[:len(open)-1]
				if b.char == '`' && c == '}' {
					_, next, ended := template(i)
					if i = next; ended {
						add(jsTemplateEnd, "")
					} else {
						open = append(open, b)
						add(jsPunct, ",") // the next expression begins
					}
					continue
				}
				regexAfter = b.regexAfter
			}
			add(jsPunct, string(c))
		default:
			text := src[i : i+size]
			for _, long := range []string{"=>", "++", "--", "?."} {
				if strings.HasPrefix(src[i:], long) {
					text = long
				}
			}
			add(jsPunct, text)
			i += len(text)
		}
	}
	return tokens
}

// jsImport is a file or package that a source file loads.
type jsImport struct {
	spec    string
	pattern bool // it stands for several files, or only the beginning is known
}

// jsImports finds what the bundler puts into the scene: import and export declarations, import(), require(),
// import.meta.glob() and new URL().
func jsImports(tokens []jsToken) []jsImport {
	at := func(i int) jsToken {
		if i < 0 || i >= len(tokens) {
			return jsToken{kind: jsPunct, text: ";"}
		}
		return tokens[i]
	}
	var found []jsImport
	argument := func(i int) { // the first argument of the call whose bracket is at i
		switch t := at(i + 1); t.kind {
		case jsString, jsTemplate:
			found = append(found, jsImport{spec: t.text})
		case jsTemplateHead:
			found = append(found, jsImport{spec: t.text, pattern: true})
		}
	}
	ownRequire := false // a function of the file with this name
	for i, t := range tokens {
		if t.is("require") && t.depth == 0 && slices.ContainsFunc([]string{"function", "const", "let", "var"}, at(i-1).is) {
			ownRequire = true
		}
	}
	for i, t := range tokens {
		if t.kind != jsWord || at(i-1).is(".") || at(i-1).is("?.") {
			continue // the name of a property
		}
		next := at(i + 1)
		switch {
		case t.text == "import" && next.kind == jsString:
			found = append(found, jsImport{spec: next.text})
		case t.text == "import" && next.is("("), t.text == "require" && next.is("(") && !ownRequire:
			argument(i + 1)
		case t.text == "URL" && at(i-1).is("new") && next.is("("):
			// Any other address is not a file of the scene.
			if arg := at(i + 2); (arg.kind == jsString || arg.kind == jsTemplate) && strings.HasPrefix(arg.text, ".") {
				argument(i + 1)
			}
		case t.text == "import" && next.is(".") && at(i+2).is("meta") && at(i+3).is(".") && strings.HasPrefix(at(i+4).text, "glob"):
			j := i + 5
			for !at(j).is("(") && !at(j).is(";") { // the type of the result
				j++
			}
			for depth := at(j).depth; j+1 < len(tokens) && at(j+1).depth > depth; j++ {
				if s := at(j + 1); s.kind == jsString || s.kind == jsTemplate {
					found = append(found, jsImport{spec: s.text, pattern: true})
				}
			}
		case t.text == "import", t.text == "export" && (next.is("*") || next.is("{")):
			// The names up to: from "...". A name can be a string too.
			for j := i + 1; ; j++ {
				n := at(j)
				if n.is("from") && at(j+1).kind == jsString {
					found = append(found, jsImport{spec: at(j + 1).text})
					break
				}
				if n.kind != jsWord && n.kind != jsString && !slices.ContainsFunc([]string{"{", "}", ",", "*"}, n.is) {
					break
				}
			}
		}
	}
	return found
}
