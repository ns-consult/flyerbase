package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/vectors"
)

// hashEmbedder embeds in process with the model gateway's hash provider, so
// the emulator needs no model and no gateway: similar words give similar
// vectors, which is enough to develop and test search against.
type hashEmbedder struct{ dims map[string]int }

func (h hashEmbedder) embed(ctx context.Context, model, task string, texts []string) ([][]float32, error) {
	res, err := modelgw.Hash{}.Embed(ctx, v1alpha1.ModelSpec{Model: model, Dimensions: h.dims[model]},
		modelgw.EmbedRequest{Model: model, Input: texts, Task: task})
	if err != nil {
		return nil, err
	}
	return res.Vectors, nil
}

// EmbedQuery implements dataapi.QueryEmbedder.
func (h hashEmbedder) EmbedQuery(ctx context.Context, model, text string) ([]float32, error) {
	v, err := h.embed(ctx, model, "query", []string{text})
	if err != nil {
		return nil, err
	}
	return v[0], nil
}

// forModel is one Spec's vectors.Embedder.
type forModel struct {
	h     hashEmbedder
	model string
}

func (f forModel) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return f.h.embed(ctx, f.model, "document", texts)
}

// startSearch indexes the -vectors specs from the log and returns the Data
// API's search over them; the first Spec listed for a collection serves it.
func startSearch(ctx context.Context, path string, js jetstream.JetStream, scope subject.Scope, shards int, pool *pgxpool.Pool) (*dataapi.Search, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	specs, err := vectors.LoadSpecs(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("-vectors: %w", err)
	}
	h := hashEmbedder{dims: map[string]int{}}
	for _, s := range specs {
		h.dims[s.Model] = s.Dimensions
	}
	store := &vectors.Store{Pool: pool}
	search := &dataapi.Search{Store: store, Specs: map[string]vectors.Spec{}, Embed: h}
	for _, spec := range specs {
		if _, ok := search.Specs[spec.Collection]; !ok {
			search.Specs[spec.Collection] = spec
		}
		// Migrate before serving, so a search right after start finds the table.
		if err := store.Migrate(ctx, spec); err != nil {
			return nil, fmt.Errorf("vector index %s: %w", spec.Collection, err)
		}
		for _, sh := range shardList(scope, shards) {
			ix := &vectors.Indexer{JS: js, Scope: scope, Shard: sh, Store: store, Spec: spec, Embed: forModel{h, spec.Model}}
			go func() {
				for ctx.Err() == nil {
					if err := ix.Run(ctx); err != nil && ctx.Err() == nil {
						slog.Error("vector indexer stopped; restarting", "collection", spec.Collection, "shard", sh.K, "err", err)
						time.Sleep(time.Second)
					}
				}
			}()
		}
	}
	return search, nil
}

// shardList is one indexer's shard per shard stream: a zero Shard for an
// unsharded database.
func shardList(s subject.Scope, n int) []subject.Shard {
	if all, err := s.Shards(n); err == nil && n > 1 {
		return all
	}
	return []subject.Shard{{}}
}
