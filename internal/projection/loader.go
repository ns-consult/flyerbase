package projection

import (
	"context"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// RulesLoader lets the rules engine load documents from the projection.
// Collections maps a Cedar entity type to the collection holding it, for
// example "Post" -> "posts". Each document's parent is its Collection entity,
// so `resource in Collection::"posts"` works.
//
// No service uses it any more: the projection can be behind, so rules read
// with ruledata.Loader. It stays only until the roadmap items whose locked
// tests name it are released.
type RulesLoader struct {
	Store       *Store
	Collections map[string]string
}

// Load implements rules.Loader.
func (l RulesLoader) Load(ctx context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.Collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	doc, found, err := l.Store.Get(ctx, coll+"/"+string(uid.ID))
	if err != nil || !found {
		return nil, err
	}
	return &rules.Loaded{
		Attrs:   rules.WithDoubles(doc.Data, doc.Types),
		Types:   doc.Types,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}
