package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

func TestCacheServesCurrentSets(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r1, err := e.Publish(ctx, "web", []byte(v1), origin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Publish(ctx, "mobile", []byte(v1), origin); err != nil {
		t.Fatal(err)
	}
	c := &Cache{Env: e}
	go func() { _ = c.Run(ctx) }()
	select {
	case <-c.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("cache never caught up")
	}
	srv := httptest.NewServer(c.SyncHandler())
	defer srv.Close()

	get := func(set, etag string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/sets/"+set, nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res, b
	}
	res, body := get("web", "")
	if res.StatusCode != http.StatusOK || res.Header.Get("ETag") != `"`+r1.Revision+`"` {
		t.Fatalf("web: %d %s", res.StatusCode, res.Header.Get("ETag"))
	}
	if fs, err := Parse(body); err != nil || fs.Revision() != r1.Revision {
		t.Fatalf("served flags %s: %v", body, err)
	}
	if res, _ := get("web", `"`+r1.Revision+`"`); res.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional get: %d", res.StatusCode)
	}
	// flagd exits on a failing source, so an unpublished set is empty.
	if res, body := get("nope", ""); res.StatusCode != http.StatusOK || string(body) != `{"flags":{}}` {
		t.Fatalf("unknown set: %d %s", res.StatusCode, body)
	}

	// A new revision reaches the cache.
	r2, err := e.Publish(ctx, "web", []byte(v2), origin)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if res, _ := get("web", ""); res.Header.Get("ETag") == `"`+r2.Revision+`"` {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the new revision never reached the cache")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCacheReadyOnEmptyStream(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Cache{Env: e}
	go func() { _ = c.Run(ctx) }()
	select {
	case <-c.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("not ready on an empty stream")
	}
}

func TestProxyRewritesContext(t *testing.T) {
	var seen struct {
		path, auth, payload string
		body                map[string]any
	}
	flagd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.path, seen.auth, seen.payload = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(caller.PayloadHeader)
		seen.body = nil
		_ = json.NewDecoder(r.Body).Decode(&seen.body)
		_, _ = w.Write([]byte(`{"key":"new-checkout","value":true,"reason":"TARGETING_MATCH","variant":"on"}`))
	}))
	defer flagd.Close()
	u, _ := url.Parse(flagd.URL)
	proxy := httptest.NewServer((&Proxy{Flagd: u, Auth: caller.Authenticator{TrustPayloadHeader: true}}).Handler())
	defer proxy.Close()

	post := func(claims *caller.Claims, path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, proxy.URL+path, bytes.NewBufferString(body))
		if claims != nil {
			b, _ := json.Marshal(claims)
			req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	evalContext := func() map[string]any { c, _ := seen.body["context"].(map[string]any); return c }

	// A signed-in user can't target as someone else.
	spoof := `{"context":{"targetingKey":"bob","plan":"pro","flyerbase":{"uid":"bob","roles":["admin"]}}}`
	if status := post(&caller.Claims{Sub: "alice", Roles: []string{"beta"}}, "/ofrep/v1/evaluate/flags/new-checkout", spoof); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	c := evalContext()
	fb, _ := c["flyerbase"].(map[string]any)
	if seen.path != "/ofrep/v1/evaluate/flags/new-checkout" || c["targetingKey"] != "alice" || c["plan"] != "pro" ||
		fb["uid"] != "alice" || fb["authType"] != "user" || len(fb["roles"].([]any)) != 1 || fb["roles"].([]any)[0] != "beta" {
		t.Fatalf("forwarded %s %+v", seen.path, seen.body)
	}
	if seen.payload != "" || seen.auth != "" {
		t.Fatal("credentials were forwarded to flagd")
	}

	// A guest keeps its own targeting key but not a claimed identity.
	if status := post(nil, "/ofrep/v1/evaluate/flags", spoof); status != http.StatusOK {
		t.Fatalf("bulk status %d", status)
	}
	c = evalContext()
	fb, _ = c["flyerbase"].(map[string]any)
	if c["targetingKey"] != "bob" || fb["authType"] != "unauthenticated" || fb["uid"] != nil || fb["roles"] != nil {
		t.Fatalf("guest context %+v", c)
	}

	if status := post(nil, "/ofrep/v1/evaluate/flags/x", `[1,2]`); status != http.StatusBadRequest {
		t.Fatalf("array body: %d", status)
	}
	if status := post(nil, "/ofrep/v2/anything", `{}`); status != http.StatusNotFound {
		t.Fatalf("other path: %d", status)
	}
}

func TestProxyRejectsBadToken(t *testing.T) {
	proxy := httptest.NewServer((&Proxy{Flagd: &url.URL{Scheme: "http", Host: "127.0.0.1:1"},
		Auth: caller.Authenticator{Verifier: rejectAll{}}}).Handler())
	defer proxy.Close()
	req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/ofrep/v1/evaluate/flags", bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer forged")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", res.StatusCode)
	}
}

type rejectAll struct{}

func (rejectAll) Verify(context.Context, string) (json.RawMessage, error) {
	return nil, io.ErrUnexpectedEOF
}
