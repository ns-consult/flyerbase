package hosting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Config is a site's routing, in the shape of the hosting section of
// Firebase's firebase.json. It is part of the release, so a change to it is
// a new release and rolls back with the files.
type Config struct {
	Redirects []Redirect   `json:"redirects,omitempty"`
	Rewrites  []Rewrite    `json:"rewrites,omitempty"`
	Headers   []HeaderRule `json:"headers,omitempty"`
}

// Pattern selects request paths: a glob in Source or an RE2 Regex.
//
// Globs: ** matches any number of path segments, * and ? match within a
// segment, {a,b} and @(a|b) match either, and a :name or :name* segment captures
// one segment or the rest of the path for a redirect's destination.
type Pattern struct {
	Source string `json:"source,omitempty"`
	Regex  string `json:"regex,omitempty"`
}

// Redirect answers matching paths with a redirect.
type Redirect struct {
	Pattern
	// Destination may use :name for values captured by the pattern.
	Destination string `json:"destination"`
	// Type is 301 (the default) or 302.
	Type int `json:"type,omitempty"`
}

// Rewrite serves another file, or a Function, for matching paths.
type Rewrite struct {
	Pattern
	// Destination is a path in the release, such as /index.html.
	Destination string `json:"destination,omitempty"`
	// Function is the name of a Function in the env; the request goes to
	// it, with any method.
	Function string `json:"function,omitempty"`
}

// HeaderRule adds headers to static responses for matching paths.
type HeaderRule struct {
	Pattern
	Headers []Header `json:"headers"`
}

// Header is one response header.
type Header struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// MaxRules bounds each of redirects, rewrites and headers.
const MaxRules = 1000

