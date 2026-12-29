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
	"os"
	"os/exec"
	"path/filepath"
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

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const ownRulesEnv = "FLYERBASE_TEST_OWN_RULES_MAIN"

func init() {
	if os.Getenv(ownRulesEnv) != "" {
		main()
		os.Exit(0)
	}
}

func ownRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func ownFreeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func ownUnsignedJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none","type":"JWT"}`)) + "." + enc.EncodeToString(b) + "."
}

func ownAuthCtx(ctx context.Context, tok string) context.Context {
	if tok == "" {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok))
}

func ownStrVal(s string) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: s}}
}

func ownImportRules(t *testing.T, rulesBody string) string {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		rulesBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate rules: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	return dir
}

// ownPGDoc is one document stored in ownFakePG.
type ownPGDoc struct {
	path       string
	collection string
	data       string
	seq        int64
	deleted    bool
	types      string
}

// ownFakePG is an in-memory pgproto3 stand-in for Postgres so flyerbase-emulator
// tests run without Postgres or network access.
type ownFakePG struct {
	mu      sync.Mutex
	applied int64
	docs    map[string]ownPGDoc
	tm      *pgtype.Map
	addr    string
}

func newOwnFakePG(t *testing.T) *ownFakePG {
	t.Helper()
	pg := &ownFakePG{
		docs: map[string]ownPGDoc{},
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

func (p *ownFakePG) url() string {
	return "postgres://u@" + p.addr + "/x?sslmode=disable"
}

func ownInt8Bytes(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[:]
}

func ownNowTSBytes() []byte {
	// Postgres timestamptz binary: microseconds since 2000-01-01 UTC.
	pgEpoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	us := time.Since(pgEpoch).Microseconds()
	return ownInt8Bytes(us)
}

func ownDecodeInt64(b []byte, format int16) int64 {
	if len(b) == 0 {
		return 0
	}
	if format == 1 && len(b) == 8 {
		return int64(binary.BigEndian.Uint64(b))
	}
	v, _ := strconv.ParseInt(string(b), 10, 64)
	return v
}

func (p *ownFakePG) decodeStringSlice(oid uint32, b []byte, format int16) []string {
	var out []string
	plan := p.tm.PlanScan(oid, format, &out)
	if plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *ownFakePG) decodePtrStringSlice(oid uint32, b []byte, format int16) []*string {
	var out []*string
	plan := p.tm.PlanScan(oid, format, &out)
	if plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *ownFakePG) decodeInt64Slice(oid uint32, b []byte, format int16) []int64 {
	var out []int64
	plan := p.tm.PlanScan(oid, format, &out)
	if plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *ownFakePG) decodeBoolSlice(oid uint32, b []byte, format int16) []bool {
	var out []bool
	plan := p.tm.PlanScan(oid, format, &out)
	if plan != nil {
		_ = plan.Scan(b, &out)
	}
	return out
}

func (p *ownFakePG) serve(c net.Conn) {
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

func ownFmt(fmts []int16, i int) int16 {
	if len(fmts) == 1 {
		return fmts[0]
	}
	if i < len(fmts) {
		return fmts[i]
	}
	return 0
}

func ownEncJSONB(s string, format int16) []byte {
	if format == 1 {
		out := make([]byte, 1+len(s))
		out[0] = 1
		copy(out[1:], s)
		return out
	}
	return []byte(s)
}

func ownEncInt8(v int64, format int16) []byte {
	if format == 1 {
		return ownInt8Bytes(v)
	}
	return []byte(strconv.FormatInt(v, 10))
}

func ownEncBool(v bool, format int16) []byte {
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

func ownEncNowTS(format int16) []byte {
	if format == 1 {
		return ownNowTSBytes()
	}
	return []byte(time.Now().UTC().Format("2006-01-02 15:04:05.999999Z07:00"))
}

func (p *ownFakePG) describe(b *pgproto3.Backend, objType byte, sql string) {
	sendParams := func(oids ...uint32) {
		if objType == 'S' {
			b.Send(&pgproto3.ParameterDescription{ParameterOIDs: oids})
		}
	}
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
	case strings.HasPrefix(strings.TrimSpace(sql), "SELECT path, data, seq, create_time, update_time, types FROM documents"):
		var oids []uint32
		for strings.Contains(sql, fmt.Sprintf("$%d", len(oids)+1)) {
			oids = append(oids, pgtype.TextOID)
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
		var oids []uint32
		if strings.Contains(sql, "$1") {
			oids = append(oids, pgtype.Int8OID)
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("applied"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "SELECT gen FROM projection_generations WHERE live"):
		sendParams()
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("gen"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "count("):
		var oids []uint32
		for strings.Contains(sql, fmt.Sprintf("$%d", len(oids)+1)) {
			oids = append(oids, pgtype.TextOID)
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("count"), DataTypeOID: pgtype.Int8OID, DataTypeSize: 8, TypeModifier: -1},
		}})
	case strings.Contains(sql, "advisory_lock("):
		var oids []uint32
		if strings.Contains(sql, "$1") {
			oids = append(oids, pgtype.TextOID)
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("locked"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
		}})
	default:
		var oids []uint32
		for strings.Contains(sql, fmt.Sprintf("$%d", len(oids)+1)) {
			oids = append(oids, pgtype.TextOID)
		}
		sendParams(oids...)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("x"), DataTypeOID: pgtype.BoolOID, DataTypeSize: 1, TypeModifier: -1},
		}})
	}
}

