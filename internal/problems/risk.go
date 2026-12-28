package problems

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

// Risk levels on a lock card.
const (
	RiskHigh = "high"
	RiskLow  = "low"
)

// riskArea is a part of a repository where a wrong change does the most harm.
type riskArea struct {
	// name is what cards and changes call it, and words say what it is about.
	name, words string
	paths       []string
}

func (a riskArea) has(file string) bool {
	return slices.ContainsFunc(a.paths, func(p string) bool { return Match(p, file) })
}

const areaDependencies = "dependencies"

// riskAreas are the areas that a path tells. A spec whose hand-ins may change
// any of them is high risk, and the person who confirms its lock reads its
// tests rather than confirming it with a batch. Whoever approves a release is
// told which changes touch one. What is as risky and has no such path isn't
// among them.
var riskAreas = []riskArea{
	{"auth", "sign-in and secrets", []string{"**/*auth/**", "**/authn/**", "**/authz/**", "**/identity/**", "**/secrets/**", "**/crypto/**", "internal/caller/**"}},
	{"rules", "access rules", []string{"**/rules/**", "**/policies/**", "**/*.cedar", "**/*.cedarschema", "**/*.rego"}},
	{"erasure", "erasure of personal data", []string{"**/erasure/**"}},
	{"billing", "billing and budgets", []string{"**/billing/**", "**/budget/**", "**/budgets/**", "**/modelgw/**"}},
	{"database", "the database's structure", []string{"**/migrations/**", "**/*.sql"}},
	// Here an agent's change could loosen the check of the next one, or what a
	// release may bring.
	{"checks", "how changes are checked and released", []string{"problems/**", "internal/problems/**", "internal/checker/**", "internal/desk/**", "internal/beta/**",
		"cmd/flyerbase-check*/**", "cmd/flyerbase-desk/**", "deploy/checker/**", ".github/**", ".gitlab-ci.yml", ".circleci/**", ".buildkite/**", "**/Jenkinsfile"}},
	{"scripts", "scripts that builds and the CI run", []string{"hack/**", "scripts/**", "**/*.sh", "**/Makefile", "**/*.mk"}},
	{"deploy", "deployment", []string{"deploy/**", "**/charts/**", "**/argocd/**", "**/Dockerfile", "**/*.Dockerfile"}},
	{"infrastructure", "infrastructure", []string{"infra/**", "**/terraform/**", "**/*.tf", "**/*.tfvars"}},
	{areaDependencies, "dependencies", []string{"**/go.mod", "**/go.sum", "**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json", "**/yarn.lock", "**/pnpm-lock.yaml",
		"**/bun.lock", "**/requirements*.txt", "**/pyproject.toml", "**/poetry.lock", "**/uv.lock", "**/Cargo.toml", "**/Cargo.lock"}},
}

// Risk rates what a spec's hand-ins may change.
type Risk struct {
	// Level is high when the allowed paths reach any risky area, and low
	// otherwise.
	Level string `json:"level"`
	// Areas are the risky areas they reach: auth, rules, erasure, billing,
	// database, checks, scripts, deploy, infrastructure and dependencies.
	Areas []string `json:"areas,omitempty"`
	// Reasons say, for each area, which allowed paths reach it and what.
	Reasons []string `json:"reasons,omitempty"`
}

// rateRisk rates allowed paths against the files at the base. A path
// reaches an area when it allows changing a file there, or when a file it
// allows creating would be in it.
func rateRisk(allowed, files []string) Risk {
	r := Risk{Level: RiskLow}
	for _, a := range riskAreas {
		var reach, hit []string
		for _, pat := range allowed {
			var mine []string
			for _, f := range files {
				if Match(pat, f) && a.has(f) {
					mine = append(mine, f)
				}
			}
			if len(mine) == 0 {
				if ex := example(pat); a.has(ex) {
					mine = append(mine, ex)
				}
			}
			if len(mine) > 0 {
				reach = append(reach, pat)
				hit = append(hit, mine...)
			}
		}
		if len(reach) == 0 {
			continue
		}
		r.Level = RiskHigh
		r.Areas = append(r.Areas, a.name)
		r.Reasons = append(r.Reasons, fmt.Sprintf("%s reaches %s: %s", strings.Join(reach, ", "), a.name, someOf(hit, 3)))
	}
	return r
}

