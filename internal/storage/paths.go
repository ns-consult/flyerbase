package storage

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Path names the parts of a file's path, as `match` does in Firebase's Storage rules.
type Path []pathPart

type pathPart struct {
	text string // what stands there, or the part's name
	name bool
	rest bool // {name=**}: all that is left
}

var pathName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParsePaths reads a comma-separated list such as /tenants/{tenantId}/{rest=**}.
func ParsePaths(list string) ([]Path, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var paths []Path
	for one := range strings.SplitSeq(list, ",") {
		p, err := parsePath(strings.TrimSpace(one))
		if err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

func parsePath(text string) (Path, error) {
	left, ok := strings.CutPrefix(text, "/")
	if !ok || left == "" {
		return nil, fmt.Errorf("path %q: it has to begin with a slash and name something", text)
	}
	segs := strings.Split(left, "/")
	var p Path
	var names []string
	for i, s := range segs {
		if s == "" {
			return nil, fmt.Errorf("path %q has an empty part", text)
		}
		if !strings.ContainsAny(s, "{}") && s != "**" {
			p = append(p, pathPart{text: s})
			continue
		}
		name, open := strings.CutPrefix(s, "{")
		name, closed := strings.CutSuffix(name, "}")
		name, rest := strings.CutSuffix(name, "=**")
		if !open || !closed || !pathName.MatchString(name) {
			return nil, fmt.Errorf("path %q: %q is neither a fixed word, {name} nor {name=**}", text, s)
		}
		if rest && i != len(segs)-1 {
			return nil, fmt.Errorf("path %q: %s can only be the last part", text, s)
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("path %q has the name %s twice", text, name)
		}
		names = append(names, name)
		p = append(p, pathPart{text: name, name: true, rest: rest})
	}
	return p, nil
}

// fit returns the parts of segs that p names, if p fits all of them.
func (p Path) fit(segs []string) (map[string]string, bool) {
	named := map[string]string{}
	for i, part := range p {
		if part.rest {
			named[part.text] = strings.Join(segs[i:], "/")
			return named, true
		}
		if i >= len(segs) || (!part.name && part.text != segs[i]) {
			return nil, false
		}
		if part.name {
			named[part.text] = segs[i]
		}
	}
	return named, len(segs) == len(p)
}

// pathParams names the parts of a file's path by all paths that fit. A name
// that would have two values is left out.
func pathParams(paths []Path, file string) map[string]any {
	params := map[string]any{}
	twice := map[string]bool{}
	segs := strings.Split(file, "/")
	for _, p := range paths {
		named, ok := p.fit(segs)
		if !ok {
			continue
		}
		for name, value := range named {
			if had, ok := params[name]; ok && had != value {
				twice[name] = true
			}
			params[name] = value
		}
	}
	for name := range twice {
		delete(params, name)
	}
	return params
}
