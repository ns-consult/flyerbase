package realtime_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// exactIntEmptyPG answers initial snapshot queries with 0 rows at applied=0,
// so realtime.Gateway opens listeners and streams live events from NATS without
// needing a Postgres binary.
type exactIntEmptyPG struct {
	ln   net.Listener
	pool *pgxpool.Pool

	mu    sync.Mutex
	conns []net.Conn
}

func newExactIntEmptyPG(t *testing.T) *exactIntEmptyPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &exactIntEmptyPG{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go p.serveConn(c)
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://test@" + ln.Addr().String() + "/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.pool = pool
	t.Cleanup(func() {
		pool.Close()
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
	})
	return p
}

func (p *exactIntEmptyPG) serveConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	b := pgproto3.NewBackend(c, c)
	for {
		msg, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest:
			if _, err := c.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		case *pgproto3.StartupMessage:
		default:
			return
		}
		break
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := b.Flush(); err != nil {
		return
	}
	txStatus := byte('I')
	for {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			sql := strings.TrimSpace(m.String)
			upper := strings.ToUpper(sql)
			switch {
			case strings.HasPrefix(upper, "BEGIN"):
				txStatus = 'T'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
			case strings.HasPrefix(upper, "COMMIT"):
				txStatus = 'I'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
			case strings.HasPrefix(upper, "ROLLBACK"):
				txStatus = 'I'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
			case strings.Contains(sql, "projection_generations"):
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
				}})
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("0")}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			case strings.Contains(sql, "deleted"):
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			default:
				nCols := exactIntRTCountCols(sql)
				if nCols < 6 {
					nCols = 6
				}
				fields := []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}
				for i := 6; i < nCols; i++ {
					fields = append(fields, pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("o%d", i)), DataTypeOID: 3802, DataTypeSize: -1, Format: 0})
				}
				b.Send(&pgproto3.RowDescription{Fields: fields})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			}
			b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			if err := b.Flush(); err != nil {
				return
			}
		}
	}
}

func exactIntRTCountCols(sql string) int {
	upper := strings.ToUpper(sql)
	fromIdx := strings.Index(upper, " FROM ")
	if fromIdx < 0 || !strings.HasPrefix(upper, "SELECT ") {
		return 6
	}
	cols := sql[len("SELECT "):fromIdx]
	count, depth, inStr := 1, 0, false
	for i := 0; i < len(cols); i++ {
		c := cols[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				count++
			}
		}
	}
	return count
}

type exactIntSSEEvent struct {
	kind string
	data map[string]any
}

type exactIntSSEStream struct {
	events chan exactIntSSEEvent
	cancel context.CancelFunc
}

func exactIntOpenSSE(t *testing.T, rtURL, rawQuery, tok string) *exactIntSSEStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rtURL+"/v1/listen?"+rawQuery, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(dataapi.PayloadHeader, tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		cancel()
		t.Fatalf("listen %s: %d %s", rawQuery, res.StatusCode, b)
	}
	ch := make(chan exactIntSSEEvent, 64)
	go func() {
		defer close(ch)
		defer func() { _ = res.Body.Close() }()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		var kind string
		var data bytes.Buffer
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if kind != "" {
					var m map[string]any
					dec := json.NewDecoder(bytes.NewReader(data.Bytes()))
					dec.UseNumber()
					_ = dec.Decode(&m)
					ch <- exactIntSSEEvent{kind: kind, data: m}
				}
				kind = ""
				data.Reset()
			case strings.HasPrefix(line, "event: "):
				kind = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(line, "data: "))
			}
		}
	}()
	t.Cleanup(cancel)
	return &exactIntSSEStream{events: ch, cancel: cancel}
}

func (s *exactIntSSEStream) next(t *testing.T) exactIntSSEEvent {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatal("SSE stream closed unexpectedly")
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for SSE event")
		return exactIntSSEEvent{}
	}
}

func exactIntRTCheckNum(t *testing.T, label string, got any, want string) {
	t.Helper()
	n, ok := got.(json.Number)
	if !ok || n.String() != want {
		t.Fatalf("%s: got %T (%v), want %s", label, got, got, want)
	}
}

