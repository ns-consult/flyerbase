package dataapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type whereverQueryDoc struct {
	Path string
	Data map[string]any
	Seq  uint64
}

// whereverQueryPG is a minimal in-memory Postgres wire-protocol server supporting pgx simple_protocol queries from projection.Store.
type whereverQueryPG struct {
	mu      sync.Mutex
	docs    []whereverQueryDoc
	applied uint64
	sqls    []string
}

func newWhereverQueryPG(t *testing.T, docs []whereverQueryDoc) (*whereverQueryPG, *projection.Store) {
	t.Helper()
	s := &whereverQueryPG{docs: slices.Clone(docs), applied: uint64(len(docs))}
	cfg, err := pgxpool.ParseConfig("postgres://test@127.0.0.1/test?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		wg.Go(func() { defer func() { _ = peer.Close() }(); s.serveConn(peer) })
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close(); wg.Wait() })
	return s, &projection.Store{Pool: pool}
}

func (s *whereverQueryPG) serveConn(c net.Conn) {
	be := pgproto3.NewBackend(c, c)
	msg, err := be.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := msg.(*pgproto3.SSLRequest); ok {
		if _, err := c.Write([]byte{'N'}); err != nil {
			return
		}
		if _, err := be.ReceiveStartupMessage(); err != nil {
			return
		}
	}
	for _, m := range []pgproto3.BackendMessage{
		&pgproto3.AuthenticationOk{},
		&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"},
		&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"},
		&pgproto3.ParameterStatus{Name: "DateStyle", Value: "ISO, MDY"},
		&pgproto3.ReadyForQuery{TxStatus: 'I'},
	} {
		be.Send(m)
	}
	if err := be.Flush(); err != nil {
		return
	}
	txStatus := byte('I')
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		switch x := m.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			txStatus = s.handleSQL(be, x.String, txStatus)
			if err := be.Flush(); err != nil {
				return
			}
		}
	}
}

// whereverPlain is a query's SQL with the document path where the order goes by a
// key of it, so that this fixture works however documents are ordered: a key is
// a function of the path, whole or cut, and a bound has another byte for each
// slash, or is that in hex digits with two added to every other byte.
func whereverPlain(sql string) string {
	sql = whereverPlainKey.ReplaceAllString(sql, "path")
	return whereverPlainBound.ReplaceAllStringFunc(sql, func(lit string) string {
		bound := whereverPlainBound.FindStringSubmatch(lit)[1]
		if raw, err := hex.DecodeString(bound); err == nil && slices.Contains(raw, 1) {
			for i := range raw {
				if raw[i] != 1 {
					raw[i] -= 2
				}
			}
			bound = string(raw)
		}
		return "'" + strings.ReplaceAll(bound, "\x01", "/") + "'::text"
	})
}

var (
	whereverPlainKey   = regexp.MustCompile(`left\(fb_\w+\(path\), \d+\)|fb_\w+\(path\)`)
	whereverPlainBound = regexp.MustCompile(`'([^']*)' *::text\b`)
)

func (s *whereverQueryPG) handleSQL(be *pgproto3.Backend, raw string, txStatus byte) byte {
	q := whereverPlain(strings.TrimSpace(raw))
	up := strings.ToUpper(q)
	switch {
	case strings.HasPrefix(up, "BEGIN"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		return 'T'
	case strings.HasPrefix(up, "COMMIT"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return 'I'
	case strings.HasPrefix(up, "ROLLBACK"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return 'I'
	case strings.Contains(q, "FROM projection_generations"):
		s.mu.Lock()
		app := s.applied
		s.mu.Unlock()
		fields := []pgproto3.FieldDescription{{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8}}
		row := [][]byte{[]byte(strconv.FormatUint(app, 10))}
		if strings.Contains(q, "projection_shard_applied") { // the shards' numbers too, and there are none
			for _, name := range []string{"shards", "seqs"} {
				fields = append(fields, pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: 1016, DataTypeSize: -1})
				row = append(row, []byte("{}"))
			}
		}
		be.Send(&pgproto3.RowDescription{Fields: fields})
		be.Send(&pgproto3.DataRow{Values: row})
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	case strings.HasPrefix(up, "WITH BASE AS"):
		s.mu.Lock()
		s.sqls = append(s.sqls, q)
		docs := slices.Clone(s.docs)
		s.mu.Unlock()
		s.execAggregate(be, q, docs, txStatus)
		return txStatus
	case strings.Contains(q, "FROM documents"):
		s.mu.Lock()
		s.sqls = append(s.sqls, q)
		docs := slices.Clone(s.docs)
		s.mu.Unlock()
		s.execSelect(be, q, docs, txStatus)
		return txStatus
	default:
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: "unsupported SQL: " + q})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	}
}

