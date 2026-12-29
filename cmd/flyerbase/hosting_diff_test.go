package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
)

// These tests stand on those of flyerbase hosting deploy -dry-run (hosting_dry_run_test.go), whose sites and
// whose way to print changes they use.

// siteDiff is flyerbase hosting diff ARGS, with its flags anywhere. It may change nothing, whatever it says.
func siteDiff(d *dryRuns, args ...string) (string, error) {
	d.Helper()
	var flags []string
	for len(args) > 0 && strings.HasPrefix(args[len(args)-1], "-") {
		flags, args = append(flags, args[len(args)-1]), args[:len(args)-1]
	}
	args = append([]string{"diff"}, args...)
	for _, f := range flags {
		args = slices.Insert(args, rand.IntN(len(args)+1), f)
	}
	before := d.still()
	out, err := d.hosting(args...)
	if after := d.still(); after != before {
		d.Fatalf("hosting %q has changed something:\n%s\nand then\n%s", args, before, after)
	}
	return out, err
}

// siteDiffText is how the changes are printed that a rollback to a release would make.
func siteDiffText(site, channel, to string, want changes) string {
	_, lines, _ := strings.Cut(want.text(site, channel), "\n")
	return fmt.Sprintf("%s/%s release %s compared with release %s:\n%s", site, channel, to, want.release, strings.TrimSuffix(lines, "Nothing was deployed.\n"))
}

// siteDiffSays checks what it says, for people and for a program. want.release is what the channel serves, and
// more is the release, if it is given.
func siteDiffSays(d *dryRuns, what, site, channel, to string, want changes, more ...string) {
	d.Helper()
	args := append([]string{site, channel}, more...)
	out, err := siteDiff(d, args...)
	if text := siteDiffText(site, channel, to, want); err != nil || out != text {
		d.Errorf("%s: hosting diff %q prints\n%swith the error %v, want\n%s", what, args, out, err, text)
		return
	}
	if out, err = siteDiff(d, append(args, "-json")...); err != nil || strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		d.Errorf("%s: hosting diff %q -json prints %q, with the error %v, want one line", what, args, out, err)
		return
	}
	var got map[string]any
	object := want.json(site, channel)
	object["to"] = to
	if err := json.Unmarshal([]byte(out), &got); err != nil || !reflect.DeepEqual(got, object) {
		d.Errorf("%s: hosting diff %q -json prints\n%s\nwith the error %v, want\n%v", what, args, out, err, object)
	}
}

// siteDiffRefuses fails the test unless it is an error with all of these words, and nothing is printed.
func siteDiffRefuses(d *dryRuns, what string, args []string, words ...string) {
	d.Helper()
	for _, more := range [][]string{nil, {"-json"}} {
		out, err := siteDiff(d, append(slices.Clone(args), more...)...)
		if err == nil || out != "" {
			d.Errorf("%s: hosting diff %q %q prints %q, with the error %v: want nothing, and an error", what, args, more, out, err)
			continue
		}
		for _, w := range words {
			if !strings.Contains(err.Error(), w) {
				d.Errorf("%s: hosting diff %q %q: the error %q doesn't have %s in it", what, args, more, err, w)
			}
		}
	}
}

// siteDiffState is a release: its files, and which of some configs it has.
type siteDiffState struct {
	release string
	files   map[string]string
	rules   [4]int // of the redirects, the rewrites, the headers and the trailingSlash. 0 is none.
}

func (s siteDiffState) config() string {
	var keys []string
	for i, k := range []string{`"redirects": [{"source": "/a", "destination": "/%d"}]`, `"rewrites": [{"source": "/b/**", "function": "f-%d"}]`,
		`"headers": [{"source": "**", "headers": [{"key": "X-A", "value": "%d"}]}]`, `"trailingSlash": %t`} {
		switch n := s.rules[i]; {
		case n == 0:
		case i == 3:
			keys = append(keys, fmt.Sprintf(k, n == 1))
		default:
			keys = append(keys, fmt.Sprintf(k, n))
		}
	}
	return "{" + strings.Join(keys, ", ") + "}"
}

// deploy makes a release of it.
func (s *siteDiffState) deploy(d *dryRuns, site string, more ...string) {
	d.Helper()
	out := d.does(append([]string{"deploy", site, d.folder(s.files), "-config", d.file(s.config()), "-json"}, more...)...)
	var said struct{ Release string }
	if err := json.Unmarshal([]byte(out), &said); err != nil || said.Release == "" {
		d.Fatalf("a deploy prints %q: %v", out, err)
	}
	s.release = said.Release
}

