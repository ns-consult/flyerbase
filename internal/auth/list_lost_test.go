package auth

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// losing sends the next request for a consumer's messages to somebody who never answers.
type losing struct {
	net.Conn
	lose *atomic.Bool
}

func (l losing) Write(b []byte) (int, error) {
	if pull := []byte("$JS.API.CONSUMER.MSG.NEXT."); bytes.Contains(b, pull) && l.lose.CompareAndSwap(true, false) {
		b = bytes.Replace(b, pull, []byte("$JX.API.CONSUMER.MSG.NEXT."), 1)
	}
	return l.Conn.Write(b)
}

func (l losing) Dial(network, address string) (net.Conn, error) {
	c, err := net.Dial(network, address)
	return losing{c, l.lose}, err
}

// A request that gets lost holds the list of users up for a moment, not for half a minute.
func TestListAsksAgain(t *testing.T) {
	nc, js := testenv.NATS(t)
	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := d.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Create(t.Context(), &User{UID: "ann", Email: "ann@example.com"}, event.Origin{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Subscribe("$JX.>", func(*nats.Msg) {}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	lose := &atomic.Bool{}
	own, err := nats.Connect(nc.ConnectedUrl(), nats.SetCustomDialer(losing{lose: lose}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(own.Close)
	if d.JS, err = jetstream.New(own); err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string]func() (int, error){
		"a page":     func() (int, error) { u, _, err := d.page(t.Context(), 1, 10); return len(u), err },
		"an address": func() (int, error) { u, err := d.lookupEmail(t.Context(), "ann@example.com"); return len(u), err },
	} {
		lose.Store(true)
		start := time.Now()
		n, err := list()
		if took := time.Since(start); err != nil || n != 1 || took > 10*time.Second {
			t.Errorf("%s: %d users, %v, after %s", name, n, err, took)
		}
		if lose.Load() {
			t.Errorf("%s: no request was lost", name)
		}
	}
}