func (s *whereverQueryPG) execSelect(be *pgproto3.Backend, q string, docs []whereverQueryDoc, txStatus byte) {
	where, limit, extraFields, err := whereverParseSelect(q)
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: err.Error()})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return
	}
	matched, err := whereverFilterDocs(docs, where)
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: err.Error()})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return
	}
	whereverOrder(matched, q)
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	fields := []pgproto3.FieldDescription{
		{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
		{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
		{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
		{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
		{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
		{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
	}
	for i := range extraFields {
		fields = append(fields, pgproto3.FieldDescription{
			Name: []byte(fmt.Sprintf("ord_%d", i)), DataTypeOID: 3802, DataTypeSize: -1, Format: 0,
		})
	}
	be.Send(&pgproto3.RowDescription{Fields: fields})
	now := "2026-12-29 12:00:00+00"
	for _, d := range matched {
		raw, _ := json.Marshal(d.Data)
		row := [][]byte{
			[]byte(d.Path),
			raw,
			[]byte(strconv.FormatUint(d.Seq, 10)),
			[]byte(now),
			[]byte(now),
			nil,
		}
		for _, ef := range extraFields {
			v, _ := whereverLookupField(d.Data, ef)
			b, _ := json.Marshal(v)
			row = append(row, b)
		}
		be.Send(&pgproto3.DataRow{Values: row})
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(matched)))})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
}

func (s *whereverQueryPG) execAggregate(be *pgproto3.Backend, q string, docs []whereverQueryDoc, txStatus byte) {
	// WITH base AS (SELECT data, types FROM documents WHERE <where>[ ORDER BY ... LIMIT N]) SELECT <cols>
	baseStart := strings.Index(q, "WHERE ")
	outerIdx := strings.LastIndex(q, ")\nSELECT ")
	sepLen := len(")\nSELECT ")
	if outerIdx < 0 {
		outerIdx = strings.LastIndex(q, ") SELECT ")
		sepLen = len(") SELECT ")
	}
	if baseStart < 0 || outerIdx < 0 || outerIdx <= baseStart {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: "bad aggregate SQL: " + q})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return
	}
	wherePart := q[baseStart+len("WHERE ") : outerIdx]
	limit := 0
	if ordIdx := strings.Index(wherePart, " ORDER BY "); ordIdx >= 0 {
		tail := wherePart[ordIdx:]
		wherePart = wherePart[:ordIdx]
		if limIdx := strings.Index(tail, " LIMIT "); limIdx >= 0 {
			limit, _ = strconv.Atoi(strings.TrimSpace(tail[limIdx+len(" LIMIT "):]))
		}
	}
	matched, err := whereverFilterDocs(docs, wherePart)
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: err.Error()})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return
	}
	whereverOrder(matched, q)
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}

	colsSQL := whereverSplitTopLevel(q[outerIdx+sepLen:], ',')
	fields := make([]pgproto3.FieldDescription, len(colsSQL))
	row := make([][]byte, len(colsSQL))
	for i, col := range colsSQL {
		col = strings.TrimSpace(col)
		switch {
		case strings.Contains(col, "count(*)") && !strings.Contains(col, "sum("):
			fields[i] = pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("c%d", i)), DataTypeOID: 20, DataTypeSize: 8, Format: 0}
			n := len(matched)
			if limIdx := strings.Index(col, " LIMIT "); limIdx >= 0 {
				rest := col[limIdx+len(" LIMIT "):]
				if end := strings.IndexByte(rest, ')'); end >= 0 {
					if upTo, err := strconv.Atoi(strings.TrimSpace(rest[:end])); err == nil && n > upTo {
						n = upTo
					}
				}
			}
			row[i] = []byte(strconv.Itoa(n))
		case strings.Contains(col, "coalesce(sum("):
			fields[i] = pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("s%d", i)), DataTypeOID: 25, DataTypeSize: -1, Format: 0}
			segs := whereverExtractFieldPath(col)
			var sum float64
			for _, d := range matched {
				if v, ok := whereverLookupField(d.Data, segs); ok {
					if f, ok := whereverToFloat(v); ok {
						sum += f
					}
				}
			}
			row[i] = []byte(whereverFmtNum(sum))
		case strings.Contains(col, "|| ' ' || count("):
			fields[i] = pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("a%d", i)), DataTypeOID: 25, DataTypeSize: -1, Format: 0}
			segs := whereverExtractFieldPath(col)
			var sum float64
			var cnt int
			for _, d := range matched {
				if v, ok := whereverLookupField(d.Data, segs); ok {
					if f, ok := whereverToFloat(v); ok {
						sum += f
						cnt++
					}
				}
			}
			if cnt == 0 {
				row[i] = nil
			} else {
				row[i] = []byte(fmt.Sprintf("%s %d", whereverFmtNum(sum), cnt))
			}
		default:
			be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: "unknown aggregate column: " + col})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			return
		}
	}
	be.Send(&pgproto3.RowDescription{Fields: fields})
	be.Send(&pgproto3.DataRow{Values: row})
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
}

// The ordered fixtures use one numeric field with the document path as
// tie-breaker. Sort the filtered rows before applying either kind of limit.
func whereverOrder(docs []whereverQueryDoc, sql string) {
	_, order, _ := strings.Cut(sql, " ORDER BY ")
	order, _, _ = strings.Cut(order, " LIMIT ")
	field := whereverExtractFieldPath(order)
	first, _, _ := strings.Cut(order, ", path ")
	slices.SortFunc(docs, func(a, b whereverQueryDoc) int {
		if len(field) > 0 {
			av, _ := whereverLookupField(a.Data, field)
			bv, _ := whereverLookupField(b.Data, field)
			x, _ := whereverToFloat(av)
			y, _ := whereverToFloat(bv)
			if c := cmp.Compare(x, y); c != 0 {
				if strings.HasSuffix(first, " DESC") {
					return -c
				}
				return c
			}
		}
		if strings.HasSuffix(order, " DESC") {
			return strings.Compare(b.Path, a.Path)
		}
		return strings.Compare(a.Path, b.Path)
	})
}

func whereverParseSelect(q string) (where string, limit int, extraFields [][]string, err error) {
	fromIdx := strings.Index(q, " FROM documents ")
	if fromIdx < 0 {
		return "", 0, nil, fmt.Errorf("unexpected SELECT: %s", q)
	}
	selCols := whereverSplitTopLevel(strings.TrimPrefix(q[:fromIdx], "SELECT "), ',')
	for i := 6; i < len(selCols); i++ {
		extraFields = append(extraFields, whereverExtractFieldPath(selCols[i]))
	}
	rest := q[fromIdx+len(" FROM documents "):]
	whereIdx := strings.Index(rest, "WHERE ")
	if whereIdx < 0 {
		return "true", 0, extraFields, nil
	}
	rest = rest[whereIdx+len("WHERE "):]
	if ordIdx := strings.Index(rest, " ORDER BY "); ordIdx >= 0 {
		tail := rest[ordIdx:]
		rest = rest[:ordIdx]
		if limIdx := strings.Index(tail, " LIMIT "); limIdx >= 0 {
			limit, _ = strconv.Atoi(strings.TrimSpace(tail[limIdx+len(" LIMIT "):]))
		}
	} else if limIdx := strings.Index(rest, " LIMIT "); limIdx >= 0 {
		limit, _ = strconv.Atoi(strings.TrimSpace(rest[limIdx+len(" LIMIT "):]))
		rest = rest[:limIdx]
	}
	return strings.TrimSpace(rest), limit, extraFields, nil
}

