package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/firestoreapi"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const rutMainEnv = "FLYERBASE_TEST_RULES_UNIT_TEST_MAIN"

func init() {
	if os.Getenv(rutMainEnv) != "" {
		main()
		os.Exit(0)
	}
}

func rutRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func rutFreeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func rutUnsignedJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString(b) + "."
}

func rutAuthCtx(ctx context.Context, tok string) context.Context {
	if tok == "" {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok))
}

func rutStrVal(s string) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: s}}
}

func rutBoolVal(v bool) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_BooleanValue{BooleanValue: v}}
}

func rutWrapRules(body string) string {
	return "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		body + "\n  }\n}\n"
}

func rutImportRulesDir(t *testing.T, rulesBody string) string {
	t.Helper()
	src := rutWrapRules(rulesBody)
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("translate rules: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("write ruleset: %v", err)
	}
	return dir
}

// rutSyncBuf is a race-free buffer for reading emulator stderr while it runs.
type rutSyncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *rutSyncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *rutSyncBuf) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *rutSyncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *rutSyncBuf) Since(offset int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if offset >= len(s) {
		return ""
	}
	return s[offset:]
}

// rutPGDoc is one document row held by rutFakePG.
type rutPGDoc struct {
	path       string
	collection string
	data       string
	seq        int64
	deleted    bool
	types      string
}

// rutFakePG is an in-memory pgproto3 stand-in for Postgres so emulator tests
// run without Postgres or network access. It supports projection.Store's
// Get, Query, CollectionIDs, Missing, and direct SELECT path queries.
type rutFakePG struct {
	mu          sync.Mutex
	applied     int64
	docs        map[string]rutPGDoc
	tm          *pgtype.Map
	addr        string
	stallDelete func()
}

func newRutFakePG(t *testing.T) *rutFakePG {
	t.Helper()
	pg := &rutFakePG{
		docs: map[string]rutPGDoc{},
		tm:   pgtype.NewMap(),
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	pg.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				pg.serve(c)
			}()
		}
	}()
	return pg
}

func (p *rutFakePG) url() string {
	return "postgres://u@" + p.addr + "/x?sslmode=disable"
}

func rutInt8Bytes(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[:]
}

func rutNowTSBytes() []byte {
	pgEpoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	us := time.Since(pgEpoch).Microseconds()
	return rutInt8Bytes(us)
}

func rutDecodeInt64(b []byte, format int16) int64 {
	if len(b) == 0 {
		return 0
	}
	if format == 1 && len(b) == 8 {
		return int64(binary.BigEndian.Uint64(b))
	}
	if format == 1 && len(b) == 4 {
		return int64(int32(binary.BigEndian.Uint32(b)))
	}
	v, _ := strconv.ParseInt(string(b), 10, 64)
	return v
}

