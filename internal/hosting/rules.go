package hosting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Config is a site's routing, in the shape of the hosting section of
// Firebase's firebase.json. It is part of the release, so a change to it is
// a new release and rolls back with the files.
type Config struct {
	Redirects []Redirect   `json:"redirects,omitempty"`
	Rewrites  []Rewrite    `json:"rewrites,omitempty"`
	Headers   []HeaderRule `json:"headers,omitempty"`
	// TrailingSlash says at which address each page is: at the one with a
	// slash at its end, or at the one without. The other one leads there. Nil
	// leaves every address as it is.
	TrailingSlash *bool `json:"trailingSlash,omitempty"`
	// FirebaseConfig is what a site loads from /__/firebase/init.json and
	// /__/firebase/init.js, for everybody to read. It can be empty, and is nil
	// if there is none.
	FirebaseConfig map[string]string `json:"firebaseConfig,omitzero"`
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
	// Config would take null for a setting that isn't there.
	var given struct {
		TrailingSlash  json.RawMessage `json:"trailingSlash"`
		FirebaseConfig json.RawMessage `json:"firebaseConfig"`
	}
	if json.NewDecoder(bytes.NewReader(raw)).Decode(&given) == nil && !slices.Contains([]string{"", "true", "false"}, string(given.TrailingSlash)) {
		return nil, fmt.Errorf("%w: site config: trailingSlash must be true or false", ErrInvalid)
	}
	var settings map[string]string
	if len(given.FirebaseConfig) > 0 {
		var err error
		if settings, err = parseSettings(given.FirebaseConfig); err != nil {
			return nil, err
		}
	}
	raw, err := plainFunctions(raw)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: site config: %w", ErrInvalid, err)
	}
	c.FirebaseConfig = settings
	for i, r := range c.Rewrites {
		// What is no name stays as it is, so that the refusal says what the file has.
		if name := functionName(r.Function); ValidName("function", name) == nil {
			c.Rewrites[i].Function = name
		}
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
		case "redirects", "rewrites", "headers", "trailingSlash", "firebaseConfig":
		case "public", "ignore", "site", "target", "predeploy", "postdeploy", "cleanUrls":
			delete(m, k)
		}
	}
	out, _ := json.Marshal(m)
	return out
}

// plainFunctions turns a rewrite's {"functionId": "api"} into "api". Firebase writes a
// function of its second generation that way. Its region and pinTag mean nothing here.
func plainFunctions(raw []byte) ([]byte, error) {
	var config map[string]json.RawMessage
	var rewrites []map[string]json.RawMessage
	if json.Unmarshal(raw, &config) != nil || json.Unmarshal(config["rewrites"], &rewrites) != nil {
		return raw, nil // for ParseConfig to refuse
	}
	changed := false
	for i, r := range rewrites {
		if f := bytes.TrimSpace(r["function"]); len(f) == 0 || f[0] != '{' {
			continue
		}
		var fn struct {
			ID     string          `json:"functionId"`
			Region json.RawMessage `json:"region"`
			PinTag json.RawMessage `json:"pinTag"`
		}
		dec := json.NewDecoder(bytes.NewReader(r["function"]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&fn); err != nil {
			return nil, fmt.Errorf("%w: rewrites[%d]: function: %w", ErrInvalid, i, err)
		}
		if fn.ID == "" {
			return nil, fmt.Errorf("%w: rewrites[%d]: function: functionId is required", ErrInvalid, i)
		}
		r["function"], _ = json.Marshal(fn.ID)
		changed = true
	}
	if !changed {
		return raw, nil
	}
	config["rewrites"], _ = json.Marshal(rewrites)
	return json.Marshal(config)
}

var (
	wordStart  = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	wordsEnd   = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	betweenFns = regexp.MustCompile(`[-._$]+`)
)

// functionName is the name of the Function resource for a function that Firebase calls
// name: placeOrder is place-order, since a resource can't have capitals. functionName of
// the bridge kit (migrate/firebase-bridge/src/codebase.ts) gives the resource its name, so
// the two have to agree: both are tested with testdata/function-names.json.
func functionName(name string) string {
	if ValidName("function", name) == nil {
		return name
	}
	name = wordStart.ReplaceAllString(name, "$1-$2")
	name = wordsEnd.ReplaceAllString(name, "$1-$2")
	return strings.ToLower(strings.Trim(betweenFns.ReplaceAllString(name, "-"), "-"))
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

// redirect returns the location and status for a request to the path p, if a
// redirect matches. The first matching rule wins. With trailingSlash one that
// leads back to p counts for nothing: a rule matches p with and without a
// slash, so it would lead in a circle.
func (c *compiled) redirect(req *http.Request, p string) (string, int, bool) {
	for _, r := range c.redirects {
		if m := r.re.FindStringSubmatch(p); m != nil {
			rd := c.cfg.Redirects[r.i]
			to := expand(r.re, m, rd.Destination)
			if c.cfg.TrailingSlash != nil && leadsBack(req, p, to) {
				continue
			}
			t := rd.Type
			if t == 0 {
				t = http.StatusMovedPermanently
			}
			return to, t, true
		}
	}
	return "", 0, false
}

// leadsBack says if a redirect to the location to brings a request for the
// path p back to p, with or without a slash at the end. What follows a ? or a
// # makes no difference, since rules match only paths.
func leadsBack(r *http.Request, p, to string) bool {
	if strings.TrimSuffix(to, "/") == strings.TrimSuffix(p, "/") {
		return true // also where a name has a ? or a %, which makes it another address or none
	}
	u, err := url.Parse(to)
	if err != nil {
		return false
	}
	at := u.Path
	switch {
	case u.Host != "":
		if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" || bareHost(u.Host) != bareHost(r.Host) {
			return false
		}
	case u.Scheme != "":
		return false
	case !strings.HasPrefix(to, "/"):
		dir, _ := path.Split(r.URL.Path) // as http.Redirect does it
		at = dir + at
	}
	return path.Clean("/"+at) == p
}

// bareHost is a host as it is compared: in lower case, without the port that
// goes without saying.
func bareHost(host string) string {
	host = strings.ToLower(host)
	host = strings.TrimSuffix(strings.TrimSuffix(host, ":80"), ":443")
	return strings.TrimSuffix(host, ".")
}

// slash says if a page's address ends with a slash, for a request to which
// trailingSlash applies. It does to GET and HEAD, but not of the home page.
func (c *compiled) slash(r *http.Request) (with, applies bool) {
	if c.cfg == nil || c.cfg.TrailingSlash == nil || path.Clean("/"+r.URL.Path) == "/" ||
		r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false, false
	}
	return *c.cfg.TrailingSlash, true
}

// files are those that a request may mean, the first one that is there
// first. With trailingSlash a page is found with and without a slash.
func (c *compiled) files(r *http.Request) []string {
	with, applies := c.slash(r)
	if !applies {
		return candidates(r.URL.Path)
	}
	p := path.Clean("/" + r.URL.Path)
	pages := []string{p + ".html", p + "/index.html"}
	if with {
		slices.Reverse(pages)
	}
	if strings.HasSuffix(r.URL.Path, "/") {
		return pages
	}
	return slices.Concat([]string{p}, pages)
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
