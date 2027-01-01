package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
)

// checkStorageFlags says what the other flags can't be with -storage-rules, before
// anything is read or fetched.
func checkStorageFlags(dir, storageDir, candDir, liveBundle, candBundle string) error {
	switch {
	case liveBundle != "" || candBundle != "":
		return errors.New("-storage-rules can't be used with -rules-bundle or -candidate-bundle yet: mount both rulesets as directories")
	case candDir != "":
		return errors.New("-storage-rules can't be used with -candidate-rules yet")
	case sameDir(dir, storageDir):
		return fmt.Errorf("-storage-rules %s is the same directory as -rules: the rules for files need a directory of their own", storageDir)
	}
	return nil
}

// sameDir says whether a and b name the same directory.
func sameDir(a, b string) bool {
	if absA, err := filepath.Abs(a); err == nil {
		if absB, err := filepath.Abs(b); err == nil && absA == absB {
			return true
		}
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// forFiles says whether manifest is the paths.json of rules for files.
func forFiles(manifest []byte) bool {
	var m firestore.Manifest
	return manifest != nil && json.Unmarshal(manifest, &m) == nil && m.Service == firestore.StorageService
}

// loadStorage reads the ruleset of -storage-rules: one that `flyerbase rules import`
// made of a storage.rules file, and no other. Once it is, lookups learn the
// documents that its conditions look up, before the engine can enforce it.
func loadStorage(dir string, lookups *ruledata.Imported) (*rules.RuleSet, error) {
	switch fi, err := os.Stat(dir); {
	case err != nil:
		return nil, err
	case !fi.IsDir():
		return nil, fmt.Errorf("%s isn't a directory", dir)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	if rs.Manifest == nil {
		return nil, fmt.Errorf("%s has no %s: it takes a directory that `flyerbase rules import` made of a storage.rules file", dir, firestore.ManifestFile)
	}
	if !forFiles(rs.Manifest) {
		return nil, fmt.Errorf("the ruleset in %s isn't one for files: it takes a directory that `flyerbase rules import` made of a storage.rules file", dir)
	}
	// Whatever the Storage API and the lookups need of paths.json has to be there.
	if _, err := storagerules.FromManifest(rs.Manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	// The Storage API asks about a StorageObject. Policies of another import beside
	// this paths.json, say while a new one is written, decide nothing about files.
	if _, ok := rs.Schema.Entities[types.EntityType(storageObject)]; !ok {
		return nil, fmt.Errorf("the schema in %s has no entity type %s: it takes a directory that `flyerbase rules import` made of a storage.rules file", dir, storageObject)
	}
	if lookups != nil {
		if err := lookups.Add(dir); err != nil {
			return nil, err
		}
	}
	return rs, nil
}

// storageObject is the type of resource that the Storage API asks about.
const storageObject = "StorageObject"

// reloadFiles is reload for the rules for files. One that can't be loaded is
// reported with the directory it is in, and the live one keeps serving, as do the
// rules for documents whatever happens here.
func (w *watcher) reloadFiles() {
	rs, err := settle(func() (*rules.RuleSet, error) { return loadStorage(w.filesDir, w.filesLookups) }, w.filesLive)
	if err != nil {
		slog.Warn("ruleset for files rejected, keeping the live one", "flag", "-storage-rules", "dir", w.filesDir, "err", err)
		return
	}
	if rs.Revision == w.filesLive {
		return
	}
	w.filesLive = rs.Revision
	old := w.files.Use(rs)
	slog.Info("ruleset for files released", "from", old.Revision, "to", rs.Revision)
}