func (p *rutFakePG) decodeStringSlice(oid uint32, b []byte, format int16) []string {
	var out []string
	if plan := p.tm.PlanScan(oid, format, &out); plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *rutFakePG) decodePtrStringSlice(oid uint32, b []byte, format int16) []*string {
	var out []*string
	if plan := p.tm.PlanScan(oid, format, &out); plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *rutFakePG) decodeInt64Slice(oid uint32, b []byte, format int16) []int64 {
	var out []int64
	if plan := p.tm.PlanScan(oid, format, &out); plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *rutFakePG) decodeBoolSlice(oid uint32, b []byte, format int16) []bool {
	var out []bool
	if plan := p.tm.PlanScan(oid, format, &out); plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func rutFmt(fmts []int16, i int) int16 {
	if len(fmts) == 1 {
		return fmts[0]
	}
	if i < len(fmts) {
		return fmts[i]
	}
	return 0
}

func rutEncJSONB(s string, format int16) []byte {
	if format == 1 {
		out := make([]byte, 1+len(s))
		out[0] = 1
		copy(out[1:], s)
		return out
	}
	return []byte(s)
}

func rutEncInt8(v int64, format int16) []byte {
	if format == 1 {
		return rutInt8Bytes(v)
	}
	return []byte(strconv.FormatInt(v, 10))
}

func rutEncBool(v bool, format int16) []byte {
	if format == 1 {
		if v {
			return []byte{1}
		}
		return []byte{0}
	}
	if v {
		return []byte("t")
	}
	return []byte("f")
}

func rutEncNowTS(format int16) []byte {
	if format == 1 {
		return rutNowTSBytes()
	}
	return []byte(time.Now().UTC().Format("2006-01-02 15:04:05.999999Z07:00"))
}

var (
	rutLimitRE       = regexp.MustCompile(`(?i)\bLIMIT\s+(\d+)`)
	rutCollGroupLit  = regexp.MustCompile(`collection_group\s*=\s*'([^']+)'`)
	rutPathAfterRE   = regexp.MustCompile(`\bpath\s+(?:COLLATE\s+"C"\s+)?>\s*\$(\d+)`)
	rutFBPathAfterRE = regexp.MustCompile(`fb_path\(path\)\s+COLLATE\s+"C"\s*>\s*\$(\d+)`)
	rutStartsWithRE  = regexp.MustCompile(`starts_with\(path,\s*\$(\d+)\)`)
	rutSelectPathRE  = regexp.MustCompile(`(?is)^SELECT\s+path\s+FROM\s+(?:documents|docs_g\d+)`)
)

func (p *rutFakePG) serve(c net.Conn) {
	b := pgproto3.NewBackend(c, c)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{1, 2, 3, 4}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

	stmts := map[string]string{}
	var boundSQL string
	var params [][]byte
	var paramFmts []int16
	var resFmts []int16

	for b.Flush() == nil {
		m, err := b.Receive()
		if err != nil {
			return
		}
		switch m := m.(type) {
		case *pgproto3.Query:
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			b.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Describe:
			q := stmts[m.Name]
			if m.ObjectType == 'P' {
				q = boundSQL
			}
			p.describe(b, m.ObjectType, q)
		case *pgproto3.Bind:
			boundSQL = stmts[m.PreparedStatement]
			params = slices.Clone(m.Parameters)
			paramFmts = slices.Clone(m.ParameterFormatCodes)
			resFmts = slices.Clone(m.ResultFormatCodes)
			b.Send(&pgproto3.BindComplete{})
		case *pgproto3.Execute:
			p.execute(b, boundSQL, params, paramFmts, resFmts)
		case *pgproto3.Close:
			if m.ObjectType == 'S' {
				delete(stmts, m.Name)
			}
			b.Send(&pgproto3.CloseComplete{})
		case *pgproto3.Sync:
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Terminate:
			return
		}
	}
}

func rutParamCount(sql string) int {
	n := 0
	for strings.Contains(sql, fmt.Sprintf("$%d", n+1)) {
		n++
	}
	return n
}

func (p *rutFakePG) describe(b *pgproto3.Backend, objType byte, sql string) {
	sendParams := func(oids ...uint32) {
		if objType == 'S' {
			b.Send(&pgproto3.ParameterDescription{ParameterOIDs: oids})
		}
	}
	trimmed := strings.TrimSpace(sql)
	switch {
	case strings.Contains(sql, "ON CONFLICT (path) DO UPDATE"):
		sendParams(pgtype.TextArrayOID, pgtype.TextArrayOID, pgtype.TextArrayOID, pgtype.Int8ArrayOID, pgtype.BoolArrayOID, pgtype.TimestamptzArrayOID, pgtype.TimestamptzArrayOID, pgtype.TextArrayOID)
		b.Send(&pgproto3.NoData{})
	case strings.Contains(sql, "UPDATE projection_generations SET applied"):
		sendParams(pgtype.Int8OID, pgtype.Int8OID)
		b.Send(&pgproto3.NoData{})
	case strings.Contains(sql, "SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = $1"):
		sendParams(pgtype.TextOID)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("data"), DataTypeOID: pgtype.JSONBOID, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("seq"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("deleted"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
			{Name: []byte("create_time"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("update_time"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("types"), DataTypeOID: pgtype.JSONBOID, DataTypeSize: -1, TypeModifier: -1},
		}})
	case strings.HasPrefix(trimmed, "SELECT path, data, seq, create_time, update_time, types FROM documents"):
		n := rutParamCount(sql)
		oids := make([]uint32, n)
		for i := range oids {
			oids[i] = pgtype.TextOID
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("data"), DataTypeOID: pgtype.JSONBOID, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("seq"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("create_time"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("update_time"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("types"), DataTypeOID: pgtype.JSONBOID, DataTypeSize: -1, TypeModifier: -1},
		}})
	case rutSelectPathRE.MatchString(trimmed):
		n := rutParamCount(sql)
		oids := make([]uint32, n)
		for i := range oids {
			oids[i] = pgtype.TextOID
		}
		if strings.Contains(sql, "LIMIT $") && n > 0 {
			oids[n-1] = pgtype.Int8OID
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1},
		}})
	case strings.Contains(sql, "split_part(substr(path, length($1) + 1), '/', 1)"):
		if strings.Contains(sql, "$3") {
			sendParams(pgtype.TextOID, pgtype.TextOID, pgtype.Int8OID)
		} else {
			sendParams(pgtype.TextOID)
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("id"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1},
		}})
	case strings.Contains(sql, "SELECT gen, live, applied, state"):
		sendParams()
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("gen"), DataTypeOID: pgtype.Int4OID, DataTypeSize: 4, TypeModifier: -1},
			{Name: []byte("live"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
			{Name: []byte("applied"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("state"), DataTypeOID: pgtype.TextOID, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("start_seq"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("start_time"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("created_at"), DataTypeOID: pgtype.TimestamptzOID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "SELECT applied FROM projection_generations"):
		if strings.Contains(sql, "$1") {
			sendParams(pgtype.Int8OID)
		} else {
			sendParams()
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("applied"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "SELECT gen FROM projection_generations WHERE live"):
		sendParams()
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("gen"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "count("):
		n := rutParamCount(sql)
		oids := make([]uint32, n)
		for i := range oids {
			oids[i] = pgtype.TextOID
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("count"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "advisory_lock("):
		if strings.Contains(sql, "$1") {
			sendParams(pgtype.TextOID)
		} else {
			sendParams()
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("locked"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
		}})
	default:
		n := rutParamCount(sql)
		oids := make([]uint32, n)
		for i := range oids {
			oids[i] = pgtype.TextOID
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("x"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
		}})
	}
}

func (p *rutFakePG) execute(b *pgproto3.Backend, sql string, params [][]byte, fmts, resFmts []int16) {
	trimmed := strings.TrimSpace(sql)
	switch {
	case strings.Contains(sql, "ON CONFLICT (path) DO UPDATE"):
		if len(params) >= 8 {
			paths := p.decodeStringSlice(pgtype.TextArrayOID, params[0], rutFmt(fmts, 0))
			colls := p.decodeStringSlice(pgtype.TextArrayOID, params[1], rutFmt(fmts, 1))
			datas := p.decodePtrStringSlice(pgtype.TextArrayOID, params[2], rutFmt(fmts, 2))
			seqs := p.decodeInt64Slice(pgtype.Int8ArrayOID, params[3], rutFmt(fmts, 3))
			dels := p.decodeBoolSlice(pgtype.BoolArrayOID, params[4], rutFmt(fmts, 4))
			types := p.decodePtrStringSlice(pgtype.TextArrayOID, params[7], rutFmt(fmts, 7))
			// Simulate a projection that has consumed a delete but has not
			// yet made it visible to readers. Leave reads unblocked.
			if slices.Contains(dels, true) {
				p.mu.Lock()
				stall := p.stallDelete
				p.stallDelete = nil
				p.mu.Unlock()
				if stall != nil {
					stall()
				}
			}
			p.mu.Lock()
			for i := range paths {
				if cur, ok := p.docs[paths[i]]; ok && cur.seq >= seqs[i] {
					continue
				}
				d := "{}"
				if i < len(datas) && datas[i] != nil {
					d = *datas[i]
				}
				tp := "{}"
				if i < len(types) && types[i] != nil {
					tp = *types[i]
				}
				p.docs[paths[i]] = rutPGDoc{
					path:       paths[i],
					collection: colls[i],
					data:       d,
					seq:        seqs[i],
					deleted:    dels[i],
					types:      tp,
				}
			}
			p.mu.Unlock()
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("INSERT 0 1")})
	case strings.Contains(sql, "UPDATE projection_generations SET applied"):
		if len(params) >= 2 {
			v := rutDecodeInt64(params[1], rutFmt(fmts, 1))
			p.mu.Lock()
			if v > p.applied {
				p.applied = v
			}
			p.mu.Unlock()
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")})
	case strings.Contains(sql, "SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = $1"):
		var doc rutPGDoc
		var ok bool
		if len(params) >= 1 {
			p.mu.Lock()
			doc, ok = p.docs[string(params[0])]
			p.mu.Unlock()
		}
		if ok {
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(doc.path),
				rutEncJSONB(doc.data, rutFmt(resFmts, 1)),
				rutEncInt8(doc.seq, rutFmt(resFmts, 2)),
				rutEncBool(doc.deleted, rutFmt(resFmts, 3)),
				rutEncNowTS(rutFmt(resFmts, 4)),
				rutEncNowTS(rutFmt(resFmts, 5)),
				rutEncJSONB(doc.types, rutFmt(resFmts, 6)),
			}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
	case strings.HasPrefix(trimmed, "SELECT path, data, seq, create_time, update_time, types FROM documents"):
		rows := p.queryDocs(sql, params)
		for _, d := range rows {
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(d.path),
				rutEncJSONB(d.data, rutFmt(resFmts, 1)),
				rutEncInt8(d.seq, rutFmt(resFmts, 2)),
				rutEncNowTS(rutFmt(resFmts, 3)),
				rutEncNowTS(rutFmt(resFmts, 4)),
				rutEncJSONB(d.types, rutFmt(resFmts, 5)),
			}})
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(rows))})
	case rutSelectPathRE.MatchString(trimmed):
		rows := p.queryDocs(sql, params)
		if strings.Contains(sql, "LIMIT $") && len(params) > 0 {
			if lim := int(rutDecodeInt64(params[len(params)-1], rutFmt(fmts, len(params)-1))); lim >= 0 && len(rows) > lim {
				rows = rows[:lim]
			}
		}
		for _, d := range rows {
			b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(d.path)}})
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(rows))})
	case strings.Contains(sql, "split_part(substr(path, length($1) + 1), '/', 1)"):
		prefix := ""
		if len(params) >= 1 {
			prefix = string(params[0])
		}
		isMissing := strings.Contains(sql, "below")
		after := ""
		limit := -1
		if isMissing && len(params) >= 3 {
			after = string(params[1])
			limit = int(rutDecodeInt64(params[2], rutFmt(fmts, 2)))
		}
		seen := map[string]bool{}
		p.mu.Lock()
		for _, d := range p.docs {
			if d.deleted || !strings.HasPrefix(d.path, prefix) {
				continue
			}
			rest := d.path[len(prefix):]
			slash := strings.IndexByte(rest, '/')
			if isMissing {
				if slash <= 0 {
					continue
				}
				id := rest[:slash]
				if id <= after {
					continue
				}
				if live, ok := p.docs[prefix+id]; ok && !live.deleted {
					continue
				}
				seen[id] = true
			} else {
				id := rest
				if slash >= 0 {
					id = rest[:slash]
				}
				if id != "" {
					seen[id] = true
				}
			}
		}
		p.mu.Unlock()
		ids := make([]string, 0, len(seen))
		for id := range seen {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		if limit >= 0 && len(ids) > limit {
			ids = ids[:limit]
		}
		for _, id := range ids {
			b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(id)}})
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(ids))})
	case strings.Contains(sql, "SELECT gen, live, applied, state"):
		p.mu.Lock()
		a := p.applied
		p.mu.Unlock()
		genVal := []byte("1")
		if rutFmt(resFmts, 0) == 1 {
			genVal = []byte{0, 0, 0, 1}
		}
		b.Send(&pgproto3.DataRow{Values: [][]byte{
			genVal,
			rutEncBool(true, rutFmt(resFmts, 1)),
			rutEncInt8(a, rutFmt(resFmts, 2)),
			[]byte("active"),
			rutEncInt8(0, rutFmt(resFmts, 4)),
			nil,
			rutEncNowTS(rutFmt(resFmts, 6)),
		}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "SELECT applied FROM projection_generations"):
		p.mu.Lock()
		a := p.applied
		p.mu.Unlock()
		b.Send(&pgproto3.DataRow{Values: [][]byte{rutEncInt8(a, rutFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "SELECT gen FROM projection_generations WHERE live"):
		b.Send(&pgproto3.DataRow{Values: [][]byte{rutEncInt8(1, rutFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "count("):
		n := int64(1)
		if strings.Contains(sql, "FROM documents") {
			n = int64(len(p.queryDocs(sql, params)))
		}
		b.Send(&pgproto3.DataRow{Values: [][]byte{rutEncInt8(n, rutFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "advisory_lock("):
		b.Send(&pgproto3.DataRow{Values: [][]byte{rutEncBool(true, rutFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	default:
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
	}
}

func (p *rutFakePG) queryDocs(sql string, params [][]byte) []rutPGDoc {
	coll := ""
	if strings.Contains(sql, "collection = $1") && len(params) >= 1 {
		coll = string(params[0])
	}
	group := ""
	if m := rutCollGroupLit.FindStringSubmatch(sql); len(m) == 2 {
		group = m[1]
	} else if strings.Contains(sql, "collection_group = $1") && len(params) >= 1 {
		group = string(params[0])
	}
	prefix := ""
	if m := rutStartsWithRE.FindStringSubmatch(sql); len(m) == 2 {
		if idx, err := strconv.Atoi(m[1]); err == nil && idx >= 1 && idx <= len(params) {
			prefix = string(params[idx-1])
		}
	}
	after := ""
	if m := rutPathAfterRE.FindStringSubmatch(sql); len(m) == 2 {
		if idx, err := strconv.Atoi(m[1]); err == nil && idx >= 1 && idx <= len(params) {
			after = string(params[idx-1])
		}
	}
	afterFB := ""
	if m := rutFBPathAfterRE.FindStringSubmatch(sql); len(m) == 2 {
		if idx, err := strconv.Atoi(m[1]); err == nil && idx >= 1 && idx <= len(params) {
			afterFB = string(params[idx-1])
		}
	}
	p.mu.Lock()
	var rows []rutPGDoc
	for _, d := range p.docs {
		if d.deleted {
			continue
		}
		if coll != "" && d.collection != coll {
			continue
		}
		if group != "" {
			last := d.collection
			if i := strings.LastIndexByte(last, '/'); i >= 0 {
				last = last[i+1:]
			}
			if last != group {
				continue
			}
		}
		if prefix != "" && !strings.HasPrefix(d.path, prefix) {
			continue
		}
		if after != "" && d.path <= after {
			continue
		}
		if afterFB != "" && strings.ReplaceAll(d.path, "/", "\x01") <= afterFB {
			continue
		}
		rows = append(rows, d)
	}
	p.mu.Unlock()
	if strings.Contains(sql, "fb_path(path)") {
		slices.SortFunc(rows, func(a, b rutPGDoc) int {
			return strings.Compare(strings.ReplaceAll(a.path, "/", "\x01"), strings.ReplaceAll(b.path, "/", "\x01"))
		})
	} else {
		slices.SortFunc(rows, func(a, b rutPGDoc) int { return strings.Compare(a.path, b.path) })
	}
	if m := rutLimitRE.FindStringSubmatch(sql); len(m) == 2 {
		if lim, err := strconv.Atoi(m[1]); err == nil && lim >= 0 && len(rows) > lim {
			rows = rows[:lim]
		}
	}
	return rows
}

type rutEmulator struct {
	pg       *rutFakePG
	cmd      *exec.Cmd
	stderr   rutSyncBuf
	done     chan struct{}
	exitErr  error
	apiURL   string
	fsAddr   string
	httpAddr string
	project  string
	db       string
	root     string
	c        pb.FirestoreClient
}

func startRutEmulator(t *testing.T, withHTTP bool, flags ...string) *rutEmulator {
	t.Helper()
	pg := newRutFakePG(t)
	fsAddr := rutFreeAddr(t)
	project := rutRand("proj-")
	args := []string{
		"-addr", "127.0.0.1:0",
		"-pg", pg.url(),
		"-project", project,
		"-firestore", fsAddr,
	}
	httpAddr := ""
	if withHTTP {
		httpAddr = rutFreeAddr(t)
		args = append(args, "-firestore-http", httpAddr)
	}
	args = append(args, flags...)

	e := &rutEmulator{
		pg:       pg,
		fsAddr:   fsAddr,
		httpAddr: httpAddr,
		project:  project,
		db:       "projects/" + project + "/databases/(default)",
		root:     "projects/" + project + "/databases/(default)/documents",
		done:     make(chan struct{}),
	}
	e.cmd = exec.CommandContext(t.Context(), os.Args[0], args...)
	e.cmd.Env = []string{
		rutMainEnv + "=1",
		"GORACE=atexit_sleep_ms=0",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}
	e.cmd.Stderr = &e.stderr
	r, w := io.Pipe()
	e.cmd.Stdout = w
	lines := make(chan string, 32)
	go func() {
		defer close(lines)
		for s := bufio.NewScanner(r); s.Scan(); {
			lines <- s.Text()
		}
	}()
	if err := e.cmd.Start(); err != nil {
		t.Fatalf("start emulator: %v", err)
	}
	go func() {
		e.exitErr = e.cmd.Wait()
		_ = w.Close()
		close(e.done)
	}()
	t.Cleanup(func() {
		_ = e.cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-e.done:
		case <-time.After(5 * time.Second):
			_ = e.cmd.Process.Kill()
			<-e.done
		}
	})

	var got []string
	deadline := time.After(20 * time.Second)
	for len(got) < 3 {
		select {
		case line, ok := <-lines:
			if !ok {
				<-e.done
				t.Fatalf("emulator exited before ready: %v\nstdout=%q\nstderr=%s", e.exitErr, got, e.stderr.String())
			}
			got = append(got, line)
		case <-deadline:
			_ = e.cmd.Process.Kill()
			<-e.done
			t.Fatalf("emulator did not become ready within 20s\nstdout=%q\nstderr=%s", got, e.stderr.String())
		}
	}
	e.apiURL = got[0]

	conn, err := grpc.NewClient(fsAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e.c = pb.NewFirestoreClient(conn)
	return e
}

func (e *rutEmulator) putRulesRaw(ctx context.Context, project, body string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"http://"+e.fsAddr+"/emulator/v1/projects/"+project+":securityRules",
		strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (e *rutEmulator) putRules(ctx context.Context, t *testing.T, project, name, content string) (int, []byte) {
	t.Helper()
	file := map[string]any{"content": content}
	if name != "" {
		file["name"] = name
	}
	b, err := json.Marshal(map[string]any{"rules": map[string]any{"files": []any{file}}})
	if err != nil {
		t.Fatal(err)
	}
	code, raw, err := e.putRulesRaw(ctx, project, string(b))
	if err != nil {
		t.Fatalf("PUT :securityRules: %v", err)
	}
	return code, raw
}

func (e *rutEmulator) clearDocs(ctx context.Context, project string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		"http://"+e.fsAddr+"/emulator/v1/projects/"+project+"/databases/(default)/documents", nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (e *rutEmulator) seedDoc(ctx context.Context, t *testing.T, project, relPath string, fields map[string]*pb.Value) {
	t.Helper()
	db := "projects/" + project + "/databases/(default)"
	_, err := e.c.Commit(rutAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: db,
		Writes: []*pb.Write{{
			Operation: &pb.Write_Update{
				Update: &pb.Document{
					Name:   db + "/documents/" + relPath,
					Fields: fields,
				},
			},
		}},
	})
	if err != nil {
		t.Fatalf("seed %s: %v", relPath, err)
	}
}

func (e *rutEmulator) getDocCode(ctx context.Context, tok, project, relPath string) codes.Code {
	name := "projects/" + project + "/databases/(default)/documents/" + relPath
	_, err := e.c.GetDocument(rutAuthCtx(ctx, tok), &pb.GetDocumentRequest{Name: name})
	return status.Code(err)
}

func (e *rutEmulator) queryDocs(ctx context.Context, t *testing.T, tok, project, parentRel, collID string) ([]string, error) {
	t.Helper()
	parent := "projects/" + project + "/databases/(default)/documents"
	if parentRel != "" {
		parent += "/" + parentRel
	}
	st, err := e.c.RunQuery(rutAuthCtx(ctx, tok), &pb.RunQueryRequest{
		Parent: parent,
		QueryType: &pb.RunQueryRequest_StructuredQuery{
			StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: collID}},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	var names []string
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		if d := m.GetDocument(); d != nil {
			names = append(names, d.GetName())
		}
	}
}

type rutFSError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

func rutAssertBadRequest(t *testing.T, label string, code int, raw []byte) string {
	t.Helper()
	if code != http.StatusBadRequest {
		t.Fatalf("%s: HTTP status %d, want 400 (body=%q)", label, code, string(raw))
	}
	var fe rutFSError
	if err := json.Unmarshal(raw, &fe); err != nil {
		t.Fatalf("%s: body is not Firestore JSON error: %v (body=%q)", label, err, string(raw))
	}
	if fe.Error.Code != 400 {
		t.Errorf("%s: error.code = %d, want 400 (body=%q)", label, fe.Error.Code, string(raw))
	}
	if fe.Error.Status != "INVALID_ARGUMENT" {
		t.Errorf("%s: error.status = %q, want INVALID_ARGUMENT (body=%q)", label, fe.Error.Status, string(raw))
	}
	if strings.TrimSpace(fe.Error.Message) == "" {
		t.Errorf("%s: error.message is empty (body=%q)", label, string(raw))
	}
	return fe.Error.Message
}

// rutWatch tracks one Firestore Listen target (document or query), supporting
// both incremental DocumentChange/DocumentRemove/DocumentDelete updates and
// TargetChange_RESET + snapshot + TargetChange_CURRENT refreshes.
type rutWatch struct {
	t           *testing.T
	events      chan *pb.ListenResponse
	recvErr     error
	closed      bool
	docs        map[string]*pb.Document
	pending     map[string]*pb.Document
	resetting   bool
	current     bool
	removed     bool
	removeCause codes.Code
}

func rutStartWatch(t *testing.T, c pb.FirestoreClient, tok, db string, target *pb.Target) *rutWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	st, err := c.Listen(rutAuthCtx(ctx, tok))
	if err != nil {
		cancel()
		t.Fatalf("Listen: %v", err)
	}
	if err := st.Send(&pb.ListenRequest{
		Database:     db,
		TargetChange: &pb.ListenRequest_AddTarget{AddTarget: target},
	}); err != nil {
		cancel()
		t.Fatalf("AddTarget: %v", err)
	}
	w := &rutWatch{
		t:      t,
		events: make(chan *pb.ListenResponse, 128),
		docs:   map[string]*pb.Document{},
	}
	go func() {
		defer close(w.events)
		for {
			m, err := st.Recv()
			if err != nil {
				w.recvErr = err
				return
			}
			select {
			case w.events <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(cancel)
	return w
}

func (w *rutWatch) apply(m *pb.ListenResponse) {
	switch x := m.GetResponseType().(type) {
	case *pb.ListenResponse_TargetChange:
		tc := x.TargetChange
		switch tc.GetTargetChangeType() {
		case pb.TargetChange_RESET:
			w.resetting = true
			w.pending = map[string]*pb.Document{}
		case pb.TargetChange_CURRENT:
			if w.resetting {
				w.docs = w.pending
				w.pending = nil
				w.resetting = false
			}
			w.current = true
		case pb.TargetChange_REMOVE:
			if len(tc.GetTargetIds()) == 0 || slices.Contains(tc.GetTargetIds(), 1) {
				w.removed = true
				w.removeCause = codes.Code(tc.GetCause().GetCode())
			}
		}
	case *pb.ListenResponse_DocumentChange:
		dc := x.DocumentChange
		dst := w.docs
		if w.resetting {
			dst = w.pending
		}
		if slices.Contains(dc.GetTargetIds(), 1) {
			dst[dc.GetDocument().GetName()] = dc.GetDocument()
		} else if slices.Contains(dc.GetRemovedTargetIds(), 1) {
			delete(dst, dc.GetDocument().GetName())
		}
	case *pb.ListenResponse_DocumentRemove:
		dr := x.DocumentRemove
		dst := w.docs
		if w.resetting {
			dst = w.pending
		}
		if len(dr.GetRemovedTargetIds()) == 0 || slices.Contains(dr.GetRemovedTargetIds(), 1) {
			delete(dst, dr.GetDocument())
		}
	case *pb.ListenResponse_DocumentDelete:
		dd := x.DocumentDelete
		dst := w.docs
		if w.resetting {
			dst = w.pending
		}
		if len(dd.GetRemovedTargetIds()) == 0 || slices.Contains(dd.GetRemovedTargetIds(), 1) {
			delete(dst, dd.GetDocument())
		}
	}
}

func (w *rutWatch) docNames() []string {
	out := make([]string, 0, len(w.docs))
	for k := range w.docs {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (w *rutWatch) waitUntil(timeout time.Duration, desc string, done func() bool) {
	w.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for !done() {
		if w.closed {
			w.t.Fatalf("watch %s: stream ended early (err=%v, removed=%v/%v, docs=%v)", desc, w.recvErr, w.removed, w.removeCause, w.docNames())
		}
		select {
		case m, ok := <-w.events:
			if !ok {
				w.closed = true
				continue
			}
			w.apply(m)
		case <-timer.C:
			w.t.Fatalf("watch %s: timed out after %s (current=%v resetting=%v removed=%v/%v docs=%v)", desc, timeout, w.current, w.resetting, w.removed, w.removeCause, w.docNames())
		}
	}
}

func (w *rutWatch) waitDocs(timeout time.Duration, want ...string) {
	w.t.Helper()
	sorted := slices.Clone(want)
	slices.Sort(sorted)
	w.waitUntil(timeout, fmt.Sprintf("docs=%v", sorted), func() bool {
		if w.removed {
			w.t.Fatalf("watch unexpectedly removed with %v while waiting for %v", w.removeCause, sorted)
		}
		return w.current && !w.resetting && slices.Equal(w.docNames(), sorted)
	})
}

func (w *rutWatch) waitDocField(timeout time.Duration, docName, field, want string) {
	w.t.Helper()
	w.waitUntil(timeout, fmt.Sprintf("%s.%s=%q", docName, field, want), func() bool {
		if w.removed {
			w.t.Fatalf("watch unexpectedly removed with %v while waiting for %s.%s=%q", w.removeCause, docName, field, want)
		}
		if !w.current || w.resetting {
			return false
		}
		d, ok := w.docs[docName]
		return ok && d.GetFields()[field].GetStringValue() == want
	})
}

func (w *rutWatch) waitDenied(timeout time.Duration) {
	w.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if w.removed && w.removeCause == codes.PermissionDenied {
			return
		}
		if w.closed {
			if status.Code(w.recvErr) == codes.PermissionDenied {
				return
			}
			w.t.Fatalf("watch waiting for PermissionDenied ended with err=%v removed=%v/%v", w.recvErr, w.removed, w.removeCause)
		}
		select {
		case m, ok := <-w.events:
			if !ok {
				w.closed = true
				continue
			}
			w.apply(m)
		case <-timer.C:
			w.t.Fatalf("watch did not receive PermissionDenied within %s (removed=%v/%v docs=%v)", timeout, w.removed, w.removeCause, w.docNames())
		}
	}
}

// TestRulesUnitTestSinglePortAndHTTP verifies that -firestore answers both gRPC
// and HTTP (REST, WebChannel, and emulator routes), that -firestore-http keeps
// working as before, and that flyerbase-firestore serves neither emulator route.
func TestRulesUnitTestSinglePortAndHTTP(t *testing.T) {
	coll := rutRand("items_")
	docID := rutRand("d-")
	val1 := rutRand("v1-")
	val2 := rutRand("v2-")
	val3 := rutRand("v3-")

	rulesDir := rutImportRulesDir(t, fmt.Sprintf(`
    match /%s/{id} {
      allow read, write: if request.auth != null;
    }
  `, coll))
	e := startRutEmulator(t, true, "-firestore-ruleset", rulesDir)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	relPath := coll + "/" + docID
	docName := e.root + "/" + relPath

	// 1. gRPC write and read on -firestore.
	if _, err := e.c.Commit(rutAuthCtx(ctx, alice), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   docName,
			Fields: map[string]*pb.Value{"msg": rutStrVal(val1)},
		}}}},
	}); err != nil {
		t.Fatalf("gRPC Commit on -firestore: %v", err)
	}
	if d, err := e.c.GetDocument(rutAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: docName}); err != nil || d.GetFields()["msg"].GetStringValue() != val1 {
		t.Fatalf("gRPC GetDocument on -firestore: got %v, %v", d, err)
	}

	// 2. HTTP REST GET and POST :commit on the SAME -firestore address.
	httpGet := func(addr string) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/"+docName, nil)
		req.Header.Set("Authorization", "Bearer "+alice)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("HTTP GET %s: %v", addr, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP GET %s: status %d (%s)", addr, resp.StatusCode, raw)
		}
		var doc struct {
			Fields map[string]struct {
				StringValue string `json:"stringValue"`
			} `json:"fields"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode REST doc: %v (%s)", err, raw)
		}
		return doc.Fields["msg"].StringValue
	}
	if got := httpGet(e.fsAddr); got != val1 {
		t.Fatalf("HTTP GET on -firestore: got %q, want %q", got, val1)
	}
	commitBody := fmt.Sprintf(`{"writes":[{"update":{"name":%q,"fields":{"msg":{"stringValue":%q}}}}]}`, docName, val2)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+e.fsAddr+"/v1/"+e.root+":commit", strings.NewReader(commitBody))
	req.Header.Set("Authorization", "Bearer "+alice)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("HTTP POST :commit on -firestore: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP POST :commit on -firestore: status %d (%s)", resp.StatusCode, raw)
	}
	if d, err := e.c.GetDocument(rutAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: docName}); err != nil || d.GetFields()["msg"].GetStringValue() != val2 {
		t.Fatalf("gRPC after HTTP commit on -firestore: got %v, %v", d, err)
	}

	// 3. WebChannel handshake on -firestore (and clean terminate).
	wcURL := "http://" + e.fsAddr + "/google.firestore.v1.Firestore/Listen/channel?VER=8&RID=1&CVER=22&X-HTTP-Session-Id=gsessionid&database=" + url.QueryEscape(e.db)
	wcReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, wcURL, strings.NewReader("count=0"))
	wcReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wcReq.Header.Set("Authorization", "Bearer "+alice)
	wcResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(wcReq)
	if err != nil {
		t.Fatalf("WebChannel open on -firestore: %v", err)
	}
	sid := wcResp.Header.Get("X-HTTP-Session-Id")
	_ = wcResp.Body.Close()
	if wcResp.StatusCode != http.StatusOK || sid == "" {
		t.Fatalf("WebChannel open on -firestore: status %d, sid %q", wcResp.StatusCode, sid)
	}
	termReq, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+e.fsAddr+"/google.firestore.v1.Firestore/Listen/channel?VER=8&SID="+url.QueryEscape(sid)+"&TYPE=terminate", nil)
	if tr, err := (&http.Client{Timeout: 5 * time.Second}).Do(termReq); err == nil {
		_ = tr.Body.Close()
	}

	// 4. -firestore-http still works as before.
	if got := httpGet(e.httpAddr); got != val2 {
		t.Fatalf("HTTP GET on -firestore-http: got %q, want %q", got, val2)
	}
	commitBody3 := fmt.Sprintf(`{"writes":[{"update":{"name":%q,"fields":{"msg":{"stringValue":%q}}}}]}`, docName, val3)
	req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+e.httpAddr+"/v1/"+e.root+":commit", strings.NewReader(commitBody3))
	req3.Header.Set("Authorization", "Bearer "+alice)
	req3.Header.Set("Content-Type", "application/json")
	resp3, err := (&http.Client{Timeout: 5 * time.Second}).Do(req3)
	if err != nil {
		t.Fatalf("HTTP POST :commit on -firestore-http: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("HTTP POST :commit on -firestore-http: status %d", resp3.StatusCode)
	}
	if d, err := e.c.GetDocument(rutAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: docName}); err != nil || d.GetFields()["msg"].GetStringValue() != val3 {
		t.Fatalf("gRPC after -firestore-http commit: got %v, %v", d, err)
	}

	// 5. Production service (flyerbase-firestore, which serves firestoreapi.New(...).HTTPHandler())
	// has neither emulator route, both without and with Emulator: true.
	validRulesJSON, _ := json.Marshal(map[string]any{
		"rules": map[string]any{
			"files": []map[string]string{{"content": rutWrapRules("match /{d=**} { allow read, write: if true; }")}},
		},
	})
	for _, emuFlag := range []bool{false, true} {
		h := firestoreapi.New(firestoreapi.Config{Flyerbase: e.apiURL, Emulator: emuFlag}).HTTPHandler()
		putRec := httptest.NewRecorder()
		putReq := httptest.NewRequest(http.MethodPut, "/emulator/v1/projects/"+e.project+":securityRules", bytes.NewReader(validRulesJSON))
		putReq.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(putRec, putReq)
		if putRec.Code == http.StatusOK || putRec.Code == http.StatusBadRequest {
			t.Errorf("flyerbase-firestore (Emulator=%v) PUT :securityRules returned %d (%s), want neither route served (e.g. 501/404)", emuFlag, putRec.Code, putRec.Body.String())
		}

		delRec := httptest.NewRecorder()
		delReq := httptest.NewRequest(http.MethodDelete, "/emulator/v1/projects/"+e.project+"/databases/(default)/documents", nil)
		h.ServeHTTP(delRec, delReq)
		if delRec.Code == http.StatusOK || delRec.Code == http.StatusNoContent {
			t.Errorf("flyerbase-firestore (Emulator=%v) DELETE /documents returned %d (%s), want neither route served", emuFlag, delRec.Code, delRec.Body.String())
		}
	}
	// Document still exists after calling the production handler.
	if got := e.getDocCode(ctx, alice, e.project, relPath); got != codes.OK {
		t.Fatalf("doc after prod handler check: %v, want OK", got)
	}
}

// TestRulesUnitTestLoadSecurityRules verifies PUT /emulator/v1/projects/{project}:securityRules:
// replacing -firestore-ruleset and earlier PUT rules across every project, with or without name,
// updating get() lookup collections, and refusing + logging untranslatable rules with their lines.
func TestRulesUnitTestLoadSecurityRules(t *testing.T) {
	initCol := rutRand("init_")
	colA := rutRand("cola_")
	colB := rutRand("colb_")
	lookupCol := rutRand("acl_")
	claimKey := rutRand("tier_")
	claimVal := rutRand("gold_")
	projA := rutRand("proja-")
	projB := rutRand("projb-")

	rulesDir := rutImportRulesDir(t, fmt.Sprintf(`
    match /%s/{id} {
      allow read, write: if request.auth != null && request.auth.uid == 'inituser';
    }
  `, initCol))
	e := startRutEmulator(t, false, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	initUser := rutUnsignedJWT(t, map[string]any{"sub": "inituser", "user_id": "inituser"})
	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice", claimKey: claimVal})
	bob := rutUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob", claimKey: "other"})

	e.seedDoc(ctx, t, e.project, initCol+"/d1", map[string]*pb.Value{"v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, colA+"/d1", map[string]*pb.Value{"v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, colB+"/d1", map[string]*pb.Value{"v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, lookupCol+"/alice", map[string]*pb.Value{"allowed": rutBoolVal(true)})
	e.seedDoc(ctx, t, e.project, lookupCol+"/bob", map[string]*pb.Value{"allowed": rutBoolVal(false)})

	if got := e.getDocCode(ctx, initUser, e.project, initCol+"/d1"); got != codes.OK {
		t.Fatalf("initial rules should allow inituser on %s: %v", initCol, got)
	}
	if got := e.getDocCode(ctx, alice, e.project, colA+"/d1"); got != codes.PermissionDenied {
		t.Fatalf("initial rules should deny alice on %s: %v", colA, got)
	}

	// 1. PUT with missing "name", using a custom claim and a brand-new get() lookup collection.
	rules1 := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} {
      allow read: if request.auth != null && request.auth.token.%s == %q;
    }
    match /%s/{id} {
      allow read: if request.auth != null
        && get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.allowed == true;
    }
  `, colA, claimKey, claimVal, colB, lookupCol))
	if code, raw := e.putRules(ctx, t, projA, "", rules1); code != http.StatusOK {
		t.Fatalf("PUT rules1 (no name): status %d (%s)", code, raw)
	}

	// Immediately in effect: initial -firestore-ruleset is replaced, and rules1 applies to EVERY project.
	for _, proj := range []string{projA, projB, e.project} {
		if got := e.getDocCode(ctx, initUser, proj, initCol+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s: old -firestore-ruleset still active on %s: %v", proj, initCol, got)
		}
		if got := e.getDocCode(ctx, alice, proj, colA+"/d1"); got != codes.OK {
			t.Errorf("project %s: alice should read %s: %v", proj, colA, got)
		}
		if got := e.getDocCode(ctx, bob, proj, colA+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s: bob should be denied %s: %v", proj, colA, got)
		}
		if got := e.getDocCode(ctx, "", proj, colA+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s: guest should be denied %s: %v", proj, colA, got)
		}
		if got := e.getDocCode(ctx, alice, proj, colB+"/d1"); got != codes.OK {
			t.Errorf("project %s: alice should read %s via new get() lookup: %v", proj, colB, got)
		}
		if got := e.getDocCode(ctx, bob, proj, colB+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s: bob should be denied %s via get() lookup: %v", proj, colB, got)
		}
	}

	// 2. PUT again under a different project with "name" present: replaces rules1 everywhere,
	// and Bearer owner (withSecurityRulesDisabled / Admin SDK) still bypasses deny-all rules.
	lockedCol := rutRand("locked_")
	rules2 := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} {
      allow read: if request.auth != null && request.auth.uid == 'bob';
    }
    match /%s/{id} {
      allow read, write: if false;
    }
  `, colA, lockedCol))
	if code, raw := e.putRules(ctx, t, projB, "firestore.rules", rules2); code != http.StatusOK {
		t.Fatalf("PUT rules2: status %d (%s)", code, raw)
	}
	for _, proj := range []string{projA, projB, e.project} {
		if got := e.getDocCode(ctx, bob, proj, colA+"/d1"); got != codes.OK {
			t.Errorf("project %s after rules2: bob should read %s: %v", proj, colA, got)
		}
		if got := e.getDocCode(ctx, alice, proj, colA+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s after rules2: alice should be denied %s: %v", proj, colA, got)
		}
		if got := e.getDocCode(ctx, alice, proj, colB+"/d1"); got != codes.PermissionDenied {
			t.Errorf("project %s after rules2: alice should be denied %s: %v", proj, colB, got)
		}
	}
	e.seedDoc(ctx, t, projB, lockedCol+"/sec1", map[string]*pb.Value{"v": rutStrVal("ok")})
	if got := e.getDocCode(ctx, "owner", projB, lockedCol+"/sec1"); got != codes.OK {
		t.Errorf("owner should still bypass deny-all rules after PUT: %v", got)
	}
	if got := e.getDocCode(ctx, bob, projB, lockedCol+"/sec1"); got != codes.PermissionDenied {
		t.Errorf("bob should be denied %s after PUT: %v", lockedCol, got)
	}

	// 3. Untranslatable rules are refused (fail closed) and each place is logged with its line.
	colOk := rutRand("ok_")
	colBad1 := rutRand("untrans1_")
	colBad2 := rutRand("untrans2_")
	e.seedDoc(ctx, t, e.project, colOk+"/d1", map[string]*pb.Value{"v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, colBad1+"/d1", map[string]*pb.Value{"label": rutStrVal("YES")})
	e.seedDoc(ctx, t, e.project, colBad2+"/d1", map[string]*pb.Value{"v": rutStrVal("1")})

	pad1 := 10 + rand.IntN(10)
	pad2 := 6 + rand.IntN(10)
	var b strings.Builder
	b.WriteString("rules_version = '2';\n")
	b.WriteString("service cloud.firestore {\n")
	b.WriteString("  match /databases/{database}/documents {\n")
	fmt.Fprintf(&b, "    match /%s/{id} { allow read: if request.auth != null; }\n", colOk)
	for range pad1 {
		b.WriteString("    // pad\n")
	}
	line1 := strings.Count(b.String(), "\n") + 1
	fmt.Fprintf(&b, "    match /%s/{id} { allow read: if resource.data.label.lower() == 'yes'; }\n", colBad1)
	for range pad2 {
		b.WriteString("    // pad\n")
	}
	line2 := strings.Count(b.String(), "\n") + 1
	fmt.Fprintf(&b, "    match /%s/{id} { allow read: if request.path == /databases/$(database)/documents/%s/d1; }\n", colBad2, colBad2)
	b.WriteString("  }\n}\n")

	logMark := e.stderr.Len()
	if code, raw := e.putRules(ctx, t, projA, "custom.rules", b.String()); code != http.StatusOK {
		t.Fatalf("PUT rules with untranslatable allows: status %d (%s)", code, raw)
	}
	if got := e.getDocCode(ctx, alice, projA, colOk+"/d1"); got != codes.OK {
		t.Errorf("translatable collection %s should allow alice: %v", colOk, got)
	}
	if got := e.getDocCode(ctx, alice, projA, colBad1+"/d1"); got != codes.PermissionDenied {
		t.Errorf("untranslatable collection %s should refuse alice: %v", colBad1, got)
	}
	if got := e.getDocCode(ctx, alice, projA, colBad2+"/d1"); got != codes.PermissionDenied {
		t.Errorf("untranslatable collection %s should refuse alice: %v", colBad2, got)
	}

	re1 := regexp.MustCompile(`\b` + strconv.Itoa(line1) + `\b`)
	re2 := regexp.MustCompile(`\b` + strconv.Itoa(line2) + `\b`)
	logged := false
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		delta := e.stderr.Since(logMark)
		if re1.MatchString(delta) && re2.MatchString(delta) {
			logged = true
			break
		}
	}
	if !logged {
		t.Errorf("emulator log after PUT did not name both untranslated lines %d and %d:\n%s", line1, line2, e.stderr.Since(logMark))
	}
}

// TestRulesUnitTestBadSecurityRules verifies that invalid rules (syntax errors
// naming their line), non-JSON bodies, empty file lists, and multi-file payloads
// return 400 in Firestore's error format while keeping the previous rules active.
func TestRulesUnitTestBadSecurityRules(t *testing.T) {
	colKeep := rutRand("keep_")
	proj := rutRand("badproj-")
	rulesDir := rutImportRulesDir(t, fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, colKeep))
	e := startRutEmulator(t, false, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	bob := rutUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob"})
	e.seedDoc(ctx, t, proj, colKeep+"/d1", map[string]*pb.Value{"v": rutStrVal("keep")})

	goodRules := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} {
      allow read: if request.auth != null && request.auth.uid == 'alice';
    }
  `, colKeep))
	if code, raw := e.putRules(ctx, t, proj, "firestore.rules", goodRules); code != http.StatusOK {
		t.Fatalf("PUT good rules: status %d (%s)", code, raw)
	}
	checkKept := func(after string) {
		t.Helper()
		if got := e.getDocCode(ctx, alice, proj, colKeep+"/d1"); got != codes.OK {
			t.Errorf("after %s: alice should still read %s, got %v", after, colKeep, got)
		}
		if got := e.getDocCode(ctx, bob, proj, colKeep+"/d1"); got != codes.PermissionDenied {
			t.Errorf("after %s: bob should still be denied %s, got %v", after, colKeep, got)
		}
	}
	checkKept("initial PUT")

	// 1. Two syntax errors on different randomized line numbers: message must name the line.
	padA := 8 + rand.IntN(12)
	padB := padA + 5 + rand.IntN(10)
	for _, pad := range []int{padA, padB} {
		var sb strings.Builder
		sb.WriteString("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n")
		for range pad {
			sb.WriteString("    // comment\n")
		}
		badLine := strings.Count(sb.String(), "\n") + 1
		sb.WriteString("    match /x/{id} { allow read: if ( ; }\n  }\n}\n")
		code, raw := e.putRules(ctx, t, proj, "bad.rules", sb.String())
		msg := rutAssertBadRequest(t, fmt.Sprintf("syntax error line %d", badLine), code, raw)
		if !regexp.MustCompile(`\b` + strconv.Itoa(badLine) + `\b`).MatchString(msg) {
			t.Errorf("syntax error at line %d: error.message %q does not contain line %d", badLine, msg, badLine)
		}
		checkKept(fmt.Sprintf("syntax error line %d", badLine))
	}

	// 2. Non-JSON body.
	code, raw, err := e.putRulesRaw(ctx, proj, "{not valid json")
	if err != nil {
		t.Fatalf("PUT non-JSON: %v", err)
	}
	rutAssertBadRequest(t, "non-JSON body", code, raw)
	checkKept("non-JSON body")

	// 3. No file (empty files list and empty object).
	for _, tc := range []struct {
		name, body string
	}{
		{"empty-files", `{"rules":{"files":[]}}`},
		{"empty-object", `{}`},
	} {
		code, raw, err := e.putRulesRaw(ctx, proj, tc.body)
		if err != nil {
			t.Fatalf("PUT %s: %v", tc.name, err)
		}
		rutAssertBadRequest(t, tc.name, code, raw)
		checkKept(tc.name)
	}

	// A valid file followed by another JSON value is not a single JSON
	// request. A streaming decoder must not activate the first value.
	otherRules, err := json.Marshal(map[string]any{"rules": map[string]any{
		"files": []map[string]string{{"content": rutWrapRules("match /{d=**} { allow read: if true; }")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	code, raw, err = e.putRulesRaw(ctx, proj, string(otherRules)+" {}")
	if err != nil {
		t.Fatal(err)
	}
	rutAssertBadRequest(t, "two JSON values", code, raw)
	checkKept("two JSON values")

	// 4. More than one file.
	twoFiles, _ := json.Marshal(map[string]any{
		"rules": map[string]any{
			"files": []map[string]string{
				{"name": "a.rules", "content": goodRules},
				{"name": "b.rules", "content": goodRules},
			},
		},
	})
	code, raw, err = e.putRulesRaw(ctx, proj, string(twoFiles))
	if err != nil {
		t.Fatalf("PUT two files: %v", err)
	}
	rutAssertBadRequest(t, "two files", code, raw)
	checkKept("two files")
}

// TestRulesUnitTestClearDocuments verifies DELETE /emulator/v1/projects/{project}/databases/(default)/documents:
// deletes every document including nested subcollections and docs under missing parents,
// notifies open document and query listeners, answers 200 only once reads find none,
// updates the commit log (so exists() in rules sees them gone), and works under deny-all rules.
func TestRulesUnitTestClearDocuments(t *testing.T) {
	colA := rutRand("orders_")
	subName := rutRand("lines_")
	deepName := rutRand("notes_")
	ghostCol := rutRand("ghosts_")
	flagCol := rutRand("flags_")
	gateCol := rutRand("gates_")
	otherProj := rutRand("other-")

	rulesDir := rutImportRulesDir(t, fmt.Sprintf(`
    match /%s/{id} {
      allow read: if request.auth != null;
      match /%s/{sid} {
        allow read: if request.auth != null;
      }
    }
    match /%s/{id} {
      allow read: if request.auth != null && !exists(/databases/$(database)/documents/%s/lock);
    }
  `, colA, subName, gateCol, flagCol))
	e := startRutEmulator(t, false, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	bob := rutUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob"})

	allPaths := []string{
		colA + "/d1",
		colA + "/d2",
		colA + "/d1/" + subName + "/s1",
		colA + "/d1/" + subName + "/s1/" + deepName + "/x1",
		ghostCol + "/missingParent/items/i1",
		flagCol + "/lock",
		gateCol + "/g1",
	}
	for _, p := range allPaths {
		e.seedDoc(ctx, t, e.project, p, map[string]*pb.Value{"path": rutStrVal(p)})
	}
	if got := e.getDocCode(ctx, bob, e.project, gateCol+"/g1"); got != codes.PermissionDenied {
		t.Fatalf("bob should be denied %s/g1 while %s/lock exists: %v", gateCol, flagCol, got)
	}

	// Open document listener, top-level query listener, and subcollection query listener.
	wDoc := rutStartWatch(t, e.c, alice, e.db, &pb.Target{
		TargetId: 1,
		TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{
			Documents: []string{e.root + "/" + colA + "/d1"},
		}},
	})
	wTop := rutStartWatch(t, e.c, alice, e.db, &pb.Target{
		TargetId: 1,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{
			Parent: e.root,
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: colA}},
			}},
		}},
	})
	wSub := rutStartWatch(t, e.c, alice, e.db, &pb.Target{
		TargetId: 1,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{
			Parent: e.root + "/" + colA + "/d1",
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: subName}},
			}},
		}},
	})
	wDoc.waitDocs(10*time.Second, e.root+"/"+colA+"/d1")
	wTop.waitDocs(10*time.Second, e.root+"/"+colA+"/d1", e.root+"/"+colA+"/d2")
	wSub.waitDocs(10*time.Second, e.root+"/"+colA+"/d1/"+subName+"/s1")

	// DELETE using another project id and no Authorization header.
	e.pg.mu.Lock()
	e.pg.stallDelete = func() { time.Sleep(250 * time.Millisecond) }
	e.pg.mu.Unlock()
	code, raw, err := e.clearDocs(ctx, otherProj)
	if err != nil {
		t.Fatalf("DELETE /documents: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("DELETE /documents: status %d (%s)", code, raw)
	}

	// Immediately after 200 (no sleep), even an eventual read (without consistency=strong)
	// and Firestore strong reads/queries must find none of the documents.
	for _, p := range []string{colA + "/d1", colA + "/d1/" + subName + "/s1"} {
		evReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.apiURL+"/v1/documents/"+p, nil)
		evReq.Header.Set("Authorization", "Bearer "+alice)
		evResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(evReq)
		if err != nil {
			t.Fatalf("eventual GET %s after DELETE: %v", p, err)
		}
		_ = evResp.Body.Close()
		if evResp.StatusCode != http.StatusNotFound {
			t.Errorf("after DELETE: eventual GET %s = %d, want 404 (projection must have applied deletes before 200)", p, evResp.StatusCode)
		}
	}
	for _, p := range allPaths {
		if got := e.getDocCode(ctx, "owner", e.project, p); got != codes.NotFound {
			t.Errorf("after DELETE: GetDocument(%s) = %v, want NotFound", p, got)
		}
	}
	for _, qc := range []struct{ parent, coll string }{
		{"", colA},
		{"", flagCol},
		{colA + "/d1", subName},
		{ghostCol + "/missingParent", "items"},
	} {
		docs, err := e.queryDocs(ctx, t, "owner", e.project, qc.parent, qc.coll)
		if err != nil || len(docs) != 0 {
			t.Errorf("after DELETE: query %s/%s = %v (%v), want empty", qc.parent, qc.coll, docs, err)
		}
	}

	// All three open listeners must see the documents go.
	wDoc.waitDocs(10 * time.Second)
	wTop.waitDocs(10 * time.Second)
	wSub.waitDocs(10 * time.Second)

	// Commit log also saw the delete: exists(flagCol/lock) is now false, so bob can read gateCol/g2.
	e.seedDoc(ctx, t, e.project, gateCol+"/g2", map[string]*pb.Value{"ok": rutStrVal("yes")})
	if got := e.getDocCode(ctx, bob, e.project, gateCol+"/g2"); got != codes.OK {
		t.Errorf("after DELETE cleared %s/lock, bob should read %s/g2: %v", flagCol, gateCol, got)
	}

	// Even under deny-all rules, DELETE without auth clears the database and succeeds when empty too.
	if code, raw := e.putRules(ctx, t, e.project, "", rutWrapRules(`match /{d=**} { allow read, write: if false; }`)); code != http.StatusOK {
		t.Fatalf("PUT deny-all rules: %d (%s)", code, raw)
	}
	if code, raw, err := e.clearDocs(ctx, e.project); err != nil || code != http.StatusOK {
		t.Fatalf("DELETE under deny-all rules: %d (%s), %v", code, raw, err)
	}
	if got := e.getDocCode(ctx, "owner", e.project, gateCol+"/g2"); got != codes.NotFound {
		t.Errorf("after second DELETE: %s/g2 = %v, want NotFound", gateCol, got)
	}
	if code, raw, err := e.clearDocs(ctx, e.project); err != nil || code != http.StatusOK {
		t.Fatalf("DELETE on empty database: %d (%s), %v", code, raw, err)
	}
}

// TestRulesUnitTestRulesFlagAndFilesStay verifies that an emulator started with
// -rules rejects PUT :securityRules with a 400 naming -firestore-ruleset, while
// DELETE /documents clears documents and leaves uploaded Storage files intact.
func TestRulesUnitTestRulesFlagAndFilesStay(t *testing.T) {
	coll := rutRand("docs_")
	bucket := rutRand("bkt-")
	fileName := "users/alice/" + rutRand("img-") + ".png"
	filePayload := []byte("file-bytes-" + rutRand("payload-"))

	cedarDir := t.TempDir()
	schema := `entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Agent = { roles: Set<String> };
entity Workload = { roles: Set<String> };
entity Collection;
entity Doc in [Collection] = { title?: String };
entity Folder in [Folder];
entity StorageObject in [Folder] = { path: String, owner?: User, size: Long, contentType: String };
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action get, list, create, update, delete appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [Doc],
  context: RequestContext,
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`
	policy := `permit (principal, action in [Action::"get", Action::"list", Action::"create", Action::"update", Action::"delete"], resource is Doc);
permit (principal is User, action in [Action::"readObject", Action::"writeObject", Action::"deleteObject"], resource is StorageObject)
when { resource has owner && resource.owner == principal };
`
	if err := os.WriteFile(filepath.Join(cedarDir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cedarDir, "rules.cedar"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}

	e := startRutEmulator(t, false, "-rules", cedarDir, "-types", coll+"=Doc")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})

	// Seed documents (top-level and subcollection) and upload a Storage file.
	e.seedDoc(ctx, t, e.project, coll+"/d1", map[string]*pb.Value{"title": rutStrVal("top")})
	e.seedDoc(ctx, t, e.project, coll+"/d1/sub/s1", map[string]*pb.Value{"title": rutStrVal("nested")})

	objURL := e.apiURL + "/v1/buckets/" + bucket + "/objects/" + fileName
	upReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, objURL, bytes.NewReader(filePayload))
	upReq.Header.Set("Authorization", "Bearer "+alice)
	upReq.Header.Set("Content-Type", "image/png")
	upResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(upReq)
	if err != nil {
		t.Fatalf("upload file: %v", err)
	}
	upBody, _ := io.ReadAll(upResp.Body)
	_ = upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload file: status %d (%s)", upResp.StatusCode, upBody)
	}

	// 1. PUT :securityRules on an emulator started with -rules returns 400 naming -firestore-ruleset.
	code, raw := e.putRules(ctx, t, e.project, "firestore.rules", rutWrapRules(`match /{d=**} { allow read, write: if false; }`))
	if code != http.StatusBadRequest {
		t.Fatalf("PUT :securityRules with -rules: status %d, want 400 (body=%q)", code, string(raw))
	}
	if !strings.Contains(string(raw), "-firestore-ruleset") {
		t.Errorf("PUT :securityRules with -rules: body %q does not say to start with -firestore-ruleset", string(raw))
	}
	// Existing -rules stay in use.
	if got := e.getDocCode(ctx, alice, e.project, coll+"/d1"); got != codes.OK {
		t.Errorf("after refused PUT with -rules: doc read = %v, want OK", got)
	}

	// 2. DELETE /documents deletes the documents while uploaded Storage files stay.
	delCode, delRaw, err := e.clearDocs(ctx, e.project)
	if err != nil || delCode != http.StatusOK {
		t.Fatalf("DELETE /documents with -rules: status %d (%s), %v", delCode, delRaw, err)
	}
	if got := e.getDocCode(ctx, alice, e.project, coll+"/d1"); got != codes.NotFound {
		t.Errorf("top-level doc after DELETE: %v, want NotFound", got)
	}
	if got := e.getDocCode(ctx, alice, e.project, coll+"/d1/sub/s1"); got != codes.NotFound {
		t.Errorf("subcollection doc after DELETE: %v, want NotFound", got)
	}

	// Download the file through its signed URL and verify its exact bytes survived.
	urlReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, objURL+"?alt=url", nil)
	urlReq.Header.Set("Authorization", "Bearer "+alice)
	urlResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(urlReq)
	if err != nil {
		t.Fatalf("get signed URL: %v", err)
	}
	urlBody, _ := io.ReadAll(urlResp.Body)
	_ = urlResp.Body.Close()
	if urlResp.StatusCode != http.StatusOK {
		t.Fatalf("get signed URL after DELETE /documents: status %d (%s)", urlResp.StatusCode, urlBody)
	}
	var signed struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(urlBody, &signed); err != nil || signed.URL == "" {
		t.Fatalf("decode signed URL: %v (%s)", err, urlBody)
	}
	dlReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, signed.URL, nil)
	dlResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(dlReq)
	if err != nil {
		t.Fatalf("download file after DELETE /documents: %v", err)
	}
	gotBytes, _ := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK || !bytes.Equal(gotBytes, filePayload) {
		t.Fatalf("file after DELETE /documents: status %d, got %q, want %q", dlResp.StatusCode, gotBytes, filePayload)
	}
}

