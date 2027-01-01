// Package firestore translates Firestore Security Rules into a Flyerbase
// ruleset: Cedar policies, a Cedar schema, and a manifest of match paths
// that tells the enforcement point how to shape each request. What does
// not translate is reported with its line. See docs/rules-firestore.md.
package firestore

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// File is a parsed firestore.rules file.
type File struct {
	Version  string
	Services []*Service
}

// Service is a `service cloud.firestore { ... }` block.
type Service struct {
	Name string
	Line int
	Body *Block
}

// Block is the body of a service or match.
type Block struct {
	Funcs   []*Func
	Allows  []*Allow
	Matches []*Match
}

// Match is a `match /path { ... }` block.
type Match struct {
	Line int
	Path []Seg
	Body *Block
}

// Seg is one segment of a match path: a literal, a {var} or a {var=**}.
type Seg struct {
	Lit       string
	Var       string
	Recursive bool
}

func (s Seg) String() string {
	switch {
	case s.Recursive:
		return "{" + s.Var + "=**}"
	case s.Var != "":
		return "{" + s.Var + "}"
	}
	return s.Lit
}

// Func is a rules function.
type Func struct {
	Line   int
	Name   string
	Params []string
	Lets   []Let
	Return Expr
}

// Let is a `let name = value;` binding inside a function.
type Let struct {
	Name  string
	Value Expr
}

// Allow is an `allow methods: if cond;` statement. Cond is nil for an
// unconditional allow.
type Allow struct {
	Line    int
	Methods []string
	Cond    Expr
	Src     string
	// CondLine and CondSrc are where the condition begins and its text.
	CondLine int
	CondSrc  string
}

// Expr is a rules expression.
type Expr interface{ line() int }

type (
	// Ident is a name.
	Ident struct {
		L    int
		Name string
	}
	// Lit is a string, number, boolean or null literal.
	Lit struct {
		L     int
		Value any // string, int64, float64, bool or nil
	}
	// ListLit is [a, b].
	ListLit struct {
		L     int
		Elems []Expr
	}
	// MapLit is {'k': v}.
	MapLit struct {
		L    int
		Keys []Expr
		Vals []Expr
	}
	// Member is X.Name.
	Member struct {
		L    int
		X    Expr
		Name string
	}
	// Index is X[Index].
	Index struct {
		L     int
		X     Expr
		Index Expr
	}
	// Slice is X[Lo:Hi], a range of a text or a list. Lo or Hi is nil when
	// it is left out, as in x[:3] or x[1:].
	Slice struct {
		L      int
		X      Expr
		Lo, Hi Expr
	}
	// Call is Fn(Args).
	Call struct {
		L    int
		Fn   Expr
		Args []Expr
	}
	// Unary is !X or -X.
	Unary struct {
		L  int
		Op string
		X  Expr
	}
	// Binary is X Op Y.
	Binary struct {
		L    int
		Op   string
		X, Y Expr
	}
	// Ternary is C ? T : F.
	Ternary struct {
		L       int
		C, T, F Expr
	}
	// Unread is a condition or a function's value of a Storage rule that the
	// parser can't read. Why is the parser's error.
	Unread struct {
		L   int
		Why string
	}
	// PathLit is /databases/$(database)/documents/users/$(uid): each part
	// is a literal segment (string) or an expression.
	PathLit struct {
		L     int
		Parts []PathPart
	}
)

// PathPart is one segment of a path literal.
type PathPart struct {
	Lit  string
	Expr Expr
}

func (e *Ident) line() int   { return e.L }
func (e *Lit) line() int     { return e.L }
func (e *ListLit) line() int { return e.L }
func (e *MapLit) line() int  { return e.L }
func (e *Member) line() int  { return e.L }
func (e *Index) line() int   { return e.L }
func (e *Slice) line() int   { return e.L }
func (e *Call) line() int    { return e.L }
func (e *Unary) line() int   { return e.L }
func (e *Binary) line() int  { return e.L }
func (e *Ternary) line() int { return e.L }
func (e *PathLit) line() int { return e.L }
func (e *Unread) line() int  { return e.L }

// SyntaxError is a parse failure with its line.
type SyntaxError struct {
	Line int
	Msg  string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Msg) }

type tokKind int

const (
	tokEOF tokKind = iota
	tokIdent
	tokString
	tokInt
	tokFloat
	tokPunct
)

type token struct {
	kind tokKind
	text string
	val  any
	pos  int
	line int
}

type parser struct {
	src  string
	pos  int
	tok  token
	peek *token
	// lenient has a condition that can't be read be an Unread, not a failure.
	lenient bool
}

// StorageService is the service that a storage.rules file is for.
const StorageService = "firebase.storage"

