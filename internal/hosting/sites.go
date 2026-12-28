package hosting

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ForSite returns a config with only the site of this name. A Firebase
// project with several sites has a list of them as the hosting section of its
// firebase.json, each with a site, a target or both, and either one is a name
// for it. ParseConfig and ParseIgnore read what comes back, and nothing looks
// at the other sites.
//
// Any other config is for one site, whatever its name, and comes back as it
// is.
func ForSite(raw []byte, name string) ([]byte, error) {
	sites, ok := sitesOf(raw)
	if !ok {
		return raw, nil
	}
	var found []json.RawMessage
	for _, site := range sites {
		if slices.Contains(siteNames(site), name) {
			found = append(found, site)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w: site config: no site is called %q: %s", ErrInvalid, name, whichSites(sites))
	case 1:
		return oneSite(found[0])
	}
	return nil, fmt.Errorf("%w: site config: more than one site is called %q, by its site or its target", ErrInvalid, name)
}

// onlySite is ForSite without a name, for a list that has just one site.
func onlySite(raw []byte) ([]byte, error) {
	sites, ok := sitesOf(raw)
	switch {
	case !ok:
		return raw, nil
	case len(sites) == 1:
		return oneSite(sites[0])
	}
	return nil, fmt.Errorf("%w: site config: say which site with -site: %s", ErrInvalid, whichSites(sites))
}

// sitesOf is the list of sites in a firebase.json, if it has one. A file that
// is broken has none, and ParseConfig says what is wrong with it.
func sitesOf(raw []byte) (sites []json.RawMessage, ok bool) {
	var file struct {
		Hosting json.RawMessage `json:"hosting"`
	}
	if json.Unmarshal(raw, &file) != nil || len(file.Hosting) == 0 || file.Hosting[0] != '[' {
		return nil, false
	}
	return sites, json.Unmarshal(file.Hosting, &sites) == nil
}

func oneSite(site json.RawMessage) ([]byte, error) {
	return json.Marshal(map[string]json.RawMessage{"hosting": site})
}

// siteNames are the names of one site in the list. One that can't be read has
// none: it matters only to whoever asks for it.
func siteNames(raw json.RawMessage) (names []string) {
	var site map[string]json.RawMessage
	if json.Unmarshal(raw, &site) != nil {
		return nil
	}
	for _, key := range []string{"site", "target"} {
		var s string
		if json.Unmarshal(site[key], &s) == nil && s != "" && !slices.Contains(names, s) {
			names = append(names, s)
		}
	}
	return names
}

// whichSites says what names there are.
func whichSites(sites []json.RawMessage) string {
	var names []string
	for _, site := range sites {
		for _, s := range siteNames(site) {
			if q := strconv.Quote(s); !slices.Contains(names, q) {
				names = append(names, q)
			}
		}
	}
	switch {
	case len(sites) == 0:
		return "its list of sites is empty"
	case len(names) == 0:
		return "none in its list has a name"
	}
	return "it has " + strings.Join(names, ", ")
}