// TestRulesUnitTestOpenListenersOnRulesChange verifies that listeners already
// open when rules change are decided by the new rules without waiting for any
// document write: losing access rejects them with PermissionDenied, narrowing
// removes disallowed documents, widening adds newly allowed documents, and
// unaffected listeners keep receiving updates.
func TestRulesUnitTestOpenListenersOnRulesChange(t *testing.T) {
	docCol := rutRand("docs_")
	col := rutRand("items_")
	rulesDir := rutImportRulesDir(t, fmt.Sprintf(`
    match /%s/{id} { allow read: if true; }
    match /%s/{id} { allow read: if true; }
  `, docCol, col))
	e := startRutEmulator(t, false, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	bob := rutUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob"})
	carol := rutUnsignedJWT(t, map[string]any{"sub": "carol", "user_id": "carol"})

	e.seedDoc(ctx, t, e.project, docCol+"/d1", map[string]*pb.Value{"owner": rutStrVal("alice"), "v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, col+"/a", map[string]*pb.Value{"owner": rutStrVal("alice"), "v": rutStrVal("1")})
	e.seedDoc(ctx, t, e.project, col+"/b", map[string]*pb.Value{"owner": rutStrVal("bob"), "v": rutStrVal("1")})

	docD1 := e.root + "/" + docCol + "/d1"
	itemA := e.root + "/" + col + "/a"
	itemB := e.root + "/" + col + "/b"

	queryTarget := &pb.Target{
		TargetId: 1,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{
			Parent: e.root,
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: col}},
			}},
		}},
	}
	wAliceDoc := rutStartWatch(t, e.c, alice, e.db, &pb.Target{
		TargetId:   1,
		TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{docD1}}},
	})
	wAliceQ := rutStartWatch(t, e.c, alice, e.db, queryTarget)
	wCarolQ := rutStartWatch(t, e.c, carol, e.db, queryTarget)
	wBobDoc := rutStartWatch(t, e.c, bob, e.db, &pb.Target{
		TargetId:   1,
		TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{itemB}}},
	})

	wAliceDoc.waitDocs(10*time.Second, docD1)
	wAliceQ.waitDocs(10*time.Second, itemA, itemB)
	wCarolQ.waitDocs(10*time.Second, itemA, itemB)
	wBobDoc.waitDocs(10*time.Second, itemB)

	// Change 1 (no document writes): deny alice on docCol, narrow col to own docs only.
	narrowRules := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} { allow read: if request.auth != null && request.auth.uid == 'bob'; }
    match /%s/{id} { allow read: if request.auth != null && resource.data.owner == request.auth.uid; }
  `, docCol, col))
	if code, raw := e.putRules(ctx, t, e.project, "", narrowRules); code != http.StatusOK {
		t.Fatalf("PUT narrow rules: %d (%s)", code, raw)
	}
	wAliceDoc.waitDenied(10 * time.Second)
	wAliceQ.waitDocs(10*time.Second, itemA)
	wCarolQ.waitDocs(10 * time.Second)

	// Bob's listener is still allowed and receives live updates.
	e.seedDoc(ctx, t, e.project, col+"/b", map[string]*pb.Value{"owner": rutStrVal("bob"), "v": rutStrVal("2")})
	wBobDoc.waitDocField(10*time.Second, itemB, "v", "2")

	// Change 2 (no document writes): widen col back to all signed-in users.
	wideRules := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} { allow read: if request.auth != null; }
  `, col))
	if code, raw := e.putRules(ctx, t, e.project, "", wideRules); code != http.StatusOK {
		t.Fatalf("PUT wide rules: %d (%s)", code, raw)
	}
	wAliceQ.waitDocs(10*time.Second, itemA, itemB)

	// Change 3 (no document writes): deny col completely.
	denyRules := rutWrapRules(fmt.Sprintf(`
    match /%s/{id} { allow read: if false; }
  `, col))
	if code, raw := e.putRules(ctx, t, e.project, "", denyRules); code != http.StatusOK {
		t.Fatalf("PUT deny rules: %d (%s)", code, raw)
	}
	wAliceQ.waitDenied(10 * time.Second)
	wBobDoc.waitDenied(10 * time.Second)
}