// Parse parses a firestore.rules or storage.rules source. A condition of a Storage rule
// that it can't read is an Unread, since much of what those may say isn't known here.
func Parse(src string) (f *File, err error) {
	p := &parser{src: src}
	defer func() {
		if r := recover(); r != nil {
			se, ok := r.(*SyntaxError)
			if !ok {
				panic(r)
			}
			f, err = nil, se
		}
	}()
	p.next()
	f = &File{}
	for p.tok.kind != tokEOF {
		switch {
		case p.isIdent("rules_version"):
			p.next()
			p.expect("=")
			if p.tok.kind != tokString {
				p.fail("rules_version wants a string")
			}
			f.Version = p.tok.val.(string)
			p.next()
			p.accept(";")
		case p.isIdent("service"):
			line := p.tok.line
			p.next()
			name := p.ident()
			for p.accept(".") {
				name += "." + p.ident()
			}
			p.lenient = name == StorageService
			f.Services = append(f.Services, &Service{Name: name, Line: line, Body: p.block()})
			p.lenient = false
		default:
			p.fail("unexpected %q", p.tok.text)
		}
	}
	return f, nil
}

func (p *parser) fail(format string, args ...any) {
	panic(&SyntaxError{Line: p.tok.line, Msg: fmt.Sprintf(format, args...)})
}

func (p *parser) lineAt(pos int) int { return strings.Count(p.src[:pos], "\n") + 1 }

func (p *parser) isIdent(s string) bool { return p.tok.kind == tokIdent && p.tok.text == s }
func (p *parser) is(s string) bool      { return p.tok.kind == tokPunct && p.tok.text == s }

func (p *parser) accept(s string) bool {
	if p.is(s) {
		p.next()
		return true
	}
	return false
}

func (p *parser) expect(s string) {
	if !p.accept(s) {
		p.fail("want %q, got %q", s, p.tok.text)
	}
}

func (p *parser) ident() string {
	if p.tok.kind != tokIdent {
		p.fail("want a name, got %q", p.tok.text)
	}
	s := p.tok.text
	p.next()
	return s
}

func (p *parser) next() {
	if p.peek != nil {
		p.tok, p.peek = *p.peek, nil
		return
	}
	p.tok = p.lex()
}

func (p *parser) skipSpace() {
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			p.pos++
		case strings.HasPrefix(p.src[p.pos:], "//"):
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		case strings.HasPrefix(p.src[p.pos:], "/*"):
			end := strings.Index(p.src[p.pos+2:], "*/")
			if end < 0 {
				p.pos = len(p.src)
			} else {
				p.pos += end + 4
			}
		default:
			return
		}
	}
}

func isIdentStart(c byte) bool { return c == '_' || unicode.IsLetter(rune(c)) }
func isIdentChar(c byte) bool  { return isIdentStart(c) || (c >= '0' && c <= '9') }

func (p *parser) lex() token {
	p.skipSpace()
	start := p.pos
	line := p.lineAt(start)
	if p.pos >= len(p.src) {
		return token{kind: tokEOF, pos: start, line: line, text: "end of file"}
	}
	c := p.src[p.pos]
	switch {
	case isIdentStart(c):
		for p.pos < len(p.src) && isIdentChar(p.src[p.pos]) {
			p.pos++
		}
		return token{kind: tokIdent, text: p.src[start:p.pos], pos: start, line: line}
	case c >= '0' && c <= '9':
		isFloat := false
		for p.pos < len(p.src) {
			d := p.src[p.pos]
			switch {
			case d >= '0' && d <= '9':
				p.pos++
				continue
			case d == '.' && !isFloat && p.pos+1 < len(p.src) && p.src[p.pos+1] >= '0' && p.src[p.pos+1] <= '9':
				isFloat = true
				p.pos++
				continue
			case (d == 'e' || d == 'E') && p.pos+1 < len(p.src):
				isFloat = true
				p.pos++
				if p.src[p.pos] == '-' || p.src[p.pos] == '+' {
					p.pos++
				}
				continue
			}
			break
		}
		text := p.src[start:p.pos]
		if isFloat {
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				panic(&SyntaxError{Line: line, Msg: "bad number " + text})
			}
			return token{kind: tokFloat, text: text, val: f, pos: start, line: line}
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			panic(&SyntaxError{Line: line, Msg: "bad number " + text})
		}
		return token{kind: tokInt, text: text, val: n, pos: start, line: line}
	case c == '\'' || c == '"':
		p.pos++
		var b strings.Builder
		for {
			if p.pos >= len(p.src) || p.src[p.pos] == '\n' {
				panic(&SyntaxError{Line: line, Msg: "unterminated string"})
			}
			d := p.src[p.pos]
			if d == c {
				p.pos++
				break
			}
			if d == '\\' && p.pos+1 < len(p.src) {
				p.pos++
				switch e := p.src[p.pos]; e {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(e)
				}
				p.pos++
				continue
			}
			b.WriteByte(d)
			p.pos++
		}
		return token{kind: tokString, text: p.src[start:p.pos], val: b.String(), pos: start, line: line}
	}
	for _, op := range []string{"&&", "||", "==", "!=", "<=", ">=", "=**"} {
		if strings.HasPrefix(p.src[p.pos:], op) {
			p.pos += len(op)
			return token{kind: tokPunct, text: op, pos: start, line: line}
		}
	}
	p.pos++
	return token{kind: tokPunct, text: string(c), pos: start, line: line}
}