func TestKeepLargeWholeNumbersExactRealtimeListeners(t *testing.T) {
	_, js := testenv.NATS(t)
	sc := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: sc}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	pg := newExactIntEmptyPG(t)

	dir := t.TempDir()
	const schema = `
entity Collection;
entity User;
entity Doc in [Collection];
action "get", "list", "create", "update", "delete" appliesTo {
  principal: [User],
  resource: [Doc],
  context: { now: datetime, updateMask?: Set<String>, limit?: Long, approval?: String }
};
`
	if err := os.WriteFile(dir+"/schema.cedarschema", []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/policies.cedar", []byte(`permit(principal, action, resource);`), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := &dataapi.API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: rules.New(rs),
		Types: map[string]string{"*": "Doc"}, Source: "//flyerbase/test/rt-exact",
		TrustPayloadHeader: true, AllowUnindexed: true,
	}
	dataSrv := httptest.NewServer(api.Handler())
	gw := &realtime.Gateway{API: api, JS: js, Scope: sc, Heartbeat: time.Hour}
	rtSrv := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		rtSrv.CloseClientConnections()
		rtSrv.Close()
		gw.Close()
		dataSrv.Close()
	})

	tokBytes, _ := json.Marshal(dataapi.Claims{Sub: "alice"})
	tok := base64.RawURLEncoding.EncodeToString(tokBytes)

	put := func(path, body string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, dataSrv.URL+"/v1/documents/"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(dataapi.PayloadHeader, tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", path, res.StatusCode, b)
		}
	}

	// Fresh odd random int64 strictly above 2^53.
	rPos := (int64(1) << 53) + 1 + rand.Int64N(1<<40)
	if rPos%2 == 0 {
		rPos++
	}
	rPosStr := strconv.FormatInt(rPos, 10)

	// 1. SSE document listener.
	docStream := exactIntOpenSSE(t, rtSrv.URL, "doc=items/doc1", tok)
	if ev := docStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("doc initial: %+v", ev)
	}

	// 2. SSE query listener: where n == 9007199254740993.
	eqQuery := url.QueryEscape(`{"collection":"items","where":[{"field":"n","op":"==","value":9007199254740993}]}`)
	eqStream := exactIntOpenSSE(t, rtSrv.URL, "query="+eqQuery, tok)
	if ev := eqStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("eq initial: %+v", ev)
	}

	// 3. SSE ordered range query listener: where n > 9007199254740992 orderBy n asc.
	ordQuery := url.QueryEscape(`{"collection":"items","where":[{"field":"n","op":">","value":9007199254740992}],"orderBy":[{"field":"n","direction":"asc"}]}`)
	ordStream := exactIntOpenSSE(t, rtSrv.URL, "query="+ordQuery, tok)
	if ev := ordStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("ord initial: %+v", ev)
	}

	// 4. SSE composite OR listener with nested field and negative MinInt64.
	orQuery := url.QueryEscape(`{"collection":"items","where":[{"or":[{"field":"nested.k","op":"==","value":9223372036854775807},{"field":"min","op":"==","value":-9223372036854775808}]}]}`)
	orStream := exactIntOpenSSE(t, rtSrv.URL, "query="+orQuery, tok)
	if ev := orStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("or initial: %+v", ev)
	}

	// 5. WebSocket query listener: where n == rPos.
	wsCtx, wsCancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer wsCancel()
	wsURL := "ws" + strings.TrimPrefix(rtSrv.URL, "http") + "/v1/connect"
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{dataapi.PayloadHeader: {tok}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer func() { _ = wsConn.CloseNow() }()
	wsListen := fmt.Sprintf(`{"type":"listen","id":"t1","query":{"collection":"items","where":[{"field":"n","op":"==","value":%s}]}}`, rPosStr)
	if err := wsConn.Write(wsCtx, websocket.MessageText, []byte(wsListen)); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	_, rawWS, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws snapshot read: %v", err)
	}
	if !strings.Contains(string(rawWS), `"snapshot"`) {
		t.Fatalf("ws first message = %s, want snapshot", rawWS)
	}

	// Write documents: first 9007199254740992 (must NOT match == 9007199254740993 or > 9007199254740992),
	// then 9007199254740993, MaxInt64, and rPos (plus rPos-1 which must NOT match ws == rPos).
	put("items/doc1", fmt.Sprintf(`{"n": 9007199254740992, "min": -9223372036854775808, "nested": {"k": 9223372036854775807}, "list": [{"id": %s}]}`, rPosStr))
	put("items/max", `{"n": 9223372036854775807}`)
	put("items/match", `{"n": 9007199254740993}`)
	put("items/near", fmt.Sprintf(`{"n": %d}`, rPos-1))
	put("items/ws", fmt.Sprintf(`{"n": %s}`, rPosStr))

	// Check composite OR listener matched items/doc1 on nested.k / min.
	orEv := orStream.next(t)
	if orEv.kind != "change" || orEv.data["path"] != "items/doc1" {
		t.Fatalf("or listener got %+v, want items/doc1", orEv)
	}

	// Check doc listener received exact numbers.
	docEv := docStream.next(t)
	if docEv.kind != "change" || docEv.data["path"] != "items/doc1" {
		t.Fatalf("doc event: %+v", docEv)
	}
	docData := docEv.data["data"].(map[string]any)
	exactIntRTCheckNum(t, "doc listener n", docData["n"], "9007199254740992")
	exactIntRTCheckNum(t, "doc listener min", docData["min"], "-9223372036854775808")
	exactIntRTCheckNum(t, "doc listener nested.k", docData["nested"].(map[string]any)["k"], "9223372036854775807")
	exactIntRTCheckNum(t, "doc listener list[0].id", docData["list"].([]any)[0].(map[string]any)["id"], rPosStr)

	// Check eq query listener received ONLY items/match (and NOT items/doc1 with 9007199254740992).
	eqEv := eqStream.next(t)
	if eqEv.kind != "change" || eqEv.data["type"] != realtime.Added || eqEv.data["path"] != "items/match" {
		t.Fatalf("eq listener got %+v, want added items/match only", eqEv)
	}
	exactIntRTCheckNum(t, "eq listener n", eqEv.data["data"].(map[string]any)["n"], "9007199254740993")

	// Updating items/match from 9007199254740993 to 9007199254740992 must remove it from eq listener.
	put("items/match", `{"n": 9007199254740992}`)
	eqRem := eqStream.next(t)
	if eqRem.kind != "change" || eqRem.data["type"] != realtime.Removed || eqRem.data["path"] != "items/match" {
		t.Fatalf("eq listener removal got %+v, want removed items/match", eqRem)
	}

	// Check ordered range listener received items/max (index 0), then items/match inserted BEFORE it (index 0!).
	ord1 := ordStream.next(t)
	if ord1.data["path"] != "items/max" || fmt.Sprint(ord1.data["newIndex"]) != "0" {
		t.Fatalf("ord event 1: %+v, want items/max at index 0", ord1)
	}
	exactIntRTCheckNum(t, "ord1 n", ord1.data["data"].(map[string]any)["n"], strconv.FormatInt(math.MaxInt64, 10))
	ord2 := ordStream.next(t)
	if ord2.data["path"] != "items/match" || fmt.Sprint(ord2.data["newIndex"]) != "0" {
		t.Fatalf("ord event 2: %+v, want items/match sorted before MaxInt64 at index 0", ord2)
	}

	// Check WebSocket listener received ONLY items/ws (not items/near with rPos-1).
	_, rawWS, err = wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("ws change read: %v", err)
	}
	var wsMsg map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawWS))
	dec.UseNumber()
	if err := dec.Decode(&wsMsg); err != nil {
		t.Fatalf("ws decode %s: %v", rawWS, err)
	}
	if wsMsg["type"] != "change" {
		t.Fatalf("ws message = %v, want change", wsMsg)
	}
	wsChange := wsMsg["data"].(map[string]any)
	if wsChange["path"] != "items/ws" {
		t.Fatalf("ws listener matched %v, want items/ws (exact %s, not %d)", wsChange["path"], rPosStr, rPos-1)
	}
	exactIntRTCheckNum(t, "ws listener n", wsChange["data"].(map[string]any)["n"], rPosStr)

	_ = jetstream.ErrMsgNotFound // keep import check tidy if needed
}