func whereverSplitTopLevel(s string, sep byte) []string {
	var out []string
	depth, inStr, start := 0, false, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if inStr && i+1 < len(s) && s[i+1] == '\'' {
				i++
			} else {
				inStr = !inStr
			}
		case '(':
			if !inStr {
				depth++
			}
		case ')':
			if !inStr {
				depth--
			}
		case sep:
			if !inStr && depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func whereverExtractFieldPath(expr string) []string {
	idx := strings.Index(expr, "#> '{")
	if idx < 0 {
		return nil
	}
	rest := expr[idx+len("#> '{"):]
	end := strings.Index(rest, "}'")
	if end < 0 {
		return nil
	}
	return whereverParsePGArray(rest[:end])
}

func whereverParsePGArray(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			switch {
			case c == '\\' && i+1 < len(s):
				i++
				cur.WriteByte(s[i])
			case c == '"':
				inQuote = false
			default:
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case ',':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if cur.Len() > 0 || len(out) > 0 {
		out = append(out, cur.String())
	}
	return out
}

func whereverLookupField(data map[string]any, segs []string) (any, bool) {
	var cur any = data
	for _, seg := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[seg]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func whereverToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func whereverFmtNum(f float64) string {
	if math.Trunc(f) == f {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// --- Lightweight SQL WHERE evaluator for query.Compile / CompileAggregate ---

type whereverTok struct {
	kind string // ident, str, num, op, lparen, rparen, comma, eof
	val  string
}

func whereverLexSQL(s string) []whereverTok {
	var toks []whereverTok
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		// Skip ::type casts and COLLATE "C".
		if c == ':' && i+1 < len(s) && s[i+1] == ':' {
			i += 2
			for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '[' || s[i] == ']' || s[i] == '_') {
				i++
			}
			continue
		}
		escapes := (c == 'E' || c == 'e') && i+1 < len(s) && s[i+1] == '\''
		if escapes {
			i++
			c = '\''
		}
		if c == '\'' {
			i++
			var b strings.Builder
			for i < len(s) {
				if s[i] == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						b.WriteByte('\'')
						i += 2
						continue
					}
					i++
					break
				}
				if escapes && s[i] == '\\' && i+1 < len(s) {
					i++
					switch s[i] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					case 'r':
						b.WriteByte('\r')
					default:
						b.WriteByte(s[i])
					}
					i++
					continue
				}
				b.WriteByte(s[i])
				i++
			}
			toks = append(toks, whereverTok{"str", b.String()})
			continue
		}
		if c == '"' {
			i++
			start := i
			for i < len(s) && s[i] != '"' {
				i++
			}
			val := s[start:i]
			if i < len(s) {
				i++
			}
			toks = append(toks, whereverTok{"ident", val})
			continue
		}
		if c == '(' {
			toks = append(toks, whereverTok{"lparen", "("})
			i++
			continue
		}
		if c == ')' {
			toks = append(toks, whereverTok{"rparen", ")"})
			i++
			continue
		}
		if c == ',' {
			toks = append(toks, whereverTok{"comma", ","})
			i++
			continue
		}
		if i+1 < len(s) {
			two := s[i : i+2]
			if two == "<>" || two == "!=" || two == "<=" || two == ">=" || two == "@>" || two == "#>" {
				toks = append(toks, whereverTok{"op", two})
				i += 2
				continue
			}
		}
		if c == '=' || c == '<' || c == '>' {
			toks = append(toks, whereverTok{"op", string(c)})
			i++
			continue
		}
		if (c >= '0' && c <= '9') || (c == '-' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9') {
			start := i
			i++
			for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
				i++
			}
			toks = append(toks, whereverTok{"num", s[start:i]})
			continue
		}
		start := i
		for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
			i++
		}
		if i == start {
			i++
			continue
		}
		word := s[start:i]
		if strings.EqualFold(word, "COLLATE") {
			// Skip following "C"
			for i < len(s) && s[i] == ' ' {
				i++
			}
			if i < len(s) && s[i] == '"' {
				i++
				for i < len(s) && s[i] != '"' {
					i++
				}
				if i < len(s) {
					i++
				}
			}
			continue
		}
		toks = append(toks, whereverTok{"ident", word})
	}
	toks = append(toks, whereverTok{"eof", ""})
	return toks
}

type whereverEvalSQL struct {
	toks []whereverTok
	pos  int
	doc  whereverQueryDoc
}

func whereverFilterDocs(docs []whereverQueryDoc, where string) ([]whereverQueryDoc, error) {
	toks := whereverLexSQL(where)
	var out []whereverQueryDoc
	for _, d := range docs {
		p := &whereverEvalSQL{toks: toks, doc: d}
		ok, err := p.parseOr()
		if err != nil {
			return nil, fmt.Errorf("eval %q: %w", where, err)
		}
		if ok {
			out = append(out, d)
		}
	}
	return out, nil
}

func (p *whereverEvalSQL) peek() whereverTok { return p.toks[p.pos] }
func (p *whereverEvalSQL) next() whereverTok { t := p.toks[p.pos]; p.pos++; return t }

func (p *whereverEvalSQL) parseOr() (bool, error) {
	left, err := p.parseAnd()
	if err != nil {
		return false, err
	}
	for p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "OR") {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return false, err
		}
		left = left || right
	}
	return left, nil
}

func (p *whereverEvalSQL) parseAnd() (bool, error) {
	left, err := p.parseNot()
	if err != nil {
		return false, err
	}
	for p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "AND") {
		p.next()
		right, err := p.parseNot()
		if err != nil {
			return false, err
		}
		left = left && right
	}
	return left, nil
}

func (p *whereverEvalSQL) parseNot() (bool, error) {
	if p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "NOT") {
		p.next()
		v, err := p.parseNot()
		return !v, err
	}
	return p.parseAtom()
}

