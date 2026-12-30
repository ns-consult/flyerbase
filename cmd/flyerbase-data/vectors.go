package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/vectors"
)

// vectorOpts are the -vectors flags.
type vectorOpts struct {
	modelgwURL, authURL, saToken string
	trustHeader                  bool
}

// loadVectorSpecs reads -vectors; an empty path means no vector indexes.
func loadVectorSpecs(path string) ([]vectors.Spec, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return vectors.LoadSpecs(f)
}

// embedAuth is how the indexers prove who they are to the model gateway:
// the workload's own token from the Auth API, exchanged for its service
// account token; or, in local development (-trust-payload-header), unsigned
// workload claims. The same identity embeds documents (indexers) and
// search queries (the Data API).
func embedAuth(o vectorOpts) (func(*http.Request) error, error) {
	if o.trustHeader && o.authURL == "" {
		claims, _ := json.Marshal(caller.Claims{Sub: "flyerbase-vectors", Kind: "workload"})
		payload := base64.RawURLEncoding.EncodeToString(claims)
		return func(r *http.Request) error { r.Header.Set(caller.PayloadHeader, payload); return nil }, nil
	}
	if o.authURL == "" {
		return nil, errors.New("-vectors needs -auth, the Auth API that exchanges the service account token")
	}
	tokens := &agent.AuthTokens{URL: o.authURL, ServiceAccountTokenFile: o.saToken}
	return func(r *http.Request) error {
		c, err := tokens.For(r.Context(), nil, false)
		if err != nil {
			return fmt.Errorf("workload token: %w", err)
		}
		c.Apply(r)
		return nil
	}, nil
}

// searchFor is the Data API's search over specs: the first Spec listed for
// a collection serves it, and queries are embedded through the model
// gateway as this workload.
func searchFor(pool *pgxpool.Pool, specs []vectors.Spec, o vectorOpts) (*dataapi.Search, error) {
	auth, err := embedAuth(o)
	if err != nil {
		return nil, err
	}
	s := &dataapi.Search{Store: &vectors.Store{Pool: pool}, Specs: map[string]vectors.Spec{},
		Embed: &vectors.GatewayEmbedder{URL: o.modelgwURL, Auth: auth}}
	for _, spec := range specs {
		if _, ok := s.Specs[spec.Collection]; !ok {
			s.Specs[spec.Collection] = spec
		}
	}
	return s, nil
}

// startVectors runs one indexer per Spec, each restarted if it stops.
// Run it in exactly one pod: each generation has one durable consumer.
func startVectors(ctx context.Context, js jetstream.JetStream, scope subject.Scope, shards int, pool *pgxpool.Pool, specs []vectors.Spec, o vectorOpts) error {
	auth, err := embedAuth(o)
	if err != nil {
		return err
	}
	store := &vectors.Store{Pool: pool}
	for _, spec := range specs {
		// One indexer per shard stream (one for an unsharded database).
		for _, sh := range shardList(scope, shards) {
			ix := &vectors.Indexer{JS: js, Scope: scope, Shard: sh, Store: store, Spec: spec,
				Embed: &vectors.GatewayEmbedder{URL: o.modelgwURL, Model: spec.Model, Auth: auth}}
			go func() {
				for ctx.Err() == nil {
					err := ix.Run(ctx)
					if ctx.Err() != nil {
						return
					}
					slog.ErrorContext(ctx, "vector indexer stopped; restarting", "collection", spec.Collection, "spec", spec.ID(), "shard", sh.K, "err", err)
					time.Sleep(5 * time.Second)
				}
			}()
		}
		slog.InfoContext(ctx, "vector index", "collection", spec.Collection, "fields", spec.Fields, "model", spec.Model, "table", spec.Table())
	}
	return nil
}
