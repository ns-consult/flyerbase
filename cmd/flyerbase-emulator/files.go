package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// files is the Storage API of flyerbase-storage on a directory, which also
// serves its own signed addresses.
type files struct {
	store *storage.LocalStore
	api   *storage.API
}

// newFiles opens the files in dir and makes the stream of their events.
func newFiles(ctx context.Context, dir string, js jetstream.JetStream, rules storage.Authorizer, verifier caller.TokenVerifier, project, env string, urlTTL time.Duration) (*files, error) {
	store, err := storage.NewLocalStore(dir)
	if err != nil {
		return nil, err
	}
	api := &storage.API{
		Blobs: store, Rules: rules, Auth: caller.Authenticator{Verifier: verifier}, JS: js,
		Project: project, Env: env, URLTTL: urlTTL,
		Source:   fmt.Sprintf("//flyerbase/projects/%s/envs/%s/storage", project, env),
		ListTime: 5 * time.Second,
	}
	if err := api.Ensure(ctx, 1); err != nil {
		return nil, fmt.Errorf("storage stream: %w", err)
	}
	return &files{store: store, api: api}, nil
}

type hostKey struct{}

// register serves the files on mux, whose server listens at addr.
func (f *files) register(mux *http.ServeMux, addr net.Addr) {
	host := addr.String()
	tcp, ok := addr.(*net.TCPAddr)
	everywhere := ok && tcp.IP.IsUnspecified()
	f.store.BaseURL = func(ctx context.Context) string {
		// Nobody can go to 0.0.0.0: the address that this caller came by works.
		if came, _ := ctx.Value(hostKey{}).(string); everywhere && came != "" {
			return "http://" + came
		}
		return "http://" + host
	}
	api := f.api.Handler()
	mux.HandleFunc("/v1/buckets/", func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), hostKey{}, r.Host)))
	})
	mux.Handle(storage.SignedPath, f.store)
}
