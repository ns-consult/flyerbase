// Package drain lets a program finish what it has begun when it is told to
// stop. Kubernetes tells the pods of the old version in every rollout: it
// sends them SIGTERM, and SIGKILL after terminationGracePeriodSeconds.
package drain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Signals returns a context that ends when the program is told to stop, by
// SIGTERM or SIGINT. The next of these signals ends the program at once.
func Signals() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

// Context returns a context for work that ctx's end shouldn't cut off: it
// ends up to grace later. With no grace it ends with ctx. Call cancel when
// the work is done.
func Context(ctx context.Context, grace time.Duration) (work context.Context, cancel context.CancelFunc) {
	if grace <= 0 {
		return context.WithCancel(ctx)
	}
	work, end := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-t.C:
			end()
		case <-work.Done():
		}
	})
	return work, func() { stop(); end() }
}

// Linger is how long Serve goes on taking requests after the program was
// told to stop. Kubernetes takes a stopping pod out of its Service at about
// the time it sends the signal, and until every node knows, new requests
// still arrive. A pod's terminationGracePeriodSeconds must have room for
// Linger, the grace, and what the program does after Serve.
const Linger = 5 * time.Second

// linger is Linger in a pod, and nothing outside Kubernetes, where no
// Service sends requests and a developer waits for the program to end.
func linger() time.Duration {
	if os.Getenv("KUBERNETES_SERVICE_HOST") == "" {
		return 0
	}
	return Linger
}

// Serve runs srv, and each of beside next to it, until ctx ends. Whatever
// they are doing then may go on for up to grace: Serve waits for each of
// beside to return, and for srv to answer the requests it has. It takes no
// more of them once beside is done, and in a pod not before Linger is over,
// which comes on top of grace. The error says that srv couldn't listen, or
// that something wasn't done in time.
//
// An answer that doesn't end by itself, such as an event stream, has to be
// ended by a function given to srv.RegisterOnShutdown. A connection taken
// over from srv, such as a WebSocket, isn't waited for.
func Serve(ctx context.Context, srv *http.Server, grace time.Duration, beside ...func()) error {
	addr := srv.Addr
	if addr == "" {
		addr = ":http"
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return ServeListener(ctx, srv, l, grace, beside...)
}

// ServeListener is Serve on a listener that is already open.
func ServeListener(ctx context.Context, srv *http.Server, l net.Listener, grace time.Duration, beside ...func()) error {
	return serve(ctx, srv, l, linger(), grace, beside...)
}

func serve(ctx context.Context, srv *http.Server, l net.Listener, linger, grace time.Duration, beside ...func()) error {
	var leaving atomic.Bool
	srv.Handler = sendAway(srv.Handler, &leaving)
	unused := trackUnused(srv)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	var running sync.WaitGroup
	for _, f := range beside {
		running.Go(f)
	}
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	slog.InfoContext(ctx, "told to stop: finishing what has begun", "linger", linger, "grace", grace)
	leaving.Store(true)
	lingered := time.After(linger)
	late, cancel := context.WithTimeout(context.WithoutCancel(ctx), linger+grace)
	defer cancel()
	done := make(chan struct{})
	go func() { running.Wait(); close(done) }()
	var errs []error
	select {
	case <-done:
	case <-late.Done():
		errs = append(errs, fmt.Errorf("work was still going on %s after the program was told to stop", linger+grace))
	}
	<-lingered
	// srv.Serve returns as soon as Shutdown is called, and the requests in
	// flight are answered only when Shutdown returns.
	stopClosing := unused.close()
	defer stopClosing()
	if err := srv.Shutdown(late); err != nil {
		errs = append(errs, fmt.Errorf("requests were still in flight %s after the program was told to stop: %w", linger+grace, err))
	}
	return errors.Join(errs...)
}

// unusedConns are the connections of a server on which no request has come
// yet. Clients open some that they never use. http.Server's Shutdown waits
// more than 5 seconds for each, though a request that comes on one meanwhile
// isn't answered.
type unusedConns struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func trackUnused(srv *http.Server) *unusedConns {
	u := &unusedConns{conns: map[net.Conn]struct{}{}}
	then := srv.ConnState
	srv.ConnState = func(c net.Conn, st http.ConnState) {
		u.mu.Lock()
		if st == http.StateNew {
			u.conns[c] = struct{}{}
		} else {
			delete(u.conns, c)
		}
		u.mu.Unlock()
		if then != nil {
			then(c, st)
		}
	}
	return u
}

// close closes them, those that a listener has just taken too, until stop is
// called.
func (u *unusedConns) close() (stop func()) {
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C: // Shutdown has begun by now
			case <-ctx.Done():
				return
			}
			u.mu.Lock()
			for c := range u.conns {
				_ = c.Close()
			}
			clear(u.conns)
			u.mu.Unlock()
		}
	}()
	return stop
}

// ServeAll is Serve for several servers. When one of them can't listen, the
// others stop too.
func ServeAll(ctx context.Context, grace time.Duration, servers ...*http.Server) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			err := Serve(ctx, srv, grace)
			stop()
			ended <- err
		}()
	}
	var errs []error
	for range servers {
		errs = append(errs, <-ended)
	}
	return errors.Join(errs...)
}

// sendAway makes each answer the last on its connection once leaving is
// set. Clients then open their next connection to another pod, instead of
// sending a request on this one at the moment it closes.
func sendAway(h http.Handler, leaving *atomic.Bool) http.Handler {
	if h == nil {
		h = http.DefaultServeMux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// An upgrade needs the Connection header for itself.
		if leaving.Load() && r.Header.Get("Upgrade") == "" {
			w.Header().Set("Connection", "close")
		}
		h.ServeHTTP(w, r)
	})
}