func (p *ownFakePG) execute(b *pgproto3.Backend, sql string, params [][]byte, fmts, resFmts []int16) {
	switch {
	case strings.Contains(sql, "ON CONFLICT (path) DO UPDATE"):
		if len(params) >= 8 {
			paths := p.decodeStringSlice(pgtype.TextArrayOID, params[0], ownFmt(fmts, 0))
			colls := p.decodeStringSlice(pgtype.TextArrayOID, params[1], ownFmt(fmts, 1))
			datas := p.decodePtrStringSlice(pgtype.TextArrayOID, params[2], ownFmt(fmts, 2))
			seqs := p.decodeInt64Slice(pgtype.Int8ArrayOID, params[3], ownFmt(fmts, 3))
			dels := p.decodeBoolSlice(pgtype.BoolArrayOID, params[4], ownFmt(fmts, 4))
			types := p.decodePtrStringSlice(pgtype.TextArrayOID, params[7], ownFmt(fmts, 7))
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
				p.docs[paths[i]] = ownPGDoc{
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
			v := ownDecodeInt64(params[1], ownFmt(fmts, 1))
			p.mu.Lock()
			if v > p.applied {
				p.applied = v
			}
			p.mu.Unlock()
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("UPDATE 1")})
	case strings.Contains(sql, "SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = $1"):
		var doc ownPGDoc
		var ok bool
		if len(params) >= 1 {
			p.mu.Lock()
			doc, ok = p.docs[string(params[0])]
			p.mu.Unlock()
		}
		if ok {
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(doc.path),
				ownEncJSONB(doc.data, ownFmt(resFmts, 1)),
				ownEncInt8(doc.seq, ownFmt(resFmts, 2)),
				ownEncBool(doc.deleted, ownFmt(resFmts, 3)),
				ownEncNowTS(ownFmt(resFmts, 4)),
				ownEncNowTS(ownFmt(resFmts, 5)),
				ownEncJSONB(doc.types, ownFmt(resFmts, 6)),
			}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
	case strings.HasPrefix(strings.TrimSpace(sql), "SELECT path, data, seq, create_time, update_time, types FROM documents"):
		coll := ""
		if strings.Contains(sql, "collection = $1") && len(params) >= 1 {
			coll = string(params[0])
		}
		p.mu.Lock()
		var rows []ownPGDoc
		for _, d := range p.docs {
			if d.deleted {
				continue
			}
			if coll != "" && d.collection != coll {
				continue
			}
			rows = append(rows, d)
		}
		p.mu.Unlock()
		slices.SortFunc(rows, func(a, b ownPGDoc) int { return strings.Compare(a.path, b.path) })
		for _, d := range rows {
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(d.path),
				ownEncJSONB(d.data, ownFmt(resFmts, 1)),
				ownEncInt8(d.seq, ownFmt(resFmts, 2)),
				ownEncNowTS(ownFmt(resFmts, 3)),
				ownEncNowTS(ownFmt(resFmts, 4)),
				ownEncJSONB(d.types, ownFmt(resFmts, 5)),
			}})
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(rows))})
	case strings.Contains(sql, "SELECT gen, live, applied, state"):
		p.mu.Lock()
		a := p.applied
		p.mu.Unlock()
		genVal := []byte("1")
		if ownFmt(resFmts, 0) == 1 {
			genVal = []byte{0, 0, 0, 1}
		}
		b.Send(&pgproto3.DataRow{Values: [][]byte{
			genVal,
			ownEncBool(true, ownFmt(resFmts, 1)),
			ownEncInt8(a, ownFmt(resFmts, 2)),
			[]byte("active"),
			ownEncInt8(0, ownFmt(resFmts, 4)),
			nil,
			ownEncNowTS(ownFmt(resFmts, 6)),
		}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "SELECT applied FROM projection_generations"):
		p.mu.Lock()
		a := p.applied
		p.mu.Unlock()
		b.Send(&pgproto3.DataRow{Values: [][]byte{ownEncInt8(a, ownFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "SELECT gen FROM projection_generations WHERE live"):
		b.Send(&pgproto3.DataRow{Values: [][]byte{ownEncInt8(1, ownFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "count("):
		n := int64(1)
		if strings.Contains(sql, "FROM documents") {
			coll := ""
			if strings.Contains(sql, "collection = $1") && len(params) >= 1 {
				coll = string(params[0])
			}
			var filter map[string]any
			if len(params) >= 2 {
				_ = json.Unmarshal(params[1], &filter)
			}
			p.mu.Lock()
			n = 0
			for _, d := range p.docs {
				if d.deleted {
					continue
				}
				if coll != "" && d.collection != coll {
					continue
				}
				if len(filter) > 0 {
					var m map[string]any
					if json.Unmarshal([]byte(d.data), &m) != nil {
						continue
					}
					matched := true
					for k, want := range filter {
						if m[k] != want {
							matched = false
							break
						}
					}
					if !matched {
						continue
					}
				}
				n++
			}
			p.mu.Unlock()
		}
		b.Send(&pgproto3.DataRow{Values: [][]byte{ownEncInt8(n, ownFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	case strings.Contains(sql, "advisory_lock("):
		b.Send(&pgproto3.DataRow{Values: [][]byte{ownEncBool(true, ownFmt(resFmts, 0))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	default:
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
	}
}

type ownEmulator struct {
	t        *testing.T
	cmd      *exec.Cmd
	stderr   bytes.Buffer
	lines    chan string
	done     chan struct{}
	exitErr  error
	apiURL   string
	grpcAddr string
	db       string
	root     string
	c        pb.FirestoreClient
}

func startOwnEmulator(t *testing.T, pg *ownFakePG, flags ...string) *ownEmulator {
	t.Helper()
	grpcAddr := ownFreeAddr(t)
	project := ownRand("demo-")
	args := append([]string{
		"-addr", "127.0.0.1:0",
		"-pg", pg.url(),
		"-project", project,
		"-firestore", grpcAddr,
	}, flags...)

	e := &ownEmulator{
		t:        t,
		grpcAddr: grpcAddr,
		db:       "projects/" + project + "/databases/(default)",
		root:     "projects/" + project + "/databases/(default)/documents",
		lines:    make(chan string, 64),
		done:     make(chan struct{}),
	}
	e.cmd = exec.CommandContext(t.Context(), os.Args[0], args...)
	e.cmd.Env = []string{
		ownRulesEnv + "=1",
		"GORACE=atexit_sleep_ms=0",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}
	e.cmd.Stderr = &e.stderr
	r, w := io.Pipe()
	e.cmd.Stdout = w
	go func() {
		defer close(e.lines)
		for s := bufio.NewScanner(r); s.Scan(); {
			e.lines <- s.Text()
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
	deadline := time.After(15 * time.Second)
	for len(got) < 3 {
		select {
		case line, ok := <-e.lines:
			if !ok {
				<-e.done
				t.Fatalf("emulator exited before ready: %v\nstdout=%q\nstderr=%s", e.exitErr, got, e.stderr.String())
			}
			got = append(got, line)
		case <-deadline:
			_ = e.cmd.Process.Kill()
			<-e.done
			t.Fatalf("emulator did not become ready within 15s\nstdout=%q\nstderr=%s", got, e.stderr.String())
		}
	}
	e.apiURL = got[0]

	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	e.c = pb.NewFirestoreClient(conn)
	return e
}

func runOwnEmulatorExpectFail(t *testing.T, flags ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], flags...)
	cmd.Env = []string{
		ownRulesEnv + "=1",
		"GORACE=atexit_sleep_ms=0",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("run emulator: %v\n%s", err, out)
	return -1, string(out)
}

// TestOwnFirestoreRulesDocumentsAndClaims checks documents under imported
// Firestore rules via -firestore-ruleset, unsigned tokens with custom claims,
// and Firebase Admin SDK (Bearer owner) server access bypassing the rules.
func TestOwnFirestoreRulesDocumentsAndClaims(t *testing.T) {
	team := ownRand("team-")
	otherTeam := ownRand("other-")
	rulesDir := ownImportRules(t, `
    match /articles/{id} {
      allow read: if request.auth != null && resource.data.team == request.auth.token.team;
      allow create: if request.auth != null && request.auth.token.role == 'editor' && request.resource.data.team == request.auth.token.team;
      allow update: if request.auth != null && request.auth.token.role == 'editor' && resource.data.team == request.auth.token.team && request.resource.data.team == resource.data.team;
      allow delete: if request.auth != null && request.auth.token.role == 'editor' && resource.data.team == request.auth.token.team;
    }
    match /locked/{id} {
      allow read, write: if false;
    }
  `)

	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	aliceEditor := ownUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice", "role": "editor", "team": team})
	bobViewer := ownUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob", "role": "viewer", "team": team})
	carolOther := ownUnsignedJWT(t, map[string]any{"sub": "carol", "user_id": "carol", "role": "editor", "team": otherTeam})

	docName := e.root + "/articles/" + ownRand("a-")
	writeDoc := func(tok, name string, fields map[string]*pb.Value) error {
		_, err := e.c.Commit(ownAuthCtx(ctx, tok), &pb.CommitRequest{
			Database: e.db,
			Writes:   []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{Name: name, Fields: fields}}}},
		})
		return err
	}

	// 1. Unsigned token with matching claims (editor + team) creates the document.
	if err := writeDoc(aliceEditor, docName, map[string]*pb.Value{
		"team":  ownStrVal(team),
		"title": ownStrVal("v1"),
	}); err != nil {
		t.Fatalf("alice editor create: %v", err)
	}

	// 2. Viewer on same team can read, cannot update; other-team editor cannot read; guest cannot read.
	if d, err := e.c.GetDocument(ownAuthCtx(ctx, bobViewer), &pb.GetDocumentRequest{Name: docName}); err != nil || d.GetFields()["title"].GetStringValue() != "v1" {
		t.Fatalf("bob viewer read: %v, %v", d, err)
	}
	if err := writeDoc(bobViewer, docName, map[string]*pb.Value{"team": ownStrVal(team), "title": ownStrVal("hacked")}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("bob viewer update: got %v, want PermissionDenied", err)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, carolOther), &pb.GetDocumentRequest{Name: docName}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("carol other-team read: got %v, want PermissionDenied", err)
	}
	if _, err := e.c.GetDocument(ctx, &pb.GetDocumentRequest{Name: docName}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("guest read: got %v, want PermissionDenied", err)
	}

	// 3. Editor updates own team doc, cannot switch its team, then deletes it.
	if err := writeDoc(aliceEditor, docName, map[string]*pb.Value{"team": ownStrVal(otherTeam), "title": ownStrVal("moved")}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("alice switching team: got %v, want PermissionDenied", err)
	}
	if err := writeDoc(aliceEditor, docName, map[string]*pb.Value{"team": ownStrVal(team), "title": ownStrVal("v2")}); err != nil {
		t.Fatalf("alice editor update: %v", err)
	}
	if _, err := e.c.Commit(ownAuthCtx(ctx, aliceEditor), &pb.CommitRequest{
		Database: e.db,
		Writes:   []*pb.Write{{Operation: &pb.Write_Delete{Delete: docName}}},
	}); err != nil {
		t.Fatalf("alice editor delete: %v", err)
	}

	// 4. Server's own access (Admin SDK "Bearer owner") bypasses locked-down rules,
	// while regular users and guests stay denied.
	lockedName := e.root + "/locked/" + ownRand("sec-")
	if err := writeDoc("owner", lockedName, map[string]*pb.Value{"secret": ownStrVal("top")}); err != nil {
		t.Fatalf("Admin SDK write to locked collection: %v", err)
	}
	if d, err := e.c.GetDocument(ownAuthCtx(ctx, "owner"), &pb.GetDocumentRequest{Name: lockedName}); err != nil || d.GetFields()["secret"].GetStringValue() != "top" {
		t.Fatalf("Admin SDK read from locked collection: %v, %v", d, err)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, aliceEditor), &pb.GetDocumentRequest{Name: lockedName}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("user read from locked collection: got %v, want PermissionDenied", err)
	}
	if err := writeDoc(aliceEditor, lockedName, map[string]*pb.Value{"secret": ownStrVal("no")}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("user write to locked collection: got %v, want PermissionDenied", err)
	}
}

// TestOwnFirestoreRulesQueriesListenersTxns checks queries, realtime listeners,
// and transactions under imported Firestore rules.
func TestOwnFirestoreRulesQueriesListenersTxns(t *testing.T) {
	rulesDir := ownImportRules(t, `
    match /tasks/{id} {
      allow read: if request.auth != null && resource.data.owner == request.auth.uid;
      allow write: if request.auth != null && request.auth.token.role == 'editor' && request.resource.data.owner == request.auth.uid;
    }
  `)

	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := ownUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice", "role": "editor"})
	aliceViewer := ownUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice", "role": "viewer"})
	carol := ownUnsignedJWT(t, map[string]any{"sub": "carol", "user_id": "carol", "role": "editor"})

	docA := e.root + "/tasks/" + ownRand("a-")
	docB := e.root + "/tasks/" + ownRand("b-")
	// Seed via Admin SDK.
	if _, err := e.c.Commit(ownAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: docA, Fields: map[string]*pb.Value{"owner": ownStrVal("alice"), "state": ownStrVal("open")}}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: docB, Fields: map[string]*pb.Value{"owner": ownStrVal("carol"), "state": ownStrVal("open")}}}},
		},
	}); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}

	// 1. Queries: alice sees only her own task; guest is denied; Admin SDK sees both.
	runQ := func(tok string) ([]string, error) {
		st, err := e.c.RunQuery(ownAuthCtx(ctx, tok), &pb.RunQueryRequest{
			Parent: e.root,
			QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "tasks"}},
			}},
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
	gotAlice, err := runQ(alice)
	if err != nil || !slices.Equal(gotAlice, []string{docA}) {
		t.Fatalf("alice query: got %v (%v), want [%s]", gotAlice, err, docA)
	}
	if _, err := runQ(""); status.Code(err) != codes.PermissionDenied {
		t.Errorf("guest query: got %v, want PermissionDenied", err)
	}
	gotAdmin, err := runQ("owner")
	if err != nil || len(gotAdmin) != 2 {
		t.Fatalf("Admin SDK query: got %v (%v), want 2 docs", gotAdmin, err)
	}

	// 2. Listeners: alice receives initial docA and a live update; carol (other team) is denied.
	lCtx, lCancel := context.WithCancel(ctx)
	defer lCancel()
	stAlice, err := e.c.Listen(ownAuthCtx(lCtx, alice))
	if err != nil {
		t.Fatalf("alice Listen: %v", err)
	}
	if err := stAlice.Send(&pb.ListenRequest{
		Database: e.db,
		TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
			TargetId: 1,
			TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{
				Documents: []string{docA},
			}},
		}},
	}); err != nil {
		t.Fatalf("alice AddTarget: %v", err)
	}
	sawState := func(want string) {
		t.Helper()
		done := make(chan string, 1)
		go func() {
			for {
				m, err := stAlice.Recv()
				if err != nil {
					done <- "ERR:" + err.Error()
					return
				}
				if dc := m.GetDocumentChange(); dc != nil {
					if dc.GetDocument().GetFields()["state"].GetStringValue() == want {
						done <- "OK"
						return
					}
				}
			}
		}()
		select {
		case res := <-done:
			if res != "OK" {
				t.Fatalf("listener waiting for %q: %s", want, res)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("listener did not receive state %q within 15s", want)
		}
	}
	sawState("open")

	// Unauthorized listener (carol on other team) gets denied when targeting docA.
	stCarol, err := e.c.Listen(ownAuthCtx(ctx, carol))
	if err != nil {
		t.Fatalf("carol Listen: %v", err)
	}
	if err := stCarol.Send(&pb.ListenRequest{
		Database: e.db,
		TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
			TargetId: 1,
			TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{
				Documents: []string{docA},
			}},
		}},
	}); err != nil {
		t.Fatalf("carol AddTarget: %v", err)
	}
	carolDenied := false
	for range 5 {
		m, err := stCarol.Recv()
		if err != nil {
			if status.Code(err) == codes.PermissionDenied {
				carolDenied = true
			}
			break
		}
		if tc := m.GetTargetChange(); tc != nil && tc.GetTargetChangeType() == pb.TargetChange_REMOVE && tc.GetCause().GetCode() == int32(codes.PermissionDenied) {
			carolDenied = true
			break
		}
		if m.GetDocumentChange() != nil {
			t.Fatalf("unauthorized listener carol received document change for %s", docA)
		}
	}
	if !carolDenied {
		t.Errorf("carol listener on docA was not denied")
	}

	// 3. Transactions: alice updates docA inside a transaction (and listener sees "done");
	// aliceViewer's transaction write is denied.
	txA, err := e.c.BeginTransaction(ownAuthCtx(ctx, alice), &pb.BeginTransactionRequest{Database: e.db})
	if err != nil {
		t.Fatalf("alice BeginTransaction: %v", err)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, alice), &pb.GetDocumentRequest{
		Name:                docA,
		ConsistencySelector: &pb.GetDocumentRequest_Transaction{Transaction: txA.GetTransaction()},
	}); err != nil {
		t.Fatalf("alice tx GetDocument: %v", err)
	}
	if _, err := e.c.Commit(ownAuthCtx(ctx, alice), &pb.CommitRequest{
		Database:    e.db,
		Transaction: txA.GetTransaction(),
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   docA,
			Fields: map[string]*pb.Value{"owner": ownStrVal("alice"), "state": ownStrVal("done")},
		}}}},
	}); err != nil {
		t.Fatalf("alice tx Commit: %v", err)
	}
	sawState("done")

	txB, err := e.c.BeginTransaction(ownAuthCtx(ctx, aliceViewer), &pb.BeginTransactionRequest{Database: e.db})
	if err != nil {
		t.Fatalf("aliceViewer BeginTransaction: %v", err)
	}
	if _, err := e.c.Commit(ownAuthCtx(ctx, aliceViewer), &pb.CommitRequest{
		Database:    e.db,
		Transaction: txB.GetTransaction(),
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   docA,
			Fields: map[string]*pb.Value{"owner": ownStrVal("alice"), "state": ownStrVal("broken")},
		}}}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("aliceViewer tx Commit: got %v, want PermissionDenied", err)
	}
}

