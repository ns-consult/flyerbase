package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/bundle"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// importedLookups reads the documents that get() and exists() of imported
// rulesets name. Which entity type is in which collection is in each
// ruleset's paths.json, so a ruleset that looks up another collection
// needs no new flag.
type importedLookups struct {
	from ruledata.Loader

	mu          sync.RWMutex
	collections map[string]string // never changed, only replaced
}

// add learns the types of the ruleset in dir. Those of earlier rulesets
// stay: a release pointer can go back to one of them. A type's name comes
// from its path, so the same name means the same collection.
func (l *importedLookups) add(dir string) error {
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
func (l *importedLookups) Load(ctx context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	from := l.from
	l.mu.RLock()
	from.Collections = l.collections
	l.mu.RUnlock()
	return from.Load(ctx, uid)
}

// fetch verifies a signed bundle and leaves its files in a directory, for
// the services that need an imported ruleset's paths.json and have no
// Sigstore client of their own. The chart runs it as their init container.
func fetch(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	ref := fs.String("bundle", "", "signed OCI ruleset bundle (registry/repo@sha256:...)")
	identity := fs.String("bundle-identity", "", "regular expression the bundle's keyless signing identity must match")
	issuer := fs.String("bundle-issuer", bundle.GitHubIssuer, "OIDC issuer of the bundle's signing certificate")
	dir := fs.String("bundle-dir", "/var/lib/flyerbase/bundles", "writable directory; the ruleset's files go in its live directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ref == "" {
		return errors.New("fetch needs -bundle")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _, err := fetchBundles(ctx, *ref, "", *dir, bundle.Policy{Identity: *identity, Issuer: *issuer})
	return err
}
