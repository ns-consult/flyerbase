package messaging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
)

var (
	alice   = &caller.Claims{Sub: "alice"}
	bob     = &caller.Claims{Sub: "bob"}
	service = &caller.Claims{Sub: "notifier", Kind: "workload"}
	anon    = &caller.Claims{Sub: "anon-1", Anonymous: true}
)

type client struct {
	t   *testing.T
	url string
}

func (c client) do(claims *caller.Claims, method, path, body string) (int, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+path, bytes.NewBufferString(body))
	if claims != nil {
		b, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestAPI(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	fcm := &fakeProvider{}
	go func() { _ = (&Worker{Env: e, Providers: map[string]Provider{FCM: fcm}}).Run(ctx) }()
	mux := http.NewServeMux()
	(&API{Env: e, Rules: rules.New(rs), Source: "//test/messaging", TrustPayloadHeader: true}).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := client{t, srv.URL}

	status, out := c.do(alice, "POST", "/v1/messaging/devices", `{"provider":"fcm","token":"alice-phone"}`)
	if status != http.StatusCreated || out["uid"] != "alice" || out["token"] != nil {
		t.Fatalf("register: %d %v", status, out)
	}
	aliceDev := out["id"].(string)
	_, out = c.do(nil, "POST", "/v1/messaging/devices", `{"provider":"fcm","token":"guest-tablet"}`)
	guestDev := out["id"].(string)
	if out["uid"] != "" {
		t.Fatalf("guest device has a user: %v", out)
	}
	// An anonymous sign-in owns its devices, as a user does.
	if _, out = c.do(anon, "POST", "/v1/messaging/devices", `{"provider":"fcm","token":"anon-phone"}`); out["uid"] != "anon-1" {
		t.Fatalf("anonymous device: %v", out)
	}
	if status, _ := c.do(alice, "POST", "/v1/messaging/devices", `{"provider":"sms","token":"x"}`); status != http.StatusBadRequest {
		t.Fatalf("bad provider: %d", status)
	}
	// Bob can't take over alice's device, or move it between topics.
	if status, _ := c.do(bob, "POST", "/v1/messaging/devices", `{"provider":"fcm","token":"alice-phone"}`); status != http.StatusForbidden {
		t.Fatalf("takeover: %d", status)
	}
	if status, _ := c.do(bob, "PUT", "/v1/messaging/topics/news/devices/"+aliceDev, ""); status != http.StatusForbidden {
		t.Fatalf("bob subscribes alice's device: %d", status)
	}
	for _, s := range []struct {
		who    *caller.Claims
		topic  string
		dev    string
		status int
	}{
		{alice, "news", aliceDev, http.StatusNoContent},
		{nil, "news", guestDev, http.StatusNoContent},
		{alice, "staff", aliceDev, http.StatusForbidden}, // not a public topic
		{alice, "news", "a.>", http.StatusBadRequest},    // not a device id
		{alice, "news", "00000000000000000000000000000000", http.StatusNotFound},
	} {
		if status, out := c.do(s.who, "PUT", "/v1/messaging/topics/"+s.topic+"/devices/"+s.dev, ""); status != s.status {
			t.Errorf("subscribe %s to %s: %d %v, want %d", s.dev, s.topic, status, out, s.status)
		}
	}

	// Users may message only their own devices; services anything.
	for _, s := range []struct {
		who    *caller.Claims
		body   string
		status int
	}{
		{alice, `{"uid":"alice","data":{"k":"v"}}`, http.StatusAccepted},
		{alice, `{"tokenId":"` + aliceDev + `","data":{"k":"v"}}`, http.StatusAccepted},
		{alice, `{"uid":"bob","data":{"k":"v"}}`, http.StatusForbidden},
		{alice, `{"topic":"news","data":{"k":"v"}}`, http.StatusForbidden},
		{nil, `{"topic":"news","data":{"k":"v"}}`, http.StatusForbidden},
		{service, `{"topic":"news","notification":{"title":"Jazz night"}}`, http.StatusAccepted},
		{service, `{"topic":"news"}`, http.StatusBadRequest},
		{service, `{"topic":"news","data":{},"extra":1}`, http.StatusBadRequest},
	} {
		status, out := c.do(s.who, "POST", "/v1/messaging/messages", s.body)
		if status != s.status {
			t.Errorf("send %s: %d %v, want %d", s.body, status, out, s.status)
		}
	}
	_, out = c.do(service, "POST", "/v1/messaging/messages", `{"topic":"news","data":{"k":"v"}}`)
	id := out["id"].(string)
	var rcs []any
	deadline := time.Now().Add(10 * time.Second)
	for len(rcs) < 2 && time.Now().Before(deadline) {
		_, out = c.do(service, "GET", "/v1/messaging/messages/"+id+"/receipts", "")
		rcs, _ = out["receipts"].([]any)
		time.Sleep(20 * time.Millisecond)
	}
	if len(rcs) != 2 {
		t.Fatalf("receipts: %v", out)
	}
	if status, _ := c.do(alice, "GET", "/v1/messaging/messages/"+id+"/receipts", ""); status != http.StatusForbidden {
		t.Fatalf("alice reads receipts: %d", status)
	}

	// Owners and services unregister; others can't.
	if status, _ := c.do(bob, "DELETE", "/v1/messaging/devices/"+aliceDev, ""); status != http.StatusForbidden {
		t.Fatalf("bob unregisters alice's device: %d", status)
	}
	if status, _ := c.do(alice, "DELETE", "/v1/messaging/topics/news/devices/"+aliceDev, ""); status != http.StatusNoContent {
		t.Fatalf("unsubscribe: %d", status)
	}
	if status, _ := c.do(alice, "DELETE", "/v1/messaging/devices/"+aliceDev, ""); status != http.StatusNoContent {
		t.Fatalf("unregister: %d", status)
	}
	if status, _ := c.do(service, "DELETE", "/v1/messaging/devices/"+guestDev, ""); status != http.StatusNoContent {
		t.Fatalf("service unregisters: %d", status)
	}
	if status, _ := c.do(alice, "DELETE", "/v1/messaging/devices/"+aliceDev, ""); status != http.StatusNotFound {
		t.Fatalf("unregister twice: %d", status)
	}
}