// TestOwnFirestoreRulesFlagsAndErrors checks that -firestore-ruleset cannot be
// combined with -rules or -types, and that a missing or broken paths.json stops
// the emulator at startup with a clear error.
func TestOwnFirestoreRulesFlagsAndErrors(t *testing.T) {
	goodDir := ownImportRules(t, `match /notes/{id} { allow read, write: if request.auth != null; }`)

	// 1. Both flags together: -firestore-ruleset with -rules, with -types, or both.
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"with-rules", []string{"-firestore-ruleset", goodDir, "-rules", "../../examples/quickstart/rules"}},
		{"with-types", []string{"-firestore-ruleset", goodDir, "-types", "notes=Note"}},
		{"with-both", []string{"-firestore-ruleset", goodDir, "-rules", "../../examples/quickstart/rules", "-types", "notes=Note"}},
	} {
		code, out := runOwnEmulatorExpectFail(t, tc.flags...)
		if code == 0 {
			t.Errorf("%s: emulator exited 0, want non-zero", tc.name)
		}
		low := strings.ToLower(out)
		if !strings.Contains(low, "firestore-ruleset") && !strings.Contains(low, "rules") && !strings.Contains(low, "types") {
			t.Errorf("%s: error output did not explain flag conflict:\n%s", tc.name, out)
		}
	}

	// 2. Missing paths.json stops at startup and says paths.json is missing.
	missingDir := ownImportRules(t, `match /notes/{id} { allow read: if true; }`)
	if err := os.Remove(filepath.Join(missingDir, "paths.json")); err != nil {
		t.Fatal(err)
	}
	code, out := runOwnEmulatorExpectFail(t, "-firestore-ruleset", missingDir)
	if code == 0 {
		t.Fatalf("missing paths.json: emulator exited 0, want non-zero")
	}
	if !strings.Contains(out, "paths.json") {
		t.Errorf("missing paths.json: output did not mention paths.json:\n%s", out)
	}

	// 3. Broken paths.json stops at startup and reports the error.
	brokenDir := ownImportRules(t, `match /notes/{id} { allow read: if true; }`)
	if err := os.WriteFile(filepath.Join(brokenDir, "paths.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = runOwnEmulatorExpectFail(t, "-firestore-ruleset", brokenDir)
	if code == 0 {
		t.Fatalf("broken paths.json: emulator exited 0, want non-zero")
	}
	if !strings.Contains(out, "paths.json") {
		t.Errorf("broken paths.json: output did not mention paths.json:\n%s", out)
	}
}

// TestOwnUnchanged checks that without -firestore-ruleset, the emulator works
// with -rules and -types as before.
func TestOwnUnchanged(t *testing.T) {
	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-rules", "../../examples/quickstart/rules", "-types", "notes=Note")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := ownUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice"})
	docName := e.root + "/notes/" + ownRand("n-")
	if _, err := e.c.Commit(ownAuthCtx(ctx, alice), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   docName,
			Fields: map[string]*pb.Value{"owner": ownStrVal("alice"), "text": ownStrVal("hi")},
		}}}},
	}); err != nil {
		t.Fatalf("quickstart rules create: %v", err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.apiURL+"/v1/documents/"+strings.TrimPrefix(docName, e.root+"/")+"?consistency=strong", nil)
	req.Header.Set("Authorization", "Bearer "+alice)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET doc: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET doc with -rules/-types: status %d, want 200", resp.StatusCode)
	}
}