func (p *whereverEvalSQL) parseAtom() (bool, error) {
	t := p.peek()
	if t.kind == "lparen" {
		// Could be a parenthesized boolean expression OR a field expression like (data #> '{userId}') ...
		if p.pos+2 < len(p.toks) && p.toks[p.pos+1].kind == "ident" && p.toks[p.pos+1].val == "data" && p.toks[p.pos+2].val == "#>" {
			return p.parseFieldPred()
		}
		p.next()
		v, err := p.parseOr()
		if err != nil {
			return false, err
		}
		if p.peek().kind == "rparen" {
			p.next()
		}
		return v, nil
	}
	if t.kind != "ident" {
		return false, fmt.Errorf("unexpected token %+v", t)
	}
	switch strings.ToLower(t.val) {
	case "true":
		p.next()
		return true, nil
	case "false":
		p.next()
		return false, nil
	case "deleted":
		p.next()
		return false, nil
	case "path":
		p.next()
		op, val := p.next(), p.next()
		return whereverCmpStr(p.doc.Path, val.val, op.val), nil
	case "collection_group":
		p.next()
		op := p.next()
		val := p.next()
		if op.val != "=" {
			return false, fmt.Errorf("collection_group op %s", op.val)
		}
		coll := path.Dir(p.doc.Path)
		group := path.Base(coll)
		return group == val.val, nil
	case "coalesce":
		p.next() // coalesce
		p.next() // (
		v, err := p.parseOr()
		if err != nil {
			return false, err
		}
		if p.peek().kind == "comma" {
			p.next()
			_, _ = p.parseOr()
		}
		if p.peek().kind == "rparen" {
			p.next()
		}
		return v, nil
	case "fb_group":
		p.next() // fb_group
		p.skipParens()
		op := p.next()
		val := p.next()
		if op.val != "=" {
			return false, fmt.Errorf("fb_group op %s", op.val)
		}
		coll := path.Dir(p.doc.Path)
		group := path.Base(coll)
		return group == val.val, nil
	case "collection":
		p.next()
		op := p.next()
		val := p.next()
		coll := path.Dir(p.doc.Path)
		if op.val == "=" {
			return coll == val.val, nil
		}
		return false, fmt.Errorf("collection op %s", op.val)
	case "starts_with":
		p.next() // starts_with
		p.next() // (
		p.next() // collection
		p.next() // ,
		val := p.next()
		p.next() // )
		return strings.HasPrefix(path.Dir(p.doc.Path), val.val), nil
	case "data":
		p.next() // data
		op := p.next()
		val := p.next()
		if op.val != "@>" {
			return false, fmt.Errorf("data op %s", op.val)
		}
		var sub map[string]any
		if err := json.Unmarshal([]byte(val.val), &sub); err != nil {
			return false, err
		}
		return whereverMapContains(p.doc.Data, sub), nil
	case "jsonb_typeof":
		p.next()
		p.next() // (
		segs := p.parseFieldRef()
		p.next() // )
		op := p.next()
		val := p.next()
		v, ok := whereverLookupField(p.doc.Data, segs)
		typ := whereverJSONType(v, ok)
		if op.val == "<>" || op.val == "!=" {
			return ok && typ != val.val, nil
		}
		return ok && typ == val.val, nil
	case "fb_rank":
		p.next()
		p.next() // (
		segs := p.parseFieldRef()
		p.skipToCloseParen()
		op := p.next()
		rhs := p.next()
		v, ok := whereverLookupField(p.doc.Data, segs)
		if !ok {
			return false, nil
		}
		wantRank, _ := strconv.Atoi(rhs.val)
		if rhs.val == "fb_rank" {
			p.next()
			var cursor any
			if err := json.Unmarshal([]byte(p.next().val), &cursor); err != nil {
				return false, err
			}
			p.skipToCloseParen()
			wantRank = whereverValueRank(cursor)
		}
		return whereverCmpInt(whereverValueRank(v), wantRank, op.val), nil
	case "fb_key":
		p.next()
		p.next() // (
		segs := p.parseFieldRef()
		p.skipToCloseParen()
		op := p.next()
		rhs := p.next()
		v, ok := whereverLookupField(p.doc.Data, segs)
		if !ok {
			return false, nil
		}
		if rhs.val == "fb_key" {
			p.next()
			var cursor any
			if err := json.Unmarshal([]byte(p.next().val), &cursor); err != nil {
				return false, err
			}
			p.skipToCloseParen()
			rhs.val, _ = cursor.(string)
		}
		sv, _ := v.(string)
		return whereverCmpStr(sv, rhs.val, op.val), nil
	case "fb_str":
		p.next()
		p.next() // (
		segs := p.parseFieldRef()
		p.skipToCloseParen()
		op := p.next()
		rhs := p.next()
		v, ok := whereverLookupField(p.doc.Data, segs)
		if !ok {
			return false, nil
		}
		sv, isStr := v.(string)
		if !isStr {
			return false, nil
		}
		return whereverCmpStr(sv, rhs.val, op.val), nil
	case "fb_val":
		p.next()
		p.next() // (
		segs := p.parseFieldRef()
		p.skipToCloseParen()
		op := p.next()
		// RHS may be fb_val('...'::jsonb, NULL) or '...'::jsonb
		rhsJSON := p.parseValRHS()
		v, ok := whereverLookupField(p.doc.Data, segs)
		if !ok {
			return false, nil
		}
		return whereverCmpJSONVal(v, rhsJSON, op.val), nil
	default:
		return false, fmt.Errorf("unknown SQL atom %q", t.val)
	}
}

func (p *whereverEvalSQL) parseFieldPred() (bool, error) {
	segs := p.parseFieldRef()
	v, ok := whereverLookupField(p.doc.Data, segs)
	if p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "IS") {
		p.next() // IS
		neg := false
		if p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "NOT") {
			p.next()
			neg = true
		}
		p.next() // NULL
		if neg {
			return ok, nil
		}
		return !ok, nil
	}
	op := p.next()
	if op.val != "=" {
		return false, fmt.Errorf("field op %s", op.val)
	}
	if p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "ANY") {
		p.next() // ANY
		p.next() // (
		arrTok := p.next()
		p.next() // )
		if !ok {
			return false, nil
		}
		for _, elem := range whereverParsePGArray(strings.TrimSuffix(strings.TrimPrefix(arrTok.val, "{"), "}")) {
			var want any
			if json.Unmarshal([]byte(elem), &want) == nil && whereverJSONEq(v, want) {
				return true, nil
			}
		}
		return false, nil
	}
	rhs := p.next()
	if !ok {
		return false, nil
	}
	var want any
	if err := json.Unmarshal([]byte(rhs.val), &want); err != nil {
		return false, err
	}
	return whereverJSONEq(v, want), nil
}

func (p *whereverEvalSQL) parseFieldRef() []string {
	p.next() // (
	p.next() // data
	p.next() // #>
	arr := p.next()
	p.next() // )
	return whereverParsePGArray(strings.TrimSuffix(strings.TrimPrefix(arr.val, "{"), "}"))
}

func (p *whereverEvalSQL) parseValRHS() any {
	if p.peek().kind == "ident" && strings.EqualFold(p.peek().val, "fb_val") {
		p.next()
		p.next() // (
		s := p.next()
		p.skipToCloseParen()
		var v any
		_ = json.Unmarshal([]byte(s.val), &v)
		if _, isStr := v.(string); isStr {
			return nil
		}
		return v
	}
	s := p.next()
	var v any
	_ = json.Unmarshal([]byte(s.val), &v)
	return v
}

func (p *whereverEvalSQL) skipParens() {
	if p.peek().kind != "lparen" {
		return
	}
	p.next()
	p.skipToCloseParen()
}

func (p *whereverEvalSQL) skipToCloseParen() {
	depth := 1
	for depth > 0 && p.peek().kind != "eof" {
		t := p.next()
		switch t.kind {
		case "lparen":
			depth++
		case "rparen":
			depth--
		}
	}
}

func whereverMapContains(doc, sub map[string]any) bool {
	for k, sv := range sub {
		dv, ok := doc[k]
		if !ok {
			return false
		}
		if sm, ok := sv.(map[string]any); ok {
			dm, ok := dv.(map[string]any)
			if !ok || !whereverMapContains(dm, sm) {
				return false
			}
			continue
		}
		if !whereverJSONEq(dv, sv) {
			return false
		}
	}
	return true
}

func whereverJSONEq(a, b any) bool {
	if af, ok1 := whereverToFloat(a); ok1 {
		if bf, ok2 := whereverToFloat(b); ok2 {
			return af == bf
		}
	}
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb)
}