// ParseConfig reads and checks a site config. It takes either the config
// itself or a firebase.json with a hosting section.
func ParseConfig(raw []byte) (*Config, error) {
	var wrapper struct {
		Hosting json.RawMessage `json:"hosting"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && len(wrapper.Hosting) > 0 {
		raw = stripFirebaseOnly(wrapper.Hosting)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: site config: %w", ErrInvalid, err)
	}
	if _, err := c.compile(); err != nil {
		return nil, err
	}
	return &c, nil
}

// stripFirebaseOnly drops firebase.json hosting keys that describe the
// deploy rather than routing (public, ignore, site, ...), so a project's
// existing firebase.json can be used as is. ParseIgnore reads the ignore list.
func stripFirebaseOnly(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	for k := range m {
		switch k {
		case "redirects", "rewrites", "headers":
		case "public", "ignore", "site", "target", "predeploy", "postdeploy", "cleanUrls":
			delete(m, k)
		}
	}
	out, _ := json.Marshal(m)
	return out
}

var forbiddenHeaders = map[string]bool{
	"content-length": true, "content-type": true, "transfer-encoding": true, "connection": true,
	"etag": true, "x-flyerbase-release": true,
}

type rule struct {
	re *regexp.Regexp
	i  int
}

type compiled struct {
	cfg       *Config
	redirects []rule
	rewrites  []rule
	headers   []rule
}

func (c *Config) compile() (*compiled, error) {
	out := &compiled{cfg: c}
	if c == nil {
		return out, nil
	}
	for _, n := range []int{len(c.Redirects), len(c.Rewrites), len(c.Headers)} {
		if n > MaxRules {
			return nil, fmt.Errorf("%w: more than %d rules", ErrInvalid, MaxRules)
		}
	}
	for i, r := range c.Redirects {
		re, err := r.compile()
		if err != nil {
			return nil, fmt.Errorf("redirects[%d]: %w", i, err)
		}
		if r.Destination == "" {
			return nil, fmt.Errorf("%w: redirects[%d]: destination is required", ErrInvalid, i)
		}
		if r.Type != 0 && r.Type != http.StatusMovedPermanently && r.Type != http.StatusFound {
			return nil, fmt.Errorf("%w: redirects[%d]: type must be 301 or 302", ErrInvalid, i)
		}
		out.redirects = append(out.redirects, rule{re, i})
	}
	for i, r := range c.Rewrites {
		re, err := r.compile()
		if err != nil {
			return nil, fmt.Errorf("rewrites[%d]: %w", i, err)
		}
		switch {
		case (r.Destination == "") == (r.Function == ""):
			return nil, fmt.Errorf("%w: rewrites[%d]: set exactly one of destination or function", ErrInvalid, i)
		case r.Destination != "" && !strings.HasPrefix(r.Destination, "/"):
			return nil, fmt.Errorf("%w: rewrites[%d]: destination must start with /", ErrInvalid, i)
		case r.Function != "":
			if err := ValidName("function", r.Function); err != nil {
				return nil, fmt.Errorf("rewrites[%d]: %w", i, err)
			}
		}
		out.rewrites = append(out.rewrites, rule{re, i})
	}
	for i, h := range c.Headers {
		re, err := h.compile()
		if err != nil {
			return nil, fmt.Errorf("headers[%d]: %w", i, err)
		}
		if len(h.Headers) == 0 {
			return nil, fmt.Errorf("%w: headers[%d]: no headers", ErrInvalid, i)
		}
		for _, kv := range h.Headers {
			k := strings.ToLower(kv.Key)
			if kv.Key == "" || forbiddenHeaders[k] || strings.ContainsAny(kv.Key+kv.Value, "\r\n") {
				return nil, fmt.Errorf("%w: headers[%d]: header %q can't be set", ErrInvalid, i, kv.Key)
			}
		}
		out.headers = append(out.headers, rule{re, i})
	}
	return out, nil
}

func (p Pattern) compile() (*regexp.Regexp, error) {
	switch {
	case (p.Source == "") == (p.Regex == ""):
		return nil, fmt.Errorf("%w: set exactly one of source or regex", ErrInvalid)
	case p.Regex != "":
		re, err := regexp.Compile("^(?:" + p.Regex + ")$")
		if err != nil {
			return nil, fmt.Errorf("%w: regex: %w", ErrInvalid, err)
		}
		return re, nil
	}
	expr, err := globToRegexp(p.Source)
	if err != nil {
		return nil, err
	}
	return regexp.Compile(expr)
}

var captureName = regexp.MustCompile(`^:([A-Za-z_][A-Za-z0-9_]*)(\*?)$`)

// globToRegexp translates a Source glob into an anchored regular
// expression. A leading / is optional in the glob.
func globToRegexp(glob string) (string, error) {
	if !strings.HasPrefix(glob, "/") {
		glob = "/" + glob
	}
	var b strings.Builder
	b.WriteString("^")
	segs := strings.Split(glob[1:], "/")
	for i, seg := range segs {
		if m := captureName.FindStringSubmatch(seg); m != nil {
			if m[2] == "*" {
				fmt.Fprintf(&b, "/(?P<%s>.*)", m[1])
			} else {
				fmt.Fprintf(&b, "/(?P<%s>[^/]+)", m[1])
			}
			continue
		}
		if seg == "**" {
			if i == len(segs)-1 {
				b.WriteString("(?:/.*)?")
			} else {
				b.WriteString("(?:/[^/]+)*")
			}
			continue
		}
		b.WriteString("/")
		inBrace, inExt := false, false
		for j := 0; j < len(seg); j++ {
			switch c := seg[j]; {
			case c == '@' && j+1 < len(seg) && seg[j+1] == '(' && !inBrace && !inExt:
				b.WriteString("(?:")
				inExt = true
				j++
			case c == '|' && inExt:
				b.WriteString("|")
			case c == ')' && inExt:
				b.WriteString(")")
				inExt = false
			case c == '*' && j+1 < len(seg) && seg[j+1] == '*':
				b.WriteString(".*")
				j++
			case c == '*':
				b.WriteString("[^/]*")
			case c == '?':
				b.WriteString("[^/]")
			case c == '{' && !inBrace:
				b.WriteString("(?:")
				inBrace = true
			case c == '}' && inBrace:
				b.WriteString(")")
				inBrace = false
			case c == ',' && inBrace:
				b.WriteString("|")
			default:
				b.WriteString(regexp.QuoteMeta(string(c)))
			}
		}
		if inBrace || inExt {
			return "", fmt.Errorf("%w: source %q: unclosed { or @(", ErrInvalid, glob)
		}
	}
	b.WriteString("/?$")
	return b.String(), nil
}

var destVar = regexp.MustCompile(`:([A-Za-z_][A-Za-z0-9_]*)\*?`)

// expand fills :name in a destination from the pattern's captures.
func expand(re *regexp.Regexp, match []string, dest string) string {
	return destVar.ReplaceAllStringFunc(dest, func(tok string) string {
		name := strings.TrimSuffix(tok[1:], "*")
		if i := re.SubexpIndex(name); i > 0 {
			return match[i]
		}
		return tok
	})
}

// redirect returns the location and status for a path, if a redirect
// matches. The first matching rule wins.
func (c *compiled) redirect(p string) (string, int, bool) {
	for _, r := range c.redirects {
		if m := r.re.FindStringSubmatch(p); m != nil {
			rd := c.cfg.Redirects[r.i]
			t := rd.Type
			if t == 0 {
				t = http.StatusMovedPermanently
			}
			return expand(r.re, m, rd.Destination), t, true
		}
	}
	return "", 0, false
}

// rewrite returns the first rewrite that matches a path.
func (c *compiled) rewrite(p string) (Rewrite, bool) {
	for _, r := range c.rewrites {
		if r.re.MatchString(p) {
			return c.cfg.Rewrites[r.i], true
		}
	}
	return Rewrite{}, false
}

// header adds every matching rule's headers.
func (c *compiled) header(p string, h http.Header) {
	for _, r := range c.headers {
		if r.re.MatchString(p) {
			for _, kv := range c.cfg.Headers[r.i].Headers {
				h.Set(kv.Key, kv.Value)
			}
		}
	}
}