// TestOwnDemo prints how flyerbase-emulator -firestore-ruleset enforces imported
// Firestore rules for unsigned user tokens while allowing Admin SDK server access.
func TestOwnDemo(t *testing.T) {
	rulesDir := ownImportRules(t, `
    match /notes/{id} {
      allow read, write: if request.auth != null && request.auth.token.team == 'red';
    }
    match /private/{id} {
      allow read, write: if false;
    }
  `)
	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	redUser := ownUnsignedJWT(t, map[string]any{"sub": "alice", "team": "red"})
	blueUser := ownUnsignedJWT(t, map[string]any{"sub": "bob", "team": "blue"})

	note := e.root + "/notes/demo"
	_, errRed := e.c.Commit(ownAuthCtx(ctx, redUser), &pb.CommitRequest{
		Database: e.db,
		Writes:   []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{Name: note, Fields: map[string]*pb.Value{"text": ownStrVal("hello")}}}}},
	})
	fmt.Printf("team=red user write /notes/demo -> %v\n", status.Code(errRed))

	_, errBlue := e.c.GetDocument(ownAuthCtx(ctx, blueUser), &pb.GetDocumentRequest{Name: note})
	fmt.Printf("team=blue user read /notes/demo -> %v\n", status.Code(errBlue))

	priv := e.root + "/private/config"
	_, errAdmin := e.c.Commit(ownAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: e.db,
		Writes:   []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{Name: priv, Fields: map[string]*pb.Value{"ok": ownStrVal("yes")}}}}},
	})
	fmt.Printf("Admin SDK write /private/config (allow if false) -> %v\n", status.Code(errAdmin))

	if errRed != nil {
		t.Fatalf("red user write failed: %v", errRed)
	}
	if status.Code(errBlue) != codes.PermissionDenied {
		t.Fatalf("blue user read: got %v, want PermissionDenied", errBlue)
	}
	if errAdmin != nil {
		t.Fatalf("Admin SDK write failed: %v", errAdmin)
	}
}

