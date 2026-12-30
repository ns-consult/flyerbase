package natsconn

import (
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A server that is gone without a word leaves the connection open. The client has to
// notice by itself and go on with the next one.
func TestASilentServerIsLeft(t *testing.T) {
	nc, _ := testenv.NATS(t)
	direct := nc.ConnectedUrl()

	// Stands before the server, and passes nothing on any more once it is silent.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	var silent atomic.Bool
	pass := func(to io.Writer, from io.Reader) {
		b := make([]byte, 32<<10)
		for {
			n, err := from.Read(b)
			if err != nil {
				return
			}
			if !silent.Load() {
				_, _ = to.Write(b[:n])
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", strings.TrimPrefix(direct, "nats://"))
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
			go pass(s, c)
			go pass(c, s)
		}
	}()

	defer func(d time.Duration) { pingEvery = d }(pingEvery)
	if pingEvery > 10*time.Second {
		t.Errorf("a silent server is noticed only after %v", 3*pingEvery)
	}
	pingEvery = 100 * time.Millisecond
	back := make(chan struct{}, 1)
	c, err := Connect("nats://"+l.Addr().String()+","+direct, nats.DontRandomize(), nats.IgnoreDiscoveredServers(),
		nats.ReconnectWait(10*time.Millisecond), nats.ReconnectHandler(func(*nats.Conn) { back <- struct{}{} }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !strings.Contains(c.ConnectedUrl(), l.Addr().String()) {
		t.Fatalf("connected to %s, not through the one that goes silent", c.ConnectedUrl())
	}
	silent.Store(true)
	select {
	case <-back:
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for the silent server")
	}
	if c.ConnectedUrl() != direct {
		t.Errorf("went on with %s", c.ConnectedUrl())
	}
}
