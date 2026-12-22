package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBenchWrites drives bench writes against a fake Data API: every
// document is created once, at most -c at a time, failures are tallied
// by status, and the catch-up read asks for the highest version written.
func TestBenchWrites(t *testing.T) {
	var (
		mu       sync.Mutex
		seen     = map[string]bool{}
		inFlight atomic.Int32
		peak     atomic.Int32
		ver      atomic.Uint64
		catchUp  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			catchUp = r.URL.String()
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["owner"] != "alice" || body["benchN"] == nil {
			t.Errorf("document %v lacks the -doc template", body)
		}
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		path := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
		mu.Lock()
		dup := seen[path]
		seen[path] = true
		mu.Unlock()
		if dup {
			t.Errorf("%s written twice", path)
		}
		if strings.HasSuffix(path, "7") { // 10 of 100 fail
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"path": path, "version": ver.Add(1)})
	}))
	defer srv.Close()

	var out bytes.Buffer
	err := benchCmd([]string{"writes", "-url", srv.URL + "/", "-token", "tok", "-collection", "posts",
		"-doc", `{"owner":"alice"}`, "-n", "100", "-c", "4", "-json"}, &out, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	var rep benchReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err, out.String())
	}
	if rep.Writes != 90 || rep.Errors["429"] != 10 || len(seen) != 100 {
		t.Errorf("writes %d errors %v seen %d", rep.Writes, rep.Errors, len(seen))
	}
	if p := peak.Load(); p > 4 || p < 2 {
		t.Errorf("peak concurrency %d, want 2..4", p)
	}
	if rep.PerSecond <= 0 || rep.P50Ms <= 0 || rep.P50Ms > rep.P95Ms || rep.P95Ms > rep.P99Ms || rep.P99Ms > rep.MaxMs {
		t.Errorf("bad stats %+v", rep)
	}
	if !strings.Contains(catchUp, "/v1/documents/posts/") || !strings.HasSuffix(catchUp, "minVersion=90") {
		t.Errorf("catch-up read %q, want the last document with minVersion=90", catchUp)
	}
}

func TestPct(t *testing.T) {
	var d []time.Duration
	for i := 1; i <= 100; i++ {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	if pct(d, 50) != 50 || pct(d, 99) != 99 || pct(d, 100) != 100 || pct(d[:1], 95) != 1 {
		t.Errorf("pct: %v %v %v", pct(d, 50), pct(d, 99), pct(d[:1], 95))
	}
}

func TestBenchArgs(t *testing.T) {
	if err := benchCmd(nil, &bytes.Buffer{}, nil); err == nil {
		t.Error("no subcommand accepted")
	}
	if err := benchCmd([]string{"writes", "-n", "0"}, &bytes.Buffer{}, nil); err == nil {
		t.Error("-n 0 accepted")
	}
}
