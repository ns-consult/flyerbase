package flyerbase

import (
	"context"
	"net/http"
)

// Hit is a search result: a document and its cosine distance to the
// search text (0: the same direction, up to 2).
type Hit struct {
	*Snapshot
	Distance float64
}

// SearchResult is a search's hits, nearest first, and the embedding model
// of the index that answered.
type SearchResult struct {
	Hits  []Hit
	Model string
}

// SearchOption changes a search.
type SearchOption func(*searchRequest)

type searchRequest struct {
	Collection string `json:"collection"`
	Text       string `json:"text"`
	Limit      int    `json:"limit,omitempty"`
	MinVersion int64  `json:"minVersion,omitempty"`
}

// SearchLimit sets how many hits to return (default 10, at most 50).
func SearchLimit(n int) SearchOption { return func(r *searchRequest) { r.Limit = n } }

// SearchMinVersion waits until the projection has applied version v. The
// vector index follows the projection, so a document just written can
// still be missing from the hits for a moment.
func SearchMinVersion(v int64) SearchOption { return func(r *searchRequest) { r.MinVersion = v } }

// Search finds the documents of the query's collection nearest to text,
// over the collection's vector index (POST /v1/search). Filters, order and
// cursors of the query are not used; the rules still decide which
// documents come back.
func (q Query) Search(ctx context.Context, text string, opts ...SearchOption) (*SearchResult, error) {
	req := searchRequest{Collection: q.req.Collection, Text: text}
	for _, o := range opts {
		o(&req)
	}
	var res struct {
		Documents []struct {
			wireDoc
			Distance float64 `json:"distance"`
		} `json:"documents"`
		Model string `json:"model"`
	}
	if err := q.c.do(ctx, http.MethodPost, "/v1/search", req, nil, &res); err != nil {
		return nil, err
	}
	out := &SearchResult{Model: res.Model, Hits: make([]Hit, len(res.Documents))}
	for i, d := range res.Documents {
		s, err := q.c.snapshot(d.wireDoc, true)
		if err != nil {
			return nil, err
		}
		out.Hits[i] = Hit{Snapshot: s, Distance: d.Distance}
	}
	return out, nil
}