// TestRulesUnitTestRevokeThenRestore models two consecutive test setups.
// A completed revocation must end the original target, even when the
// next setup restores access before a periodic rules refresh.
func TestRulesUnitTestRevokeThenRestore(t *testing.T) {
	coll := rutRand("plans_")
	path := coll + "/" + rutRand("plan-")
	allow := fmt.Sprintf("match /%s/{id} { allow read: if true; }", coll)
	deny := fmt.Sprintf("match /%s/{id} { allow read: if false; }", coll)
	e := startRutEmulator(t, false, "-firestore-ruleset", rutImportRulesDir(t, allow))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	user := rutUnsignedJWT(t, map[string]any{"sub": "reader", "user_id": "reader"})
	e.seedDoc(ctx, t, e.project, path, map[string]*pb.Value{"title": rutStrVal("plan")})
	name := e.root + "/" + path
	for cycle := range 2 {
		w := rutStartWatch(t, e.c, user, e.db, &pb.Target{
			TargetId:   1,
			TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{name}}},
		})
		w.waitDocs(5*time.Second, name)
		for _, step := range []struct {
			rules string
			want  codes.Code
		}{{deny, codes.PermissionDenied}, {allow, codes.OK}} {
			if code, raw := e.putRules(ctx, t, rutRand("project-"), "", rutWrapRules(step.rules)); code != http.StatusOK {
				t.Fatalf("cycle %d: PUT rules: %d (%s)", cycle, code, raw)
			}
			if got := e.getDocCode(ctx, user, e.project, path); got != step.want {
				t.Fatalf("cycle %d: read under new rules: got %v, want %v", cycle, got, step.want)
			}
		}
		// Allow for transport delay. Only a new listener can regain access.
		w.waitDenied(3 * time.Second)
	}
}

