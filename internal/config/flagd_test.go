package config

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// TestWithFlagd runs a real flagd against the sync source and the proxy.
// It runs when FLYERBASE_TEST_FLAGD names a flagd binary (v0.19).
func TestWithFlagd(t *testing.T) {
	bin := os.Getenv("FLYERBASE_TEST_FLAGD")
	if bin == "" {
		t.Skip("set FLYERBASE_TEST_FLAGD to a flagd binary")
	}
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	set := `{"flags": {"new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
	  "targeting": {"if": [{"in": ["beta", {"var": "flyerbase.roles"}]}, "on", "off"]}}}}`
	if _, err := e.Publish(ctx, "web", []byte(set), origin); err != nil {
		t.Fatal(err)
	}
	c := &Cache{Env: e}
	go func() { _ = c.Run(ctx) }()
	<-c.Ready()
	syncSrv := httptest.NewServer(c.SyncHandler())
	defer syncSrv.Close()

	ofrep, mgmt, evalPort := freePort(t), freePort(t), freePort(t)
	sources := fmt.Sprintf(`[{"uri":"%s/v1/sets/web","provider":"http","interval":1}]`, syncSrv.URL)
	cmd := exec.CommandContext(ctx, bin, "start", "--sources", sources, "--ofrep-port", fmt.Sprint(ofrep),
		"--management-port", fmt.Sprint(mgmt), "--port", fmt.Sprint(evalPort), "--sync-port", fmt.Sprint(freePort(t)))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()

	u, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ofrep))
	proxy := httptest.NewServer((&Proxy{Flagd: u, Auth: caller.Authenticator{TrustPayloadHeader: true}}).Handler())
	defer proxy.Close()
	eval := func(claims *caller.Claims) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/ofrep/v1/evaluate/flags/new-checkout",
			bytes.NewBufferString(`{"context":{"targetingKey":"device-1","flyerbase":{"roles":["beta"]}}}`))
		if claims != nil {
			b, _ := json.Marshal(claims)
			req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, nil
		}
		defer func() { _ = res.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if status, out := eval(&caller.Claims{Sub: "alice", Roles: []string{"beta"}}); status == http.StatusOK && out["value"] == true {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("beta user: %d %v", status, out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// A guest claiming the beta role in its context does not get it.
	if status, out := eval(nil); status != http.StatusOK || out["value"] != false {
		t.Fatalf("guest: %d %v", status, out)
	}

	// A new revision reaches flagd through the poll.
	off := `{"flags": {"new-checkout": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off"}}}`
	if _, err := e.Publish(ctx, "web", []byte(off), origin); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		if status, out := eval(&caller.Claims{Sub: "alice", Roles: []string{"beta"}}); status == http.StatusOK && out["value"] == false {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("after the new revision: %d %v", status, out)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}
