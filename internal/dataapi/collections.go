package dataapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
)

// CollectionIDs lists the ids of the collections directly under parent (a
// document path, or "" for the top level) that hold at least one document,
// in order, as Firestore's ListCollectionIds does. Firestore lets only
// privileged callers list collections, and rules can't say who may, so
// this is for operators, the system, workloads and callers with the admin
// role. It waits for the projection to catch up with the log first.
func (a *API) CollectionIDs(ctx context.Context, p Principal, parent string) ([]string, error) {
	if parent != "" {
		if err := checkDocPath(parent); err != nil {
			return nil, err
		}
	}
	if !mayListCollections(p) {
		return nil, fmt.Errorf("%w: only operators, workloads and admins may list collections", ErrDenied)
	}
	// Strong, as Firestore lists: parent's subtree lives in its shard.
	if err := a.WaitStrong(ctx, parent); err != nil {
		return nil, err
	}
	return a.Store.CollectionIDs(ctx, parent)
}

func mayListCollections(p Principal) bool {
	if p.Shared != nil {
		return false
	}
	switch p.AuthType {
	case event.AuthOperator, event.AuthSystem, event.AuthWorkload:
		return true
	}
	return slices.Contains(p.Roles, "admin")
}

// serveCollections is GET /v1/collections?parent={document path}.
func (a *API) serveCollections(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	ids, err := a.CollectionIDs(r.Context(), p, r.URL.Query().Get("parent"))
	if err != nil {
		fail(w, err)
		return
	}
	if ids == nil {
		ids = []string{}
	}
	reply(w, http.StatusOK, map[string]any{"collectionIds": ids})
}

// maxMissing is the most ids that one GET /v1/missing answers with.
const maxMissing = 1000

// Missing lists the ids directly in collection that have no document but a
// document somewhere below them, in byte order. Whoever walks a database
// through its documents doesn't come by these, nor by what is below them.
// It returns at most limit ids that come behind after, and whether there are
// more. Like CollectionIDs it is a strong read for privileged callers.
func (a *API) Missing(ctx context.Context, p Principal, collection, after string, limit int) ([]string, bool, error) {
	// A collection's path is one that a document's id can follow.
	if err := checkDocPath(collection + "/x"); err != nil || collection[0] == '/' {
		return nil, false, fmt.Errorf("%w: %q is not a collection path", ErrBadInput, collection)
	}
	if after != "" {
		if err := checkDocPath("c/" + after); err != nil {
			return nil, false, fmt.Errorf("%w: after: %q is not a document id", ErrBadInput, after)
		}
	}
	if limit < 1 || limit > maxMissing {
		return nil, false, fmt.Errorf("%w: limit must be 1 to %d", ErrBadInput, maxMissing)
	}
	if !mayListCollections(p) {
		return nil, false, fmt.Errorf("%w: only operators, workloads and admins may list missing documents", ErrDenied)
	}
	// A top-level collection's documents can be in every shard.
	doc := ""
	if i := strings.LastIndexByte(collection, '/'); i >= 0 {
		doc = collection[:i]
	}
	if err := a.WaitStrong(ctx, doc); err != nil {
		return nil, false, err
	}
	return a.Store.Missing(ctx, collection, after, limit)
}

// serveMissing is GET /v1/missing?collection={path}&after={id}&limit={n}.
func (a *API) serveMissing(w http.ResponseWriter, r *http.Request) {
	p, err := a.principal(r)
	if err != nil {
		fail(w, err)
		return
	}
	q, limit := r.URL.Query(), maxMissing
	if s := q.Get("limit"); s != "" {
		if limit, err = strconv.Atoi(s); err != nil {
			fail(w, fmt.Errorf("%w: limit must be 1 to %d", ErrBadInput, maxMissing))
			return
		}
	}
	ids, more, err := a.Missing(r.Context(), p, q.Get("collection"), q.Get("after"), limit)
	if err != nil {
		fail(w, err)
		return
	}
	if ids == nil {
		ids = []string{}
	}
	reply(w, http.StatusOK, map[string]any{"documentIds": ids, "more": more})
}