func whereverJSONType(v any, ok bool) string {
	if !ok || v == nil {
		return "null"
	}
	switch v.(type) {
	case bool:
		return "boolean"
	case int, int64, float64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "null"
}

func whereverValueRank(v any) int {
	switch v.(type) {
	case nil:
		return 0
	case bool:
		return 1
	case int, int64, float64, json.Number:
		return 2
	case string:
		return 3
	case []any:
		return 4
	case map[string]any:
		return 5
	}
	return 0
}

func whereverCmpInt(a, b int, op string) bool {
	switch op {
	case "=":
		return a == b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	}
	return false
}

func whereverCmpStr(a, b, op string) bool {
	switch op {
	case "=":
		return a == b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	}
	return false
}

func whereverCmpJSONVal(a, b any, op string) bool {
	if op == "<>" {
		return !whereverCmpJSONVal(a, b, "=")
	}
	if _, isStr := a.(string); isStr {
		// In fb_val, strings collapse to null::jsonb; equality with null holds.
		return op == "=" && b == nil
	}
	if af, ok1 := whereverToFloat(a); ok1 {
		if bf, ok2 := whereverToFloat(b); ok2 {
			switch op {
			case "=":
				return af == bf
			case "<":
				return af < bf
			case "<=":
				return af <= bf
			case ">":
				return af > bf
			case ">=":
				return af >= bf
			}
		}
		if b == nil && op == ">" {
			return true
		}
		return false
	}
	if op == "=" {
		return whereverJSONEq(a, b)
	}
	return false
}

// --- Test harness for Item 2 ---

type whereverQueryFixture struct {
	t   *testing.T
	api *API
}

func newWhereverQueryFixture(t *testing.T, docs []whereverQueryDoc, ruleLines ...string) *whereverQueryFixture {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(ruleLines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("expected all allows translated, got %d/%d:\n%s", r.Translated, r.Allows, r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, st := newWhereverQueryPG(t, docs)
	api := &API{
		Store:              st,
		Rules:              rules.New(rs),
		Firestore:          m,
		AllowUnindexed:     true,
		Source:             "//test/wherever-query",
		TrustPayloadHeader: true,
	}
	return &whereverQueryFixture{t: t, api: api}
}

func (f *whereverQueryFixture) post(who *Claims, endpoint string, body any) (int, map[string]any) {
	f.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	rec := httptest.NewRecorder()
	f.api.Handler().ServeHTTP(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		f.t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Code, out
}

func whereverPaths(out map[string]any) []string {
	paths := whereverOrderedPaths(out)
	slices.Sort(paths)
	return paths
}

func whereverOrderedPaths(out map[string]any) []string {
	docs, _ := out["documents"].([]any)
	paths := make([]string, 0, len(docs))
	for _, raw := range docs {
		if m, ok := raw.(map[string]any); ok {
			if p, ok := m["path"].(string); ok {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

func TestWhereverQueryDemo(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "feedback/top-a", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 1},
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "alice", "score": 20}, Seq: 2},
		{Path: "sessions/s1/feedback/f2", Data: map[string]any{"userId": "bob", "score": 50}, Seq: 3},
		{Path: "sessions/s2/feedback/f3", Data: map[string]any{"userId": "alice", "score": 30}, Seq: 4},
		{Path: "orgs/o1/sessions/s3/feedback/f4", Data: map[string]any{"userId": "bob", "score": 40}, Seq: 5},
		{Path: "sessions/s1/notes/n1", Data: map[string]any{"userId": "alice", "score": 99}, Seq: 6},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{path=**}/feedback/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; }`,
		`match /sessions/{s}/notes/{id} { allow list: if true; }`,
	)
	alice := &Claims{Sub: "alice"}
	work := &Claims{Sub: "worker", Kind: "workload"}
	say := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	say("rule: match /{path=**}/feedback/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; }")

	qSt, qOut := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10})
	say("  alice query feedback     -> HTTP %d docs=%v", qSt, whereverPaths(qOut))

	aSt, aOut := f.post(alice, "/v1/aggregate", map[string]any{
		"collectionGroup": "feedback",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
	})
	say("  alice aggregate feedback -> HTTP %d result=%v", aSt, aOut["result"])

	wqSt, wqOut := f.post(work, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10})
	say("  workload query feedback  -> HTTP %d docs=%d", wqSt, len(whereverPaths(wqOut)))

	waSt, waOut := f.post(work, "/v1/aggregate", map[string]any{
		"collectionGroup": "feedback",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
	})
	say("  workload agg feedback    -> HTTP %d result=%v", waSt, waOut["result"])

	nSt, _ := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "notes", "limit": 10})
	say("  fixed-only group notes   -> HTTP %d (refused as today)", nSt)

	wantAlice := []string{"feedback/top-a", "sessions/s1/feedback/f1", "sessions/s2/feedback/f3"}
	if qSt != http.StatusOK || !slices.Equal(whereverPaths(qOut), wantAlice) {
		t.Errorf("alice query: HTTP %d %v, want 200 %v", qSt, qOut, wantAlice)
	}
	resMap, _ := aOut["result"].(map[string]any)
	if aSt != http.StatusOK || resMap["n"] != float64(3) || resMap["total"] != float64(60) {
		t.Errorf("alice aggregate: HTTP %d %v, want n=3 total=60", aSt, aOut)
	}
	if wqSt != http.StatusOK || len(whereverPaths(wqOut)) != 5 {
		t.Errorf("workload query: HTTP %d %v, want 5 docs", wqSt, wqOut)
	}
	wRes, _ := waOut["result"].(map[string]any)
	if waSt != http.StatusOK || wRes["n"] != float64(5) || wRes["total"] != float64(150) {
		t.Errorf("workload aggregate: HTTP %d %v, want n=5 total=150", waSt, waOut)
	}
	if nSt != http.StatusForbidden {
		t.Errorf("fixed-only group notes: HTTP %d, want 403", nSt)
	}
}

func TestWhereverQueryGroupFilter(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "review-notes2/top-a", Data: map[string]any{"userId": "alice", "public": false, "team": "red", "score": 5}, Seq: 1},
		{Path: "sessions/s1/review-notes2/f1", Data: map[string]any{"userId": "alice", "public": false, "team": "red", "score": 10}, Seq: 2},
		{Path: "sessions/s1/review-notes2/f2", Data: map[string]any{"userId": "bob", "public": false, "team": "blue", "score": 20}, Seq: 3},
		{Path: "sessions/s2/review-notes2/f3", Data: map[string]any{"userId": "bob", "public": true, "team": "blue", "score": 30}, Seq: 4},
		{Path: "orgs/o1/sessions/s3/review-notes2/f4", Data: map[string]any{"userId": "alice", "public": false, "team": "blue", "score": 40}, Seq: 5},
		{Path: "sessions/s1/other/x1", Data: map[string]any{"userId": "alice", "public": true, "team": "red", "score": 99}, Seq: 6},
	}
	f := newWhereverQueryFixture(t, docs,
		// Leading wildcard with renamed var + hyphen/digit collection + overlapping fixed-location match that allows everyone.
		`match /{scope=**}/review-notes2/{noteID} {`,
		`  allow list: if request.query.limit <= 5 && ((request.auth != null && resource.data.userId == request.auth.uid) || resource.data.public == true);`,
		`}`,
		`match /sessions/{s}/review-notes2/{noteID} {`,
		`  allow list: if true;`,
		`}`,
	)

	alice := &Claims{Sub: "alice"}
	bob := &Claims{Sub: "bob"}
	carol := &Claims{Sub: "carol"}
	agentForAlice := &Claims{Sub: "agent-1", Kind: "agent", ActOnBehalf: "alice"}

	// Alice gets her 3 docs + bob's public doc, NEVER bob's private doc (even though sessions/{s}/review-notes2 allows true!).
	st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 5})
	wantAlice := []string{
		"orgs/o1/sessions/s3/review-notes2/f4",
		"review-notes2/top-a",
		"sessions/s1/review-notes2/f1",
		"sessions/s2/review-notes2/f3",
	}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantAlice) {
		t.Fatalf("alice group query: HTTP %d %v, want %v", st, out, wantAlice)
	}

	// Bob gets his 2 docs only, never Alice's private ones.
	st, out = f.post(bob, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 5})
	wantBob := []string{"sessions/s1/review-notes2/f2", "sessions/s2/review-notes2/f3"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantBob) {
		t.Errorf("bob group query: HTTP %d %v, want %v", st, out, wantBob)
	}

	// Carol and guest get only the public doc.
	for _, who := range []*Claims{carol, nil} {
		st, out = f.post(who, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 5})
		if st != http.StatusOK || !slices.Equal(whereverPaths(out), []string{"sessions/s2/review-notes2/f3"}) {
			t.Errorf("caller %+v: HTTP %d %v, want only public doc", who, st, out)
		}
	}

	// Delegated agent acting for Alice gets only Alice's view (never Bob's private doc).
	st, out = f.post(agentForAlice, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 5})
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantAlice) {
		t.Errorf("agent for alice: HTTP %d %v, want %v", st, out, wantAlice)
	}

	// Client where filter combines with the rules filter.
	st, out = f.post(alice, "/v1/query", map[string]any{
		"collectionGroup": "review-notes2",
		"limit":           5,
		"where":           []map[string]any{{"field": "team", "op": "==", "value": "blue"}},
	})
	wantBlue := []string{"orgs/o1/sessions/s3/review-notes2/f4", "sessions/s2/review-notes2/f3"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantBlue) {
		t.Errorf("alice with where team==blue: HTTP %d %v, want %v", st, out, wantBlue)
	}

	// Limit boundary: 5 passes (above), 6 is refused by request.query.limit <= 5.
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 6}); st != http.StatusForbidden {
		t.Errorf("limit 6: HTTP %d %v, want 403", st, out)
	}

	// Nested match syntax with claim gate and range filter also works.
	nf := newWhereverQueryFixture(t, docs,
		"match /{tree=**} {\n  match /review-notes2/{id} {\n    allow list: if request.auth != null && request.auth.token.team == 'red' && resource.data.team == 'red';\n  }\n}",
	)
	redUser := &Claims{Sub: "u1", Custom: map[string]any{"team": "red"}}
	blueUser := &Claims{Sub: "u2", Custom: map[string]any{"team": "blue"}}
	st, out = nf.post(redUser, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 10})
	wantRed := []string{"review-notes2/top-a", "sessions/s1/review-notes2/f1"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantRed) {
		t.Errorf("nested claim filter: HTTP %d %v, want %v", st, out, wantRed)
	}
	if st, out := nf.post(blueUser, "/v1/query", map[string]any{"collectionGroup": "review-notes2", "limit": 10}); st != http.StatusForbidden {
		t.Errorf("nested claim filter wrong team: HTTP %d %v, want 403", st, out)
	}

	// Freshly generated group, user, and claim names each run prevent hard-coded fakes.
	dynGroup := fmt.Sprintf("entries-%d", rand.IntN(9000)+1000)
	dynUser := fmt.Sprintf("u%d", rand.IntN(9000)+1000)
	dynOther := fmt.Sprintf("o%d", rand.IntN(9000)+1000)
	dynOrg := fmt.Sprintf("org-%d", rand.IntN(9000)+1000)
	dynDocs := []whereverQueryDoc{
		{Path: "a/1/" + dynGroup + "/d1", Data: map[string]any{"owner": dynUser, "score": 11}, Seq: 1},
		{Path: "a/2/b/3/" + dynGroup + "/d2", Data: map[string]any{"owner": dynOther, "score": 22}, Seq: 2},
		{Path: dynGroup + "/d3", Data: map[string]any{"owner": dynUser, "score": 33}, Seq: 3},
	}
	df := newWhereverQueryFixture(t, dynDocs,
		fmt.Sprintf(`match /{root=**}/%s/{docID} { allow list: if request.auth != null && request.auth.token.org == '%s' && resource.data.owner == request.auth.uid; }`, dynGroup, dynOrg),
	)
	st, out = df.post(&Claims{Sub: dynUser, Custom: map[string]any{"org": dynOrg}}, "/v1/query", map[string]any{"collectionGroup": dynGroup, "limit": 10})
	wantDyn := []string{"a/1/" + dynGroup + "/d1", dynGroup + "/d3"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantDyn) {
		t.Errorf("dynamic group %s: HTTP %d %v, want %v", dynGroup, st, out, wantDyn)
	}
}

func TestWhereverQueryAggregates(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "feedback/top-a", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 1},
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "alice", "score": 20}, Seq: 2},
		{Path: "sessions/s1/feedback/f2", Data: map[string]any{"userId": "bob", "score": 100}, Seq: 3},
		{Path: "orgs/o1/sessions/s2/feedback/f3", Data: map[string]any{"userId": "alice", "score": 30}, Seq: 4},
		{Path: "sessions/s2/feedback/f4", Data: map[string]any{"userId": "bob", "score": 50}, Seq: 5},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{prefix=**}/feedback/{id} {`,
		`  allow list: if request.auth != null && resource.data.userId == request.auth.uid;`,
		`}`,
		// Overlapping fixed-location match must NOT inflate collection group counts or sums.
		`match /sessions/{s}/feedback/{id} {`,
		`  allow list: if true;`,
		`}`,
	)
	aggs := []map[string]any{
		{"alias": "n", "op": "count"},
		{"alias": "total", "op": "sum", "field": "score"},
		{"alias": "mean", "op": "avg", "field": "score"},
	}

	alice := &Claims{Sub: "alice"}
	bob := &Claims{Sub: "bob"}
	carol := &Claims{Sub: "carol"}
	agentForAlice := &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: "alice"}
	agentForBob := &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: "bob"}

	st, out := f.post(alice, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(3) || res["total"] != float64(60) || res["mean"] != float64(20) {
		t.Errorf("alice aggregate: HTTP %d %v, want n=3 total=60 mean=20", st, out)
	}

	st, out = f.post(bob, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(2) || res["total"] != float64(150) || res["mean"] != float64(75) {
		t.Errorf("bob aggregate: HTTP %d %v, want n=2 total=150 mean=75", st, out)
	}

	st, out = f.post(carol, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(0) || res["total"] != float64(0) || res["mean"] != nil {
		t.Errorf("carol aggregate: HTTP %d %v, want n=0 total=0 mean=nil", st, out)
	}

	// Guest denied.
	if st, out := f.post(nil, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs}); st != http.StatusForbidden {
		t.Errorf("guest aggregate: HTTP %d %v, want 403", st, out)
	}

	// Delegated agents for Alice and Bob each get only their user's counts and sums.
	st, out = f.post(agentForAlice, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(3) || res["total"] != float64(60) {
		t.Errorf("agent for alice aggregate: HTTP %d %v, want n=3 total=60", st, out)
	}
	st, out = f.post(agentForBob, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": aggs})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(2) || res["total"] != float64(150) {
		t.Errorf("agent for bob aggregate: HTTP %d %v, want n=2 total=150", st, out)
	}

	// Rule capping request.query.limit allows bounded aggregate and refuses unbounded aggregate.
	lf := newWhereverQueryFixture(t, docs,
		`match /{path=**}/feedback/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid && request.query.limit <= 2; }`,
	)
	st, out = lf.post(alice, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "limit": 2, "aggregations": []map[string]any{{"alias": "n", "op": "count"}}})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(2) {
		t.Errorf("bounded aggregate limit=2: HTTP %d %v, want n=2", st, out)
	}
	if st, out := lf.post(alice, "/v1/aggregate", map[string]any{"collectionGroup": "feedback", "aggregations": []map[string]any{{"alias": "n", "op": "count"}}}); st != http.StatusForbidden {
		t.Errorf("unbounded aggregate with limit<=2 rule: HTTP %d %v, want 403", st, out)
	}
}

func TestWhereverQueryFixedMatchRefused(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 1},
		{Path: "sessions/s1/notes/n1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 2},
		{Path: "toponly/t1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 3},
		{Path: "orgs/o1/sub/a/anchored/x1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 4},
		{Path: "sessions/s1/getonly/g1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 5},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{path=**}/feedback/{id} { allow list: if true; }`,
		`match /sessions/{s}/notes/{id} { allow read; }`,
		`match /toponly/{id} { allow read; }`,
		`match /orgs/{o}/{rest=**}/anchored/{id} { allow read; }`,
		`match /{path=**}/getonly/{id} { allow get: if true; }`,
	)
	alice := &Claims{Sub: "alice"}

	// Positive anchor: leading-wildcard match opens collection group feedback.
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10}); st != http.StatusOK || len(whereverPaths(out)) != 1 {
		t.Fatalf("feedback group query: HTTP %d %v, want 200 with 1 doc", st, out)
	}

	// Workload privileges do not turn a fixed collection into group coverage.
	work := &Claims{Sub: "backend", Kind: "workload"}
	if st, out := f.post(work, "/v1/query", map[string]any{"collectionGroup": "notes", "limit": 10}); st != http.StatusForbidden {
		t.Errorf("workload fixed-only query: HTTP %d %v, want 403", st, out)
	}
	if st, out := f.post(work, "/v1/aggregate", map[string]any{"collectionGroup": "notes", "aggregations": []map[string]any{{"alias": "n", "op": "count"}}}); st != http.StatusForbidden {
		t.Errorf("workload fixed-only count: HTTP %d %v, want 403", st, out)
	}

	// None of these have a leading-wildcard list rule: all must be refused (403) for both query and aggregate.
	refused := []string{"notes", "toponly", "anchored", "getonly", "unknown"}
	for _, group := range refused {
		if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": group, "limit": 10}); st != http.StatusForbidden {
			t.Errorf("query collectionGroup %q: HTTP %d %v, want 403", group, st, out)
		}
		if st, out := f.post(alice, "/v1/aggregate", map[string]any{
			"collectionGroup": group,
			"aggregations":    []map[string]any{{"alias": "n", "op": "count"}},
		}); st != http.StatusForbidden {
			t.Errorf("aggregate collectionGroup %q: HTTP %d %v, want 403", group, st, out)
		}
	}
}

func TestWhereverQueryUntranslatable(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "sessions/s1/secret/s1", Data: map[string]any{"a": "x", "b": "x", "score": 10}, Seq: 1},
		{Path: "sessions/s1/mixed/m1", Data: map[string]any{"userId": "alice", "a": "x", "b": "y", "score": 15}, Seq: 2},
		{Path: "sessions/s1/mixed/m2", Data: map[string]any{"userId": "bob", "a": "x", "b": "x", "score": 40}, Seq: 3},
		{Path: "sessions/s1/bypath/p1", Data: map[string]any{"userId": "alice", "score": 5}, Seq: 4},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{path=**}/secret/{id} { allow list: if resource.data.a == resource.data.b; }`,
		`match /{path=**}/mixed/{id} {`,
		`  allow list: if request.auth != null && resource.data.userId == request.auth.uid;`,
		`  allow list: if resource.data.a == resource.data.b;`,
		`}`,
		`match /{path=**}/bypath/{id} { allow list: if path == 'sessions/s1'; }`,
	)
	alice := &Claims{Sub: "alice"}

	// Only an untranslatable rule -> query and aggregate fail (403).
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "secret", "limit": 10}); st != http.StatusForbidden {
		t.Errorf("untranslatable query secret: HTTP %d %v, want 403", st, out)
	}
	if st, out := f.post(alice, "/v1/aggregate", map[string]any{
		"collectionGroup": "secret",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}},
	}); st != http.StatusForbidden {
		t.Errorf("untranslatable aggregate secret: HTTP %d %v, want 403", st, out)
	}

	// One translatable + one untranslatable -> returns only docs allowed by the translatable rule, leaves out m2.
	st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "mixed", "limit": 10})
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), []string{"sessions/s1/mixed/m1"}) {
		t.Errorf("mixed query: HTTP %d %v, want only m1", st, out)
	}
	omitted, _ := out["omittedRules"].([]any)
	if len(omitted) == 0 {
		t.Errorf("mixed query: expected non-empty omittedRules, got %v", out)
	}
	st, out = f.post(alice, "/v1/aggregate", map[string]any{
		"collectionGroup": "mixed",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
	})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(1) || res["total"] != float64(15) {
		t.Errorf("mixed aggregate: HTTP %d %v, want n=1 total=15", st, out)
	}

	if omitted, _ := out["omittedRules"].([]any); len(omitted) == 0 {
		t.Errorf("mixed aggregate: missing omittedRules: %v", out)
	}

	// A rule depending on path cannot open a collection group query (path is unknown).
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "bypath", "limit": 10}); st != http.StatusForbidden {
		t.Errorf("bypath group query: HTTP %d %v, want 403", st, out)
	}
}

func TestWhereverQueryWorkload(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "feedback/top-1", Data: map[string]any{"userId": "alice", "score": 5}, Seq: 1},
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "bob", "score": 15}, Seq: 2},
		{Path: "orgs/o1/sessions/s2/feedback/f2", Data: map[string]any{"score": 25}, Seq: 3},
		{Path: "sessions/s1/locked/l1", Data: map[string]any{"score": 7}, Seq: 4},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{path=**}/feedback/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; }`,
		`match /{path=**}/locked/{id} { allow list: if false; }`,
	)
	work := &Claims{Sub: "backend", Kind: "workload"}
	alice := &Claims{Sub: "alice"}

	// Workload sees all feedback docs (including bob's and docs without userId) and all locked docs.
	st, out := f.post(work, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10})
	wantAll := []string{"feedback/top-1", "orgs/o1/sessions/s2/feedback/f2", "sessions/s1/feedback/f1"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantAll) {
		t.Errorf("workload feedback query: HTTP %d %v, want %v", st, out, wantAll)
	}
	st, out = f.post(work, "/v1/aggregate", map[string]any{
		"collectionGroup": "feedback",
		"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
	})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(3) || res["total"] != float64(45) {
		t.Errorf("workload feedback aggregate: HTTP %d %v, want n=3 total=45", st, out)
	}
	st, out = f.post(work, "/v1/query", map[string]any{"collectionGroup": "locked", "limit": 10})
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), []string{"sessions/s1/locked/l1"}) {
		t.Errorf("workload locked query: HTTP %d %v, want l1", st, out)
	}

	// Regular user is still restricted on the same server.
	st, out = f.post(alice, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10})
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), []string{"feedback/top-1"}) {
		t.Errorf("alice feedback query: HTTP %d %v, want only top-1", st, out)
	}
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "locked", "limit": 10}); st != http.StatusForbidden {
		t.Errorf("alice locked query: HTTP %d %v, want 403", st, out)
	}
}

