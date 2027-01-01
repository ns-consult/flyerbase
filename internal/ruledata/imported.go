package ruledata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
)

// Imported reads the documents that get() and exists() of imported
// rulesets name. Which entity type is in which collection is in each
// ruleset's paths.json, so a ruleset that looks up another collection
// needs no new flag.
type Imported struct {
	From Loader // its Collections aren't used

	mu          sync.RWMutex
	collections map[string]string // never changed, only replaced
	// matchers are those of rulesets for files, by their manifests' ids.
	matchers map[string]*storagerules.Matcher
	// warned is set once a missing stream has been logged.
	warned atomic.Bool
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

// Resolve implements rules.Resolver: it works out the conditions of a ruleset for files
// that look up documents, with the documents as they were committed last.
func (l *Imported) Resolve(ctx context.Context, manifest []byte, lookup json.RawMessage) ([]string, error) {
	m, err := l.matcher(manifest)
	if err != nil {
		return nil, err
	}
	r, err := storagerules.ReadLookup(lookup)
	if err != nil {
		return nil, fmt.Errorf("%w: lookup: %w", rules.ErrBadInput, err)
	}
	return m.Resolve(ctx, r, l.document)
}

// document reads a document for Resolve. Where the log has no stream for the database,
// the error is storagerules.ErrNoLog: the rules then decide without the document, and
// never let somebody in because of it, not even with !firestore.exists().
func (l *Imported) document(ctx context.Context, path string) (map[string]any, map[string]string, bool, error) {
	data, typs, found, err := l.From.Document(ctx, path)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		if l.warned.CompareAndSwap(false, true) {
			slog.WarnContext(ctx, "the commit log has no stream for this database: Storage rules that look up documents say no until it has one; check -project, -env and -database", "error", err)
		}
		return nil, nil, false, fmt.Errorf("%w: %w", storagerules.ErrNoLog, err)
	}
	return data, typs, found, err
}

// maxMatchers is how many rulesets' matchers are kept: the live one, a candidate and a
// few that a release pointer can go back to.
const maxMatchers = 8

func (l *Imported) matcher(manifest []byte) (*storagerules.Matcher, error) {
	id := rules.ManifestID(manifest)
	l.mu.RLock()
	m := l.matchers[id]
	l.mu.RUnlock()
	if m != nil {
		return m, nil
	}
	m, err := storagerules.FromManifest(manifest)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.matchers == nil || len(l.matchers) >= maxMatchers {
		l.matchers = map[string]*storagerules.Matcher{}
	}
	l.matchers[id] = m
	return m, nil
}
