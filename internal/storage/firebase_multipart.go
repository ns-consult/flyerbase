package storage

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strings"
)

// firebaseMultipart reads the SDK's multipart/related body. A line that only
// looks like the boundary, such as --boundary--extra, stays in the part.
type firebaseMultipart struct {
	r        *bufio.Reader
	boundary string
	left     []byte // bytes read past a delimiter, for the next part
	started  bool
	closed   bool
	part     *firebasePart
}

type firebasePart struct {
	Header textproto.MIMEHeader
	mr     *firebaseMultipart
	buf    []byte
	eof    bool
	done   bool
}

func newFirebaseMultipart(r io.Reader, boundary string) *firebaseMultipart {
	return &firebaseMultipart{r: bufio.NewReader(r), boundary: boundary}
}

func (m *firebaseMultipart) nextPart() (*firebasePart, error) {
	if m.part != nil && !m.part.done {
		if _, err := io.Copy(io.Discard, m.part); err != nil {
			return nil, err
		}
	}
	if m.closed {
		return nil, io.EOF
	}
	if !m.started {
		if err := m.readFirstBoundary(); err != nil {
			return nil, err
		}
		m.started = true
		if m.closed {
			return nil, io.EOF
		}
	}
	h, err := m.readHeaders()
	if err != nil {
		return nil, err
	}
	m.part = &firebasePart{Header: h, mr: m}
	return m.part, nil
}

func (m *firebaseMultipart) readFirstBoundary() error {
	for {
		line, err := m.readLine()
		if err != nil && len(line) == 0 {
			return fmt.Errorf("%w: missing opening boundary", errFirebaseMultipart)
		}
		kind := m.boundaryKind(bytes.TrimRight(line, "\r\n"))
		switch kind {
		case delimNext:
			return nil
		case delimClose:
			m.closed = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: missing opening boundary", errFirebaseMultipart)
		}
	}
}

func (m *firebaseMultipart) readHeaders() (textproto.MIMEHeader, error) {
	h := textproto.MIMEHeader{}
	for {
		line, err := m.readLine()
		if err != nil && len(line) == 0 {
			return nil, fmt.Errorf("%w: truncated part headers", errFirebaseMultipart)
		}
		trim := bytes.TrimRight(line, "\r\n")
		if len(trim) == 0 {
			if err != nil {
				return nil, fmt.Errorf("%w: truncated part headers", errFirebaseMultipart)
			}
			return h, nil
		}
		key, val, ok := strings.Cut(string(trim), ":")
		if !ok || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("%w: malformed part header", errFirebaseMultipart)
		}
		h.Add(strings.TrimSpace(key), strings.TrimSpace(val))
		if err != nil {
			return nil, fmt.Errorf("%w: truncated part headers", errFirebaseMultipart)
		}
	}
}

func (p *firebasePart) Read(dst []byte) (int, error) {
	if p.done {
		return 0, io.EOF
	}
	if len(dst) == 0 {
		return 0, nil
	}
	needle := []byte("\r\n--" + p.mr.boundary)
	for {
		if i := bytes.Index(p.buf, needle); i >= 0 {
			rest := p.buf[i+len(needle):]
			kind, n, ready := p.mr.classifyAfterBoundary(rest, p.eof)
			if !ready {
				if err := p.fill(); err != nil {
					return 0, err
				}
				continue
			}
			if kind == delimNone {
				// The lookalike belongs to the file: emit through the first byte and keep looking.
				n := copy(dst, p.buf[:i+1])
				p.buf = p.buf[n:]
				return n, nil
			}
			if i > 0 {
				n := copy(dst, p.buf[:i])
				p.buf = p.buf[n:]
				return n, nil
			}
			p.mr.left = append([]byte(nil), p.buf[len(needle)+n:]...)
			p.buf = nil
			p.done = true
			p.mr.part = nil
			if kind == delimClose {
				p.mr.closed = true
			}
			return 0, io.EOF
		}
		keep := len(needle) - 1
		if len(p.buf) > keep {
			n := copy(dst, p.buf[:len(p.buf)-keep])
			p.buf = p.buf[n:]
			return n, nil
		}
		if p.eof {
			return 0, fmt.Errorf("%w: truncated part", errFirebaseMultipart)
		}
		if err := p.fill(); err != nil {
			return 0, err
		}
	}
}