func TestWhereverQueryExistingBehaviorStays(t *testing.T) {
	docs := []whereverQueryDoc{
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "alice", "score": 10}, Seq: 1},
		{Path: "sessions/s1/notes/n1", Data: map[string]any{"owner": "alice", "score": 7}, Seq: 2},
		{Path: "sessions/s1/notes/n2", Data: map[string]any{"owner": "bob", "score": 9}, Seq: 3},
	}
	f := newWhereverQueryFixture(t, docs,
		`match /{path=**}/feedback/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; }`,
		`match /sessions/{s}/notes/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }`,
	)
	alice := &Claims{Sub: "alice"}

	// Positive anchor (fails on base): collection group query under imported rules works.
	if st, out := f.post(alice, "/v1/query", map[string]any{"collectionGroup": "feedback", "limit": 10}); st != http.StatusOK || len(whereverPaths(out)) != 1 {
		t.Fatalf("imported group query feedback: HTTP %d %v, want 200 with 1 doc", st, out)
	}
	// Single-collection query and aggregate on fixed-location match keep working.
	st, out := f.post(alice, "/v1/query", map[string]any{"collection": "sessions/s1/notes", "limit": 10})
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), []string{"sessions/s1/notes/n1"}) {
		t.Errorf("single-collection query notes: HTTP %d %v, want n1", st, out)
	}
	st, out = f.post(alice, "/v1/aggregate", map[string]any{
		"collection":   "sessions/s1/notes",
		"aggregations": []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
	})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(1) || res["total"] != float64(7) {
		t.Errorf("single-collection aggregate notes: HTTP %d %v, want n=1 total=7", st, out)
	}

	// Non-Firestore Cedar ruleset (API.Types) collection group query keeps working unchanged.
	cedarDocs := []whereverQueryDoc{
		{Path: "posts/a1/comments/c1", Data: map[string]any{"owner": "alice", "published": false, "visibility": "private", "title": "t", "readers": []any{}}, Seq: 1},
		{Path: "posts/b1/comments/c2", Data: map[string]any{"owner": "bob", "published": true, "visibility": "public", "title": "t", "readers": []any{}}, Seq: 2},
		{Path: "posts/b2/comments/c3", Data: map[string]any{"owner": "bob", "published": false, "visibility": "private", "title": "t", "readers": []any{}}, Seq: 3},
	}
	_, pgStore := newWhereverQueryPG(t, cedarDocs)
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	cedarAPI := &API{
		Store:              pgStore,
		Rules:              rules.New(rs),
		Types:              map[string]string{"posts": "Post"},
		AllowUnindexed:     true,
		Source:             "//test/wherever-cedar",
		TrustPayloadHeader: true,
	}
	cf := &whereverQueryFixture{t: t, api: cedarAPI}
	st, out = cf.post(alice, "/v1/query", map[string]any{"collectionGroup": "comments", "limit": 10})
	wantCedar := []string{"posts/a1/comments/c1", "posts/b1/comments/c2"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), wantCedar) {
		t.Errorf("non-Firestore Cedar group query: HTTP %d %v, want %v", st, out, wantCedar)
	}
}

