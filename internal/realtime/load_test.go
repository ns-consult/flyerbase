package realtime

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestLoad measures fan-out: how long a committed write takes to reach
// every open listener, and the memory each listener costs. It runs only
// with FLYERBASE_REALTIME_LOAD set to the number of listeners, e.g.
//
//	FLYERBASE_REALTIME_LOAD=2000 go test -run TestLoad -v ./internal/realtime
//
// Listeners are WebSocket targets, 50 per connection, all on one query, so
// every write reaches every listener.
func TestLoad(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FLYERBASE_REALTIME_LOAD"))
	if n == 0 {
		t.Skip("set FLYERBASE_REALTIME_LOAD to the number of listeners")
	}
	writes := 20
	if w, _ := strconv.Atoi(os.Getenv("FLYERBASE_REALTIME_WRITES")); w > 0 {
		writes = w
	}
	f := setup(t)
	f.write(t, "bob", "POST", "posts/seed", doc("bob", true))
	time.Sleep(200 * time.Millisecond)

	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	const perConn = 50
	var mu sync.Mutex
	arrivals := map[string][]time.Time{} // path -> one arrival per listener
	var conns []*wsClient
	for i := 0; i < n; i += perConn {
		c := f.dial(t)
		c.send(ClientMessage{Type: "auth", Token: token("alice")})
		if m := c.next(); m.Type != "authenticated" {
			t.Fatalf("%+v", m)
		}
		for j := i; j < min(i+perConn, n); j++ {
			c.send(ClientMessage{Type: "listen", ID: fmt.Sprint(j), Query: json.RawMessage(`{"collection":"posts","limit":50,"where":[{"field":"published","op":"==","value":true}]}`)})
		}
		for j := i; j < min(i+perConn, n); j++ {
			if m := c.next(); m.Type != "snapshot" {
				t.Fatalf("%+v", m)
			}
		}
		conns = append(conns, c)
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)

	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(func() {
			for m := range c.msgs {
				if m.Type != "change" {
					continue
				}
				p := m.Data.(map[string]any)["path"].(string)
				mu.Lock()
				arrivals[p] = append(arrivals[p], time.Now())
				mu.Unlock()
			}
		})
	}

	var lat []time.Duration
	for i := range writes {
		path := fmt.Sprintf("posts/load%d", i)
		start := time.Now()
		f.write(t, "bob", "POST", path, doc("bob", true))
		deadline := time.Now().Add(30 * time.Second)
		for {
			mu.Lock()
			got := slices.Clone(arrivals[path])
			mu.Unlock()
			if len(got) >= n {
				for _, at := range got {
					lat = append(lat, at.Sub(start))
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s reached %d of %d listeners", path, len(got), n)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	slices.Sort(lat)
	pct := func(p float64) time.Duration { return lat[int(p*float64(len(lat)-1))] }
	perListener := int64(after.HeapAlloc-before.HeapAlloc) / int64(n)
	t.Logf("listeners=%d writes=%d deliveries=%d p50=%s p99=%s max=%s heap/listener=%dB (gateway and test client share the process)",
		n, writes, len(lat), pct(0.5), pct(0.99), lat[len(lat)-1], perListener)
	for _, c := range conns {
		_ = c.conn.CloseNow()
	}
	wg.Wait()
}