// TestRulesUnitTestDemo shows a @firebase/rules-unit-testing cycle against a
// single -firestore address: load rules over HTTP, enforce them over gRPC, and
// clear all documents between tests.
func TestRulesUnitTestDemo(t *testing.T) {
	rulesDir := rutImportRulesDir(t, `match /{d=**} { allow read, write: if false; }`)
	e := startRutEmulator(t, false, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	demoRules := rutWrapRules(`
    match /notes/{id} {
      allow read, write: if request.auth != null && request.auth.uid == 'alice';
    }
  `)
	putBody, _ := json.Marshal(map[string]any{
		"rules": map[string]any{"files": []map[string]string{{"content": demoRules}}},
	})
	putCode, putRaw, putErr := e.putRulesRaw(ctx, "demo-app", string(putBody))
	if putErr != nil {
		fmt.Printf("PUT /emulator/v1/projects/demo-app:securityRules -> error\n")
		t.Fatalf("PUT :securityRules on -firestore failed: %v", putErr)
	}
	fmt.Printf("PUT /emulator/v1/projects/demo-app:securityRules -> %d\n", putCode)
	if putCode != http.StatusOK {
		t.Fatalf("PUT :securityRules: status %d (%s)", putCode, putRaw)
	}

	alice := rutUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	bob := rutUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob"})
	db := "projects/demo-app/databases/(default)"
	note := db + "/documents/notes/welcome"

	_, errAlice := e.c.Commit(rutAuthCtx(ctx, alice), &pb.CommitRequest{
		Database: db,
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   note,
			Fields: map[string]*pb.Value{"text": rutStrVal("hello")},
		}}}},
	})
	fmt.Printf("gRPC alice write /notes/welcome -> %v\n", status.Code(errAlice))

	_, errBob := e.c.GetDocument(rutAuthCtx(ctx, bob), &pb.GetDocumentRequest{Name: note})
	fmt.Printf("gRPC bob read /notes/welcome -> %v\n", status.Code(errBob))

	// Seed more than one default page and a descendant of a document
	// beyond the first page. One commit keeps setup independent of latency.
	count := 103 + rand.IntN(12)
	var writes []*pb.Write
	nested := note + "/comments/" + rutRand("reply-")
	for i := range count + 1 {
		name := nested
		if i < count {
			name = fmt.Sprintf("%s/documents/notes/d%03d", db, i)
		}
		writes = append(writes, &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
			Name: name, Fields: map[string]*pb.Value{"text": rutStrVal("seed")},
		}}})
	}
	if _, err := e.c.Commit(rutAuthCtx(ctx, "owner"), &pb.CommitRequest{Database: db, Writes: writes}); err != nil {
		t.Fatalf("seed notes: %v", err)
	}
	for _, name := range []string{writes[count-1].GetUpdate().GetName(), nested} {
		if _, err := e.c.GetDocument(rutAuthCtx(ctx, "owner"), &pb.GetDocumentRequest{Name: name}); err != nil {
			t.Fatalf("before clear: %s: %v", name, err)
		}
	}
	fmt.Printf("Seeded %d notes and a nested comment\n", count+1)

	delCode, delRaw, delErr := e.clearDocs(ctx, "demo-app")
	if delErr != nil {
		fmt.Printf("DELETE /emulator/v1/projects/demo-app/databases/(default)/documents -> error\n")
		t.Fatalf("DELETE /documents failed: %v", delErr)
	}
	fmt.Printf("DELETE /emulator/v1/projects/demo-app/databases/(default)/documents -> %d\n", delCode)

	_, errAfter := e.c.GetDocument(rutAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: note})
	fmt.Printf("gRPC alice read /notes/welcome after clear -> %v\n", status.Code(errAfter))

	if remaining, err := e.queryDocs(ctx, t, "owner", "demo-app", "", "notes"); err != nil || len(remaining) != 0 {
		t.Fatalf("notes after clear: %v, %v", remaining, err)
	}
	if _, err := e.c.GetDocument(rutAuthCtx(ctx, "owner"), &pb.GetDocumentRequest{Name: nested}); status.Code(err) != codes.NotFound {
		t.Fatalf("nested comment after clear: %v, want NotFound", err)
	}
	fmt.Println("No notes or nested comment remain")
	if errAlice != nil {
		t.Fatalf("alice write failed: %v", errAlice)
	}
	if status.Code(errBob) != codes.PermissionDenied {
		t.Fatalf("bob read: got %v, want PermissionDenied", errBob)
	}
	if delCode != http.StatusOK {
		t.Fatalf("DELETE /documents: status %d (%s)", delCode, delRaw)
	}
	if status.Code(errAfter) != codes.NotFound {
		t.Fatalf("alice read after clear: got %v, want NotFound", errAfter)
	}
}
