// Command flyerbase-boards serves the shared problems' desk for many projects of a shared
// cluster, with a board and a hidden Git repository for each (internal/boards;
// docs/projects.md, "A board for each project"). A service of yours stands in front of it,
// signs people in and says which project they may see.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/boards"
	"github.com/ns-consult/flyerbase/internal/repos"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-boards", "err", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("flyerbase-boards", flag.ContinueOnError)
	s := &boards.Server{Repos: &repos.Store{}, Version: version.Version}
	addr := fs.String("addr", ":8080", "listen address; only the service in front of the boards should reach it")
	frontURL := fs.String("front", "http://flyerbase-front.flyerbase-system.svc:8080", "flyerbase-front's address inside the cluster")
	fs.StringVar(&s.Domain, "domain", "", "flyerbase-front's -domain")
	fs.StringVar(&s.Env, "env", "board", "name of the environment that a project's board is in")
	fs.StringVar(&s.Issuer, "issuer", "", "the environments' token issuer, with {label} for the name of each one's address (default https://{label}.DOMAIN/auth)")
	fs.StringVar(&s.Repos.Dir, "repos", "/var/lib/flyerbase/repos", "folder of the projects' repositories, on a disk that lasts")
	fs.DurationVar(&s.Lease, "lease", 45*time.Minute, "how long an item stays with an agent that says nothing")
	fs.DurationVar(&s.MaxHold, "max-hold", 8*time.Hour, "how long an item stays with an agent at most")
	if err := fs.Parse(args); err != nil {
		return err
	}
	u, err := url.Parse(*frontURL)
	switch {
	case err != nil || u.Host == "":
		return fmt.Errorf("-front %q isn't an address", *frontURL)
	case s.Domain == "":
		return errors.New("set -domain, flyerbase-front's own")
	case s.Lease <= 0 || s.MaxHold < s.Lease:
		return fmt.Errorf("-lease %s and -max-hold %s: want a positive lease no longer than the hold", s.Lease, s.MaxHold)
	}
	if s.Front = u; s.Issuer == "" {
		s.Issuer = "https://{label}." + strings.ToLower(s.Domain) + "/auth"
	}
	if err := os.MkdirAll(s.Repos.Dir, 0o700); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-boards")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	h, err := s.Handler()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", *addr, "domain", s.Domain, "env", s.Env)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