func (p *firebasePart) fill() error {
	if len(p.mr.left) > 0 {
		p.buf = append(p.buf, p.mr.left...)
		p.mr.left = nil
		return nil
	}
	tmp := make([]byte, 32<<10)
	n, err := p.mr.r.Read(tmp)
	if n > 0 {
		p.buf = append(p.buf, tmp[:n]...)
	}
	if errors.Is(err, io.EOF) {
		p.eof = true
		return nil
	}
	return err
}

func (m *firebaseMultipart) readLine() ([]byte, error) {
	var line []byte
	for {
		if len(m.left) > 0 {
			i := bytes.IndexByte(m.left, '\n')
			if i >= 0 {
				line = append(line, m.left[:i+1]...)
				m.left = m.left[i+1:]
				return line, nil
			}
			line = append(line, m.left...)
			m.left = nil
		}
		b, err := m.r.ReadByte()
		if err != nil {
			return line, err
		}
		line = append(line, b)
		if b == '\n' {
			return line, nil
		}
	}
}

func (p *firebasePart) Close() error {
	if p.done {
		return nil
	}
	_, err := io.Copy(io.Discard, p)
	return err
}

type delimKind int

const (
	delimNone delimKind = iota
	delimNext
	delimClose
)

func (m *firebaseMultipart) boundaryKind(line []byte) delimKind {
	prefix := []byte("--" + m.boundary)
	if !bytes.HasPrefix(line, prefix) {
		return delimNone
	}
	rest := line[len(prefix):]
	if bytes.HasPrefix(rest, []byte("--")) {
		if onlyLWSP(rest[2:]) {
			return delimClose
		}
		return delimNone
	}
	if onlyLWSP(rest) {
		return delimNext
	}
	return delimNone
}

func onlyLWSP(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' {
			return false
		}
	}
	return true
}

// classifyAfterBoundary reads what follows the boundary itself. n is how many
// of rest belong to the delimiter. ready is false when more bytes are needed.
func (m *firebaseMultipart) classifyAfterBoundary(rest []byte, eof bool) (kind delimKind, n int, ready bool) {
	if bytes.HasPrefix(rest, []byte("--")) {
		i := 2
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
			i++
		}
		if i == len(rest) {
			if eof {
				return delimClose, i, true
			}
			return delimNone, 0, false
		}
		if rest[i] == '\n' {
			return delimClose, i + 1, true
		}
		if rest[i] == '\r' {
			if i+1 == len(rest) {
				if eof {
					return delimNone, 0, true
				}
				return delimNone, 0, false
			}
			if rest[i+1] == '\n' {
				return delimClose, i + 2, true
			}
		}
		return delimNone, 0, true
	}
	if len(rest) == 0 {
		if eof {
			return delimNone, 0, true
		}
		return delimNone, 0, false
	}
	if rest[0] == '-' {
		if len(rest) == 1 && !eof {
			return delimNone, 0, false
		}
		return delimNone, 0, true
	}
	i := 0
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
		i++
	}
	if i == len(rest) {
		if eof {
			return delimNone, 0, true
		}
		return delimNone, 0, false
	}
	if rest[i] == '\n' {
		return delimNext, i + 1, true
	}
	if rest[i] == '\r' {
		if i+1 == len(rest) {
			if eof {
				return delimNone, 0, true
			}
			return delimNone, 0, false
		}
		if rest[i+1] == '\n' {
			return delimNext, i + 2, true
		}
	}
	return delimNone, 0, true
}

var errFirebaseMultipart = errors.New("malformed multipart body")
