package drain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestContext(t *testing.T) {
	t.Parallel()
	type key struct{}
	for _, c := range []struct {
		name  string
		grace time.Duration
		// after is how long the work runs once ctx has ended, and cut
		// whether it gets to its end.
		after time.Duration
		cut   bool
	}{
		{"none", 0, 0, true},
		{"negative", -time.Second, 0, true},
		{"in time", time.Minute, time.Minute - time.Second, false},
		{"too long", time.Minute, time.Minute, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(context.WithValue(t.Context(), key{}, "v"))
				work, cancel := Context(ctx, c.grace)
				defer cancel()
				time.Sleep(time.Hour)
				synctest.Wait()
				if work.Err() != nil || work.Value(key{}) != "v" {
					t.Fatalf("before ctx ends: %v, value %v", work.Err(), work.Value(key{}))
				}
				stop()
				time.Sleep(c.after)
				synctest.Wait()
				if cut := work.Err() != nil; cut != c.cut {
					t.Fatalf("%s after ctx ended: cut off %t, want %t", c.after, cut, c.cut)
				}
			})
		})
	}
	// A deadline is an end like any other, and cancel ends the work whether
	// ctx has ended or not.
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		work, cancel := Context(ctx, time.Minute)
		defer cancel()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if ctx.Err() == nil || work.Err() != nil {
			t.Fatalf("within the grace after a deadline: %v, work %v", ctx.Err(), work.Err())
		}
		cancel()
		if work.Err() == nil {
			t.Error("cancel didn't end the work")
		}
	})
}

// server is a server whose handler answers once release is closed.
type server struct {
	*http.Server
	addr    chan string
	begun   chan struct{}
	release chan struct{}
}

func newServer() *server {
	s := &server{addr: make(chan string, 1), begun: make(chan struct{}), release: make(chan struct{})}
	s.Server = &http.Server{Addr: "127.0.0.1:0", ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(l net.Listener) context.Context { s.addr <- l.Addr().String(); return context.Background() },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(s.begun)
			<-s.release
			_, _ = io.WriteString(w, "answered")
		})}
	return s
}

// ask sends the server a request, waits until it has it, and returns where
// its answer will be.
func (s *server) ask(t *testing.T) <-chan string {
	t.Helper()
	url := "http://" + <-s.addr
	got := make(chan string, 1)
	go func() {
		res, err := http.Get(url)
		if err != nil {
			got <- err.Error()
			return
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		got <- fmt.Sprint(string(b), err)
	}()
	<-s.begun
	return got
}

// goesOn checks that nothing comes out of c for a while.
func goesOn(t *testing.T, c <-chan error, what string) {
	t.Helper()
	select {
	case err := <-c:
		t.Fatalf("%s: Serve returned %v", what, err)
	case <-time.After(50 * time.Millisecond):
	}
}

// Serve goes on until ctx ends, and then until both the work beside it is
// done and the request in flight is answered, in either order.
func TestServe(t *testing.T) {
	t.Parallel()
	for _, last := range []string{"the request", "the work"} {
		t.Run(last+" last", func(t *testing.T) {
			t.Parallel()
			s := newServer()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			work, worked := make(chan struct{}), atomic.Bool{}
			ended := make(chan error, 1)
			go func() {
				ended <- Serve(ctx, s.Server, time.Minute, func() { <-work; worked.Store(true) }, func() {})
			}()
			answer := s.ask(t)
			goesOn(t, ended, "before it was told to stop")
			stop()
			goesOn(t, ended, "with both going on")
			first, second := work, s.release
			if last == "the work" {
				first, second = second, first
			}
			close(first)
			goesOn(t, ended, "with "+last+" going on")
			close(second)
			if err := <-ended; err != nil || !worked.Load() {
				t.Errorf("Serve returned %v, work done %t", err, worked.Load())
			}
			if got := <-answer; got != "answered<nil>" {
				t.Errorf("the request in flight got %q", got)
			}
		})
	}
}

// What takes longer than the grace is given up on, and said.
func TestServeTooLong(t *testing.T) {
	t.Parallel()
	s := newServer()
	t.Cleanup(func() { close(s.release) })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- Serve(ctx, s.Server, 100*time.Millisecond, func() { <-s.release }) }()
	s.ask(t)
	stop()
	err := <-ended
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "work was still going on 100ms after") ||
		!strings.Contains(err.Error(), "requests were still in flight 100ms after") {
		t.Errorf("Serve returned %v", err)
	}
}