func TestWhereverQueryCatchAllPages(t *testing.T) {
	// Place a disallowed high score and an unrelated collection ahead of
	// the permitted rows. A tie spans the page boundary at different depths.
	group := fmt.Sprintf("ratings-%d", rand.IntN(100000))
	top, deep := group+"/low", "orgs/o/sessions/s/"+group+"/tie"
	high, tie := "sessions/b/"+group+"/high", "sessions/a/"+group+"/tie"
	docs := []whereverQueryDoc{
		{Path: top, Data: map[string]any{"userId": "alice", "score": 2}, Seq: 1},
		{Path: deep, Data: map[string]any{"userId": "alice", "score": 8}, Seq: 2},
		{Path: high, Data: map[string]any{"userId": "alice", "score": 12}, Seq: 3},
		{Path: tie, Data: map[string]any{"userId": "alice", "score": 8}, Seq: 4},
		{Path: "sessions/c/" + group + "/private", Data: map[string]any{"userId": "bob", "score": 50}, Seq: 5},
		{Path: "other/unrelated", Data: map[string]any{"userId": "alice", "score": 60}, Seq: 6},
	}
	f := newWhereverQueryFixture(t, docs, `match /{document=**} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; }`)
	agent := &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: "alice"}
	order := []map[string]any{{"field": "score", "direction": "desc"}}
	req := map[string]any{"collectionGroup": group, "orderBy": order, "limit": 2}
	st, out := f.post(agent, "/v1/query", req)
	if st != http.StatusOK || !slices.Equal(whereverOrderedPaths(out), []string{high, tie}) {
		t.Fatalf("ordered catch-all page: HTTP %d %v, want [%s %s]", st, out, high, tie)
	}
	cursor, _ := out["nextCursor"].(string)
	if cursor == "" {
		t.Fatal("missing nextCursor after full page")
	}
	for key, want := range map[string][]string{"startAfter": {deep, top}, "startAt": {tie, deep}} {
		page := map[string]any{"collectionGroup": group, "orderBy": order, "limit": 2, key: cursor}
		st, out := f.post(agent, "/v1/query", page)
		if st != http.StatusOK || !slices.Equal(whereverOrderedPaths(out), want) {
			t.Errorf("%s: HTTP %d %v, want %v", key, st, out, want)
		}
	}
	req["aggregations"] = []map[string]any{{"alias": "n", "op": "count"}, {"alias": "sum", "op": "sum", "field": "score"}}
	st, out = f.post(agent, "/v1/aggregate", req)
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(2) || res["sum"] != float64(20) {
		t.Errorf("ordered catch-all aggregate: HTTP %d %v, want n=2 sum=20", st, out)
	}
}
