package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestMain runs the gateway itself when a test starts this binary as one.
func TestMain(m *testing.M) {
	if os.Getenv("MODELGW_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// claims sends an agent's claims unsigned, as in local development.
type claims caller.Claims

func (c claims) Apply(r *http.Request) {
	b, _ := json.Marshal(caller.Claims(c))
	r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
}

const manifest = `apiVersion: flyerbase.dev/v1alpha1
kind: Model
metadata:
  name: writer
spec:
  provider: anthropic
  model: claude-test
  maxTokens: 1000
`

// A call that the model is answering when a rollout stops the gateway gets
// its answer. It may have taken minutes, and cost tokens.
func TestStopsAfterItsCalls(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(asked)
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}

event: message_stop
data: {"type":"message_stop"}

`)
	}))
	t.Cleanup(provider.Close)
	models := t.TempDir()
	if err := os.WriteFile(filepath.Join(models, "writer.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	nc, _ := testenv.NATS(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	gw := exec.Command(os.Args[0], "-addr", addr, "-nats", nc.ConnectedUrl(), "-models", models, "-trust-payload-header", "-live-roles=false") //nolint:gosec // this test itself
	gw.Env = append(os.Environ(), "MODELGW_TEST_MAIN=1", "ANTHROPIC_BASE_URL="+provider.URL, "ANTHROPIC_API_KEY=none")
	gw.Stdout, gw.Stderr = t.Output(), t.Output()
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Process.Kill() })
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		res, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway never listened: %v", err)
		}
	}

	type answer struct {
		res modelgw.Response
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := agent.Gateway{URL: "http://" + addr}.Complete(context.Background(), claims{Sub: "lock-assistant", Kind: "agent"},
			modelgw.Request{Model: "writer", Session: "s", Messages: []modelgw.Message{{Role: "user", Content: []modelgw.Part{{Type: modelgw.Text, Text: "hi"}}}}})
		got <- answer{res, err}
	}()
	select {
	case <-asked:
	case a := <-got:
		t.Fatalf("the model was never asked: %+v, %v", a.res, a.err)
	}
	if err := gw.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// It takes no more calls, and goes on with the one it has.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := net.Dial("tcp", addr)
		if errors.Is(err, syscall.ECONNREFUSED) {
			break
		}
		if err == nil {
			_ = c.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway still listens: %v", err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	if a := <-got; a.err != nil || len(a.res.Content) != 1 || a.res.Content[0].Text != "done" || a.res.Usage.Total() != 5 {
		t.Errorf("the call in progress got %+v, %v", a.res, a.err)
	}
	if err := gw.Wait(); err != nil {
		t.Errorf("the gateway ended with %v", err)
	}
}
