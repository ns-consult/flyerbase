// Package pagecheck looks at the files of a small web app for mistakes that break it and
// that can be seen without running any of its code: code that no browser can read, a file
// that a page loads and that isn't there, a name that one file imports and the other
// doesn't have any more, as when two agents changed them at once, and a key in a file that
// everybody can read. It also names what a person or another agent should look at first.
//
// The files are named as in an app's folder: app/ is what the browser gets, rules/ says
// who may do what, and functions/ runs on the server.
package pagecheck

import (
	"bytes"
	"cmp"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/evanw/esbuild/pkg/api"
	"golang.org/x/net/html"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// Names of what is checked, as a verdict has them.
const (
	Code  = "code"
	Files = "files"
	Keys  = "keys"
)

// All is every check, in the order in which people are told of them.
var All = []string{Code, Files, Keys}

// Kinds of places to look at first.
const (
	KindRules   = "rules"
	KindForeign = "foreign-code"
)

// maxCode is how large a file of code is read. A larger one is somebody's library.
const maxCode = 2 << 20

// maxFaults is how many mistakes are named, and maxPlaces how many places.
const maxFaults, maxPlaces = 20, 30

// Fault is a mistake that breaks the app, or gives a key away.
type Fault struct {
	Check string `json:"check"`
	Path  string `json:"path"`
	Line  int    `json:"line,omitempty"`
	Text  string `json:"text"`
}

func (f Fault) String() string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", f.Path, f.Line, f.Text)
	}
	return f.Path + ": " + f.Text
}

// Report is what a change brings.
type Report struct {
	// Faults are mistakes that weren't there before the change.
	Faults []Fault `json:"faults,omitempty"`
	// Places are where whoever reviews the change looks first. Nothing needs to be wrong there.
	Places []problems.Place `json:"places,omitempty"`
}

// Changes looks at an app's files and says what is new since before.
func Changes(before, after map[string][]byte) Report {
	was, now := look(before), look(after)
	r := Report{}
	for _, f := range now.faults {
		// Lines move, so a mistake is the same one wherever it is in its file.
		if !slices.ContainsFunc(was.faults, func(o Fault) bool { return o.Path == f.Path && o.Text == f.Text }) && len(r.Faults) < maxFaults {
			r.Faults = append(r.Faults, f)
		}
	}
	r.Places = rulesChanged(before, after)
	for _, p := range now.foreign {
		if !slices.ContainsFunc(was.foreign, func(o problems.Place) bool { return o.Why == p.Why }) {
			r.Places = append(r.Places, p)
		}
	}
	r.Places = r.Places[:min(len(r.Places), maxPlaces)]
	return r
}

// found is all that one version of an app has.
type found struct {
	files   map[string][]byte
	faults  []Fault
	foreign []problems.Place
}

func look(files map[string][]byte) *found {
	f := &found{files: files}
	f.pages()
	f.functions()
	f.keys()
	slices.SortStableFunc(f.faults, func(a, b Fault) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), a.Line-b.Line, strings.Compare(a.Text, b.Text))
	})
	f.faults = slices.Compact(f.faults)
	return f
}

func (f *found) fault(check, at string, line int, format string, args ...any) {
	f.faults = append(f.faults, Fault{check, at, line, fmt.Sprintf(format, args...)})
}

// loadsFrom notes that the app runs code from another site.
func (f *found) loadsFrom(at string, line int, from string) {
	u, err := url.Parse(from)
	if err != nil || u.Host == "" {
		return
	}
	why := "It loads code from " + u.Host + ". That site decides what the code does, for everybody who uses the app"
	if !slices.ContainsFunc(f.foreign, func(p problems.Place) bool { return p.Why == why }) {
		f.foreign = append(f.foreign, problems.Place{Kind: KindForeign, Path: at, Line: line, Why: why})
	}
}

