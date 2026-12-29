package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"go.opentelemetry.io/otel/attribute"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/vectors"
)

// Search limits.
const (
	DefaultSearchLimit = 10
	MaxSearchLimit     = 50
	maxSearchText      = 8 << 10
	// searchOverfetch is how many candidates are ranked per result asked
	// for, so documents the caller may not list do not starve the page.
	searchOverfetch = 4
)

// QueryEmbedder turns search text into a vector with the Spec's Model.
type QueryEmbedder interface {
	EmbedQuery(ctx context.Context, model, text string) ([]float32, error)
}

// Search is semantic search over the vector indexes (internal/vectors).
type Search struct {
	Store *vectors.Store
	// Specs is the index that serves each collection.
	Specs map[string]vectors.Spec
	Embed QueryEmbedder
}

// SearchRequest asks for the documents of a collection closest in meaning
// to text.
type SearchRequest struct {
	Collection string `json:"collection"`
	Text       string `json:"text"`
	// Limit is at most MaxSearchLimit; 0 means DefaultSearchLimit.
	Limit int `json:"limit,omitempty"`
	// MinVersion waits until the projection has applied a version the
	// caller wrote. The vector index follows the log on its own and may
	// lag a little further.
	MinVersion uint64 `json:"minVersion,omitempty"`
}

// SearchHit is a document with its cosine distance to the text (0 is the
// same direction, 2 the opposite).
type SearchHit struct {
	Doc
	Distance float64 `json:"distance"`
}

// SearchResult is the closest documents the caller may list, closest first.
type SearchResult struct {
	Documents []SearchHit `json:"documents"`
	// Model is the embedding Model of the index that answered.
	Model string `json:"model"`
}

// ErrNoIndex is a search on a collection without a vector index.
var ErrNoIndex = fmt.Errorf("%w: no vector index", ErrNotFound)

// Search ranks the collection's indexed documents by distance to text and
// returns the closest ones the caller may list. Retrieval is authorized
// like any read: each document passes the `list` rule, with context.limit
// and context.search set, so an agent acting for a user recalls only what
// that user can see.
func (a *API) Search(ctx context.Context, p Principal, r SearchRequest) (_ SearchResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.search")
	defer func() { endSpan(span, err) }()
	span.SetAttributes(attribute.String("flyerbase.collection", r.Collection))
	if a.Vectors == nil {
		return SearchResult{}, fmt.Errorf("%w: search is not enabled", ErrNotFound)
	}
	switch {
	case r.Text == "":
		return SearchResult{}, fmt.Errorf("%w: text is required", ErrBadInput)
	case len(r.Text) > maxSearchText:
		return SearchResult{}, fmt.Errorf("%w: text is over %d bytes", ErrBadInput, maxSearchText)
	case r.Limit < 0 || r.Limit > MaxSearchLimit:
		return SearchResult{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrBadInput, MaxSearchLimit)
	case r.Limit == 0:
		r.Limit = DefaultSearchLimit
	}
	if r.MinVersion > 0 {
		if err := a.waitFor(ctx, r.MinVersion); err != nil {
			return SearchResult{}, err
		}
	}
	if err := a.sharedQueryGate(p, r.Collection, ""); err != nil {
		return SearchResult{}, err
	}
	spec, ok := a.Vectors.Specs[r.Collection]
	if !ok {
		return SearchResult{}, fmt.Errorf("%w for collection %q", ErrNoIndex, r.Collection)
	}
	v, err := a.Vectors.Embed.EmbedQuery(ctx, spec.Model, r.Text)
	if err != nil {
		return SearchResult{}, fmt.Errorf("embed: %w", err)
	}
	hits, err := a.Vectors.Store.Nearest(ctx, spec, v, r.Limit*searchOverfetch)
	if err != nil {
		return SearchResult{}, err
	}
	out := SearchResult{Documents: []SearchHit{}, Model: spec.Model}
	rctx := map[string]any{"limit": r.Limit, "search": true}
	for _, h := range hits {
		if len(out.Documents) == r.Limit {
			break
		}
		d, found, err := a.Store.Get(ctx, h.Path)
		if err != nil {
			return SearchResult{}, err
		}
		if !found {
			continue // deleted since it was indexed
		}
		if err := a.authorize(withDocTypes(ctx, d.Types, nil), p, "list", h.Path, d.Data, rctx); err != nil {
			if errors.Is(err, ErrDenied) {
				continue
			}
			return SearchResult{}, err
		}
		out.Documents = append(out.Documents, SearchHit{Doc: Doc{Path: h.Path, Data: d.Data, Version: a.apiVersion(h.Path, d.Seq), CreateTime: d.CreateTime, UpdateTime: d.UpdateTime, Types: d.Types}, Distance: h.Distance})
	}
	span.SetAttributes(attribute.Int("flyerbase.candidates", len(hits)), attribute.Int("flyerbase.results", len(out.Documents)))
	return out, nil
}

func (a *API) serveSearch(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	var req SearchRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := event.Decode(dec, &req); err != nil {
		fail(w, fmt.Errorf("%w: %w", ErrBadInput, err))
		return
	}
	res, err := a.Search(r.Context(), p, req)
	if err != nil {
		if !errors.Is(err, ErrBadInput) && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrDenied) {
			slog.ErrorContext(r.Context(), "search failed", "collection", req.Collection, "err", err)
		}
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, res)
}
