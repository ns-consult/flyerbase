package ruledata

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Imported reads the documents that get() and exists() of imported
// rulesets name. Which entity type is in which collection is in each
// ruleset's paths.json, so a ruleset that looks up another collection
// needs no new flag.
type Imported struct {
	From Loader // its Collections aren't used

	mu          sync.RWMutex
	collections map[string]string // never changed, only replaced
}

// Add learns the types of the ruleset in dir. Those of earlier rulesets
// stay: a release pointer can go back to one of them. A type's name comes
// from its path, so the same name means the same collection.
func (l *Imported) Add(dir string) error {
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		return fmt.Errorf("the ruleset in %s has no usable %s: %w", dir, firestore.ManifestFile, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := maps.Clone(l.collections)
	if next == nil {
		next = map[string]string{}
	}
	for _, kv := range strings.Split(m.EntitiesFlag(), ",") {
		if typ, coll, ok := strings.Cut(kv, "="); ok {
			next[typ] = coll
		}
	}
	l.collections = next
	return nil
}

// Load implements rules.Loader.
func (l *Imported) Load(ctx context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	from := l.From
	l.mu.RLock()
	from.Collections = l.collections
	l.mu.RUnlock()
	return from.Load(ctx, uid)
}
