package drain

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// Clients open connections before they need them: a browser does, and so does Go's
// own when two requests start at once. Such a connection has no request that
// a program could wait for, so it doesn't hold up its end, and isn't
// reported as a request in flight.
func TestServeDoesNotWaitForAnUnusedConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	srv := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * time.Second)
		_, _ = io.WriteString(w, "done")
	})}
	ended := make(chan error, 1)
	go func() { ended <- serve(ctx, srv, l, 0, 5*time.Second) }()
	unused, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unused.Close() }()
	answer := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + l.Addr().String())
		if err != nil {
			answer <- err.Error()
			return
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		answer <- string(b)
	}()
	time.Sleep(200 * time.Millisecond) // the server has both
	start := time.Now()
	stop()
	if err := <-ended; err != nil {
		t.Errorf("after %v: %v", time.Since(start), err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("it took %v to end", took)
	}
	if got := <-answer; got != "done" {
		t.Errorf("the request in flight got %q", got)
	}
}