// TestOwnFirestoreRulesLookupHTTPAndDynamic checks imported rules with
// randomized collection names, a get() lookup rule, a nested collection, and
// direct HTTP Data API requests carrying unsigned custom claims.
func TestOwnFirestoreRulesLookupHTTPAndDynamic(t *testing.T) {
	colA := ownRand("ledger_")
	orgCol := ownRand("org_")
	subCol := ownRand("sub_")
	rulesDir := ownImportRules(t, fmt.Sprintf(`
    match /members/{uid} {
      allow read: if request.auth != null && request.auth.uid == uid;
    }
    match /%s/{id} {
      allow read: if request.auth != null && request.auth.token.clearance == resource.data.level;
      allow create: if request.auth != null && request.auth.token.clearance == request.resource.data.level;
      allow update, delete: if request.auth != null && request.auth.token.clearance == resource.data.level;
    }
    match /%s/{org}/%s/{item} {
      allow read: if request.auth != null
        && get(/databases/$(database)/documents/members/$(request.auth.uid)).data.org == org;
      allow write: if false;
    }
  `, colA, orgCol, subCol))

	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	alice := ownUnsignedJWT(t, map[string]any{"sub": "alice", "user_id": "alice", "clearance": "gold"})
	bob := ownUnsignedJWT(t, map[string]any{"sub": "bob", "user_id": "bob", "clearance": "silver"})

	// Admin seeds membership docs and a nested collection document.
	nestedRel := orgCol + "/acme/" + subCol + "/r1"
	if _, err := e.c.Commit(ownAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{
			{Operation: &pb.Write_Update{Update: &pb.Document{
				Name:   e.root + "/members/alice",
				Fields: map[string]*pb.Value{"org": ownStrVal("acme")},
			}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{
				Name:   e.root + "/members/bob",
				Fields: map[string]*pb.Value{"org": ownStrVal("globex")},
			}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{
				Name:   e.root + "/" + nestedRel,
				Fields: map[string]*pb.Value{"secret": ownStrVal("top")},
			}}},
		},
	}); err != nil {
		t.Fatalf("admin seed lookup and nested docs: %v", err)
	}

	// get() lookup rule on nested collection: alice (org=acme) allowed, bob (org=globex) denied.
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: e.root + "/" + nestedRel}); err != nil {
		t.Errorf("alice gRPC GetDocument nested lookup doc: %v", err)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, bob), &pb.GetDocumentRequest{Name: e.root + "/" + nestedRel}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("bob gRPC GetDocument nested lookup doc: got %v, want PermissionDenied", err)
	}

	httpDo := func(method, relPath, tok, body string) int {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, e.apiURL+"/v1/documents/"+relPath+"?consistency=strong", r)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, relPath, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Nested lookup via HTTP Data API.
	if st := httpDo(http.MethodGet, nestedRel, alice, ""); st != http.StatusOK {
		t.Errorf("alice HTTP GET nested doc: status %d, want 200", st)
	}
	if st := httpDo(http.MethodGet, nestedRel, bob, ""); st != http.StatusForbidden {
		t.Errorf("bob HTTP GET nested doc: status %d, want 403", st)
	}

	// Dynamic collection with custom claim (clearance) via HTTP Data API and gRPC.
	dynRel := colA + "/d1"
	if st := httpDo(http.MethodPut, dynRel, alice, `{"level":"gold","title":"ok"}`); st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("alice HTTP PUT %s: status %d, want 200/201", dynRel, st)
	}
	if st := httpDo(http.MethodGet, dynRel, alice, ""); st != http.StatusOK {
		t.Errorf("alice HTTP GET %s: status %d, want 200", dynRel, st)
	}
	if st := httpDo(http.MethodGet, dynRel, bob, ""); st != http.StatusForbidden {
		t.Errorf("bob HTTP GET %s: status %d, want 403", dynRel, st)
	}
	if st := httpDo(http.MethodPut, colA+"/d2", bob, `{"level":"gold","title":"bad"}`); st != http.StatusForbidden {
		t.Errorf("bob HTTP PUT mismatched level: status %d, want 403", st)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, alice), &pb.GetDocumentRequest{Name: e.root + "/" + dynRel}); err != nil {
		t.Errorf("alice gRPC GetDocument %s: %v", dynRel, err)
	}
	if _, err := e.c.GetDocument(ownAuthCtx(ctx, bob), &pb.GetDocumentRequest{Name: e.root + "/" + dynRel}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("bob gRPC GetDocument %s: got %v, want PermissionDenied", dynRel, err)
	}
}

