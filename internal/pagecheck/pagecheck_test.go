package pagecheck

import (
	"strings"
	"testing"
)

func files(kv ...string) map[string][]byte {
	out := map[string][]byte{}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = []byte(kv[i+1])
	}
	return out
}

func with(f map[string][]byte, kv ...string) map[string][]byte {
	out := files(kv...)
	for k, v := range f {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	return out
}

const page = `<!doctype html>
<link rel="stylesheet" href="style.css">
<script type="module" src="app.js"></script>
`

var app = files("app/index.html", page, "app/style.css", "a{}",
	"app/app.js", "import { Flyerbase } from \"/sdk/index.js\";\nimport { NAME } from \"./pages.js?v=2\";\nconst me = await Flyerbase.me(NAME);\n",
	"app/pages.js", "export const NAME = \"Shop\";\n",
	"rules/app.cedar", `@id("read") permit (principal is User, action, resource is Item);`+"\n"+`@id("own") permit (principal is User, action, resource is Item) when { resource.owner == principal };`)

func TestFaults(t *testing.T) {
	stripe := "sk_li" + "ve_" + strings.Repeat("a1", 12)
	for name, c := range map[string]struct {
		files map[string][]byte
		want  []string // a fault's start each
	}{
		"as it was":                   {app, nil},
		"code that nobody can read":   {with(app, "app/pages.js", "export const NAME = \"Shop\";\nconst x = ;\n"), []string{"app/pages.js:2: Unexpected"}},
		"a name that is gone":         {with(app, "app/pages.js", "export const TITLE = 1;\n"), []string{`app/app.js:2: No matching export in "app/pages.js" for import "NAME"`}},
		"a file that isn't there":     {with(app, "app/app.js", "import \"./no.js\";\n"), []string{`app/app.js:1: it imports "./no.js", and there is no file app/no.js`}},
		"a package's name":            {with(app, "app/app.js", "import \"lodash\";\n"), []string{`app/app.js:1: a browser can't load "lodash"`}},
		"with an import map":          {with(app, "app/index.html", `<script type="importmap">{}</script>`+page, "app/app.js", "import \"lodash\";\n"), nil},
		"a page without its script":   {with(app, "app/index.html", page+`<script src="/more.js"></script>`), []string{`app/index.html:4: it loads the script "/more.js"`}},
		"code in the page":            {with(app, "app/index.html", page+"<script type=module>\nlet a = {;\n</script>"), []string{"app/index.html:5: Expected"}},
		"what no page loads":          {with(app, "app/old.js", "import \"node:test\"; let ="), nil},
		"code for something else":     {with(app, "app/index.html", page+`<script type="text/babel" src="x.jsx"></script>`), nil},
		"an import that may be there": {with(app, "app/app.js", "import('./no.js').catch(() => {});\n"), nil},
		"classic code":                {with(app, "app/index.html", `<script src="a.js"></script>`, "app/a.js", "var let_ = 1; with (window) { alert }"), nil},
		"out of the app's folder":     {with(app, "app/app.js", "import \"../../rules/app.cedar\";\n"), []string{`app/app.js:1: it imports "../../rules/app.cedar", and there is no file app/rules/app.cedar`}},
		"a function":                  {with(app, "functions/index.js", "const { onCall } = require(\"firebase-functions/v2/https\");\nconst a = require(\"./lib/a\");\nexports.x = onCall(() => a);", "functions/lib/a.js", "module.exports = 1;"), nil},
		"a function without its file": {with(app, "functions/index.js", "require(\"./lib\");"), []string{`functions/index.js:1: it imports "./lib"`}},
		"a function with a mistake":   {with(app, "functions/index.js", "exports.x = (;"), []string{"functions/index.js:1: Unexpected"}},
		"a key":                       {with(app, "app/pages.js", "export const NAME = 1;\nconst k = \""+stripe+"\";"), []string{"app/pages.js:2: this looks like a secret key of Stripe's"}},
		"an example of one":           {with(app, "app/note.txt", "AKIAIOSFODNN7EXAMPLE"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := Changes(app, c.files)
			if len(r.Faults) != len(c.want) {
				t.Fatalf("%v", r.Faults)
			}
			for i, w := range c.want {
				if got := r.Faults[i].String(); !strings.HasPrefix(got, w) || strings.Contains(got, stripe) || strings.Contains(got, "here:") {
					t.Errorf("%s\nnot %s", got, w)
				}
			}
			// What was wrong before doesn't stop the next change.
			if r := Changes(c.files, with(c.files, "app/index.html", "\n"+string(c.files["app/index.html"]))); len(r.Faults) != 0 {
				t.Errorf("again: %v", r.Faults)
			}
		})
	}
	big := with(app, "app/pages.js", strings.Repeat(" ", maxCode)+"let = ;")
	if r := Changes(app, big); len(r.Faults) != 0 {
		t.Errorf("a file that is too large: %v", r.Faults)
	}
}

func TestPlaces(t *testing.T) {
	after := with(app,
		"rules/app.cedar", "@id(\"read\")\npermit (principal, action, resource is Item);\n@id(\"new\") forbid (principal, action, resource is Item);",
		"app/index.html", page+`<script src="https://cdn.example.com/x.js"></script>`,
		"app/app.js", "import \"https://cdn.example.com/y.js\"; import \"https://other.example.com/z.js\";")
	r := Changes(app, after)
	var got []string
	for _, p := range r.Places {
		got = append(got, p.Kind+" "+p.Path+" "+p.Why)
	}
	for i, want := range []string{"rules/app.cedar It changes who may do what: a rule is gone (own)", "different (read). The rule can count for people who aren't signed in", "different (new)", "cdn.example.com", "other.example.com"} {
		if i >= len(got) || !strings.Contains(got[i], want) {
			t.Fatalf("%d: %s", i, strings.Join(got, "\n"))
		}
	}
	if len(got) != 5 || strings.Contains(got[2], "signed in") {
		t.Errorf("%s", strings.Join(got, "\n"))
	}
	// Laid out in another way, they are the same rules.
	if r := Changes(app, with(app, "rules/app.cedar", strings.ReplaceAll(string(app["rules/app.cedar"]), ") permit", ")\npermit\n"))); len(r.Places) != 0 {
		t.Errorf("%v", r.Places)
	}
}
