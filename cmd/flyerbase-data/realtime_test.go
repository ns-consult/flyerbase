package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// With -realtime the data service serves listeners on its own router,
// beside the Data API: a write through one shows up on the other. The
// listener's unindexed query works there while the Data API, which
// requires indexes, refuses it, as flyerbase-realtime and flyerbase-data
// do apart.
func TestEmbeddedRealtime(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	rs, err := rules.LoadDir("../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: map[string]string{"posts": "Post"},
		Source: "//flyerbase/test", TrustPayloadHeader: true}
	gw := realtimeGateway(api, js, scope, nil, realtimeOptions{heartbeat: time.Hour, maxDuration: time.Hour, maxTargets: 10, buffer: 100})
	srv := httptest.NewServer(dataMux(api, nil, gw))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		gw.Close()
		cancel()
		<-done
	})
	if api.AllowUnindexed {
		t.Fatal("the gateway's copy changed the Data API")
	}
	alice := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice"}`))
	q := `{"collection":"posts","limit":10,"where":[{"field":"owner","op":"==","value":"alice"}],"orderBy":[{"field":"title"}]}`

	// The Data API refuses the unindexed query.
	req, _ := http.NewRequest("POST", srv.URL+"/v1/query", strings.NewReader(q))
	req.Header.Set(dataapi.PayloadHeader, alice)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Fatal("unindexed query allowed by the Data API")
	}

	// The listener takes it on the same port.
	lctx, lcancel := context.WithCancel(ctx)
	defer lcancel()
	req, _ = http.NewRequestWithContext(lctx, "GET", srv.URL+"/v1/listen?"+url.Values{"query": {q}}.Encode(), nil)
	req.Header.Set(dataapi.PayloadHeader, alice)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	events := make(chan string, 10)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if k, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				events <- k
			}
		}
		close(events)
	}()
	next := func() string {
		t.Helper()
		select {
		case k := <-events:
			return k
		case <-time.After(10 * time.Second):
			t.Fatal("no event")
		}
		return ""
	}
	if k := next(); k != "snapshot" {
		t.Fatal(k)
	}
	b, _ := json.Marshal(map[string]any{"owner": "alice", "visibility": "public", "published": false, "readers": []any{}, "title": "t"})
	req, _ = http.NewRequest("POST", srv.URL+"/v1/documents/posts/a1", bytes.NewReader(b))
	req.Header.Set(dataapi.PayloadHeader, alice)
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res2.Body.Close()
	if res2.StatusCode != http.StatusCreated && res2.StatusCode != http.StatusOK {
		t.Fatal(res2.Status)
	}
wait:
	for {
		switch k := next(); k {
		case "change":
			break wait
		case "sync":
		default:
			t.Fatal(k)
		}
	}

	// And the WebSocket, with the token in the header.
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/connect",
		&websocket.DialOptions{HTTPHeader: http.Header{dataapi.PayloadHeader: {alice}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if err := wsjson.Write(ctx, conn, realtime.ClientMessage{Type: "listen", ID: "a", Doc: "posts/a1"}); err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	defer rcancel()
	var m realtime.ServerMessage
	if err := wsjson.Read(rctx, conn, &m); err != nil || m.Type != "snapshot" {
		t.Fatalf("%+v %v", m, err)
	}
}
