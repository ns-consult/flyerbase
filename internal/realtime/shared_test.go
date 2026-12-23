package realtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/share"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// jwtVerifier accepts unsigned test JWTs with its iss and aud.
type jwtVerifier struct{ iss, aud string }

func (v jwtVerifier) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWS")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c struct{ Iss, Aud string }
	if err := json.Unmarshal(raw, &c); err != nil || c.Iss != v.iss || c.Aud != v.aud {
		return nil, errors.New("wrong issuer or audience")
	}
	return raw, nil
}

func jwt(aud, sub string) string {
	b, _ := json.Marshal(map[string]any{"iss": "https://auth.example", "aud": aud, "sub": sub})
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

type allowAll struct{}

func (allowAll) Evaluate(context.Context, rules.Request) (rules.Decision, error) {
	return rules.Decision{Allow: true, Revision: "rs-test"}, nil
}

const postsShare = `[{"name": "posts-for-shop", "collection": "posts",
  "to": [{"project": "shop", "env": "prod", "issuer": "https://auth.example"}]}]`

func TestSharedListenerClosesOnRevoke(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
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
	set, err := share.Parse([]byte(postsShare))
	if err != nil {
		t.Fatal(err)
	}
	api := &dataapi.API{Log: l, Store: st, Rules: allowAll{}, Types: map[string]string{"posts": "Post", "orders": "Order"},
		Source: "//flyerbase/test", AllowUnindexed: true,
		Verifier: jwtVerifier{"https://auth.example", "fb-acme-dev"}, Shares: share.NewLive(set),
		SharedVerifier: dataapi.NewSharedVerifiers(func(g share.Grantee) caller.TokenVerifier { return jwtVerifier{g.Issuer, g.Aud()} })}
	data := httptest.NewServer(api.Handler())
	gw := &Gateway{API: api, JS: js, Scope: scope, Heartbeat: 50 * time.Millisecond}
	rt := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		rt.CloseClientConnections()
		rt.Close()
		gw.Close()
		data.Close()
		cancel()
		<-done
	})

	own, shop := jwt("fb-acme-dev", "alice"), jwt("fb-shop-prod", "alice")
	b, _ := json.Marshal(doc("alice", true))
	req, _ := http.NewRequest(http.MethodPost, data.URL+"/v1/documents/posts/p1", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+own)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusCreated {
		t.Fatalf("seed: %v %v", res, err)
	}
	_ = res.Body.Close()

	listen := func(params string) (int, *bufio.Scanner, func()) {
		lctx, lcancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(lctx, http.MethodGet, rt.URL+"/v1/listen?"+params, nil)
		req.Header.Set("Authorization", "Bearer "+shop)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, bufio.NewScanner(res.Body), func() { lcancel(); _ = res.Body.Close() }
	}
	q := url.Values{"query": {`{"collection": "posts", "limit": 10}`}}.Encode()

	// Listeners on what is not shared are refused.
	for _, p := range []string{"doc=orders/o1", url.Values{"query": {`{"collection": "orders", "limit": 10}`}}.Encode(),
		url.Values{"query": {`{"collectionGroup": "posts", "limit": 10}`}}.Encode()} {
		code, _, stop := listen(p)
		stop()
		if code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, code)
		}
	}

	// A shared query listener works until the share is removed, then
	// ends with a permission error on the next heartbeat.
	for _, p := range []string{q, "doc=posts/p1"} {
		api.Shares.Store(set)
		code, sc, stop := listen(p)
		if code != http.StatusOK {
			t.Fatalf("%s: %d", p, code)
		}
		events := make(chan string, 100)
		go func() {
			for sc.Scan() {
				if line := sc.Text(); strings.HasPrefix(line, "event: ") || strings.HasPrefix(line, "data: ") {
					events <- line
				}
			}
			close(events)
		}()
		want := func(prefix string) string {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case line, ok := <-events:
					if !ok {
						t.Fatalf("%s: stream ended before %q", p, prefix)
					}
					if strings.HasPrefix(line, prefix) {
						return line
					}
				case <-deadline:
					t.Fatalf("%s: no %q", p, prefix)
				}
			}
		}
		want("event: snapshot")
		want("event: sync")
		api.Shares.Store(&share.Set{})
		want("event: error")
		if line := want("data: "); !strings.Contains(line, `"status":403`) {
			t.Errorf("%s: error %s", p, line)
		}
		select {
		case _, ok := <-events:
			for ok {
				_, ok = <-events
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: stream still open after the error", p)
		}
		stop()
	}
}