// TestOwnFirestoreRulesCollectionListenAndCount checks that collection query
// listeners and count aggregations enforce imported rules per user while Admin
// SDK counts every document.
func TestOwnFirestoreRulesCollectionListenAndCount(t *testing.T) {
	coll := ownRand("feed_")
	rulesDir := ownImportRules(t, fmt.Sprintf(`
    match /%s/{id} {
      allow read: if request.auth != null && resource.data.owner == request.auth.uid;
      allow write: if false;
    }
  `, coll))

	pg := newOwnFakePG(t)
	e := startOwnEmulator(t, pg, "-firestore-ruleset", rulesDir)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	nora := ownUnsignedJWT(t, map[string]any{"sub": "nora", "user_id": "nora"})
	sam := ownUnsignedJWT(t, map[string]any{"sub": "sam", "user_id": "sam"})

	// Seed 2 nora docs and 1 sam doc as Admin.
	if _, err := e.c.Commit(ownAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: e.root + "/" + coll + "/n1", Fields: map[string]*pb.Value{"owner": ownStrVal("nora")}}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: e.root + "/" + coll + "/n2", Fields: map[string]*pb.Value{"owner": ownStrVal("nora")}}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: e.root + "/" + coll + "/s1", Fields: map[string]*pb.Value{"owner": ownStrVal("sam")}}}},
		},
	}); err != nil {
		t.Fatalf("admin seed %s: %v", coll, err)
	}

	openCollectionListener := func(tok string, wantInitial []string) pb.Firestore_ListenClient {
		t.Helper()
		st, err := e.c.Listen(ownAuthCtx(ctx, tok))
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		if err := st.Send(&pb.ListenRequest{
			Database: e.db,
			TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
				TargetId: 1,
				TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{
					Parent: e.root,
					QueryType: &pb.Target_QueryTarget_StructuredQuery{
						StructuredQuery: &pb.StructuredQuery{
							From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
						},
					},
				}},
			}},
		}); err != nil {
			t.Fatalf("Listen Send: %v", err)
		}
		var seen []string
		for {
			msg, err := st.Recv()
			if err != nil {
				t.Fatalf("Listen Recv initial: %v", err)
			}
			if dc := msg.GetDocumentChange(); dc != nil {
				seen = append(seen, filepath.Base(dc.GetDocument().GetName()))
			}
			if tc := msg.GetTargetChange(); tc != nil {
				if tc.GetTargetChangeType() == pb.TargetChange_REMOVE {
					t.Fatalf("collection listener rejected: %v", tc.GetCause())
				}
				if tc.GetTargetChangeType() == pb.TargetChange_CURRENT {
					break
				}
			}
		}
		slices.Sort(seen)
		slices.Sort(wantInitial)
		if !slices.Equal(seen, wantInitial) {
			t.Fatalf("initial collection listen docs = %v, want %v", seen, wantInitial)
		}
		return st
	}

	stNora := openCollectionListener(nora, []string{"n1", "n2"})
	stSam := openCollectionListener(sam, []string{"s1"})

	// Admin writes s2 (sam) then n3 (nora). Each listener must see only its own.
	if _, err := e.c.Commit(ownAuthCtx(ctx, "owner"), &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: e.root + "/" + coll + "/s2", Fields: map[string]*pb.Value{"owner": ownStrVal("sam")}}}},
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: e.root + "/" + coll + "/n3", Fields: map[string]*pb.Value{"owner": ownStrVal("nora")}}}},
		},
	}); err != nil {
		t.Fatalf("admin live writes: %v", err)
	}

	waitDoc := func(st pb.Firestore_ListenClient, want, forbid string) {
		t.Helper()
		for {
			msg, err := st.Recv()
			if err != nil {
				t.Fatalf("Listen Recv live: %v", err)
			}
			if dc := msg.GetDocumentChange(); dc != nil {
				id := filepath.Base(dc.GetDocument().GetName())
				if id == forbid {
					t.Fatalf("listener received forbidden doc %q", id)
				}
				if id == want {
					return
				}
			}
		}
	}
	waitDoc(stSam, "s2", "n3")
	waitDoc(stNora, "n3", "s2")

	// Count aggregation: nora sees 3, sam sees 2, admin sees 5.
	runCount := func(tok string) (int64, error) {
		st, err := e.c.RunAggregationQuery(ownAuthCtx(ctx, tok), &pb.RunAggregationQueryRequest{
			Parent: e.root,
			QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{
				StructuredAggregationQuery: &pb.StructuredAggregationQuery{
					QueryType: &pb.StructuredAggregationQuery_StructuredQuery{
						StructuredQuery: &pb.StructuredQuery{
							From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
						},
					},
					Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{
						Alias:    "total",
						Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}},
					}},
				},
			},
		})
		if err != nil {
			return 0, err
		}
		for {
			resp, err := st.Recv()
			if err != nil {
				return 0, err
			}
			if res := resp.GetResult(); res != nil {
				return res.GetAggregateFields()["total"].GetIntegerValue(), nil
			}
		}
	}

	if got, err := runCount(nora); err != nil || got != 3 {
		t.Errorf("nora count = (%d, %v), want (3, nil)", got, err)
	}
	if got, err := runCount(sam); err != nil || got != 2 {
		t.Errorf("sam count = (%d, %v), want (2, nil)", got, err)
	}
	if got, err := runCount("owner"); err != nil || got != 5 {
		t.Errorf("owner count = (%d, %v), want (5, nil)", got, err)
	}
}

