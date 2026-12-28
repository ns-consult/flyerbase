package problems

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// nodeTestFile matches the test files of a Node package: name.test.ts, or .js and their
// like. Whatever else its test directory has only helps them.
var nodeTestFile = regexp.MustCompile(`\.test\.[cm]?[jt]sx?$`)

// nodeCode matches the files of a Node package that hold code, tests or not.
var nodeCode = regexp.MustCompile(`\.[cm]?[jt]sx?$`)

// IsNode reports whether the spec's tests are run by Node's own test runner.
func (l Loaded) IsNode() bool { return l.Spec.Tests.Runner == RunnerNode }

// nodeSlash stands for a slash in the name of a Node test, since "suite/test" names a test in
// a suite.
const nodeSlash = "∕" // U+2215

// nodeName is how specs, verdicts and cards write the name of a Node test or suite.
func nodeName(name string) string { return strings.ReplaceAll(name, "/", nodeSlash) }

// maxNodeName bounds the name of a Node test in a spec, with those of the suites around it.
const maxNodeName = 300

// isNodeName accepts what a spec may call a Node test: any text on one line.
func isNodeName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= maxNodeName && strings.TrimSpace(name) == name && !Hides(name) &&
		!strings.ContainsFunc(name, unicode.IsControl) && !slices.Contains(strings.Split(name, "/"), "")
}

// nodeTest is a test or a suite that a file declares with a name that it spells out.
type nodeTest struct {
	// name has the names of the suites around it, as in "suite/test".
	name string
	// text is what it is declared as, without its layout and comments.
	text string
}

// nodeTestsIn lists the tests and suites that a TypeScript or JavaScript file declares at its
// top level, or directly in a suite that it lists, in their order. It leaves out what has no
// fixed name, and what only a loop, a condition or a function declares. rest is the
// file's other code.
//
// It goes by the file's tokens, since the desk and the checker's own process have no parser
// for the language, and never run any of it.
func nodeTestsIn(src []byte) (tests []nodeTest, rest string) {
	toks := nodeTokens(string(src))
	var others []string
	// close is where the bracket that opens at i closes.
	closing := func(i int) int {
		depth := 0
		for j := i; j < len(toks); j++ {
			switch toks[j].text {
			case "(", "[", "{", "${":
				depth++
			case ")", "]", "}":
				if depth--; depth == 0 {
					return j
				}
			}
		}
		return len(toks) - 1
	}
	var read func(from, to int, in string)
	read = func(from, to int, in string) {
		starts := true // whether a statement may start here
		for i := from; i < to; i++ {
			t := toks[i]
			if starts || t.newline {
				if name, open := nodeDeclares(toks[i:to]); name != "" {
					end := closing(i + open)
					full := in + nodeName(name)
					tests = append(tests, nodeTest{name: full, text: joinTokens(toks[i : end+1])})
					if t.text == "describe" || t.text == "suite" {
						// Its function's body is the first block after the name.
						for j := i + open; j < end; j++ {
							if toks[j].text == "{" && (toks[j-1].text == "=>" || toks[j-1].text == ")") {
								read(j+1, closing(j), full+"/")
								break
							}
						}
					}
					i, starts = end, true
					continue
				}
			}
			switch t.text {
			case "(", "[", "{", "${":
				end := closing(i)
				if in == "" {
					others = append(others, joinTokens(toks[i:end+1]))
				}
				starts, i = t.text == "{", end
			default:
				if in == "" {
					others = append(others, t.text)
				}
				starts = t.text == ";" || t.text == "await" || t.text == "void"
			}
		}
	}
	read(0, len(toks), "")
	return tests, strings.Join(others, " ")
}

// nodeDeclares is the name of the test or suite that these tokens begin with, and which of them
// is the bracket after test, or "".
func nodeDeclares(toks []nodeToken) (name string, open int) {
	if len(toks) < 4 || !slices.Contains([]string{"test", "it", "describe", "suite"}, toks[0].text) {
		return "", 0
	}
	open = 1
	if toks[1].text == "." && slices.Contains([]string{"skip", "only", "todo"}, toks[2].text) {
		open = 3
	}
	if len(toks) < open+3 || toks[open].text != "(" || !toks[open+1].str || toks[open+2].text != "," && toks[open+2].text != ")" {
		return "", 0
	}
	return toks[open+1].value, open
}

// nodeToken is a token of TypeScript or JavaScript.
type nodeToken struct {
	text string
	// str says that it is a string whose value is known.
	str   bool
	value string
	// newline says that it is the first one on its line.
	newline bool
}

func joinTokens(toks []nodeToken) string {
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.text
	}
	// A line's end and a comma before a bracket mean nothing.
	return strings.NewReplacer(" , )", " )", " , ]", " ]", " , }", " }").Replace(strings.Join(out, " "))
}

// beforeRegexp are the words after which a slash begins a regular expression.
var beforeRegexp = []string{"return", "typeof", "case", "in", "of", "do", "else", "void", "delete", "throw", "new", "await", "yield", "instanceof"}