// fromUs says that the service behind the app serves a path itself.
func fromUs(at string) bool { return strings.HasPrefix(at, "sdk/") || at == "config.json" }

// elsewhere says that a URL leads out of the app.
func elsewhere(ref string) bool {
	return strings.HasPrefix(ref, "//") || regexpScheme.MatchString(ref)
}

var regexpScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)

// target is the file that a URL in the file from leads to, without app/.
func target(from, ref string) string {
	u, err := url.Parse(ref)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(u.Path, "/") {
		return strings.TrimPrefix(path.Clean(u.Path), "/")
	}
	return strings.TrimPrefix(path.Join("/", path.Dir(from), u.Path), "/")
}

// script is code that a page starts with: a file, or what stands in the page itself.
type script struct {
	name string
	code []byte // of one in the page
}

// pages checks every page of the app with the code that it loads.
func (f *found) pages() {
	var names []string
	for name := range f.files {
		if strings.HasPrefix(name, "app/") && strings.EqualFold(path.Ext(name), ".html") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if scripts, mapped := f.page(name); len(scripts) > 0 {
			f.read("app/", scripts, mapped)
		}
	}
}

// page reads one page. mapped says that it has an import map, so a name can lead anywhere.
func (f *found) page(name string) (scripts []script, mapped bool) {
	z, line := html.NewTokenizer(bytes.NewReader(f.files[name])), 1
	in := ""
	for {
		t := z.Next()
		at := line
		line += bytes.Count(z.Raw(), []byte("\n"))
		if t == html.ErrorToken {
			return scripts, mapped
		}
		tok := z.Token()
		if t == html.TextToken && in == "module" && strings.TrimSpace(tok.Data) != "" {
			// The code keeps the lines that it has in the page.
			scripts = append(scripts, script{name, []byte(strings.Repeat("\n", at-1) + tok.Data)})
		}
		in = ""
		if t != html.StartTagToken && t != html.SelfClosingTagToken {
			continue
		}
		has := map[string]string{}
		for _, a := range tok.Attr {
			has[a.Key] = strings.TrimSpace(a.Val)
		}
		ref, what := "", ""
		switch tok.Data {
		case "base":
			return nil, false // its addresses start somewhere else
		case "link":
			if slices.Contains(strings.Fields(strings.ToLower(has["rel"])), "stylesheet") {
				ref, what = has["href"], "stylesheet"
			}
		case "script":
			kind := strings.ToLower(has["type"])
			switch kind {
			case "importmap":
				mapped = true
				continue
			case "", "module", "text/javascript", "application/javascript":
			default:
				continue // something else reads it
			}
			if ref, what = has["src"], "script"; ref == "" {
				in = kind
			}
		}
		if ref == "" {
			continue
		}
		if elsewhere(ref) {
			if what == "script" {
				f.loadsFrom(name, at, ref)
			}
			continue
		}
		to := target(strings.TrimPrefix(name, "app/"), ref)
		switch _, there := f.files["app/"+to]; {
		case fromUs(to):
		case !there:
			f.fault(Files, name, at, "it loads the %s %q, and there is no file app/%s", what, ref, to)
		case what == "script":
			scripts = append(scripts, script{name: "app/" + to})
		}
	}
}

// functions checks what runs on the server.
func (f *found) functions() {
	const first = "functions/index.js"
	if _, ok := f.files[first]; ok {
		f.read("functions/", []script{{name: first}}, true)
	}
}

