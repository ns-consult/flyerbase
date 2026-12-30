package dataapi

import "github.com/ns-consult/flyerbase/internal/query"

// indexes are the composite indexes that are declared now.
func (a *API) indexes() []query.Index {
	if a.IndexesNow != nil {
		return a.IndexesNow()
	}
	return a.Indexes
}
