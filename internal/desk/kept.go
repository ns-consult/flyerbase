package desk

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// neverChange are the collections whose documents nobody may update or delete, by the
// problems' rules: what people, agents and the checker did and said. A problem's board is
// made of all of them, and they are nearly all that there is to read for it.
//
// Hand-ins are among them, although the checker marks one as verified: it does so in the
// commit that brings its verdict, and whoever reads that mark here goes by the verdict too.
var neverChange = []string{"specs", "attacks", "cards", "verdicts", "handins", "locks", "releases", "readings", "opinions",
	"rejections", "admissions", "upheld", "splits", "releaseApprovals", "demoAnswers", "ideaSays"}

// maxKept is how many of a problem's collections a process keeps: those of eight problems.
var maxKept = 8 * len(neverChange)

// Kept is what a process has read of a problem's documents that never change, so that it
// asks for the new ones only. Since such a collection only grows, as many documents as
// before are the same ones, and a count says whether there are more.
//
// It belongs to one caller's credentials, the desk's or the checker's own: what somebody
// else may read isn't in it. Whoever gets documents from it must not change them, since
// others have the same ones.
type Kept struct {
	mu   sync.Mutex
	sets map[string]*keptSet
	uses int
}

// keptSet is what is kept of one problem's collection.
type keptSet struct {
	// turn is whoever holds it reading: the others wait for what that one reads, rather
	// than read the same.
	turn chan struct{}
	docs []dataapi.Doc // by path, as Query gives them
	used int
}

// set is what is kept for q, and lets go of what was used longest ago if there is too much.
func (k *Kept) set(key string) *keptSet {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.uses++
	s := k.sets[key]
	if s == nil {
		if k.sets == nil {
			k.sets = map[string]*keptSet{}
		}
		if len(k.sets) >= maxKept {
			oldest := ""
			for id, s := range k.sets {
				if oldest == "" || s.used < k.sets[oldest].used {
					oldest = id
				}
			}
			delete(k.sets, oldest)
		}
		s = &keptSet{turn: make(chan struct{}, 1)}
		k.sets[key] = s
	}
	s.used = k.uses
	return s
}

// ofProblem gives a problem's documents in a collection that never change, by path.
func (k *Kept) ofProblem(ctx context.Context, c Client, collection, problemID string) ([]dataapi.Doc, error) {
	q := ofProblem(collection, problemID)
	s := k.set(collection + "/" + problemID)
	select {
	case s.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.turn }()
	if len(s.docs) > 0 {
		enough, err := s.upTo(ctx, c, q)
		if status(err) == http.StatusServiceUnavailable {
			return nil, err // a Data API that is away isn't asked for more
		}
		// Without a count it reads them all, as it would if it kept none.
		if err == nil && enough {
			return slices.Clone(s.docs), nil
		}
	}
	docs, err := c.query(ctx, q, dataapi.ConsistencyEventual)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(docs, func(x, y dataapi.Doc) int { return strings.Compare(x.Path, y.Path) })
	s.docs = docs
	return slices.Clone(docs), nil
}

// upTo adds the newest documents to those that are kept, so that there are as many as the
// Data API counts, and says whether there are.
func (s *keptSet) upTo(ctx context.Context, c Client, q query.Query) (bool, error) {
	n, err := c.count(ctx, q)
	if err != nil {
		return false, err
	}
	more := n - len(s.docs)
	switch {
	case more == 0:
		return true, nil
	case more < 0, more > longPage/2:
		return false, nil
	}
	// A document says itself when it was made, and one can show later than a newer one. So
	// this looks at some more than it needs.
	q.OrderBy, q.Limit = []query.Order{{Field: "createdAt", Direction: "desc"}}, longPage
	newest, err := c.Page(ctx, q)
	if err != nil {
		return false, err
	}
	docs := slices.Clone(s.docs)
	for _, d := range newest {
		if at, there := slices.BinarySearchFunc(docs, d.Path, func(d dataapi.Doc, path string) int { return strings.Compare(d.Path, path) }); !there {
			docs = slices.Insert(docs, at, d)
		}
	}
	// One more than it counted came since.
	if len(docs) < n {
		return false, nil
	}
	s.docs = docs
	return true, nil
}

// count is how many documents q finds.
func (c Client) count(ctx context.Context, q query.Query) (int, error) {
	var res dataapi.AggregateResult
	err := c.do(ctx, http.MethodPost, "/v1/aggregate", dataapi.AggregateRequest{Query: q, Consistency: dataapi.ConsistencyEventual,
		Aggregations: []query.Aggregation{{Alias: "n", Op: query.AggCount}}}, &res)
	if err != nil {
		return 0, err
	}
	n, ok := res.Result["n"].(float64)
	if !ok {
		return 0, &Error{Status: http.StatusBadGateway, Msg: "a count without a number"}
	}
	return int(n), nil
}