// read has esbuild read the scripts and all that they import, without running any of it
// and without a look at the disk.
func (f *found) read(root string, scripts []script, mapped bool) {
	const space = "here"
	browser := root == "app/"
	start, inPage := strings.Builder{}, map[string][]byte{}
	for i, s := range scripts {
		name := s.name
		if s.code != nil {
			name = fmt.Sprintf("%s#%d", s.name, i)
			inPage[name] = s.code
		}
		fmt.Fprintf(&start, "import %q;\n", name)
	}
	plugin := api.Plugin{Name: "files", Setup: func(b api.PluginBuild) {
		outside := api.OnResolveResult{External: true}
		b.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
			if a.Importer == "" || a.Importer == "<stdin>" {
				return api.OnResolveResult{Path: a.Path, Namespace: space}, nil
			}
			from, _, _ := strings.Cut(a.Importer, "#")
			outside.Path = a.Path
			to := f.resolve(root, strings.TrimPrefix(from, root), a.Path)
			switch {
			case elsewhere(a.Path):
				if browser {
					f.loadsFrom(from, 0, a.Path)
				}
				return outside, nil
			case to == "" && mapped || browser && fromUs(to):
				return outside, nil
			case a.Kind == api.ResolveJSDynamicImport || a.Kind == api.ResolveJSRequireCall && browser:
				return outside, nil // it may well expect that there is none
			case to == "":
				return outside, mistake(fmt.Sprintf("a browser can't load %q by this name: use the address of a file, such as ./%s.js", a.Path, path.Base(a.Path)))
			case f.files[root+to] == nil:
				return outside, mistake(fmt.Sprintf("it imports %q, and there is no file %s", a.Path, root+to))
			case !isCode(to) && path.Ext(to) != ".json":
				return outside, nil
			}
			return api.OnResolveResult{Path: root + to, Namespace: space}, nil
		})
		b.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: space}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
			code, ok := inPage[a.Path]
			if !ok {
				code = f.files[a.Path]
			}
			loader, text := api.LoaderJS, string(code)
			if path.Ext(a.Path) == ".json" {
				loader = api.LoaderJSON
			}
			if len(code) > maxCode {
				// Nobody knows what it exports, and this says just that.
				loader, text = api.LoaderJS, "module.exports = globalThis.x;"
			}
			return api.OnLoadResult{Contents: &text, Loader: loader}, nil
		})
	}}
	o := api.BuildOptions{Stdin: &api.StdinOptions{Contents: start.String(), Sourcefile: "<stdin>"}, Bundle: true, Format: api.FormatESModule,
		Target: api.ESNext, Platform: api.PlatformNeutral, LogLevel: api.LogLevelSilent, LogLimit: 50, TsconfigRaw: "{}", Plugins: []api.Plugin{plugin}}
	for _, m := range api.Build(o).Errors {
		if strings.Contains(m.Text, `"esm" output format`) {
			continue // old code that a browser takes, and only this way to read it doesn't
		}
		at, line := scripts[0].name, 0
		if m.Location != nil {
			at, _, _ = strings.Cut(strings.TrimPrefix(m.Location.File, space+":"), "#")
			line = m.Location.Line
		}
		if why, ok := m.Detail.(mistake); ok {
			f.fault(Files, at, line, "%s", string(why))
			continue
		}
		f.fault(Code, at, line, "%s", strings.ReplaceAll(m.Text, space+":", ""))
	}
}

// mistake is an import that leads nowhere.
type mistake string

func (m mistake) Error() string { return string(m) }

func isCode(name string) bool {
	return slices.Contains([]string{".js", ".mjs", ".cjs"}, path.Ext(name))
}

// resolve is the file below root that an import in the file from means, or "" for a name
// that isn't an address. A browser takes an address as it is, and Node tries a few endings.
func (f *found) resolve(root, from, ref string) string {
	if !strings.HasPrefix(ref, "./") && !strings.HasPrefix(ref, "../") && ref != "." && ref != ".." && !strings.HasPrefix(ref, "/") {
		return ""
	}
	to := target(from, ref)
	if root == "app/" {
		return to
	}
	for _, end := range []string{"", ".js", ".json", "/index.js"} {
		if f.files[root+to+end] != nil {
			return strings.TrimPrefix(to+end, "/")
		}
	}
	return to
}

