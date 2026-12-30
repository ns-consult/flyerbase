package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Ruleset is an imported Storage ruleset the Storage API asks about.
type Ruleset struct {
	Manifest *Manifest
}

// Load reads a ruleset directory made from storage.rules.
func Load(dir string) (*Ruleset, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "paths.json"))
	if err != nil {
		return nil, fmt.Errorf("no ruleset for files in %s: %w", dir, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("no ruleset for files in %s: %w", dir, err)
	}
	if m.Service != "firebase.storage" {
		return nil, fmt.Errorf("%s has no ruleset for files", dir)
	}
	if _, err := rules.LoadDir(dir); err != nil {
		return nil, fmt.Errorf("ruleset for files in %s: %w", dir, err)
	}
	return &Ruleset{Manifest: &m}, nil
}

// Matching returns the ids of allow statements whose whole path fits the file.
// A listing is refused when the file has no rules_version = '2', as on Firebase.
func (r *Ruleset) Matching(bucket, name, method string) []string {
	if r == nil || r.Manifest == nil {
		return nil
	}
	if method == "list" && r.Manifest.RulesVersion != "2" {
		return nil
	}
	file := FilePath(bucket, name)
	var ids []string
	for _, a := range r.Manifest.Allows {
		if Fits(a.Path, file) {
			ids = append(ids, a.ID)
		}
	}
	return ids
}