// TestOwnFirestoreRulesFlagsWithNormalArgs verifies flag-conflict and
// paths.json errors when the emulator is started with the same listen and -pg
// flags as a normal run, so generic startup failures cannot pass.
func TestOwnFirestoreRulesFlagsWithNormalArgs(t *testing.T) {
	pg := newOwnFakePG(t)
	goodDir := ownImportRules(t, `match /notes/{id} { allow read, write: if request.auth != null; }`)
	baseFlags := func() []string {
		return []string{
			"-addr", ownFreeAddr(t),
			"-firestore", ownFreeAddr(t),
			"-pg", pg.url(),
			"-data", t.TempDir(),
		}
	}

	for _, tc := range []struct {
		name     string
		extra    []string
		wantBoth []string
	}{
		{"with-rules", []string{"-firestore-ruleset", goodDir, "-rules", "../../examples/quickstart/rules"}, []string{"firestore-ruleset", "rules"}},
		{"with-types", []string{"-firestore-ruleset", goodDir, "-types", "notes=Note"}, []string{"firestore-ruleset", "types"}},
	} {
		code, out := runOwnEmulatorExpectFail(t, append(baseFlags(), tc.extra...)...)
		if code == 0 {
			t.Errorf("%s: emulator exited 0, want non-zero", tc.name)
		}
		low := strings.ToLower(out)
		for _, want := range tc.wantBoth {
			if !strings.Contains(low, want) {
				t.Errorf("%s: error output did not mention %q:\n%s", tc.name, want, out)
			}
		}
	}

	missingDir := ownImportRules(t, `match /notes/{id} { allow read: if true; }`)
	if err := os.Remove(filepath.Join(missingDir, "paths.json")); err != nil {
		t.Fatal(err)
	}
	code, out := runOwnEmulatorExpectFail(t, append(baseFlags(), "-firestore-ruleset", missingDir)...)
	if code == 0 || !strings.Contains(out, "paths.json") {
		t.Errorf("missing paths.json: code=%d, out=%s", code, out)
	}

	brokenDir := ownImportRules(t, `match /notes/{id} { allow read: if true; }`)
	if err := os.WriteFile(filepath.Join(brokenDir, "paths.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = runOwnEmulatorExpectFail(t, append(baseFlags(), "-firestore-ruleset", brokenDir)...)
	if code == 0 || !strings.Contains(out, "paths.json") {
		t.Errorf("broken paths.json: code=%d, out=%s", code, out)
	}
}