// keyKinds are keys that only their owner may have, by how they begin. Those that belong
// in a page, such as Google's for maps, aren't among them.
var keyKinds = []struct {
	of string
	is *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----\s*[A-Za-z0-9+/=]{20}`)},
	{"a key of Anthropic's", regexp.MustCompile(`\bsk-ant-[\w-]{20,}`)},
	{"a key of OpenAI's", regexp.MustCompile(`\bsk-(proj|svcacct|admin)-[\w-]{20,}`)},
	{"a secret key of Stripe's", regexp.MustCompile(`\b[sr]k_live_[0-9a-zA-Z]{16,}`)},
	{"a key of Amazon's", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"a token of GitHub's", regexp.MustCompile(`\b(gh[pousr]_[0-9A-Za-z]{36,}|github_pat_\w{40,})`)},
	{"a token of Slack's", regexp.MustCompile(`\bxox[abprs]-[0-9A-Za-z-]{20,}`)},
	{"a key of SendGrid's", regexp.MustCompile(`\bSG\.[\w-]{22}\.[\w-]{43}`)},
	{"this app's own key for tools", regexp.MustCompile(`\bfbk_\w{20,}`)},
}

// keys looks for keys in every file. What it says never holds one.
func (f *found) keys() {
	for name, b := range f.files {
		for _, k := range keyKinds {
			for _, at := range k.is.FindAllIndex(b, 5) {
				if !bytes.Contains(b[at[0]:at[1]], []byte("EXAMPLE")) {
					f.fault(Keys, name, 1+bytes.Count(b[:at[0]], []byte("\n")), "this looks like %s. Whoever gets the file could use it", k.of)
				}
			}
		}
	}
}

// rule is a policy of an app, with where it stands.
type rule struct {
	path string
	line int
	id   string
	ast  *ast.Policy
}

// rulesOf are an app's policies by their text, however it is laid out.
func rulesOf(files map[string][]byte) map[string]rule {
	out := map[string]rule{}
	for name, b := range files {
		if !strings.HasPrefix(name, "rules/") || path.Ext(name) != ".cedar" {
			continue
		}
		list, err := cedar.NewPolicyListFromBytes(name, b)
		if err != nil {
			continue // whoever puts the rules in force says so
		}
		for _, p := range list {
			out[name+"\x00"+string(p.MarshalCedar())] = rule{name, p.Position().Line, string(p.Annotations()["id"]), (*ast.Policy)(p.AST())}
		}
	}
	return out
}

// guests says that a rule can let in people who haven't signed in.
func (r rule) guests() bool {
	if r.ast.Effect != ast.EffectPermit {
		return false
	}
	switch s := r.ast.Principal.(type) {
	case ast.ScopeTypeAll:
		return true
	case ast.ScopeTypeIs:
		return s.Type == "Guest"
	}
	return false
}

func rulesChanged(before, after map[string][]byte) []problems.Place {
	was, now := rulesOf(before), rulesOf(after)
	var out []problems.Place
	named := func(r rule) string {
		if r.id == "" {
			return ""
		}
		return fmt.Sprintf(" (%s)", r.id)
	}
	kept := map[string]bool{} // the ids that still have a rule
	for key, r := range now {
		kept[r.id] = true
		if _, ok := was[key]; ok {
			continue
		}
		why := "It changes who may do what, with a rule that is new or different" + named(r)
		if r.guests() {
			why += ". The rule can count for people who aren't signed in"
		}
		out = append(out, problems.Place{Kind: KindRules, Path: r.path, Line: r.line, Why: why})
	}
	for key, r := range was {
		if _, ok := now[key]; !ok && (r.id == "" || !kept[r.id]) {
			out = append(out, problems.Place{Kind: KindRules, Path: r.path, Why: "It changes who may do what: a rule is gone" + named(r)})
		}
	}
	slices.SortFunc(out, func(a, b problems.Place) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), a.Line-b.Line, strings.Compare(a.Why, b.Why))
	})
	return out
}