// siteDiffWant is what is different in b.
func siteDiffWant(a, b siteDiffState) changes {
	want := changes{release: a.release}
	for _, n := range slices.Sorted(maps.Keys(b.files)) {
		switch text, ok := a.files[n]; {
		case !ok:
			want.new = append(want.new, "/"+n)
		case text != b.files[n]:
			want.changed = append(want.changed, "/"+n)
		default:
			want.unchanged++
		}
	}
	for _, n := range slices.Sorted(maps.Keys(a.files)) {
		if _, ok := b.files[n]; !ok {
			want.gone = append(want.gone, "/"+n)
		}
	}
	for i, k := range []string{"redirects", "rewrites", "headers", "trailingSlash"} {
		if a.rules[i] != b.rules[i] {
			want.rules = append(want.rules, k)
		}
	}
	return want
}

func siteDiffMadeUp() siteDiffState {
	s := siteDiffState{files: map[string]string{"index.html": fmt.Sprint(rand.IntN(2))}}
	for _, n := range []string{"a.html", "a/index.html", "C.css", "b.css", "b.css.map", "a-b.html", "a b", "é.html", "z/z/z.js", "0.json", "x%20y.html", "new.html", "rules"} {
		if i := rand.IntN(4); i > 0 {
			s.files[n] = []string{"", "one", "two", "one "}[i]
		}
	}
	for i := range s.rules {
		s.rules[i] = rand.IntN(3)
	}
	s.files["id.txt"] = fmt.Sprint(rand.Uint64()) // no two are the same
	return s
}

func siteDiffOrigin() event.Origin {
	return event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test", Sensitivity: event.Internal}
}

