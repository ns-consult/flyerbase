package problems

import (
	"fmt"
	"sort"
	"strings"
)

// Risk levels on a lock card.
const (
	RiskHigh = "high"
	RiskLow  = "low"
)

// riskAreas are the paths where a wrong change does the most harm. A spec
// whose hand-ins may change any of them is high risk, and the person who
// confirms its lock reads its tests rather than confirming it with a
// batch.
var riskAreas = []struct {
	area  string
	paths []string
}{
	{"auth", []string{"**/auth/**", "**/authn/**", "**/authz/**", "**/oauth/**", "**/liveauth/**", "**/identity/**", "internal/caller/**"}},
	{"rules", []string{"**/rules/**", "**/policies/**", "**/*.cedar", "**/*.cedarschema", "**/*.rego"}},
	{"erasure", []string{"**/erasure/**"}},
	{"billing", []string{"**/billing/**", "**/budget/**", "**/budgets/**", "**/modelgw/**"}},
	{"deploy", []string{"deploy/**", "**/charts/**", "**/argocd/**", "**/Dockerfile", "**/*.Dockerfile"}},
	{"infrastructure", []string{"infra/**", "**/terraform/**", "**/*.tf", "**/*.tfvars"}},
	{"dependencies", []string{"**/go.mod", "**/go.sum"}},
}

// Risk rates what a spec's hand-ins may change.
type Risk struct {
	// Level is high when the allowed paths reach any risky area, and low
	// otherwise.
	Level string `json:"level"`
	// Areas are the risky areas they reach: auth, rules, erasure, billing,
	// deploy, infrastructure and dependencies.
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
		risky := func(p string) bool {
			for _, q := range a.paths {
				if Match(q, p) {
					return true
				}
			}
			return false
		}
		var reach, hit []string
		for _, pat := range allowed {
			var mine []string
			for _, f := range files {
				if Match(pat, f) && risky(f) {
					mine = append(mine, f)
				}
			}
			if len(mine) == 0 {
				if ex := example(pat); risky(ex) {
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
		r.Areas = append(r.Areas, a.area)
		r.Reasons = append(r.Reasons, fmt.Sprintf("%s reaches %s: %s", strings.Join(reach, ", "), a.area, someOf(hit, 3)))
	}
	return r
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
