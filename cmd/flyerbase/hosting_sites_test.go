package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode"

	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// sitesEntry is a site of a firebase.json: what it is called, and what only its own rules do.
type sitesEntry struct {
	site, target string // "" without one
	own          string // the word in its rules
	left         string // the folder that it leaves out, "" for Firebase's defaults
	all          bool   // its list of what it leaves out is empty
	slash        string // its trailingSlash, "" without one
}

// sitesQuoted writes a string as JSON does, or with each letter escaped.
func sitesQuoted(s string) string {
	if rand.IntN(3) == 0 {
		var b strings.Builder
		for _, r := range s {
			if r > 0xffff {
				b.WriteRune(r)
			} else {
				_, _ = fmt.Fprintf(&b, `\u%04x`, r)
			}
		}
		return `"` + b.String() + `"`
	}
	raw, _ := json.Marshal(s)
	return string(raw)
}

// json is the entry with its keys in any order. More keys may come along.
func (e sitesEntry) json(more ...string) string {
	keys := append([]string{`"public": "dist/` + e.own + `"`,
		fmt.Sprintf(`"redirects": [{"source": "/old", "destination": "/%s", "type": 302}, {"source": "/to-%[1]s/:x", "destination": "https://%[1]s.example/:x"}]`, e.own),
		fmt.Sprintf(`"rewrites": [{"source": "/app/**", "destination": "/%s.html"}, {"source": "/fn/**", "function": "fn-%[1]s"}]`, e.own),
		fmt.Sprintf(`"headers": [{"source": "**", "headers": [{"key": "X-Own", "value": "%s"}]}]`, e.own)}, more...)
	if e.site != "" {
		keys = append(keys, `"site": `+sitesQuoted(e.site))
	}
	if e.target != "" {
		keys = append(keys, `"target": `+sitesQuoted(e.target))
	}
	if e.left != "" {
		keys = append(keys, `"ignore": ["`+e.left+`/**"]`)
	}
	if e.all {
		keys = append(keys, `"ignore": `+[]string{"[]", "[ ]"}[rand.IntN(2)])
	}
	if e.slash != "" {
		keys = append(keys, `"trailingSlash": `+e.slash)
	}
	rand.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	return "{" + strings.Join(keys, ", ") + "}"
}

// names is what the entry is called.
func (e sitesEntry) names() (names []string) {
	for _, n := range []string{e.site, e.target} {
		if n != "" {
			names = append(names, n)
		}
	}
	return names
}

func sitesFile(entries ...string) string {
	space := []string{"", " ", "\n\t"}[rand.IntN(3)]
	return `{"firestore": {"rules": "x"}, "hosting":` + space + `[` + space + strings.Join(entries, ", ") + `]}`
}

func sitesJSON(entries []sitesEntry) (out []string) {
	for _, e := range entries {
		out = append(out, e.json())
	}
	return out
}

// sitesFolder is a directory with the page of each of these entries, and the folders that they
// leave out.
func sitesFolder(t *testing.T, entries []sitesEntry) string {
	t.Helper()
	files := map[string]string{"index.html": "home", "404.html": "nothing here", "firebase.json": "{}", "node_modules/x.js": "x", "about.html": "about"}
	for _, e := range entries {
		files[e.own+".html"] = "the page of " + e.own
		if e.left != "" {
			files[e.left+"/draft.txt"] = "a draft of " + e.own
		}
	}
	return serveSiteDir(t, files)
}

// sitesMadeUp has entries with a site, with a target, with both, and with one name for both, in any
// order.
func sitesMadeUp(n int) []sitesEntry {
	word := serveSiteWord
	var entries []sitesEntry
	for i := range n {
		e := sitesEntry{own: word("own")}
		switch i % 4 {
		case 0:
			e.site = word("s")
		case 1:
			e.target = word("t")
		case 2:
			e.site, e.target = word("s"), word("t")
		default:
			e.site = word("b")
			e.target = e.site
		}
		switch i % 3 {
		case 0:
			e.left = word("drafts")
		case 2:
			e.all = true
		}
		e.slash = []string{"", "true", "false"}[(i/2)%3]
		entries = append(entries, e)
	}
	rand.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
	return entries
}

// sitesDeploy runs a deploy, and gives what it prints and stores.
func sitesDeploy(t *testing.T, nats, site, dir, config string, more ...string) (string, map[string][]byte, error) {
	t.Helper()
	blobs := &memBlobs{objs: map[string][]byte{}}
	var out bytes.Buffer
	err := hostingCmd(append([]string{"deploy", site, dir, "-nats", nats, "-config", serveSiteConfig(t, config)}, more...), &out, blobs)
	return out.String(), blobs.objs, err
}