// For a while after it is told to stop, the server goes on taking requests,
// and tells their clients to connect elsewhere next time. Only then does it
// close its listener and end what doesn't end by itself.
func TestServeLingers(t *testing.T) {
	t.Parallel()
	const linger = time.Second
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	over, streaming := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/upgrade", func(w http.ResponseWriter, _ *http.Request) { w.Header().Add("Connection", "Upgrade") })
	mux.HandleFunc("/stream", func(http.ResponseWriter, *http.Request) { close(streaming); <-over })
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	srv.RegisterOnShutdown(func() { close(over) })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- serve(ctx, srv, l, linger, time.Minute) }()

	// Each client has a connection of its own, which it keeps.
	client := &http.Client{Transport: &http.Transport{}}
	get := func(path, upgrade string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodGet, "http://"+l.Addr().String()+path, nil)
		if upgrade != "" {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", upgrade)
		}
		res, err := client.Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		return res, err
	}
	if res, err := get("/", ""); err != nil || res.Close {
		t.Fatalf("before it was told to stop: %+v, %v", res, err)
	}
	streamed := make(chan error, 1)
	go func() { _, err := get("/stream", ""); streamed <- err }()
	<-streaming
	stop()
	told := time.Now()
	time.Sleep(linger / 10)
	for range 3 {
		if res, err := get("/", ""); err != nil || !res.Close {
			t.Fatalf("while it lingers: %+v, %v", res, err)
		}
	}
	if res, err := get("/upgrade", "websocket"); err != nil || res.Header.Get("Connection") != "Upgrade" {
		t.Errorf("an upgrade while it lingers: %+v, %v", res, err)
	}
	if err := <-ended; err != nil || time.Since(told) < linger {
		t.Errorf("Serve returned %v after %s", err, time.Since(told))
	}
	if err := <-streamed; err != nil {
		t.Errorf("the stream: %v", err)
	}
	if _, err := get("/", ""); err == nil {
		t.Error("it still takes requests")
	}
}

func TestLinger(t *testing.T) {
	for host, want := range map[string]time.Duration{"": 0, "10.96.0.1": Linger} {
		t.Setenv("KUBERNETES_SERVICE_HOST", host)
		if got := linger(); got != want {
			t.Errorf("KUBERNETES_SERVICE_HOST=%q: %s, want %s", host, got, want)
		}
	}
}

func TestServeCannotListen(t *testing.T) {
	t.Parallel()
	err := Serve(context.Background(), &http.Server{Addr: "not an address", ReadHeaderTimeout: time.Second}, time.Minute, func() { select {} })
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Errorf("an address it can't listen on: %v", err)
	}
}

// Several servers stop together, each once it has answered, and when one
// can't listen the others don't stay behind.
func TestServeAll(t *testing.T) {
	t.Parallel()
	a, b := newServer(), newServer()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- ServeAll(ctx, time.Minute, a.Server, b.Server) }()
	first, second := a.ask(t), b.ask(t)
	stop()
	close(a.release)
	goesOn(t, ended, "with a request going on")
	close(b.release)
	if err := <-ended; err != nil {
		t.Errorf("ServeAll returned %v", err)
	}
	for _, c := range []<-chan string{first, second} {
		if got := <-c; got != "answered<nil>" {
			t.Errorf("a request in flight got %q", got)
		}
	}

	err := ServeAll(context.Background(), time.Minute, newServer().Server, &http.Server{Addr: "not an address", ReadHeaderTimeout: time.Second})
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Errorf("with one that can't listen: %v", err)
	}
}

// The first signal ends the context, and the second the program.
func TestSignals(t *testing.T) {
	if os.Getenv("DRAIN_TEST_CHILD") != "" {
		ctx, stop := Signals()
		defer stop()
		fmt.Println("ready")
		<-ctx.Done()
		fmt.Println("told")
		time.Sleep(20 * time.Second)
		return
	}
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSignals$") //nolint:gosec // this test itself
		cmd.Env = append(os.Environ(), "DRAIN_TEST_CHILD=1")
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		for _, want := range []string{"ready\n", "told\n"} {
			got := make([]byte, len(want))
			if _, err := io.ReadFull(out, got); err != nil || string(got) != want {
				t.Fatalf("%s: the program said %q, %v; want %q", sig, got, err, want)
			}
			time.Sleep(20 * time.Millisecond) // for the signal's own handling to be over
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
		}
		var exit *exec.ExitError
		if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != sig {
			t.Errorf("%s twice: %v", sig, err)
		}
	}
}