// maxTouched is how many files of an area a touch names.
const maxTouched = 20

// Touch is a risky area that a hand-in changes something in, for whoever
// decides whether it goes out: there they look for themselves.
type Touch struct {
	// Area is one of those that a card's risk goes by, and Words say what it is
	// about, to go after "it changes".
	Area  string `json:"area"`
	Words string `json:"words"`
	// Files are what the hand-in changes there, and More how many further ones.
	Files []string `json:"files"`
	More  int      `json:"more,omitempty"`
	// What says for dependencies which it adds or changes, and from what to
	// what. It can be empty: a lock file alone names none.
	What string `json:"what,omitempty"`
}

// Where names the first files, and how many more there are.
func (t Touch) Where() string {
	const most = 3
	n := min(len(t.Files), most)
	where := strings.Join(t.Files[:n], ", ")
	if more := len(t.Files) - n + t.More; more > 0 {
		where += fmt.Sprintf(" and %d more", more)
	}
	return where
}

// Text says where that is, and for dependencies what they change.
func (t Touch) Text() string {
	if t.What == "" {
		return t.Where()
	}
	return t.Where() + ". " + t.What
}

// Touches are the risky areas that the hand-in changes something in, each file in
// the first one that it belongs to. Tests and texts do no harm there: which tests
// may change is for the scope gate to say.
func (v *Verdict) Touches() []Touch {
	in := map[string][]string{}
	for _, ch := range v.Patch.Changed {
		if path.Ext(ch.Path) == ".md" || slices.ContainsFunc(slices.Concat(testPaths, nodeTestPaths), func(p string) bool { return Match(p, ch.Path) }) {
			continue
		}
		if i := slices.IndexFunc(riskAreas, func(a riskArea) bool { return a.has(ch.Path) }); i >= 0 {
			in[riskAreas[i].name] = append(in[riskAreas[i].name], ch.Path)
		}
	}
	var out []Touch
	for _, a := range riskAreas {
		files := in[a.name]
		if len(files) == 0 {
			continue
		}
		n := min(len(files), maxTouched)
		t := Touch{Area: a.name, Words: a.words, Files: files[:n], More: len(files) - n}
		if i := slices.IndexFunc(v.Gates, func(g Gate) bool { return g.Name == GateDependencies && g.Passed }); a.name == areaDependencies && i >= 0 {
			t.What = v.Gates[i].Detail
		}
		out = append(out, t)
	}
	return out
}

// example is a path that pattern matches: a ** segment stands for no
// segment, and each wildcard in a segment for the letter x.
func example(pattern string) string {
	var segs []string
	for _, seg := range strings.Split(pattern, "/") {
		if seg != "**" {
			segs = append(segs, literal(seg))
		}
	}
	return strings.Join(segs, "/")
}

// literal turns a path.Match segment into a name it matches.
func literal(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; c {
		case '\\':
			if i+1 < len(seg) {
				i++
				b.WriteByte(seg[i])
			}
		case '*', '?':
			b.WriteByte('x')
		case '[':
			end := strings.IndexByte(seg[i:], ']')
			if end < 0 {
				return b.String()
			}
			class := seg[i+1 : i+end]
			if class == "" || class[0] == '^' || class[0] == '!' || class[0] == '\\' {
				b.WriteByte('x') // a negated class rarely excludes x
			} else {
				b.WriteByte(class[0])
			}
			i += end
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// someOf lists up to n of items, sorted, and how many more there are.
func someOf(items []string, n int) string {
	items = append([]string(nil), items...)
	sort.Strings(items)
	items = dedupe(items)
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:n], ", "), len(items)-n)
}

func dedupe(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}