func sitesSame(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, there := b[k]; !there || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

// A deploy takes the entry with the site's name, and makes the same release of it as of a
// firebase.json that has only this one.
func TestSitesDeployTakesItsEntry(t *testing.T) {
	nc, _ := testenv.NATS(t)
	for _, n := range []int{1, 1, 2, 5, 12} {
		entries := sitesMadeUp(n)
		dir := sitesFolder(t, entries)
		file := sitesFile(sitesJSON(entries)...)
		seen := map[string]string{}
		for i, e := range entries {
			for _, name := range e.names() {
				alone := `{"hosting": ` + e.json() + `}`
				for _, more := range [][]string{{"-no-release"}, {"-no-release", "-json"}, {"-dry-run", "-channel", "pr-1"}} {
					want, stored, err := sitesDeploy(t, nc.ConnectedUrl(), name, dir, alone, more...)
					if err != nil {
						t.Fatal(err)
					}
					got, has, err := sitesDeploy(t, nc.ConnectedUrl(), name, dir, file, more...)
					if err != nil || got != want || !sitesSame(has, stored) {
						t.Errorf("deploy %s %q, entry %d of %d: %v, it prints\n%s\nand stores %d things. With only this entry it prints\n%s\nand stores %d",
							name, more, i+1, n, err, got, len(has), want, len(stored))
					}
					if more[len(more)-1] == "-json" {
						var said struct{ Release string }
						if err := json.Unmarshal([]byte(got), &said); err != nil || said.Release == "" {
							t.Fatalf("a deploy says %q: %v", got, err)
						}
						if other, there := seen[said.Release]; there && other != e.own {
							t.Errorf("two sites with other rules have the release %s", said.Release)
						}
						seen[said.Release] = e.own
					}
				}
			}
		}
	}
}

// sitesReleased is what a site has after a deploy in one of the ways: what it prints, what is stored, and what
// the history and the hosting server say.
func sitesReleased(t *testing.T, site, dir, config string, more ...string) (string, map[string][]byte) {
	t.Helper()
	nc, js := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	var out bytes.Buffer
	run := func(args ...string) {
		if err := hostingCmd(append(args, "-nats", nc.ConnectedUrl()), &out, blobs); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}
	file := serveSiteConfig(t, config)
	run(append([]string{"deploy", site, dir, "-config", file}, more...)...)
	channel := "live"
	if i := slices.Index(more, "-channel"); i >= 0 {
		channel = more[i+1]
	}
	run("history", site, channel)
	said := regexp.MustCompile(`\d{4}-\d\d-\d\d[T ]\d\d:\d\d(:\d\d)?(\.\d+)?(Z|[+-]\d\d:?\d\d)?`).ReplaceAllString(out.String(), "TIME")

	// And the hosting server answers from that channel.
	s := &hosting.Server{Env: hosting.Env{JS: js, Blobs: blobs, Project: "demo", Env: "dev"}, Hosts: map[string]hosting.Target{"127.0.0.1": {Site: site, Channel: channel}}}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { _ = s.Run(ctx); close(ended) }()
	srv := httptest.NewServer(s)
	defer func() { srv.Close(); cancel(); <-ended }()
	for _, path := range []string{"/old", "/app/x", "/about", "/about/", "/node_modules/x.js", "/firebase.json"} {
		got := serveSiteAsk(t, http.MethodGet, srv.URL, path)
		said += fmt.Sprintf("%s: %d %q to %q, X-Own %q\n", path, got.status, got.body, got.header.Get("Location"), got.header.Get("X-Own"))
	}
	return said, blobs.objs
}

// What is released is the same too, on the live site and in a preview, for each kind of entry.
func TestSitesDeployReleasesItsEntry(t *testing.T) {
	entries := sitesMadeUp(3)
	entries[0].left, entries[0].all = "", false
	entries[1].left, entries[1].all = "", true
	entries[2].left, entries[2].all = serveSiteWord("drafts"), false
	dir := sitesFolder(t, entries)
	for i, e := range entries {
		name := e.names()[rand.IntN(len(e.names()))]
		// The names of these are only alike, and two of them have one name.
		twin := serveSiteWord("twin")
		var file []string
		for _, n := range []string{strings.ToUpper(name), " " + name, name + " ", name + "\n", name + "-2", name[1:], twin, twin} {
			o := sitesEntry{own: serveSiteWord("own"), site: n}
			if rand.IntN(2) == 0 {
				o.site, o.target = "", n
			}
			file = append(file, o.json())
		}
		for _, near := range []string{sitesFile(file...), sitesFile(append([]string{entries[(i+1)%3].json()}, file...)...)} {
			sitesRefuses(t, "only names that are alike", name, dir, near, name, twin)
		}
		file = append(file, e.json())
		rand.Shuffle(len(file), func(i, j int) { file[i], file[j] = file[j], file[i] })
		alone := `{"hosting": ` + e.json() + `}`
		for _, more := range [][]string{nil, {"-json"}, {"-channel", "pr-1"}, {"-channel", "pr-1", "-expires", "2h", "-json"}} {
			want, stored := sitesReleased(t, name, dir, alone, more...)
			for what, config := range map[string]string{"a list of one": sitesFile(e.json()), "a list with names that are alike": sitesFile(file...)} {
				if got, has := sitesReleased(t, name, dir, config, more...); got != want || !sitesSame(has, stored) {
					t.Errorf("deploy %s %q from %s:\n%s\nand stores %d things. With only this entry:\n%s\nand stores %d", name, more, what, got, len(has), want, len(stored))
				}
			}
		}
	}
}

// sitesFollows says if the site at an address has the rules of an entry, and none of another.
func sitesFollows(t *testing.T, what, at string, e sitesEntry, others []sitesEntry) {
	t.Helper()
	ask := func(path string) serveSiteAnswer { return serveSiteAsk(t, http.MethodGet, at, path) }
	if got := ask("/old"); got.status != http.StatusFound || got.header.Get("Location") != "/"+e.own {
		t.Errorf("%s: GET /old: %d to %q, want 302 to /%s", what, got.status, got.header.Get("Location"), e.own)
	}
	if got := ask("/app/x"); got.status != http.StatusOK || got.body != "the page of "+e.own || got.header.Get("X-Own") != e.own {
		t.Errorf("%s: GET /app/x: %d %q with X-Own %q, want the page and the header of %s", what, got.status, got.body, got.header.Get("X-Own"), e.own)
	}
	bare, slash := map[string]int{"": 200, "false": 200, "true": 301}[e.slash], map[string]int{"": 404, "false": 301, "true": 200}[e.slash]
	if a, b := ask("/about"), ask("/about/"); a.status != bare || b.status != slash {
		t.Errorf("%s: /about answers %d and /about/ %d, want %d and %d with trailingSlash %q", what, a.status, b.status, bare, slash, e.slash)
	}
	// Firebase's defaults hold only for an entry without a list of its own.
	if got := ask("/node_modules/x.js"); (got.status == http.StatusOK) != (e.left != "" || e.all) {
		t.Errorf("%s: GET /node_modules/x.js: %d, and the entry's ignore list is %q, or empty: %v", what, got.status, e.left, e.all)
	}
	for _, o := range append([]sitesEntry{e}, others...) {
		if o.left != "" {
			if got := ask("/" + o.left + "/draft.txt"); (got.status == http.StatusNotFound) != (o.own == e.own) {
				t.Errorf("%s: GET /%s/draft.txt: %d, and that this site leaves it out is %v", what, o.left, got.status, o.own == e.own)
			}
		}
		if got := ask("/to-" + o.own + "/x"); (got.status == http.StatusMovedPermanently) != (o.own == e.own) {
			t.Errorf("%s: GET /to-%s/x: %d to %q, and that this is its redirect is %v", what, o.own, got.status, got.header.Get("Location"), o.own == e.own)
		}
	}
}

// On this computer -site says which one it is, by any name that the list may have.
func TestSitesServeTakesTheNamedOne(t *testing.T) {
	shop := serveSiteWord("shop")
	entries := sitesMadeUp(4)
	// These are names of their own, each of them: only the very same one counts.
	for _, name := range []string{shop, strings.ToUpper(shop), shop + "-2", shop[1:], " " + shop, shop + " ", shop + `"#%41é\`, "%22" + shop, "*", shop + ",b", "-" + shop} {
		e := sitesEntry{own: serveSiteWord("own"), left: serveSiteWord("drafts")}
		if rand.IntN(2) == 0 {
			e.site = name
		} else {
			e.target = name
		}
		entries = append(entries, e)
	}
	rand.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
	dir := sitesFolder(t, entries)
	config := serveSiteConfig(t, sitesFile(sitesJSON(entries)...))
	for i, e := range entries {
		others := []sitesEntry{entries[(i+1)%len(entries)], entries[(i+len(entries)-1)%len(entries)]}
		for _, name := range e.names() {
			sitesFollows(t, fmt.Sprintf("serve -site %q", name), serveSite(t, dir, "-config", config, "-site", name), e, others)
		}
	}
	// What the hosting server has after a deploy of the site is the same.
	entries[0].site, entries[0].target = "www", serveSiteWord("t")
	entries[1].site, entries[1].target = serveSiteWord("s"), serveSiteWord("t")
	config = serveSiteConfig(t, sitesFile(sitesJSON(entries)...))
	sitesFollows(t, "the hosting server", serveSiteAsHosted(t, dir, config), entries[0], entries[1:3])
	entries[0].site, entries[0].target = "", "www"
	config = serveSiteConfig(t, sitesFile(sitesJSON(entries)...))
	sitesFollows(t, "the hosting server, by its target", serveSiteAsHosted(t, dir, config), entries[0], entries[1:3])
}

// sitesRefuses runs a deploy in each way on a site that is there already. Each has to be refused
// with these words, and nothing is stored or moved.
func sitesRefuses(t *testing.T, what, site, dir, config string, words ...string) string {
	t.Helper()
	nc, _ := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := hostingCmd(append(args, "-nats", nc.ConnectedUrl()), &out, blobs)
		return out.String(), err
	}
	if _, err := run("deploy", site, dir); err != nil {
		t.Fatal(err)
	}
	before, err := run("history", site, "live", "-json")
	if err != nil {
		t.Fatal(err)
	}
	stored, file := len(blobs.objs), serveSiteConfig(t, config)
	said := ""
	for _, more := range [][]string{nil, {"-json"}, {"-no-release"}, {"-dry-run"}, {"-channel", "pr-1"}, {"-channel", "pr-1", "-expires", "2h"}} {
		out, err := run(append([]string{"deploy", site, dir, "-config", file}, more...)...)
		if err == nil {
			t.Errorf("%s: deploy %s %q is not refused, and prints %q", what, site, more, out)
			continue
		}
		said = err.Error()
		sitesSays(t, fmt.Sprintf("%s: deploy %s %q", what, site, more), said, words...)
		if out != "" || len(blobs.objs) != stored {
			t.Errorf("%s: deploy %s %q is refused, but prints %q and stores %d things", what, site, more, out, len(blobs.objs)-stored)
		}
	}
	if after, err := run("history", site, "live", "-json"); err != nil || after != before {
		t.Errorf("%s: %s/live was %s and is now %s, %v", what, site, before, after, err)
	}
	if chs, err := run("channels", site); err != nil || strings.Contains(chs, "pr-1") {
		t.Errorf("%s: the channels are now %q, %v", what, chs, err)
	}
	return said
}

func sitesSays(t *testing.T, what, said string, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(said, w) {
			t.Errorf("%s says %q, want %q in it", what, said, w)
		}
	}
	if strings.ContainsFunc(said, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) {
		t.Errorf("%s says %q, with a control character", what, said)
	}
}

func sitesServeRefuses(t *testing.T, what, dir, config string, flags []string, words ...string) string {
	t.Helper()
	at, err := serveSiteStart(t, append([]string{dir, "-addr", "127.0.0.1:0", "-config", serveSiteConfig(t, config)}, flags...)...)
	if err == nil {
		t.Errorf("%s: serve %q is not refused, and is at %s", what, flags, at)
		return ""
	}
	sitesSays(t, fmt.Sprintf("%s: serve %q", what, flags), err.Error(), words...)
	return err.Error()
}

// If no entry has the name, all that there are are said.
func TestSitesWithoutTheName(t *testing.T) {
	for _, n := range []int{1, 3, 40} {
		entries := sitesMadeUp(n)
		var names []string
		for _, e := range entries {
			names = append(names, e.names()...)
		}
		dir := sitesFolder(t, entries[:1])
		config := sitesFile(sitesJSON(entries)...)
		// A name that is only alike is another one, and so is a word from elsewhere in the entry.
		for i, name := range []string{serveSiteWord("other"), names[0] + "x", names[len(names)-1][1:], entries[0].own} {
			words := append([]string{name}, names...)
			if i < 2 || n == 3 {
				sitesRefuses(t, fmt.Sprintf("%d sites", n), name, dir, config, words...)
			}
			sitesServeRefuses(t, fmt.Sprintf("%d sites", n), dir, config, []string{"-site", name}, words...)
		}
		sitesServeRefuses(t, fmt.Sprintf("%d sites", n), dir, config, []string{"-site", strings.ToUpper(names[0])}, names...)
	}
	// There may be no name at all, or no site.
	dir, name := serveSiteDir(t, map[string]string{"index.html": "home"}), serveSiteWord("shop")
	for _, config := range []string{`{"hosting": []}`, `{"hosting": [ ]}`, `{"hosting": [{"public": "a"}, {"public": "b"}]}`, `{"hosting": [{"public": "a"}]}`} {
		sitesRefuses(t, config, name, dir, config)
		sitesServeRefuses(t, config, dir, config, []string{"-site", name})
	}
	sitesServeRefuses(t, "no site", dir, `{"hosting": []}`, nil)
}

// A name isn't a way to write to the terminal, wherever it is said.
func TestSitesWithOddNames(t *testing.T) {
	dir, name := serveSiteDir(t, map[string]string{"index.html": "home"}), serveSiteWord("shop")
	odds := []string{"\x1b[31m" + name + "\u009b\r\a\x7f"}
	for r := range rune(0xa0) {
		if unicode.IsControl(r) {
			odds = append(odds, name+string(r)+"z")
		}
	}
	for i, odd := range odds {
		// A text may have several lines, but not since a name has.
		raw := func(what, said string) {
			if strings.Contains(said, odd) || strings.Contains(said, name+"\n") {
				t.Errorf("%s says %q, with the name as it is", what, said)
			}
		}
		config := sitesFile(sitesEntry{own: "a", site: odd}.json(), sitesEntry{own: "b", target: odd + "2"}.json())
		twice := sitesFile(sitesEntry{own: "a", site: odd}.json(), sitesEntry{own: "b", target: odd}.json())
		what := fmt.Sprintf("the name %q", odd)
		if i < 3 {
			raw(what, sitesRefuses(t, what, "www", dir, config, name))
		}
		raw(what, sitesServeRefuses(t, what, dir, config, []string{"-site", "www"}, name))
		raw(what, sitesServeRefuses(t, what, dir, config, nil, name))
		raw(what, sitesServeRefuses(t, what, dir, config, []string{"-site", odd + "3"}, name))
		raw(what, sitesServeRefuses(t, what, dir, twice, []string{"-site", odd}, name, "more than one"))
		if i > 10 {
			continue
		}
		// Nor are the pages, once the list has changed.
		file := serveSiteConfig(t, config)
		at := serveSite(t, dir, "-config", file, "-site", odd)
		for _, now := range []string{twice, sitesFile(sitesEntry{own: "a", site: odd + "4"}.json())} {
			if err := os.WriteFile(file, []byte(now), 0o600); err != nil {
				t.Fatal(err)
			}
			got := serveSiteAsk(t, http.MethodGet, at, "/")
			if got.status != http.StatusInternalServerError {
				t.Errorf("%s, GET /: %d %q, want 500", what, got.status, got.body)
			}
			sitesSays(t, what+", GET /", got.body, name)
			raw(what+", GET /", got.body)
		}
	}
}

// If two entries have the name, neither is taken. That is so only for the name that is asked for.
func TestSitesWithTheNameTwice(t *testing.T) {
	name, other, own := serveSiteWord("shop"), serveSiteWord("blog"), func() string { return serveSiteWord("own") }
	third := sitesEntry{own: own(), site: other, left: serveSiteWord("drafts")}
	for what, entries := range map[string][]sitesEntry{
		"two sites":           {{own: own(), site: name}, {own: own(), site: name}},
		"two targets":         {{own: own(), target: name}, {own: own(), target: name}},
		"a site and a target": {{own: own(), site: name, target: serveSiteWord("t")}, {own: own(), site: serveSiteWord("s"), target: name}},
		"a target and a site": {{own: own(), site: serveSiteWord("s"), target: name}, {own: own(), site: name}},
		"three":               {{own: own(), site: name}, {own: own(), target: name}, {own: own(), site: name, target: name}},
	} {
		at := rand.IntN(len(entries) + 1)
		entries = append(entries[:at:at], append([]sitesEntry{third}, entries[at:]...)...)
		dir := sitesFolder(t, entries)
		config := sitesFile(sitesJSON(entries)...)
		sitesRefuses(t, what, name, dir, config, name, "more than one")
		sitesServeRefuses(t, what, dir, config, []string{"-site", name}, name, "more than one")
		sitesFollows(t, what+", and the third one", serveSite(t, dir, "-config", serveSiteConfig(t, config), "-site", other), third, entries[at+1:at+2])
	}
	// Two that are the same, letter by letter, are two.
	same := sitesEntry{own: own(), site: name}.json()
	dir := sitesFolder(t, []sitesEntry{third})
	sitesRefuses(t, "the same twice", name, dir, sitesFile(same, same), name, "more than one")
	sitesServeRefuses(t, "the same twice", dir, sitesFile(same, third.json(), same), []string{"-site", name}, name, "more than one")
}

// Without -site, serve takes the only one there is, and else says which there are.
func TestSitesServeWithoutAName(t *testing.T) {
	entries := sitesMadeUp(3)
	dir := sitesFolder(t, entries)
	var names []string
	for _, e := range entries {
		names = append(names, e.names()...)
		config := serveSiteConfig(t, sitesFile(e.json()))
		sitesFollows(t, "a list of one", serveSite(t, dir, "-config", config), e, nil)
		sitesFollows(t, "a list of one, by its name", serveSite(t, dir, "-config", config, "-site", e.names()[0]), e, nil)
		// Its name is no matter then, nor that it has one.
		e.site, e.target = "", ""
		sitesFollows(t, "a list of one without a name", serveSite(t, dir, "-config", serveSiteConfig(t, sitesFile(e.json()))), e, nil)
	}
	sitesServeRefuses(t, "three sites", dir, sitesFile(sitesJSON(entries)...), nil, append([]string{"-site"}, names...)...)
	sitesServeRefuses(t, "three sites", dir, sitesFile(sitesJSON(entries)...), []string{"-site", ""}, append([]string{"-site"}, names...)...)
	sitesServeRefuses(t, "two sites", dir, sitesFile(sitesJSON(entries[:2])...), nil, "-site")
	// An entry that has no name isn't what an empty name means.
	sitesServeRefuses(t, "one without a name", dir, sitesFile(entries[0].json(), `{"public": "x"}`), nil, append([]string{"-site"}, entries[0].names()...)...)
	sitesServeRefuses(t, "one with an empty name", dir, sitesFile(entries[0].json(), `{"site": "", "target": ""}`), []string{"-site", ""}, append([]string{"-site"}, entries[0].names()...)...)
}

// A mistake in the entry that is used is refused in the words of today, and any in another one
// isn't.
func TestSitesWithMistakes(t *testing.T) {
	good := sitesEntry{own: serveSiteWord("own"), site: serveSiteWord("shop"), target: serveSiteWord("t"), left: serveSiteWord("drafts"), slash: "true"}
	dir := sitesFolder(t, []sitesEntry{good})
	var wrong []string
	for _, mistake := range []string{
		`"i18n": {"root": "/x"}`, `"` + serveSiteWord("key") + `": true`,
		`"redirects": [{"source": "/a", "destination": "/b", "type": 307}]`, `"redirects": [{"source": "/a"}]`, `"redirects": "/a"`,
		`"rewrites": [{"source": "**", "run": {"serviceId": "x"}}]`, `"rewrites": [{"source": "**"}]`,
		`"headers": [{"source": "**", "headers": []}]`, `"headers": [{"regex": "(", "headers": [{"key": "a", "value": "b"}]}]`,
		`"trailingSlash": null`, `"trailingSlash": "true"`, `"ignore": ["!x"]`, `"ignore": "x"`, `"ignore": [1]`,
	} {
		bad := serveSiteWord("bad")
		entry := `{"public": "x", "site": "` + bad + `", ` + mistake + `}`
		wrong = append(wrong, entry)
		alone := sitesRefuses(t, "alone, "+mistake, bad, dir, `{"hosting": `+entry+`}`)
		config := sitesFile(good.json(), entry)
		sitesRefuses(t, "in a list, "+mistake, bad, dir, config, alone)
		sitesServeRefuses(t, "in a list, "+mistake, dir, config, []string{"-site", bad}, alone)
		sitesServeRefuses(t, "in a list of one, "+mistake, dir, sitesFile(entry), nil, alone)
	}
	// All of these are beside the good one, and some that are hardly entries.
	wrong = append(wrong, `null`, `7`, `"`+good.site+`"`, `[]`, `["`+good.site+`"]`, `{}`, `true`, `{"site": 7, "target": null}`, `{"site": ["`+good.site+`"]}`, `{"target": {"site": "`+good.site+`"}}`,
		// Keys are what they are too.
		`{"Site": "`+good.site+`"}`, `{"SITE": "`+good.target+`", "site": "y"}`, `{"TARGET": "`+good.site+`"}`, `{"Target": "`+good.target+`", "target": 1}`, `{"site ": "`+good.site+`"}`, `{"name": "`+good.site+`"}`,
		`{"public": "`+good.site+`"}`, `{"redirects": [{"site": "`+good.site+`"}], "site": "x"}`)
	rand.Shuffle(len(wrong), func(i, j int) { wrong[i], wrong[j] = wrong[j], wrong[i] })
	at := rand.IntN(len(wrong))
	config := sitesFile(append(append(append([]string{}, wrong[:at]...), good.json()), wrong[at:]...)...)
	nc, _ := testenv.NATS(t)
	for _, name := range good.names() {
		sitesFollows(t, "beside mistakes", serveSite(t, dir, "-config", serveSiteConfig(t, config), "-site", name), good, nil)
		got, has, err := sitesDeploy(t, nc.ConnectedUrl(), name, dir, config, "-no-release")
		want, stored, err2 := sitesDeploy(t, nc.ConnectedUrl(), name, dir, `{"hosting": `+good.json()+`}`, "-no-release")
		if err != nil || err2 != nil || got != want || !sitesSame(has, stored) {
			t.Errorf("a deploy beside mistakes: %v, it prints %q, want %q", err, got, want)
		}
	}
	// Alone they aren't the site either.
	for _, key := range []string{"Site", "SITE", "Target", "TARGET", "tarGet", "name", "id"} {
		config := sitesFile(`{"`+key+`": "`+good.site+`"}`, `{"site": "x"}`)
		sitesServeRefuses(t, "the key "+key, dir, config, []string{"-site", good.site}, good.site)
		if out, has, err := sitesDeploy(t, nc.ConnectedUrl(), good.site, dir, config); err == nil || out != "" || len(has) != 0 {
			t.Errorf("a deploy to the site of the key %s: %v, it prints %q", key, err, out)
		}
	}
	// They are said by their names, those that have one.
	sitesServeRefuses(t, "beside mistakes", dir, config, []string{"-site", serveSiteWord("none")}, good.site, good.target)
	// The names of the used entry may be odd in their own way.
	odd := `{"site": 7, "target": "www", "redirects": [{"source": "/old", "destination": "/new"}]}`
	if _, _, err := sitesDeploy(t, nc.ConnectedUrl(), "www", dir, sitesFile(good.json(), odd)); err != nil {
		t.Errorf("a deploy by the target, of an entry whose site is a number: %v", err)
	}
	// What isn't JSON is refused wherever it is.
	sitesRefuses(t, "not JSON", good.site, dir, sitesFile(good.json(), `{"site": "x",}`))
}

// A firebase.json with a single site, and a config without any, work whatever the name is.
func TestSitesOfASingleSite(t *testing.T) {
	e := sitesEntry{own: serveSiteWord("own"), site: serveSiteWord("shop"), target: serveSiteWord("t"), left: serveSiteWord("drafts")}
	dir := sitesFolder(t, []sitesEntry{e})
	nc, _ := testenv.NATS(t)
	releases := map[string]bool{}
	for _, name := range []string{e.site, e.target, serveSiteWord("other")} {
		out, _, err := sitesDeploy(t, nc.ConnectedUrl(), name, dir, `{"hosting": `+e.json()+`}`, "-json", "-no-release")
		var said struct{ Release string }
		if err != nil || json.Unmarshal([]byte(out), &said) != nil || said.Release == "" {
			t.Fatalf("deploy %s of a single site: %v, %q", name, err, out)
		}
		releases[said.Release] = true
		sitesFollows(t, "a single site, -site "+name, serveSite(t, dir, "-config", serveSiteConfig(t, `{"hosting": `+e.json()+`}`), "-site", name), e, nil)
	}
	if len(releases) != 1 {
		t.Errorf("a single site has the releases %v under other names, want one", releases)
	}
	config := serveSiteConfig(t, `{"redirects": [{"source": "/old", "destination": "/new"}]}`)
	for _, flags := range [][]string{{"-config", config}, {"-config", config, "-site", e.site}} {
		if got := serveSiteAsk(t, http.MethodGet, serveSite(t, dir, flags...), "/old"); got.header.Get("Location") != "/new" {
			t.Errorf("serve %q: GET /old: %d to %q, want /new", flags, got.status, got.header.Get("Location"))
		}
	}
	if got := serveSiteAsk(t, http.MethodGet, serveSite(t, dir, "-site", e.site), "/"); got.body != "home" {
		t.Errorf("serve -site without a config: GET /: %d %q", got.status, got.body)
	}
}

// The list may change while the site is served, and the name stays the same.
func TestSitesWhileServing(t *testing.T) {
	entries := sitesMadeUp(6)
	for i := range entries {
		entries[i].site, entries[i].target = serveSiteWord("s"), ""
	}
	name, dir := serveSiteWord("shop"), sitesFolder(t, entries)
	called := func(e sitesEntry) sitesEntry { e.site = name; return e }
	file := serveSiteConfig(t, sitesFile(entries[1].json(), called(entries[0]).json()))
	at := serveSite(t, dir, "-config", file, "-site", name)
	sitesFollows(t, "at the start", at, entries[0], entries[1:2])
	for i, c := range []struct {
		config string
		is     *sitesEntry
		says   []string
	}{
		{sitesFile(called(entries[2]).json(), entries[0].json(), entries[1].json()), &entries[2], nil},
		{sitesFile(entries[0].json(), entries[1].json()), nil, []string{name, entries[0].site, entries[1].site}},
		{sitesFile(entries[1].json(), entries[3].json(), called(entries[4]).json()), &entries[4], nil},
		{sitesFile(called(entries[1]).json(), called(entries[2]).json()), nil, []string{name, "more than one"}},
		{sitesFile(called(entries[1]).json(`"nonsense": 1`), entries[2].json()), nil, []string{"nonsense"}},
		{sitesFile(entries[1].json(`"nonsense": 1`), called(entries[5]).json()), &entries[5], nil},
		{`{"hosting": ` + entries[3].json() + `}`, &entries[3], nil},
		{sitesFile(), nil, nil},
		{sitesFile(called(entries[0]).json(), entries[2].json()), &entries[0], nil},
	} {
		if err := os.WriteFile(file, []byte(c.config), 0o600); err != nil {
			t.Fatal(err)
		}
		what := fmt.Sprintf("after change %d", i+1)
		if c.is != nil {
			sitesFollows(t, what, at, *c.is, nil)
			continue
		}
		got := serveSiteAsk(t, http.MethodGet, at, "/")
		if got.status != http.StatusInternalServerError {
			t.Errorf("%s, GET /: %d %q, want 500 and why", what, got.status, got.body)
		}
		sitesSays(t, what+", GET /", got.body, c.says...)
	}
	// Without a name the only one there is stays the one, until there are two.
	file = serveSiteConfig(t, sitesFile(entries[0].json()))
	at = serveSite(t, dir, "-config", file)
	for i, list := range [][]sitesEntry{entries[:1], entries[1:2], entries[2:4], entries[4:5]} {
		if err := os.WriteFile(file, []byte(sitesFile(sitesJSON(list)...)), 0o600); err != nil {
			t.Fatal(err)
		}
		if len(list) == 1 {
			sitesFollows(t, fmt.Sprintf("without a name, list %d", i+1), at, list[0], nil)
		} else if got := serveSiteAsk(t, http.MethodGet, at, "/"); got.status != http.StatusInternalServerError || !strings.Contains(got.body, list[0].site) || !strings.Contains(got.body, list[1].site) {
			t.Errorf("without a name, two sites: GET /: %d %q, want 500 and which there are", got.status, got.body)
		}
	}
	// A pipe gives its text only once.
	pipe := t.TempDir() + "/pipe"
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skip("no pipes here:", err)
	}
	go func() { _ = os.WriteFile(pipe, []byte(sitesFile(entries[1].json(), entries[2].json())), 0o600) }()
	at = serveSite(t, dir, "-config", pipe, "-site", entries[2].site)
	for range 2 {
		sitesFollows(t, "from a pipe", at, entries[2], entries[1:2])
	}
}

// Only serve needs the flag, and the others say so before they do anything.
func TestSitesFlagIsForServe(t *testing.T) {
	name, dir := serveSiteWord("shop"), serveSiteDir(t, map[string]string{"index.html": "home"})
	nc, _ := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := hostingCmd(append(args, "-nats", nc.ConnectedUrl()), &out, blobs)
		return out.String(), err
	}
	for range 2 {
		if _, err := run("deploy", name, dir, "-channel", "pr-1"); err != nil {
			t.Fatal(err)
		}
		serveSiteWrite(t, dir, "index.html", "home again")
	}
	before, _ := run("history", name, "pr-1")
	for _, args := range [][]string{{"deploy", name, dir}, {"deploy", name, dir, "-dry-run"}, {"release", name, "pr-1", "0123456789abcdef"}, {"rollback", name, "pr-1"}, {"remove", name, "pr-1"}, {"channels", name}, {"history", name, "pr-1"}} {
		if out, err := run(append(args, "-site", name)...); err == nil || !strings.Contains(err.Error(), "-site") || out != "" {
			t.Errorf("%q with -site: %v, and it prints %q, want an error that names -site", args, err, out)
		}
	}
	if after, err := run("history", name, "pr-1"); err != nil || after != before {
		t.Errorf("the channel was\n%s\nand is now\n%s, %v", before, after, err)
	}
	if !regexp.MustCompile(`(?m)-site\b`).MatchString(hostingUsage) {
		t.Error("flyerbase hosting -h doesn't name -site")
	}
}

// The docs say that a list is followed, and how.
func TestSitesAreInTheDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/hosting.md")
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(raw), "")
	_, part, _ := strings.Cut(shown, "\n## What a firebase.json brings\n")
	part, _, _ = strings.Cut(part, "\n## ")
	followed := false
	for line := range strings.Lines(part) {
		if !strings.HasPrefix(line, "|") || !strings.Contains(line, "sites") {
			continue
		}
		if strings.Contains(line, "refused") {
			t.Errorf("docs/hosting.md still says that a list of sites is refused:\n%s", line)
		}
		followed = followed || strings.Contains(line, "`site`") && strings.Contains(line, "`target`")
	}
	if !followed {
		t.Error("docs/hosting.md, under \"What a firebase.json brings\", has no row on a list of several sites that names `site` and `target`")
	}
	if !regexp.MustCompile(`flyerbase hosting serve [^\n]*-site [a-z]`).MatchString(shown) {
		t.Error("docs/hosting.md has no example of flyerbase hosting serve with -site")
	}
}

// What a person sees: one firebase.json with two sites, and each of them.
func TestSitesDemo(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "Home", "sale.html": "The sale", "news.html": "The news"})
	const config = `{"hosting": [
  {"site": "shop", "public": "dist", "redirects": [{"source": "/now", "destination": "/sale"}]},
  {"site": "acme-blog", "target": "blog", "public": "dist", "redirects": [{"source": "/now", "destination": "/news"}]}
]}`
	stderr := os.Stderr
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = null
		t.Cleanup(func() { os.Stderr = stderr; _ = null.Close() })
	}
	fmt.Printf("firebase.json:\n%s\n", config)
	file := serveSiteConfig(t, config)
	for _, c := range []struct{ name, want string }{{"shop", "/sale"}, {"blog", "/news"}, {"docs", ""}, {"", ""}} {
		args := []string{dir, "-addr", "127.0.0.1:0", "-config", file}
		fmt.Print("\n$ flyerbase hosting serve ./dist -config firebase.json")
		if c.name != "" {
			args = append(args, "-site", c.name)
			fmt.Print(" -site ", c.name)
		}
		fmt.Println()
		at, err := serveSiteStart(t, args...)
		if err != nil {
			fmt.Println("flyerbase hosting:", err)
			if c.want != "" {
				t.Errorf("there is no site %s: %v", c.name, err)
			}
			sitesSays(t, "serve", err.Error(), "shop", "blog")
			continue
		}
		got := serveSiteAsk(t, http.MethodGet, at, "/now")
		fmt.Println("/now goes to", got.header.Get("Location"))
		if c.want == "" || got.header.Get("Location") != c.want {
			t.Errorf("-site %q: /now goes to %q, want %q", c.name, got.header.Get("Location"), c.want)
		}
	}
	nc, _ := testenv.NATS(t)
	fmt.Println("\n$ flyerbase hosting deploy blog ./dist -config firebase.json")
	if err := hostingCmd([]string{"deploy", "blog", dir, "-nats", nc.ConnectedUrl(), "-config", file}, os.Stdout, &memBlobs{objs: map[string][]byte{}}); err != nil {
		t.Errorf("deploy blog: %v", err)
	}
}