func (p *parser) block() *Block {
	p.expect("{")
	b := &Block{}
	for !p.is("}") {
		switch {
		case p.tok.kind == tokEOF:
			p.fail("unclosed block")
		case p.isIdent("match"):
			b.Matches = append(b.Matches, p.match())
		case p.isIdent("allow"):
			b.Allows = append(b.Allows, p.allow())
		case p.isIdent("function"):
			if p.lenient {
				b.Funcs = append(b.Funcs, p.functionOrUnread())
			} else {
				b.Funcs = append(b.Funcs, p.function())
			}
		case p.accept(";"):
		default:
			p.fail("unexpected %q", p.tok.text)
		}
	}
	p.expect("}")
	return b
}

// match scans the path straight from the source: paths are not tokens.
func (p *parser) match() *Match {
	line := p.tok.line
	// The token after "match" may already be lexed; rescan from its start.
	if p.peek != nil {
		p.fail("internal: lookahead before match path")
	}
	p.pos = p.tok.pos + len("match")
	p.skipSpace()
	var segs []Seg
	for p.pos < len(p.src) && p.src[p.pos] == '/' {
		p.pos++
		if p.pos < len(p.src) && p.src[p.pos] == '{' {
			end := strings.IndexByte(p.src[p.pos:], '}')
			if end < 0 {
				p.fail("unclosed wildcard in match path")
			}
			inner := strings.TrimSpace(p.src[p.pos+1 : p.pos+end])
			p.pos += end + 1
			if name, ok := strings.CutSuffix(inner, "=**"); ok {
				segs = append(segs, Seg{Var: strings.TrimSpace(name), Recursive: true})
			} else {
				segs = append(segs, Seg{Var: inner})
			}
			continue
		}
		start := p.pos
		for p.pos < len(p.src) && !strings.ContainsRune("/{ \t\r\n", rune(p.src[p.pos])) {
			p.pos++
		}
		if p.pos == start {
			p.fail("empty segment in match path")
		}
		segs = append(segs, Seg{Lit: p.src[start:p.pos]})
	}
	if len(segs) == 0 {
		p.fail("match needs a path")
	}
	p.tok = p.lex()
	return &Match{Line: line, Path: segs, Body: p.block()}
}

func (p *parser) allow() *Allow {
	start := p.tok.pos
	a := &Allow{Line: p.tok.line}
	p.next()
	for {
		a.Methods = append(a.Methods, p.ident())
		if !p.accept(",") {
			break
		}
	}
	if p.accept(":") {
		if !p.isIdent("if") {
			p.fail("want if, got %q", p.tok.text)
		}
		from := p.tok.pos + len("if")
		p.pos = from
		p.skipSpace()
		a.CondLine = p.lineAt(p.pos)
		p.pos = from
		if p.lenient {
			a.Cond = p.condOrUnread(from, a.CondLine)
		} else {
			p.next()
			a.Cond = p.expr()
		}
		a.CondSrc = strings.Join(strings.Fields(p.src[from:p.tok.pos]), " ")
	}
	end := p.tok.pos
	p.accept(";")
	a.Src = strings.Join(strings.Fields(p.src[start:end]), " ")
	return a
}

func (p *parser) function() *Func {
	f := &Func{Line: p.tok.line}
	p.next()
	f.Name = p.ident()
	p.expect("(")
	for !p.is(")") {
		f.Params = append(f.Params, p.ident())
		if !p.accept(",") {
			break
		}
	}
	p.expect(")")
	p.expect("{")
	for p.isIdent("let") {
		p.next()
		name := p.ident()
		p.expect("=")
		f.Lets = append(f.Lets, Let{Name: name, Value: p.expr()})
		p.accept(";")
	}
	if !p.isIdent("return") {
		p.fail("function %s: want return, got %q", f.Name, p.tok.text)
	}
	p.next()
	f.Return = p.expr()
	p.accept(";")
	p.expect("}")
	return f
}

// Precedence, lowest first: ?:, ||, &&, == !=, in is < <= > >=, + -, * / %.
func (p *parser) expr() Expr {
	c := p.binary(0)
	if p.is("?") {
		l := p.tok.line
		p.next()
		t := p.expr()
		p.expect(":")
		f := p.expr()
		return &Ternary{L: l, C: c, T: t, F: f}
	}
	return c
}