// nodeTokens splits source into its tokens, without comments. A template's text is a token,
// and so is each ${ and } in it. What it can't make out goes in a character at a time.
func nodeTokens(src string) []nodeToken {
	var out []nodeToken
	var templates []int // the depth of brackets at which each open ${ began
	depth, newline := 0, true
	add := func(t nodeToken) {
		t.newline = newline
		newline = false
		out = append(out, t)
	}
	// template reads the text of a template from i on, up to its end or the next ${.
	template := func(i int) int {
		from := i
		for i < len(src) {
			switch {
			case src[i] == '\\':
				i++
			case src[i] == '`':
				text := src[from:i]
				whole := from > 0 && src[from-1] == '`'
				value, ok := unquoteNode(text)
				add(nodeToken{text: "`" + text + "`", str: whole && ok, value: value})
				return i + 1
			case strings.HasPrefix(src[i:], "${"):
				add(nodeToken{text: "`" + src[from:i]})
				add(nodeToken{text: "${"})
				templates = append(templates, depth)
				depth++
				return i + 2
			}
			i++
		}
		return i
	}
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			newline = true
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case strings.HasPrefix(src[i:], "//"), i == 0 && strings.HasPrefix(src, "#!"):
			if n := strings.IndexByte(src[i:], '\n'); n >= 0 {
				i += n
			} else {
				i = len(src)
			}
		case strings.HasPrefix(src[i:], "/*"):
			n := strings.Index(src[i+2:], "*/")
			if n < 0 {
				return out
			}
			newline = newline || strings.Contains(src[i:i+2+n], "\n")
			i += n + 4
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(src) && src[j] != c && src[j] != '\n' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j, len(src))
			value, ok := unquoteNode(src[i+1 : j])
			add(nodeToken{text: strconv.Quote(value), str: ok, value: value})
			i = min(j+1, len(src))
		case c == '`':
			i = template(i + 1)
		case c == '}' && len(templates) > 0 && depth-1 == templates[len(templates)-1]:
			depth--
			templates = templates[:len(templates)-1]
			add(nodeToken{text: "}"})
			i = template(i + 1)
		case c == '/' && regexpMayStart(out):
			j, class := i+1, false
			for j < len(src) && src[j] != '\n' && (src[j] != '/' || class) {
				switch src[j] {
				case '\\':
					j++
				case '[':
					class = true
				case ']':
					class = false
				}
				j++
			}
			j = min(j+1, len(src))
			add(nodeToken{text: src[i:j]})
			i = j
		case strings.HasPrefix(src[i:], "=>"):
			add(nodeToken{text: "=>"})
			i += 2
		default:
			r, n := utf8.DecodeRuneInString(src[i:])
			j := i + n
			if wordRune(r) {
				for j < len(src) {
					r, n := utf8.DecodeRuneInString(src[j:])
					if !wordRune(r) {
						break
					}
					j += n
				}
			}
			switch c {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
			}
			add(nodeToken{text: src[i:j]})
			i = j
		}
	}
	return out
}

func wordRune(r rune) bool { return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// regexpMayStart says whether a slash after these tokens begins a regular expression, and
// doesn't divide.
func regexpMayStart(before []nodeToken) bool {
	if len(before) == 0 {
		return true
	}
	last := before[len(before)-1]
	if last.str || strings.HasSuffix(last.text, "`") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(last.text)
	if wordRune(r) {
		return slices.Contains(beforeRegexp, last.text)
	}
	return last.text != ")" && last.text != "]" && last.text != "}" && !strings.HasPrefix(last.text, `"`)
}

// unquoteNode is what the text between a string's quotes stands for, if it has only the usual
// escapes.
func unquoteNode(s string) (string, bool) {
	if !strings.Contains(s, `\`) {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i++; i == len(s) {
			return s, false
		}
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case '\\', '\'', '"', '`', '$', '/':
			b.WriteByte(s[i])
		case 'u':
			if i+4 >= len(s) {
				return s, false
			}
			n, err := strconv.ParseUint(s[i+1:i+5], 16, 16)
			if err != nil {
				return s, false
			}
			b.WriteRune(rune(n))
			i += 4
		default:
			return s, false
		}
	}
	return b.String(), true
}

// nodeRest stands for the code of a test file besides its tests, among its declarations.
const nodeRest = "the code around its tests"

// nodeDeclarations are declarations for a TypeScript or JavaScript test file: its tests and
// suites, and all other code in it as one.
func nodeDeclarations(src []byte) map[string]string {
	tests, rest := nodeTestsIn(src)
	out := map[string]string{nodeRest: rest}
	for _, t := range tests {
		out[t.name] = strings.TrimSpace(out[t.name] + " " + t.text)
	}
	return out
}

// NodeTestSources are the tests that a locked file declares, each with its code, as a spec names
// them. It has none for a file that isn't a Node test.
func (l Loaded) NodeTestSources(file, content string) map[string]string {
	if !l.IsNode() || !nodeTestFile.MatchString(file) {
		return nil
	}
	out := nodeDeclarations([]byte(content))
	delete(out, nodeRest)
	return out
}

// PackageOf is the package that a locked file's tests are in, as mustPass names packages: its
// directory for Go, and for Node the innermost of the spec's packages that it is in.
func (l Loaded) PackageOf(file string) string {
	if !l.IsNode() {
		return packageOf(file)
	}
	best := ""
	for _, p := range testPackages(l) {
		p = strings.TrimSuffix(p, "/...")
		if dir := strings.TrimPrefix(p, "./"); (p == "." || strings.HasPrefix(file, dir+"/")) && len(p) > len(best) {
			best = p
		}
	}
	if best == "" {
		return packageOf(file)
	}
	return best
}
