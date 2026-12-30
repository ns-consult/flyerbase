package firestore

import "strings"

// try runs f, and returns the syntax error that stopped it.
func (p *parser) try(f func()) (err *SyntaxError) {
	defer func() {
		if r := recover(); r != nil {
			se, ok := r.(*SyntaxError)
			if !ok {
				panic(r)
			}
			err = se
		}
	}()
	f()
	return nil
}

// condOrUnread reads the condition that begins at from. If it can't, or something is
// left behind what it can read, the whole condition is an Unread.
func (p *parser) condOrUnread(from, line int) Expr {
	var e Expr
	err := p.try(func() {
		p.next()
		e = p.expr()
		if !p.is(";") && !p.is("}") && p.tok.kind != tokEOF && !startsStatement(p.tok.text) {
			p.fail("unexpected %q", p.tok.text)
		}
	})
	if err == nil {
		return e
	}
	p.pos, p.peek = p.condEnd(from), nil
	p.next()
	return &Unread{L: line, Why: err.Msg}
}

// functionOrUnread reads a function. One that it can't read has an Unread for its value.
func (p *parser) functionOrUnread() *Func {
	from, line := p.tok.pos, p.tok.line
	var f *Func
	err := p.try(func() { f = p.function() })
	if err == nil {
		return f
	}
	p.pos, p.peek = from+len("function"), nil
	p.next()
	name := p.ident()
	depth := 0
	for at := from; ; {
		switch at = p.skipQuoted(at); {
		case at >= len(p.src):
			panic(err) // it has no end
		case p.src[at] == '{':
			depth++
		case p.src[at] == '}':
			depth--
			if depth <= 0 {
				p.pos = at + 1
				p.next()
				return &Func{Line: line, Name: name, Return: &Unread{L: line, Why: err.Msg}}
			}
		}
		at++
	}
}

func startsStatement(word string) bool {
	return word == "allow" || word == "match" || word == "function"
}

// condEnd is where the condition that begins at at ends: at a semicolon, at the brace that
// closes the match, or where the next statement begins if the semicolon was left out.
func (p *parser) condEnd(at int) int {
	var open []byte
	word := false // the character before belongs to the same word, or is its dot
	for {
		if next := p.skipQuoted(at); next != at {
			at, word = next, false
			continue
		}
		if at >= len(p.src) {
			return at
		}
		c := p.src[at]
		switch c {
		case ';':
			return at
		case '(', '[', '{':
			open = append(open, c)
		case ')', ']':
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		case '}':
			if len(open) == 0 || open[len(open)-1] != '{' {
				return at
			}
			open = open[:len(open)-1]
		}
		if !word && len(open) == 0 && isIdentStart(c) {
			end := at
			for end < len(p.src) && isIdentChar(p.src[end]) {
				end++
			}
			if startsStatement(p.src[at:end]) {
				return at
			}
		}
		word = isIdentChar(c) || c == '.'
		at++
	}
}

// skipQuoted is at, or the end of the text in quotes or the comment that begins there. A text
// without an end goes on to the end of its line.
func (p *parser) skipQuoted(at int) int {
	rest := p.src[at:]
	switch {
	case strings.HasPrefix(rest, "//"):
		if n := strings.IndexByte(rest, '\n'); n >= 0 {
			return at + n
		}
		return len(p.src)
	case strings.HasPrefix(rest, "/*"):
		if n := strings.Index(rest[2:], "*/"); n >= 0 {
			return at + 2 + n + 2
		}
		return len(p.src)
	case rest != "" && (rest[0] == '\'' || rest[0] == '"'):
		for i := 1; i < len(rest); i++ {
			switch rest[i] {
			case '\\':
				i++
			case '\n':
				return at + i
			case rest[0]:
				return at + i + 1
			}
		}
		return len(p.src)
	}
	return at
}