var levels = [][]string{{"||"}, {"&&"}, {"==", "!="}, {"<", "<=", ">", ">=", "in", "is"}, {"+", "-"}, {"*", "/", "%"}}

func (p *parser) opAt(level int) (string, bool) {
	for _, op := range levels[level] {
		if (p.tok.kind == tokPunct || p.tok.kind == tokIdent) && p.tok.text == op {
			return op, true
		}
	}
	return "", false
}

func (p *parser) binary(level int) Expr {
	if level == len(levels) {
		return p.unary()
	}
	x := p.binary(level + 1)
	for {
		op, ok := p.opAt(level)
		if !ok {
			return x
		}
		l := p.tok.line
		p.next()
		y := p.binary(level + 1)
		x = &Binary{L: l, Op: op, X: x, Y: y}
	}
}

func (p *parser) unary() Expr {
	if p.is("!") || p.is("-") {
		l, op := p.tok.line, p.tok.text
		p.next()
		return &Unary{L: l, Op: op, X: p.unary()}
	}
	return p.postfix(p.primary())
}

func (p *parser) postfix(x Expr) Expr {
	for {
		switch {
		case p.is("."):
			l := p.tok.line
			p.next()
			x = &Member{L: l, X: x, Name: p.ident()}
		case p.is("["):
			l := p.tok.line
			p.next()
			var lo Expr
			if !p.is(":") {
				lo = p.expr()
			}
			if !p.accept(":") {
				p.expect("]")
				x = &Index{L: l, X: x, Index: lo}
				continue
			}
			var hi Expr
			if !p.is("]") && !p.is(":") {
				hi = p.expr()
			}
			if p.is(":") {
				p.fail("a range is [start:end], without a step")
			}
			p.expect("]")
			x = &Slice{L: l, X: x, Lo: lo, Hi: hi}
		case p.is("("):
			l := p.tok.line
			p.next()
			var args []Expr
			for !p.is(")") {
				args = append(args, p.expr())
				if !p.accept(",") {
					break
				}
			}
			p.expect(")")
			x = &Call{L: l, Fn: x, Args: args}
		default:
			return x
		}
	}
}

func (p *parser) primary() Expr {
	t := p.tok
	switch t.kind {
	case tokInt, tokFloat, tokString:
		p.next()
		return &Lit{L: t.line, Value: t.val}
	case tokIdent:
		p.next()
		switch t.text {
		case "true":
			return &Lit{L: t.line, Value: true}
		case "false":
			return &Lit{L: t.line, Value: false}
		case "null":
			return &Lit{L: t.line, Value: nil}
		}
		return &Ident{L: t.line, Name: t.text}
	}
	switch t.text {
	case "(":
		p.next()
		e := p.expr()
		p.expect(")")
		return e
	case "[":
		p.next()
		l := &ListLit{L: t.line}
		for !p.is("]") {
			l.Elems = append(l.Elems, p.expr())
			if !p.accept(",") {
				break
			}
		}
		p.expect("]")
		return l
	case "{":
		p.next()
		m := &MapLit{L: t.line}
		for !p.is("}") {
			m.Keys = append(m.Keys, p.expr())
			p.expect(":")
			m.Vals = append(m.Vals, p.expr())
			if !p.accept(",") {
				break
			}
		}
		p.expect("}")
		return m
	case "/":
		return p.pathLit()
	}
	p.fail("unexpected %q", t.text)
	return nil
}

// pathLit scans /a/$(expr)/b from the source.
func (p *parser) pathLit() Expr {
	pl := &PathLit{L: p.tok.line}
	p.pos = p.tok.pos
	for p.pos < len(p.src) && p.src[p.pos] == '/' {
		p.pos++
		if strings.HasPrefix(p.src[p.pos:], "$(") {
			p.pos += 2
			p.tok = p.lex()
			e := p.expr()
			if !p.is(")") {
				p.fail("want ) after $(, got %q", p.tok.text)
			}
			p.pos = p.tok.pos + 1
			pl.Parts = append(pl.Parts, PathPart{Expr: e})
			continue
		}
		start := p.pos
		if strings.HasPrefix(p.src[p.pos:], "(default)") {
			p.pos += len("(default)") // the name of the default database
		}
		for p.pos < len(p.src) && (isIdentChar(p.src[p.pos]) || strings.ContainsRune("-.~%", rune(p.src[p.pos]))) {
			p.pos++
		}
		if p.pos == start {
			p.fail("empty segment in path")
		}
		pl.Parts = append(pl.Parts, PathPart{Lit: p.src[start:p.pos]})
	}
	p.tok = p.lex()
	return pl
}
