// Package drain lets a program finish what it has begun when it is told to
// stop. Kubernetes tells the pods of the old version in every rollout: it
// sends them SIGTERM, and SIGKILL after terminationGracePeriodSeconds.
package drain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/signal"
	"sync"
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

// Serve runs srv, and each of beside next to it, until ctx ends. Whatever
// they are doing then may go on for up to grace: Serve waits for each of
// beside to return, and for srv to answer the requests it has. It takes no
// more of them once beside is done. The error says that srv couldn't
// listen, or that something wasn't done in time.
func Serve(ctx context.Context, srv *http.Server, grace time.Duration, beside ...func()) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	var running sync.WaitGroup
	for _, f := range beside {
		running.Go(f)
	}
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	slog.Info("told to stop: finishing what has begun", "grace", grace)
	late, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	done := make(chan struct{})
	go func() { running.Wait(); close(done) }()
	var errs []error
	select {
	case <-done:
	case <-late.Done():
		errs = append(errs, fmt.Errorf("work was still going on %s after the program was told to stop", grace))
	}
	// ListenAndServe returns as soon as Shutdown is called, and the requests
	// in flight are answered only when Shutdown returns.
	if err := srv.Shutdown(late); err != nil {
		errs = append(errs, fmt.Errorf("requests were still in flight %s after the program was told to stop: %w", grace, err))
	}
	return errors.Join(errs...)
}
