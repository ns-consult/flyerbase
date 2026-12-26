package problems

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// maxDependencyNotes is how many changes the dependencies gate's detail
// lists.
const maxDependencyNotes = 10

// packageLists are the lists of a package.json that name packages to
// install, or the versions to install them at.
var packageLists = []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies", "overrides", "resolutions"}

// checkDependency accepts a module or package name, or a prefix of one
// ending in /... .
func checkDependency(d string) error {
	name := strings.TrimSuffix(d, "/...")
	if name == "" || len(d) > 300 || strings.Contains(name, "...") || strings.ContainsFunc(d, func(r rune) bool {
		return r <= ' ' || r == 0x7f
	}) {
		return fmt.Errorf("%q must be a module or package name, or a name/... pattern for everything under one", d)
	}
	return nil
}

// DependencyAllowed reports whether the spec lets a hand-in add the module
// or package name, or change its version.
func (l Loaded) DependencyAllowed(name string) bool {
	for _, d := range l.Spec.AllowDependencies {
		if prefix, ok := strings.CutSuffix(d, "/..."); ok {
			if name == prefix || strings.HasPrefix(name, prefix+"/") {
				return true
			}
		} else if name == d {
			return true
		}
	}
	return false
}

// dependency is one dependency a hand-in adds or changes: the module or
// package it names, and what the change is.
type dependency struct{ name, what string }

// dependencies lists what the hand-in changes in go.mod and package.json
// files: what the spec allows, and what it doesn't. work is the base's
// checkout with the hand-in applied and staged; none of the hand-in's code
// runs.
func (c Checker) dependencies(ctx context.Context, work string, spec Loaded, changes []Change) (allowed, refused []string, err error) {
	for _, ch := range changes {
		kind := path.Base(ch.Path)
		if kind != "go.mod" && kind != "package.json" {
			continue
		}
		var before, after []byte
		if ch.Status != "A" {
			b, err := c.git(ctx, work, nil, "show", "HEAD:"+ch.Path)
			if err != nil {
				return nil, nil, err
			}
			before = b
		}
		if ch.Status != "D" {
			b, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(ch.Path)))
			if err != nil {
				return nil, nil, err
			}
			after = b
		}
		var found []dependency
		var notes []string
		if kind == "go.mod" {
			found, notes = goModChanges(ch.Path, before, after)
		} else {
			found, notes = packageJSONChanges(ch.Path, before, after)
		}
		refused = append(refused, notes...)
		for _, d := range found {
			says := ch.Path + " " + d.what
			if spec.DependencyAllowed(d.name) {
				allowed = append(allowed, says)
			} else {
				refused = append(refused, says+", which the task doesn't allow")
			}
		}
	}
	return allowed, refused, nil
}

// dependencyDetail is the dependencies gate's detail: what it refused, or else
// what it let through.
func dependencyDetail(notes []string) string {
	if len(notes) <= maxDependencyNotes {
		return strings.Join(notes, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(notes[:maxDependencyNotes], "; "), len(notes)-maxDependencyNotes)
}

// goModChanges lists the requirements, replacements and exclusions a
// change to a go.mod adds or changes. A go.mod that no longer parses, and
// a directory it newly ignores, which package patterns such as ./... then
// skip, are notes the gate refuses whatever the spec allows. A deleted
// go.mod adds nothing.
func goModChanges(file string, before, after []byte) ([]dependency, []string) {
	if after == nil {
		return nil, nil
	}
	newer, err := modfile.Parse(file, after, nil)
	if err != nil {
		return nil, []string{fmt.Sprintf("%s doesn't parse: %v", file, err)}
	}
	required, replaced, excluded, ignored := map[string]string{}, map[string]string{}, map[string]bool{}, map[string]bool{}
	if before != nil {
		// A base go.mod that doesn't parse counts as empty: everything
		// the new one names is new.
		if older, err := modfile.Parse(file, before, nil); err == nil {
			for _, r := range older.Require {
				required[r.Mod.Path] = r.Mod.Version
			}
			for _, r := range older.Replace {
				replaced[r.Old.String()] = r.New.String()
			}
			for _, x := range older.Exclude {
				excluded[x.Mod.String()] = true
			}
			for _, i := range older.Ignore {
				ignored[i.Path] = true
			}
		}
	}
	var out []dependency
	for _, r := range newer.Require {
		p, v := r.Mod.Path, r.Mod.Version
		switch was, ok := required[p]; {
		case !ok:
			out = append(out, dependency{p, fmt.Sprintf("adds %s %s", p, v)})
		case was != v:
			out = append(out, dependency{p, fmt.Sprintf("changes %s from %s to %s", p, was, v)})
		}
	}
	for _, r := range newer.Replace {
		if was, ok := replaced[r.Old.String()]; !ok || was != r.New.String() {
			out = append(out, dependency{r.Old.Path, fmt.Sprintf("replaces %s with %s", r.Old, r.New)})
		}
	}
	for _, x := range newer.Exclude {
		if !excluded[x.Mod.String()] {
			out = append(out, dependency{x.Mod.Path, fmt.Sprintf("excludes %s", x.Mod)})
		}
	}
	var notes []string
	for _, i := range newer.Ignore {
		if !ignored[i.Path] {
			notes = append(notes, fmt.Sprintf("%s ignores %s, so package patterns such as ./... would skip its tests", file, i.Path))
		}
	}
	return out, notes
}

// packageJSONChanges lists the packages a change to a package.json adds to
// its dependency lists, or changes the version of. A package.json that no
// longer parses is a note the gate refuses.
func packageJSONChanges(file string, before, after []byte) ([]dependency, []string) {
	if after == nil {
		return nil, nil
	}
	newer, err := readPackageLists(after)
	if err != nil {
		return nil, []string{fmt.Sprintf("%s doesn't parse: %v", file, err)}
	}
	older, err := readPackageLists(before)
	if err != nil {
		older = nil // a base that doesn't parse lists nothing
	}
	var out []dependency
	for _, list := range packageLists {
		for _, name := range slices.Sorted(maps.Keys(newer[list])) {
			v := newer[list][name]
			switch was, ok := older[list][name]; {
			case !ok:
				out = append(out, dependency{name, fmt.Sprintf("adds %s %s to %s", name, v, list)})
			case was != v:
				out = append(out, dependency{name, fmt.Sprintf("changes %s in %s from %s to %s", name, list, was, v)})
			}
		}
	}
	return out, nil
}

// readPackageLists reads a package.json's dependency lists: for each list,
// each package's name and the version it asks for.
func readPackageLists(b []byte) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	if b == nil {
		return out, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	for _, list := range packageLists {
		raw, ok := doc[list]
		if !ok {
			continue
		}
		var deps map[string]json.RawMessage
		if err := json.Unmarshal(raw, &deps); err != nil {
			return nil, fmt.Errorf("%s: %w", list, err)
		}
		m := make(map[string]string, len(deps))
		for name, v := range deps {
			m[name] = jsonText(v)
		}
		out[list] = m
	}
	return out, nil
}

// jsonText is a JSON string's text, or any other value as compact JSON.
func jsonText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}