// Without a release it is about the one that a rollback goes to, whatever moved the channel. The rollback then
// does just that.
func TestHostingDiffOfARollback(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site, channel := d.name(), []string{"live", d.name()}[rand.IntN(2)]
	a, b, c := siteDiffMadeUp(), siteDiffMadeUp(), siteDiffMadeUp()
	other, elsewhere := siteDiffMadeUp(), siteDiffMadeUp()
	a.deploy(d, site, "-channel", channel)
	b.deploy(d, site, "-channel", channel)
	siteDiffSays(d, "after two deploys", site, channel, a.release, siteDiffWant(b, a))
	// Only this channel of this site counts, and no release that no channel serves.
	other.deploy(d, site, "-channel", d.name())
	elsewhere.deploy(d, d.name(), "-channel", channel)
	c.deploy(d, site, "-no-release")
	siteDiffSays(d, "beside others", site, channel, a.release, siteDiffWant(b, a))
	d.does("rollback", site, channel)
	siteDiffSays(d, "after a rollback", site, channel, b.release, siteDiffWant(a, b))
	d.does("release", site, channel, c.release)
	siteDiffSays(d, "after a release", site, channel, a.release, siteDiffWant(c, a))
	d.does("rollback", site, channel, b.release)
	siteDiffSays(d, "after a rollback to a release", site, channel, c.release, siteDiffWant(b, c))
	d.does("rollback", site, channel)
	if now := d.serving(site, channel); now != c.release {
		t.Errorf("a rollback goes to %s, want %s", now, c.release)
	}
	b.deploy(d, site, "-channel", channel)
	b.deploy(d, site, "-channel", channel) // moves nothing
	siteDiffSays(d, "after the same deploy twice", site, channel, c.release, siteDiffWant(b, c))
	// What a deploy with -dry-run says is as it was.
	d.would("a deploy", site, channel, d.folder(a.files), a.config(), siteDiffWant(b, a))

	// Another end is no other release.
	preview := d.name()
	a.deploy(d, site, "-channel", preview)
	b.deploy(d, site, "-channel", preview, "-expires", "7d")
	b.deploy(d, site, "-channel", preview, "-expires", "30m")
	siteDiffSays(d, "after another end", site, preview, a.release, siteDiffWant(b, a))
	// Also after more ends than its history keeps.
	for i := range hosting.History + 2 {
		if _, err := d.env.ReleaseUntil(t.Context(), site, preview, b.release, time.Now().Add(time.Duration(i+1)*time.Hour).UTC().Truncate(time.Second), siteDiffOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	siteDiffSays(d, "after many other ends", site, preview, a.release, siteDiffWant(b, a))

	// The channel has served more releases than its history keeps.
	for i := range hosting.History + 2 {
		if _, err := d.env.Release(t.Context(), site, preview, []siteDiffState{a, b}[i%2].release, siteDiffOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	now, before := a, b
	if d.serving(site, preview) == b.release {
		now, before = b, a
	}
	siteDiffSays(d, "after many moves", site, preview, before.release, siteDiffWant(now, before))
	siteDiffSays(d, "with one that it served never", site, preview, c.release, siteDiffWant(now, c), c.release)
}

// With a release it is that one, if it is stored for the site, wherever it was served or never.
func TestHostingDiffWithARelease(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	var states []siteDiffState
	for i := range 6 {
		s := siteDiffMadeUp()
		s.deploy(d, site, [][]string{nil, {"-channel", "pr-1"}, {"-no-release"}}[i%3]...)
		states = append(states, s)
	}
	for _, now := range states {
		d.does("release", site, "live", now.release)
		for _, to := range states {
			siteDiffSays(d, "with a release", site, "live", to.release, siteDiffWant(now, to), to.release)
		}
	}
	// Also where the channel has no earlier one.
	d.does("deploy", site, d.folder(states[0].files), "-config", d.file(states[0].config()), "-channel", "pr-2")
	siteDiffSays(d, "on a channel with one release", site, "pr-2", states[1].release, siteDiffWant(states[0], states[1]), states[1].release)
	siteDiffSays(d, "with the one that it serves", site, "pr-2", states[0].release, siteDiffWant(states[0], states[0]), states[0].release)
}

// Each kind of rule counts by itself, and a file by what is in it and by its type.
func TestHostingDiffOfRulesAndTypes(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	files := map[string]string{"index.html": "hello", "a.map": "m"}
	s := siteDiffState{files: files}
	s.deploy(d, site)
	for i := range 4 {
		for _, n := range []int{1, 2, 0} {
			next := siteDiffState{files: files, rules: s.rules}
			next.rules[i] = n
			next.deploy(d, site)
			siteDiffSays(d, "with other rules", site, "live", s.release, siteDiffWant(next, s))
			s = next
		}
	}
	dir := d.folder(files)
	m, local, err := hosting.Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := m.Files["/a.map"]
	f.ContentType = "text/x-old"
	m.Files["/a.map"] = f
	id, _, err := d.env.Upload(t.Context(), site, m, local)
	if err != nil {
		t.Fatal(err)
	}
	siteDiffSays(d, "where one has another type", site, "live", id, changes{release: s.release, changed: []string{"/a.map"}, unchanged: 1}, id)

	// Any two types are different, whatever they are.
	types := []string{"text/html; charset=utf-8", "text/plain; charset=utf-8", "application/json", "application/octet-stream", "text/x-" + d.name(), "TEXT/HTML; charset=utf-8", "text/html", ""}
	served := func(types ...string) string {
		t.Helper()
		m := &hosting.Manifest{Files: maps.Clone(m.Files)}
		for i, n := range []string{"/index.html", "/a.map"} {
			f := m.Files[n]
			f.ContentType = types[i]
			m.Files[n] = f
		}
		id, _, err := d.env.Upload(t.Context(), site, m, local)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	last := served("text/x-none", types[0])
	d.does("release", site, "typed", last)
	for i, k := range rand.Perm(len(types)) {
		one := types[(k+i)%len(types)]
		next := served(types[k], one)
		d.does("release", site, "typed", next)
		want := changes{release: next, changed: []string{"/a.map", "/index.html"}}
		if d.siteDiffType(site, last, "/a.map") == one {
			want.changed, want.unchanged = want.changed[1:], 1
		}
		siteDiffSays(d, "a rollback to other types", site, "typed", last, want)
		last = next
	}

	// A name is no way to write to the terminal. For a program it is as it is.
	odd := map[string]string{"index.html": "hello", "a\x1b[31m\nb.html": "x"}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "a\x1b[31m\nb.html"), nil, 0o600); err != nil {
		t.Skip("no such names here:", err)
	}
	d.does("deploy", site, d.folder(odd), "-no-release", "-channel", "live")
	m, _, err = hosting.Scan(d.folder(odd))
	if err != nil {
		t.Fatal(err)
	}
	out, err := siteDiff(d, site, "live", m.ID())
	want := siteDiffText(site, "live", m.ID(), changes{release: s.release, new: []string{`/a\u001b[31m\u000ab.html`}, gone: []string{"/a.map"}, unchanged: 1})
	if err != nil || out != want {
		t.Errorf("with a name that has control characters it prints\n%q\nwith the error %v, want\n%q", out, err, want)
	}
	var got struct{ New []string }
	if out, err := siteDiff(d, site, "live", m.ID(), "-json"); err != nil || json.Unmarshal([]byte(out), &got) != nil || !slices.Equal(got.New, []string{"/a\x1b[31m\nb.html"}) {
		t.Errorf("with a name that has control characters it prints %q as JSON, %v", out, err)
	}
}

// siteDiffType is the type of a file in a release.
func (d *dryRuns) siteDiffType(site, release, name string) string {
	d.Helper()
	m, err := d.env.Manifest(d.Context(), site, release)
	if err != nil {
		d.Fatal(err)
	}
	return m.Files[name].ContentType
}

// Whatever there is to a rule counts, and so does the order of the rules.
func TestHostingDiffOfEachPartOfARule(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello", "404.html": "no"})
	kinds := []string{"redirects", "rewrites", "headers"}
	// The first is the one that the others are like, but for one thing.
	like := [][]string{{
		`{"source": "/s", "destination": "/"}`, `{"source": "/t", "destination": "/"}`, `{"source": "/s", "destination": "/404"}`, `{"regex": "/s", "destination": "/"}`,
		`{"source": "/s", "destination": "/", "type": 302}`,
	}, {
		`{"source": "/s", "destination": "/index.html"}`, `{"source": "/t", "destination": "/index.html"}`, `{"source": "/s", "destination": "/404.html"}`, `{"regex": "/s", "destination": "/index.html"}`,
		`{"source": "/s", "function": "f"}`, `{"source": "/s", "function": "g"}`,
	}, {
		`{"source": "/s", "headers": [{"key": "X-A", "value": "1"}]}`, `{"source": "/t", "headers": [{"key": "X-A", "value": "1"}]}`, `{"regex": "/s", "headers": [{"key": "X-A", "value": "1"}]}`,
		`{"source": "/s", "headers": [{"key": "X-B", "value": "1"}]}`, `{"source": "/s", "headers": [{"key": "X-A", "value": "2"}]}`, `{"source": "/s", "headers": [{"key": "X-A", "value": "1"}, {"key": "X-B", "value": "1"}]}`,
		`{"source": "/s", "headers": [{"key": "X-A", "value": "1"}, {"key": "X-B", "value": "2"}]}`,
	}}
	type rules [3]string
	releases := map[rules]string{}
	release := func(r rules) string {
		t.Helper()
		if releases[r] == "" {
			var keys []string
			for i, k := range kinds {
				keys = append(keys, fmt.Sprintf(`%q: [%s]`, k, r[i]))
			}
			out := d.does("deploy", site, dir, "-no-release", "-json", "-config", d.file("{"+strings.Join(keys, ", ")+"}"))
			var said struct{ Release string }
			if err := json.Unmarshal([]byte(out), &said); err != nil || said.Release == "" {
				t.Fatalf("a deploy prints %q: %v", out, err)
			}
			releases[r] = said.Release
		}
		return releases[r]
	}
	compare := func(now, then rules) {
		t.Helper()
		want := changes{release: release(now), unchanged: 2}
		for i, k := range kinds {
			if now[i] != then[i] {
				want.rules = append(want.rules, k)
			}
		}
		to := release(then)
		if _, err := d.env.Release(t.Context(), site, "live", want.release, siteDiffOrigin()); err != nil {
			t.Fatal(err)
		}
		siteDiffSays(d, fmt.Sprintf("%q instead of %q", then, now), site, "live", to, want, to)
	}
	for i, variants := range like {
		first := variants[0]
		lists := []string{""}
		for _, v := range variants[1:] {
			lists = append(lists, v, first+", "+v, v+", "+first)
		}
		others := rules{like[0][0], like[1][0], like[2][0]}
		with := func(list string) rules {
			r := others
			r[i] = list
			return r
		}
		for k, list := range lists {
			compare(with(first), with(list))
			compare(with(list), with(lists[(k+1)%len(lists)]))
		}
	}
	for range 25 {
		var two [2]rules
		for i := range two[0] {
			for k := range two {
				if k == 1 && rand.IntN(3) == 0 {
					two[1][i] = two[0][i]
					continue
				}
				var some []string
				for _, n := range rand.Perm(len(like[i]))[:rand.IntN(4)] {
					some = append(some, like[i][n])
				}
				two[k][i] = strings.Join(some, ", ")
			}
		}
		compare(two[0], two[1])
	}
}

// Names with characters that a terminal acts on are spelled out, wherever a file is named.
func TestHostingDiffSpellsNamesOut(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	marks := []rune{0x7f, 0x061c, 0x200e, 0x200f, 0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069}
	for r := rune(1); r < 0x20; r++ {
		marks = append(marks, r)
	}
	for r := rune(0x80); r < 0xa0; r++ {
		marks = append(marks, r)
	}
	now, then := &hosting.Manifest{Files: map[string]hosting.File{}}, &hosting.Manifest{Files: map[string]hosting.File{}}
	want := changes{}
	printed := map[string]string{}
	for _, r := range marks {
		name := func(what string) string {
			raw := "/" + what + string(r) + ".html"
			printed[raw] = "/" + what + fmt.Sprintf(`\u%04x`, r) + ".html"
			return raw
		}
		file := func(text string) hosting.File {
			return hosting.File{Hash: fmt.Sprintf("%064x", text), Size: int64(len(text)), ContentType: "text/html; charset=utf-8"}
		}
		n, c, g := name("n"), name("c"), name("g")
		then.Files[n], want.new = file("x"), append(want.new, n)
		now.Files[c], then.Files[c], want.changed = file("x"), file("y"), append(want.changed, c)
		now.Files[g], want.gone = file("x"), append(want.gone, g)
	}
	put := func(m *hosting.Manifest) string {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.store.Put(t.Context(), d.env.ManifestKey(site, m.ID()), strings.NewReader(string(raw)), int64(len(raw)), "application/json"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.env.Release(t.Context(), site, "live", m.ID(), siteDiffOrigin()); err != nil {
			t.Fatal(err)
		}
		return m.ID()
	}
	first := siteDiffMadeUp() // makes the stream
	first.deploy(d, site)
	to := put(then)
	want.release = put(now)
	shown := changes{release: want.release}
	for _, l := range []struct{ from, to *[]string }{{&want.new, &shown.new}, {&want.changed, &shown.changed}, {&want.gone, &shown.gone}} {
		slices.Sort(*l.from)
		for _, n := range *l.from {
			*l.to = append(*l.to, printed[n])
		}
	}
	if out, err := siteDiff(d, site, "live"); err != nil || out != siteDiffText(site, "live", to, shown) {
		t.Errorf("with names that have control characters it prints\n%q\nwith the error %v, want\n%q", out, err, siteDiffText(site, "live", to, shown))
	}
	var got struct{ New, Changed, Gone []string }
	if out, err := siteDiff(d, site, "live", "-json"); err != nil || json.Unmarshal([]byte(out), &got) != nil ||
		!slices.Equal(got.New, want.new) || !slices.Equal(got.Changed, want.changed) || !slices.Equal(got.Gone, want.gone) {
		t.Errorf("with names that have control characters it prints %q as JSON, %v", out, err)
	}
}

// A large site has all of its files in it.
func TestHostingDiffOfALargeSite(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	a, b := siteDiffState{files: map[string]string{}}, siteDiffState{files: map[string]string{}}
	for i := range 2200 {
		name, text := fmt.Sprintf("%02d/%04d.html", i%50, i), fmt.Sprint(i)
		if i%4 != 0 {
			a.files[name] = text
		}
		if i%4 != 1 {
			b.files[name] = text + map[bool]string{true: "!"}[i%4 == 2]
		}
	}
	a.deploy(d, site)
	b.deploy(d, site)
	siteDiffSays(d, "2,200 files", site, "live", a.release, siteDiffWant(b, a))
}

// What isn't there is an error that says which.
func TestHostingDiffOfWhatIsNotThere(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site, other, preview := d.name(), d.name(), d.name()
	a, b, c := siteDiffMadeUp(), siteDiffMadeUp(), siteDiffMadeUp()
	a.deploy(d, site)
	b.deploy(d, site)
	c.deploy(d, other)
	missing := d.name()
	for _, release := range [][]string{nil, {a.release}, {c.release}, {"0123456789abcdef"}} {
		siteDiffRefuses(d, "a site that isn't there", append([]string{missing, "live"}, release...), missing)
		siteDiffRefuses(d, "a channel that isn't there", append([]string{site, missing}, release...), missing, site)
	}

	// Where nobody has deployed anything there is no stream, and there is none afterwards.
	empty := &dryRuns{removals: &removals{T: t, nats: d.nats, env: d.env}, store: d.store}
	empty.env.Env = "new" + d.env.Env
	siteDiffRefuses(empty, "an env without a stream", []string{site, "live"}, site, "live")
	siteDiffRefuses(empty, "an env without a stream", []string{site, "live", a.release}, site, "live")

	// A release is there by its whole id, for its own site.
	no := func(release string) {
		t.Helper()
		siteDiffRefuses(d, "a release that isn't there", []string{site, "live", release}, release)
	}
	for _, release := range []string{"0123456789abcdef", c.release, a.release[:15], a.release[1:], a.release + "0", a.release + ".json", "latest", "live", "1"} {
		no(release)
	}
	if up := strings.ToUpper(a.release); up != a.release {
		no(up)
	}
	siteDiffRefuses(d, "an empty release", []string{site, "live", ""}, "release")

	// Neither is a release before the first one, nor one from before a channel was taken down.
	siteDiffRefuses(d, "a site with one release", []string{other, "live"}, other, "live", "no earlier release")
	a.deploy(d, site, "-channel", preview)
	b.deploy(d, site, "-channel", preview)
	d.does("remove", site, preview)
	siteDiffRefuses(d, "a channel that was taken down", []string{site, preview}, site, preview)
	siteDiffRefuses(d, "a channel that was taken down", []string{site, preview, a.release}, site, preview)
	c = siteDiffMadeUp()
	c.deploy(d, site, "-channel", preview)
	siteDiffRefuses(d, "a channel that is back", []string{site, preview}, site, preview, "no earlier release")
	siteDiffSays(d, "a channel that is back, with a release", site, preview, b.release, siteDiffWant(c, b), b.release)

	// A preview that has ended isn't there either.
	d.does("release", site, preview, a.release)
	if _, err := d.env.ReleaseUntil(t.Context(), site, preview, b.release, time.Now().Add(-time.Minute).UTC().Truncate(time.Second), siteDiffOrigin()); err != nil {
		t.Fatal(err)
	}
	siteDiffRefuses(d, "a preview that has ended", []string{site, preview}, site, preview)
	siteDiffRefuses(d, "a preview that has ended", []string{site, preview, a.release}, site, preview)

	// One of the two may be gone from the store, or not be readable.
	siteDiffSays(d, "before that", site, "live", a.release, siteDiffWant(b, a))
	for _, r := range []string{a.release, b.release} {
		key := d.env.ManifestKey(site, r)
		was := d.store.objs[key]
		d.store.objs[key] = was[:len(was)/2]
		siteDiffRefuses(d, "a release that is cut off", []string{site, "live"})
		delete(d.store.objs, key)
		siteDiffRefuses(d, "a release that is gone from the store", []string{site, "live"}, r)
		siteDiffRefuses(d, "a release that is gone from the store", []string{site, "live", a.release}, r)
		d.store.objs[key] = was
	}
	d.store.down.Store(true)
	siteDiffRefuses(d, "a store that can't be read", []string{site, "live"}, errDryRunStore.Error())
	siteDiffRefuses(d, "a store that can't be read", []string{site, "live", a.release}, errDryRunStore.Error())
	d.store.down.Store(false)
}

// siteDiffFull is an output that takes so many bytes.
type siteDiffFull struct{ left int }

var errSiteDiffFull = errors.New("the disk is full")

func (w *siteDiffFull) Write(p []byte) (int, error) {
	if len(p) > w.left {
		n := w.left
		w.left = 0
		return n, errSiteDiffFull
	}
	w.left -= len(p)
	return len(p), nil
}

// What makes no sense is refused, and what can't be read or written is an error.
func TestHostingDiffRefuses(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	a, b := siteDiffMadeUp(), siteDiffMadeUp()
	a.deploy(d, site)
	b.deploy(d, site)
	for what, args := range map[string][]string{
		"no arguments": nil, "no channel": {site}, "one too many": {site, "live", a.release, b.release},
		"a site that can't have a name": {"My_Site", "live"}, "a channel that can't": {site, "PR 12"}, "every channel": {site, "*"}, "every site": {"*", "live"}, "no name": {"", "live"}, "no channel's name": {site, ""},
	} {
		siteDiffRefuses(d, what, args)
	}
	for _, name := range []string{"a-", "a.b", "a>", ">", "a/b", "a:b", "é", "a" + strings.Repeat("b", 63), "A", "a_b", "a\nb", "a\n", "a b", "a*", "$", "%61"} {
		if hosting.ValidName("site", name) == nil {
			t.Fatalf("%q can be a name", name)
		}
		for _, args := range [][]string{{name, "live"}, {site, name}, {name, "live", a.release}, {site, name, a.release}} {
			siteDiffRefuses(d, "what can't be a name", args)
		}
	}
	siteDiffRefuses(d, "with -dry-run", []string{site, "live", "-dry-run"}, "-dry-run")
	siteDiffRefuses(d, "with -expires", []string{site, "live", "-expires=7d"}, "-expires")
	for _, more := range [][]string{nil, {"-json"}} {
		all, err := siteDiff(d, append([]string{site, "live"}, more...)...)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{0, 1, len(all) / 2, len(all) - 1} {
			args := append([]string{"diff", site, "live", "-nats", d.nats, "-project", d.env.Project, "-env", d.env.Env}, more...)
			if err := hostingCmd(args, &siteDiffFull{left: n}, d.store); !errors.Is(err, errSiteDiffFull) {
				t.Errorf("hosting diff %q, with an output that takes %d bytes: %v, want %v", more, n, err, errSiteDiffFull)
			}
		}
	}
	// A NATS that can't say is no channel that isn't there.
	_, missing := d.hosting("diff", site, "missing")
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Shutdown)
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("no NATS server")
	}
	d.nats = s.ClientURL()
	for _, args := range [][]string{{site, "missing"}, {site, "missing", a.release}} {
		if out, err := d.hosting(append([]string{"diff"}, args...)...); err == nil || missing == nil || out != "" || err.Error() == missing.Error() {
			t.Errorf("with a NATS that has no streams it prints %q, %v, and for a channel that isn't there it says %v", out, err, missing)
		}
	}
	d.nats = "nats://127.0.0.1:1"
	if out, err := d.hosting("diff", site, "live"); err == nil || out != "" {
		t.Errorf("without NATS it prints %q, %v", out, err)
	}
}

// siteDiffMoving is a store that does something once, when the first release is read from it.
type siteDiffMoving struct {
	hosting.Blobs
	once sync.Once
	do   func()
}

func (s *siteDiffMoving) Get(ctx context.Context, key string) ([]byte, error) {
	s.once.Do(s.do)
	return s.Blobs.Get(ctx, key)
}

// If the channel moves meanwhile, all of it is still about one and the same pair of releases.
func TestHostingDiffWhileTheChannelMoves(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	a, b, c := siteDiffMadeUp(), siteDiffMadeUp(), siteDiffMadeUp()
	c.deploy(d, site, "-no-release")
	a.deploy(d, site)
	b.deploy(d, site)
	store := &siteDiffMoving{Blobs: d.store, do: func() { d.does("release", site, "live", c.release) }}
	var out strings.Builder
	err := hostingCmd([]string{"diff", site, "live", "-nats", d.nats, "-project", d.env.Project, "-env", d.env.Env}, &out, store)
	before, after := siteDiffText(site, "live", a.release, siteDiffWant(b, a)), siteDiffText(site, "live", b.release, siteDiffWant(c, b))
	if err != nil || out.String() != before && out.String() != after {
		t.Errorf("while the channel moves it prints\n%swith the error %v, want\n%sor\n%s", out.String(), err, before, after)
	}
}

// The program itself reads from the env's bucket, with the keys that a rollback needs, and only reads.
func TestHostingDiffReadsFromTheBucket(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	a, b := siteDiffMadeUp(), siteDiffMadeUp()
	a.deploy(d, site)
	b.deploy(d, site)
	var mu sync.Mutex
	var asked []string
	bucket := "/pictures/"
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		key := strings.TrimPrefix(r.URL.Path, bucket)
		mu.Unlock()
		raw, err := d.store.memBlobs.Get(r.Context(), key)
		if err != nil {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>no such key</Message></Error>`)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(s3.Close)
	args := []string{"hosting", "diff", site, "live", "-nats", d.nats, "-project", d.env.Project, "-env", d.env.Env, "-s3-endpoint", s3.URL, "-s3-bucket", "pictures"}
	keys := []string{"S3_ACCESS_KEY_ID=key", "S3_SECRET_ACCESS_KEY=secret"}
	before := d.still()
	out, errs, err := d.program(keys, args...)
	if want := siteDiffText(site, "live", a.release, siteDiffWant(b, a)); err != nil || out != want {
		t.Errorf("the program prints\n%s%s%v, want\n%s", out, errs, err, want)
	}
	if out, errs, err := d.program(keys, append(args, "0123456789abcdef")...); err == nil || out != "" || !strings.Contains(errs, "0123456789abcdef") {
		t.Errorf("with a release that isn't there the program prints %q and %q, %v", out, errs, err)
	}
	mu.Lock()
	for _, a := range asked {
		if !strings.HasPrefix(a, "GET /pictures/") && !strings.HasPrefix(a, "HEAD /pictures/") {
			t.Errorf("it asked the bucket for %s", a)
		}
	}
	mu.Unlock()
	// Without a name for it, it is the env's own bucket.
	mu.Lock()
	asked, bucket = nil, "/fb-"+d.env.Project+"-"+d.env.Env+"/"
	mu.Unlock()
	if out, errs, err := d.program(keys, args[:len(args)-2]...); err != nil || out != siteDiffText(site, "live", a.release, siteDiffWant(b, a)) {
		t.Errorf("without -s3-bucket the program prints\n%s%s%v", out, errs, err)
	}
	mu.Lock()
	for _, a := range asked {
		if !strings.HasPrefix(a, "GET "+bucket) && !strings.HasPrefix(a, "HEAD "+bucket) {
			t.Errorf("without -s3-bucket it asked for %s", a)
		}
	}
	mu.Unlock()
	for _, some := range [][]string{nil, keys[:1], keys[1:]} {
		if out, errs, err := d.program(some, args...); err == nil || out != "" || !strings.Contains(errs, "S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set") {
			t.Errorf("without keys but %q the program prints %q and %q, %v, want what a rollback says", some, out, errs, err)
		}
	}
	if after := d.still(); after != before {
		t.Errorf("it has changed something:\n%s\nand then\n%s", before, after)
	}
}

func TestHostingDiffIsInTheHelp(t *testing.T) {
	t.Parallel()
	d := &dryRuns{removals: &removals{T: t}}
	if out, errs, _ := d.program(nil, "hosting", "-h"); !strings.Contains(out+errs, "diff <site> <channel> [release]") {
		t.Errorf("flyerbase hosting -h doesn't have diff <site> <channel> [release]:\n%s%s", out, errs)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "hosting.md"))
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(raw), "")
	for what, line := range map[string]string{"by itself": `(?m)^(\$ )?flyerbase hosting diff [a-z-]+ live *(#.*)?$`, "with a release": `(?m)^(\$ )?flyerbase hosting diff [a-z-]+ live [0-9a-f]{16} *(#.*)?$`} {
		if !regexp.MustCompile(line).MatchString(shown) {
			t.Errorf("docs/hosting.md has no line with flyerbase hosting diff SITE live %s", what)
		}
	}
}

// What a person sees before a rollback, and after it.
func TestHostingDiffDemo(t *testing.T) {
	d := newDryRuns(t)
	web := d.server()
	page := func() string {
		_, body := d.ask(web, d.at("shop", "live"), "/", "")
		return body
	}
	summer := siteDiffState{files: map[string]string{"index.html": "<h1>Summer sale</h1>", "about.html": "About us", "summer.html": "Swimsuits"}, rules: [4]int{1}}
	winter := siteDiffState{files: map[string]string{"index.html": "<h1>Winter sale</h1>", "about.html": "About us", "winter.html": "Coats"}, rules: [4]int{2}}
	summer.deploy(d, "shop")
	winter.deploy(d, "shop")
	shows := func(s siteDiffState) {
		d.until("the release is served", func() string {
			if p := page(); p != s.files["index.html"] {
				return p
			}
			return ""
		})
		fmt.Printf("\nhttp://%s/ shows: %s\n", d.at("shop", "live"), page())
	}
	shows(winter)
	out, err := siteDiff(d, "shop", "live")
	fmt.Printf("\n$ flyerbase hosting diff shop live\n%s", out)
	if err != nil {
		fmt.Println(err)
	}
	if want := siteDiffText("shop", "live", summer.release, siteDiffWant(winter, summer)); err != nil || out != want {
		t.Errorf("want\n%s", want)
	}
	shows(winter)
	fmt.Printf("\n$ flyerbase hosting rollback shop live\n%s", d.does("rollback", "shop", "live"))
	shows(summer)
}
