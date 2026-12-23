package faults

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Proxy forwards TCP connections to a target address and can break them:
// cut every open connection, refuse new ones, delay traffic, or swallow what
// the target sends back while still passing what the client sends. The last
// one is how a lost ack looks to a client: the server applied the request,
// the client never hears so.
type Proxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	conns map[net.Conn]struct{}

	down    atomic.Bool
	drop    atomic.Bool
	latency atomic.Int64 // nanoseconds, each way
}

// NewProxy listens on a free local port and forwards to target. It closes
// when the test ends.
func NewProxy(t testing.TB, target string) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.accept()
	t.Cleanup(func() { _ = ln.Close(); p.Cut() })
	return p
}

// Addr is the proxy's listening address.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// URL is the proxy as a NATS client URL.
func (p *Proxy) URL() string { return "nats://" + p.Addr() }

// Cut closes every open connection through the proxy. New ones are still
// accepted unless the proxy is Down.
func (p *Proxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
	}
	clear(p.conns)
}

// Down partitions clients from the target while on: it cuts every
// connection and refuses new ones.
func (p *Proxy) Down(on bool) {
	p.down.Store(on)
	if on {
		p.Cut()
	}
}

// DropReplies discards everything the target sends to clients while on.
// Requests still reach the target.
func (p *Proxy) DropReplies(on bool) { p.drop.Store(on) }

// Latency delays every chunk of traffic in both directions by d.
func (p *Proxy) Latency(d time.Duration) { p.latency.Store(int64(d)) }

func (p *Proxy) accept() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if p.down.Load() {
			_ = c.Close()
			continue
		}
		u, err := net.DialTimeout("tcp", p.target, time.Second)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.mu.Lock()
		p.conns[c], p.conns[u] = struct{}{}, struct{}{}
		p.mu.Unlock()
		go p.pipe(u, c, false)
		go p.pipe(c, u, true)
	}
}

// pipe copies from src to dst until either side closes, then closes both.
func (p *Proxy) pipe(dst, src net.Conn, reply bool) {
	defer func() {
		_ = src.Close()
		_ = dst.Close()
		p.mu.Lock()
		delete(p.conns, src)
		delete(p.conns, dst)
		p.mu.Unlock()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if d := time.Duration(p.latency.Load()); d > 0 {
				time.Sleep(d)
			}
			if !reply || !p.drop.Load() {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// Proxies puts a proxy in front of every node of c.
func Proxies(t testing.TB, c *Cluster) []*Proxy {
	t.Helper()
	var ps []*Proxy
	for i := range c.Size() {
		ps = append(ps, NewProxy(t, c.Addr(i)))
	}
	return ps
}

// ConnectVia opens a client connection that reaches the cluster only through
// the given proxies, in a random order, and never learns the nodes' real
// addresses.
func ConnectVia(t testing.TB, ps []*Proxy) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	var urls string
	for i, p := range ps {
		if i > 0 {
			urls += ","
		}
		urls += p.URL()
	}
	return connect(t, urls)
}
