package dataapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"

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
