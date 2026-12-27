package main

import (
	"bytes"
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
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
)

// These tests stand on those of flyerbase hosting remove (hosting_remove_test.go), whose sites
// and servers they use.

// dryRunArgs is the variable with which this test's own program is flyerbase, with the
// arguments in it.
const dryRunArgs = "FLYERBASE_TEST_HOSTING_DRY_RUN_ARGS"

func init() {
	if args, ok := os.LookupEnv(dryRunArgs); ok {
		os.Args = append(os.Args[:1:1], strings.Split(args, "\n")...)
		main()
		os.Exit(0)
	}
}

// dryRunStore counts what is written to it, and can refuse to be read.
type dryRunStore struct {
	*memBlobs
	puts atomic.Int64
	down atomic.Bool
}

var errDryRunStore = errors.New("the store takes a nap")

func (s *dryRunStore) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	s.puts.Add(1)
	return s.memBlobs.Put(ctx, key, body, size, contentType)
}

func (s *dryRunStore) Get(ctx context.Context, key string) ([]byte, error) {
	if s.down.Load() {
		return nil, errDryRunStore
	}
	return s.memBlobs.Get(ctx, key)
}

// dryRuns are sites that somebody asks about before they deploy.
type dryRuns struct {
	*removals
	store *dryRunStore
	asked int
}

func newDryRuns(t *testing.T) *dryRuns {
	t.Helper()
	r := newRemovals(t)
	s := &dryRunStore{memBlobs: r.blobs.memBlobs}
	r.env.Blobs = s
	return &dryRuns{removals: r, store: s}
}

// hosting is flyerbase hosting ARGS.
func (d *dryRuns) hosting(args ...string) (string, error) {
	var out bytes.Buffer
	err := hostingCmd(append(args, "-nats", d.nats, "-project", d.env.Project, "-env", d.env.Env), &out, d.store)
	return out.String(), err
}

// program is flyerbase ARGS as a program of its own, with these variables and no other keys.
func (d *dryRuns) program(env []string, args ...string) (stdout, stderr string, err error) {
	d.Helper()
	self, err := os.Executable()
	if err != nil {
		d.Fatal(err)
	}
	cmd := exec.CommandContext(d.Context(), self)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + d.TempDir(), "TMPDIR=" + d.TempDir(), dryRunArgs + "=" + strings.Join(args, "\n")}, env...)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	return out.String(), errs.String(), err
}

func (d *dryRuns) does(args ...string) string {
	d.Helper()
	out, err := d.hosting(args...)
	if err != nil {
		d.Fatalf("flyerbase hosting %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// folder is a directory with these files.
func (d *dryRuns) folder(files map[string]string) string {
	d.Helper()
	dir := d.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(body), 0o600)); err != nil {
			d.Fatal(err)
		}
	}
	return dir
}

// file is a file with this text, such as a firebase.json.
func (d *dryRuns) file(text string) string {
	d.Helper()
	return filepath.Join(d.folder(map[string]string{"firebase.json": text}), "firebase.json")
}

// serving is the release that a channel serves.
func (d *dryRuns) serving(site, channel string) string {
	d.Helper()
	p, err := d.env.Current(d.Context(), site, channel)
	if err != nil {
		d.Fatal(err)
	}
	return p.Release
}

// still is all that a deploy could change: the store, and the stream with its events. It
// changes with everything that is written, also with the same again.
func (d *dryRuns) still() string {
	d.Helper()
	d.store.mu.Lock()
	objects := fmt.Sprint(d.store.puts.Load(), " writes, ", len(d.store.objs), " objects")
	d.store.mu.Unlock()
	names := []string{}
	streams := d.env.JS.StreamNames(d.Context())
	for n := range streams.Name() {
		names = append(names, n)
	}
	if err := streams.Err(); err != nil {
		d.Fatal(err)
	}
	slices.Sort(names)
	s, err := d.env.JS.Stream(d.Context(), d.env.Stream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Sprint(objects, ", streams ", names)
	}
	if err != nil {
		d.Fatal(err)
	}
	i := s.CachedInfo()
	return fmt.Sprintf("%s, streams %v, made at %s, as %+v, %d events up to %d", objects, names, i.Created, i.Config, i.State.Msgs, i.State.LastSeq)
}

// dry is flyerbase hosting deploy ARGS -dry-run, which may change nothing, whatever it says.
// As every flag of the command it may stand anywhere.
func (d *dryRuns) dry(args ...string) (string, error) {
	d.Helper()
	before := d.still()
	d.asked++
	var with []string
	switch args := append([]string{"deploy"}, args...); d.asked % 4 {
	case 0:
		with = append([]string{"-dry-run"}, args...)
	case 1:
		with = slices.Concat(args, []string{"-dry-run"})
	case 2:
		with = slices.Concat(args, []string{"-dry-run=true"})
	case 3:
		with = append([]string{"deploy", "--dry-run"}, args[1:]...)
	}
	out, err := d.hosting(with...)
	if after := d.still(); after != before {
		d.Fatalf("a dry run of deploy %s has changed something:\n%s\nand then\n%s", strings.Join(args, " "), before, after)
	}
	return out, err
}

// changes is what a deploy would change.
type changes struct {
	release            string // what the channel serves, if anything
	new, changed, gone []string
	rules              []string
	unchanged          int
}

// text is how the changes are printed for people.
func (c changes) text(site, channel string) string {
	var b strings.Builder
	if c.release == "" {
		fmt.Fprintf(&b, "%s/%s serves nothing now:\n", site, channel)
	} else {
		fmt.Fprintf(&b, "%s/%s compared with release %s:\n", site, channel, c.release)
	}
	for _, n := range c.new {
		fmt.Fprintf(&b, "new file: %s\n", n)
	}
	for _, n := range c.changed {
		fmt.Fprintf(&b, "changed file: %s\n", n)
	}
	for _, n := range c.gone {
		fmt.Fprintf(&b, "gone file: %s\n", n)
	}
	if len(c.rules) > 0 {
		fmt.Fprintf(&b, "changed rules: %s\n", strings.Join(c.rules, ", "))
	}
	if len(c.new)+len(c.changed)+len(c.gone)+len(c.rules) == 0 {
		b.WriteString("nothing would change\n")
	}
	fmt.Fprintf(&b, "unchanged files: %d\nNothing was deployed.\n", c.unchanged)
	return b.String()
}

// json is how they are printed for a program.
func (c changes) json(site, channel string) map[string]any {
	list := func(names []string) []any {
		out := []any{}
		for _, n := range names {
			out = append(out, n)
		}
		return out
	}
	out := map[string]any{"site": site, "channel": channel, "new": list(c.new), "changed": list(c.changed), "gone": list(c.gone),
		"rules": list(c.rules), "unchanged": float64(c.unchanged)}
	if c.release != "" {
		out["release"] = c.release
	}
	return out
}

// leftOut is the line that a deploy begins with where the config has it leave files out. A
// dry run may do so too.
const leftOut = "left out by the config's ignore list: "

// would checks what a dry run of a deploy says, for people and for a program.
func (d *dryRuns) would(what, site, channel, dir, config string, want changes, more ...string) {
	d.Helper()
	args := append([]string{site, dir, "-channel", channel}, more...)
	if channel == "live" {
		args = append([]string{site, dir}, more...)
	}
	if config != "" {
		args = append(args, "-config", d.file(config))
	}
	out, err := d.dry(args...)
	if err != nil {
		d.Errorf("%s: %v", what, err)
		return
	}
	if first, rest, _ := strings.Cut(out, "\n"); strings.HasPrefix(first, leftOut) {
		out = rest
	}
	if text := want.text(site, channel); out != text {
		d.Errorf("%s: it prints\n%swant\n%s", what, out, text)
	}
	if out, err = d.dry(append(args, "-json")...); err != nil {
		d.Errorf("%s, with -json: %v", what, err)
		return
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		d.Errorf("%s: with -json it prints %q: %v", what, out, err)
	} else if text := want.json(site, channel); !reflect.DeepEqual(got, text) {
		d.Errorf("%s: with -json it prints\n%v\nwant\n%v", what, got, text)
	}
}

func TestDeployDryRunSaysWhatWouldChange(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site, preview := d.name(), d.name()
	before := map[string]string{"index.html": "Our shop", "about.html": "About us", "summer.html": "The sale", "img/logo.svg": "<svg/>", "img/old.svg": "<svg></svg>", "B.html": "b", "a b.html": "a b"}
	config := `{"hosting": {"public": "dist", "redirects": [{"source": "/shop", "destination": "/"}], "rewrites": [{"source": "/api/**", "function": "hello"}],
		"headers": [{"source": "**", "headers": [{"key": "X-Shop", "value": "1"}]}]}}`
	d.does("deploy", site, d.folder(before), "-config", d.file(config))
	first := d.serving(site, "live")

	after := maps.Clone(before)
	delete(after, "summer.html")
	delete(after, "img/old.svg")
	after["index.html"], after["img/logo.svg"] = "Our new shop", "<SVG/>" // which is as long as before
	after["winter.html"], after["img/a/b.svg"], after["C.html"], after["über uns.html"] = "The sale", "", "c", "Wir"
	now := d.folder(after)
	other := `{"hosting": {"public": "dist", "redirects": [{"source": "/shop", "destination": "/", "type": 302}], "rewrites": [{"source": "/api/**", "function": "hello"}],
		"headers": [{"source": "**", "headers": [{"key": "X-Shop", "value": "2"}]}]}}`
	want := changes{release: first, new: []string{"/C.html", "/img/a/b.svg", "/winter.html", "/über uns.html"}, changed: []string{"/img/logo.svg", "/index.html"},
		gone: []string{"/img/old.svg", "/summer.html"}, unchanged: 3}
	d.would("with other files", site, "live", now, config, want)
	want.rules = []string{"redirects", "headers"}
	d.would("with other files and rules", site, "live", now, other, want)
	want.rules = []string{"redirects", "rewrites", "headers"}
	d.would("without the rules", site, "live", now, "", want)

	// Each channel by what it serves itself, whatever the others do.
	d.does("deploy", site, now, "-channel", preview, "-config", d.file(other))
	second := d.serving(site, preview)
	all := changes{release: second, unchanged: len(after)}
	d.would("the same again", site, preview, now, other, all)
	d.would("the same again, for an end that it sets anew", site, preview, now, other, all, "-expires", "7d")
	back := changes{release: second, new: want.gone, changed: want.changed, gone: want.new, rules: []string{"redirects", "headers"}, unchanged: 3}
	d.would("the other way", site, preview, d.folder(before), config, back)
	d.would("the first one again", site, "live", d.folder(before), config, changes{release: first, unchanged: len(before)})
	// What it says of a deploy that uploads only is open, but it uploads nothing.
	_, _ = d.dry(site, now, "-no-release")

	// By what it serves now, and not by what was deployed last.
	d.does("deploy", site, now, "-config", d.file(other))
	d.does("rollback", site, "live")
	want.rules = []string{"redirects", "headers"}
	d.would("after a rollback", site, "live", now, other, want)
	d.does("release", site, preview, first)
	d.would("after a release by its id", site, preview, now, other, want)

	// What it says is what the deploy does then.
	d.does("deploy", site, now, "-config", d.file(other))
	d.would("after the deploy", site, "live", now, other, all)
}

// A large site has all of its files in it.
func TestDeployDryRunOfALargeSite(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	was, will := map[string]string{}, map[string]string{}
	var want changes
	for i := range 2200 {
		name, text := fmt.Sprintf("%02d/%04d.html", i%50, i), fmt.Sprint(i)
		switch i % 4 {
		case 0:
			will[name] = text
			want.new = append(want.new, "/"+name)
		case 1:
			was[name], will[name] = text, text+"!"
			want.changed = append(want.changed, "/"+name)
		case 2:
			was[name] = text
			want.gone = append(want.gone, "/"+name)
		case 3:
			was[name], will[name] = text, text
			want.unchanged++
		}
	}
	for _, names := range [][]string{want.new, want.changed, want.gone} {
		slices.Sort(names)
	}
	d.does("deploy", site, d.folder(was))
	want.release = d.serving(site, "live")
	d.would("2,200 files", site, "live", d.folder(will), "", want)
}

// However files come and go, it says so.
func TestDeployDryRunOfAnySite(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	names := []string{"a", "a.html", "a/index.html", "a/b/c.txt", "Ab.html", "b.css", "b.css.map", "a-b.html", "a b", "é.html", "z/z/z.js", "0.json", "~x.html", "x%20y.html"}
	texts := []string{"", "one", "two", "one ", "\x00\x01", "<h1>one</h1>"}
	files, release := map[string]string{}, ""
	for range 25 {
		was := maps.Clone(files)
		for _, n := range names {
			if n == "a" && (rand.IntN(2) == 0 || slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(f string) bool { return strings.HasPrefix(f, "a/") })) {
				delete(files, n)
				continue // a file and a directory don't share a name
			}
			if _, ok := files["a"]; ok && strings.HasPrefix(n, "a/") {
				continue
			}
			switch rand.IntN(4) {
			case 0:
				files[n] = texts[rand.IntN(len(texts))]
			case 1:
				delete(files, n)
			}
		}
		files["index.html"] = texts[rand.IntN(len(texts))]
		want := changes{release: release}
		for _, n := range slices.Sorted(maps.Keys(files)) {
			switch text, ok := was[n]; {
			case !ok:
				want.new = append(want.new, "/"+n)
			case text != files[n]:
				want.changed = append(want.changed, "/"+n)
			default:
				want.unchanged++
			}
		}
		for _, n := range slices.Sorted(maps.Keys(was)) {
			if _, ok := files[n]; !ok {
				want.gone = append(want.gone, "/"+n)
			}
		}
		dir := d.folder(files)
		d.would(fmt.Sprintf("%q instead of %q", files, was), site, "live", dir, "", want)
		d.does("deploy", site, dir)
		release = d.serving(site, "live")
		if d.Failed() {
			return
		}
	}
}

func TestDeployDryRunSaysWhichRulesWouldChange(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	dir := d.folder(map[string]string{"index.html": "hello", "404.html": "no"})
	const (
		shop, sale = `{"source": "/shop", "destination": "/"}`, `{"source": "/sale", "destination": "/"}`
		api, app   = `{"source": "/api/**", "function": "hello"}`, `{"source": "**", "destination": "/index.html"}`
		one, two   = `{"source": "**", "headers": [{"key": "X-A", "value": "1"}]}`, `{"source": "**", "headers": [{"key": "X-A", "value": "2"}]}`
	)
	rules := func(redirects, rewrites, headers string) string {
		return fmt.Sprintf(`{"redirects": [%s], "rewrites": [%s], "headers": [%s]}`, redirects, rewrites, headers)
	}
	for i, c := range []struct {
		was, will string
		want      []string
	}{
		{"", "", nil},
		{"", "{}", nil},
		{"{}", "", nil},
		{"", rules("", "", ""), nil},
		{rules("", "", ""), `{"hosting": {}}`, nil},
		{rules(shop, api, one), `{"hosting": ` + rules(shop, api, one) + `}`, nil},
		{"", rules(shop, "", ""), []string{"redirects"}},
		{rules("", app, ""), "", []string{"rewrites"}},
		{rules("", "", one), rules("", "", ""), []string{"headers"}},
		{rules(shop, app, one), rules(sale, app, one), []string{"redirects"}},
		{rules(shop, app, one), rules(shop, api, one), []string{"rewrites"}},
		{rules(shop, app, one), rules(shop, app, two), []string{"headers"}},
		{rules(shop, app, one), rules(shop+","+sale, app, one), []string{"redirects"}},
		{rules(shop+","+sale, app, one), rules(sale+","+shop, app, one), []string{"redirects"}}, // the first that fits is the one that counts
		{rules(shop, api+","+app, one), rules(shop, app+","+api, one), []string{"rewrites"}},
		{rules(shop, app, one+","+two), rules(shop, app, two+","+one), []string{"headers"}},
		{rules("", api, one+","+two), rules("", app, one), []string{"rewrites", "headers"}},
		{"", rules(shop, app, one), []string{"redirects", "rewrites", "headers"}},
		{rules(shop, app, one), "", []string{"redirects", "rewrites", "headers"}},
		// Whatever there is to a rule counts.
		{rules(shop, "", ""), rules(`{"regex": "/shop", "destination": "/"}`, "", ""), []string{"redirects"}},
		{rules(shop, "", ""), rules(`{"source": "/shop", "destination": "/sale"}`, "", ""), []string{"redirects"}},
		{rules(`{"source": "/shop", "destination": "/", "type": 301}`, "", ""), rules(`{"source": "/shop", "destination": "/", "type": 302}`, "", ""), []string{"redirects"}},
		{rules("", api, ""), rules("", `{"source": "/api/**", "function": "bye"}`, ""), []string{"rewrites"}},
		{rules("", api, ""), rules("", `{"source": "/api/**", "destination": "/index.html"}`, ""), []string{"rewrites"}},
		{rules("", app, ""), rules("", `{"source": "**", "destination": "/404.html"}`, ""), []string{"rewrites"}},
		{rules("", app, ""), rules("", `{"regex": ".*", "destination": "/index.html"}`, ""), []string{"rewrites"}},
		{rules("", "", one), rules("", "", `{"source": "/a/**", "headers": [{"key": "X-A", "value": "1"}]}`), []string{"headers"}},
		{rules("", "", one), rules("", "", `{"regex": ".*", "headers": [{"key": "X-A", "value": "1"}]}`), []string{"headers"}},
		{rules("", "", one), rules("", "", `{"source": "**", "headers": [{"key": "X-B", "value": "1"}]}`), []string{"headers"}},
		{rules("", "", one), rules("", "", `{"source": "**", "headers": [{"key": "X-A", "value": "1"}, {"key": "X-B", "value": "1"}]}`), []string{"headers"}},
		{rules("", "", `{"source": "**", "headers": [{"key": "X-A", "value": "1"}, {"key": "X-B", "value": "1"}]}`),
			rules("", "", `{"source": "**", "headers": [{"key": "X-A", "value": "1"}, {"key": "X-B", "value": "2"}]}`), []string{"headers"}},
		{rules(shop+","+sale, api+","+app, one+","+two), rules(shop, api, one), []string{"redirects", "rewrites", "headers"}},
		{rules(shop, api, one), rules(shop, api+","+app, one+","+two), []string{"rewrites", "headers"}},
	} {
		site := fmt.Sprintf("site-%d", i)
		args := []string{"deploy", site, dir}
		if c.was != "" {
			args = append(args, "-config", d.file(c.was))
		}
		d.does(args...)
		d.would(fmt.Sprintf("%s instead of %s", c.will, c.was), site, "live", dir, c.will, changes{release: d.serving(site, "live"), rules: c.want, unchanged: 2})
	}

	// A config may have a trailingSlash by now. That is one more setting that decides what visitors get.
	if _, err := hosting.ParseConfig([]byte(`{"trailingSlash": true}`)); err != nil {
		return
	}
	slash := func(want bool) string {
		return fmt.Sprintf(`{"trailingSlash": %t, "redirects": [%s]}`, want, shop)
	}
	for i, c := range []struct {
		was, will string
		want      []string
	}{
		{slash(true), slash(true), nil},
		{slash(false), `{"hosting": ` + slash(false) + `}`, nil},
		{slash(true), slash(false), []string{"trailingSlash"}},
		{slash(false), rules(shop, "", ""), []string{"trailingSlash"}}, // without one, addresses stay as they are
		{rules(shop, "", ""), slash(true), []string{"trailingSlash"}},
		{"", slash(false), []string{"redirects", "trailingSlash"}},
	} {
		site := fmt.Sprintf("slash-%d", i)
		args := []string{"deploy", site, dir}
		if c.was != "" {
			args = append(args, "-config", d.file(c.was))
		}
		d.does(args...)
		d.would(fmt.Sprintf("%s instead of %s", c.will, c.was), site, "live", dir, c.will, changes{release: d.serving(site, "live"), rules: c.want, unchanged: 2})
	}
}

// A preview that ends some day serves its release until then.
func TestDeployDryRunOfAPreviewThatEnds(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	was, will := d.folder(map[string]string{"index.html": "hello", "a.html": "a"}), d.folder(map[string]string{"index.html": "hello", "b.html": "b"})
	d.does("deploy", site, was, "-channel", "pr-1", "-expires", "7d")
	now := changes{release: d.serving(site, "pr-1"), new: []string{"/b.html"}, gone: []string{"/a.html"}, unchanged: 1}
	d.would("a preview that ends in a week", site, "pr-1", will, "", now)
	d.would("a preview that ends in a week, with another end", site, "pr-1", will, "", now, "-expires", "30m")
	d.would("a preview that ends in a week, as it is", site, "pr-1", was, "", changes{release: now.release, unchanged: 2})

	origin := event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test", Sensitivity: event.Internal}
	end := time.Now().Add(2 * time.Second).UTC().Truncate(time.Second)
	if _, err := d.env.ReleaseUntil(t.Context(), site, "pr-2", now.release, end, origin); err != nil {
		t.Fatal(err)
	}
	if out, err := d.dry(site, will, "-channel", "pr-2"); time.Now().Before(end) && (err != nil || out != now.text(site, "pr-2")) {
		t.Errorf("just before a preview's end: %v, it prints\n%swant\n%s", err, out, now.text(site, "pr-2"))
	}
	time.Sleep(time.Until(end.Add(50 * time.Millisecond)))
	d.would("just after a preview's end", site, "pr-2", will, "", changes{new: []string{"/b.html", "/index.html"}})
}

// A channel that serves nothing has none of the files yet, whatever was there once.
func TestDeployDryRunOfAChannelThatServesNothing(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello", "a/b.html": "b"})
	config := `{"redirects": [{"source": "/shop", "destination": "/"}]}`
	want := changes{new: []string{"/a/b.html", "/index.html"}}
	d.would("a site that isn't there", site, "live", dir, "", want)
	d.does("deploy", site, dir)
	d.would("a preview that isn't there", site, "pr-1", dir, "", want)
	d.would("a site that isn't there, beside one that is", d.name(), "live", dir, "", want)
	d.does("deploy", site, dir, "-channel", "pr-2")
	d.does("remove", site, "pr-2")
	d.would("a preview that was taken down", site, "pr-2", dir, "", want)
	origin := event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test", Sensitivity: event.Internal}
	if _, err := d.env.ReleaseUntil(t.Context(), site, "pr-3", d.serving(site, "live"), time.Now().Add(-time.Minute).UTC().Truncate(time.Second), origin); err != nil {
		t.Fatal(err)
	}
	d.would("a preview that has ended", site, "pr-3", dir, "", want)
	const rewrites, headers = `"rewrites": [{"source": "/api/**", "function": "hello"}]`, `"headers": [{"source": "**", "headers": [{"key": "X-A", "value": "1"}]}]`
	all := `{"redirects": [{"source": "/shop", "destination": "/"}], ` + rewrites + `, ` + headers + `}`
	for _, c := range []struct {
		config string
		rules  []string
	}{
		{config, []string{"redirects"}}, {"{" + rewrites + "}", []string{"rewrites"}}, {"{" + headers + "}", []string{"headers"}},
		{all, []string{"redirects", "rewrites", "headers"}}, {`{"redirects": [], "rewrites": [], "headers": []}`, nil},
	} {
		want.rules = c.rules
		d.would("a preview that was taken down, with "+c.config, site, "pr-2", dir, c.config, want)
		d.would("a preview that has ended, with "+c.config, site, "pr-3", dir, c.config, want)
		d.would("a site that isn't there, with "+c.config, d.name(), "live", dir, c.config, want)
	}

	// Where nobody has deployed anything yet, there isn't even a stream, and there is none afterwards.
	empty := &dryRuns{removals: &removals{T: t, nats: d.nats, env: d.env}, store: d.store}
	empty.env.Env = "new" + d.env.Env
	want.rules = []string{"redirects", "rewrites", "headers"}
	empty.would("an env without a stream", site, "live", dir, all, want)
}

// It goes by the same files as the deploy, and by how they are served.
func TestDeployDryRunTakesTheFilesThatADeployTakes(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello", "drafts/next.html": "not yet", ".env": "secret", ".git/config": "x", "node_modules/a.js": "a", "a.map": "m", "a/b.map": "m"})
	if err := os.Symlink(filepath.Join(dir, "index.html"), filepath.Join(dir, "link.html")); err != nil {
		t.Fatal(err)
	}
	d.would("without a config", site, "live", dir, "", changes{new: []string{"/a.map", "/a/b.map", "/drafts/next.html", "/index.html", "/node_modules/a.js"}})
	d.would("with Firebase's own list", site, "live", dir, `{"hosting": {}}`, changes{new: []string{"/a.map", "/a/b.map", "/drafts/next.html", "/index.html"}})
	ignore := `{"hosting": {"ignore": ["drafts/**", "*.map", "**/node_modules/**"]}}`
	d.would("with a list", site, "live", dir, ignore, changes{new: []string{"/a/b.map", "/index.html"}})
	d.does("deploy", site, dir)
	d.would("after a deploy of all", site, "live", dir, ignore,
		changes{release: d.serving(site, "live"), gone: []string{"/a.map", "/drafts/next.html", "/node_modules/a.js"}, unchanged: 2})

	// The same bytes as another type are another answer.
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
	d.does("release", site, "live", id)
	d.would("where one had another type", site, "live", dir, "", changes{release: id, changed: []string{"/a.map"}, unchanged: 4})
}

func TestDeployDryRunRefusesWhatADeployDoes(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello"})
	d.does("deploy", site, dir)
	large := d.folder(map[string]string{"index.html": "hello", "film.mp4": ""})
	if err := os.Truncate(filepath.Join(large, "film.mp4"), hosting.MaxFile+1); err != nil {
		t.Fatal(err)
	}
	some, fewer := d.folder(map[string]string{"index.html": "hello", "a.map": "m"}), d.file(`{"hosting": {"ignore": ["*.map"]}}`)
	for what, args := range map[string][]string{
		"no directory":                   {site},
		"one argument too many":          {site, dir, "live"},
		"a directory that isn't there":   {site, filepath.Join(dir, "dist")},
		"a directory without files":      {site, d.folder(nil)},
		"a file that is too large":       {site, large},
		"a site that can't have a name":  {"My_Site", dir},
		"a channel that can't":           {site, dir, "-channel", "PR 12"},
		"neither of the two":             {"My_Site", dir, "-channel", "PR 12"},
		"a site without a name":          {"", dir},
		"a channel without one":          {site, dir, "-channel", ""},
		"a config that isn't there":      {site, dir, "-config", filepath.Join(dir, "firebase.json")},
		"a config that isn't JSON":       {site, dir, "-config", d.file(`{"redirects": [`)},
		"a config with a word":           {site, dir, "-config", d.file(`{"redirect": []}`)},
		"a redirect to nowhere":          {site, dir, "-config", d.file(`{"hosting": {"redirects": [{"source": "/shop"}]}}`)},
		"a pattern that can't be":        {site, dir, "-config", d.file(`{"rewrites": [{"regex": "(", "destination": "/index.html"}]}`)},
		"a header that can't be set":     {site, dir, "-config", d.file(`{"headers": [{"source": "**", "headers": [{"key": "ETag", "value": "1"}]}]}`)},
		"an ignore list that can't":      {site, dir, "-config", d.file(`{"hosting": {"ignore": ["!drafts/**"]}}`)},
		"an ignore list of everything":   {site, dir, "-config", d.file(`{"hosting": {"ignore": ["**"]}}`)},
		"a site, with files left out":    {"My_Site", some, "-config", fewer},
		"a channel, with files left out": {site, some, "-channel", "PR 12", "-config", fewer},
		"an end for live":                {site, dir, "-expires", "7d"},
		"an end that is none":            {site, dir, "-channel", "pr-1", "-expires", "7"},
		"an end that is empty":           {site, dir, "-channel", "pr-1", "-expires", ""},
		"an end at once":                 {site, dir, "-channel", "pr-1", "-expires", "0m"},
		"an end that is too far":         {site, dir, "-channel", "pr-1", "-expires", "99999999999d"},
		"an end for no release":          {site, dir, "-channel", "pr-1", "-expires", "7d", "-no-release"},
		"a flag that isn't there":        {site, dir, "-draft"},
	} {
		for _, more := range [][]string{nil, {"-json"}} {
			args := append(slices.Clone(args), more...)
			said, got := d.dry(args...)
			_, want := d.hosting(append([]string{"deploy"}, args...)...)
			if want == nil {
				t.Fatalf("%s %v: the deploy doesn't refuse it", what, more)
			}
			if got == nil || got.Error() != want.Error() || said != "" {
				t.Errorf("%s %v: the dry run says %q and %v, want only %v", what, more, said, got, want)
			}
		}
	}
}

// Where it can't tell what the channel serves, it says so, and not that everything is new.
func TestDeployDryRunSaysWhenItCantTell(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello", "a.map": "m"})
	d.does("deploy", site, dir)
	release := d.serving(site, "live")
	fewer := d.file(`{"hosting": {"ignore": ["*.map"]}}`)
	fails := func(what, want string) {
		t.Helper()
		for _, more := range [][]string{nil, {"-json"}, {"-config", fewer}, {"-config", fewer, "-json"}} {
			if out, err := d.dry(append([]string{site, dir}, more...)...); err == nil || !strings.Contains(err.Error(), want) || out != "" {
				t.Errorf("%s %v: %q, %v, want an error with %q", what, more, out, err, want)
			}
		}
	}
	d.store.down.Store(true)
	fails("the store can't be read", errDryRunStore.Error())
	d.store.down.Store(false)
	key := d.env.ManifestKey(site, release)
	d.store.mu.Lock()
	d.store.objs[key] = []byte(`{"files": {`)
	d.store.mu.Unlock()
	fails("the release is cut off", "")
	d.store.mu.Lock()
	delete(d.store.objs, key)
	d.store.mu.Unlock()
	fails("the release is gone from the store", release)
	d.nats = "nats://127.0.0.1:1"
	fails("no server answers", "nats")
	plain, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	plain.Start()
	t.Cleanup(plain.Shutdown)
	if !plain.ReadyForConnections(10 * time.Second) {
		t.Fatal("the server without streams isn't up")
	}
	d.nats = plain.ClientURL()
	fails("the server has no streams", "")
}

// With another command it changes nothing either: that one refuses it.
func TestDeployDryRunIsOnlyForDeploys(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	dir := d.folder(map[string]string{"index.html": "hello"})
	d.does("deploy", site, dir)
	first := d.serving(site, "live")
	d.does("deploy", site, d.folder(map[string]string{"index.html": "hello again"}))
	d.does("deploy", site, dir, "-channel", "pr-1")
	for _, args := range [][]string{
		{"release", site, "live", first}, {"rollback", site, "live"}, {"rollback", site, "live", first}, {"remove", site, "pr-1"},
		{"channels", site}, {"history", site, "live"}, {"serve", dir, "-addr", "no such address"},
	} {
		before := d.still()
		out, err := d.hosting(append(args, "-dry-run")...)
		if err == nil || !strings.Contains(err.Error(), "dry-run") || out != "" {
			t.Errorf("%v with -dry-run: %q, %v, want an error that names it", args, out, err)
		}
		if after := d.still(); after != before {
			t.Errorf("%v with -dry-run has changed something:\n%s\nand then\n%s", args, before, after)
		}
	}
	// Nor does it where nobody has deployed anything yet.
	empty := &dryRuns{removals: &removals{T: t, nats: d.nats, env: d.env}, store: d.store}
	empty.env.Env = "new" + d.env.Env
	for _, args := range [][]string{{"release", site, "live", first}, {"rollback", site, "live"}, {"remove", site, "pr-1"}, {"channels", site}, {"history", site, "live"}} {
		before := empty.still()
		out, err := empty.hosting(append([]string{"-dry-run"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "dry-run") || out != "" {
			t.Errorf("%v with -dry-run in a new env: %q, %v, want an error that names it", args, out, err)
		}
		if after := empty.still(); after != before {
			t.Errorf("%v with -dry-run has made something in a new env:\n%s\nand then\n%s", args, before, after)
		}
	}
	if out := d.does("deploy", site, dir, "-dry-run=false"); !strings.Contains(out, "now serves release "+first) {
		t.Errorf("a deploy with -dry-run=false prints %q", out)
	}
}

// The program itself reads from the env's bucket, and only reads.
func TestDeployDryRunReadsFromTheBucket(t *testing.T) {
	t.Parallel()
	d := newDryRuns(t)
	site := d.name()
	d.does("deploy", site, d.folder(map[string]string{"index.html": "hello", "a.html": "a"}))
	var mu sync.Mutex
	var asked []string
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		mu.Unlock()
		raw, err := d.store.memBlobs.Get(r.Context(), strings.TrimPrefix(r.URL.Path, "/pictures/"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(s3.Close)
	dir := d.folder(map[string]string{"index.html": "hello", "b.html": "b"})
	in := func(env, site, channel string) []string {
		return []string{"hosting", "deploy", site, dir, "-channel", channel, "-dry-run", "-nats", d.nats, "-project", d.env.Project, "-env", env,
			"-s3-endpoint", s3.URL, "-s3-bucket", "pictures"}
	}
	keys := []string{"S3_ACCESS_KEY_ID=key", "S3_SECRET_ACCESS_KEY=secret"}
	before := d.still()
	out, errs, err := d.program(keys, in(d.env.Env, site, "live")...)
	want := changes{release: d.serving(site, "live"), new: []string{"/b.html"}, gone: []string{"/a.html"}, unchanged: 1}
	if err != nil || out != want.text(site, "live") {
		t.Errorf("the program prints\n%s%s%v, want\n%s", out, errs, err, want.text(site, "live"))
	}
	mu.Lock()
	for _, a := range asked {
		if !strings.HasPrefix(a, "GET /pictures/") && !strings.HasPrefix(a, "HEAD /pictures/") {
			t.Errorf("it asked the bucket for %s", a)
		}
	}
	mu.Unlock()
	if after := d.still(); after != before {
		t.Errorf("it has changed something:\n%s\nand then\n%s", before, after)
	}
	// Without the keys a deploy goes nowhere, so neither does this, whatever the channel serves.
	fresh := "new" + d.env.Env
	for what, args := range map[string][]string{
		"a site": in(d.env.Env, site, "live"), "a preview that isn't there": in(d.env.Env, site, "pr-1"), "a site that isn't there": in(d.env.Env, d.name(), "live"),
		"an env where nobody has deployed": in(fresh, site, "live"),
	} {
		for _, some := range [][]string{nil, keys[:1], keys[1:]} {
			if out, errs, err := d.program(some, args...); err == nil || out != "" || !strings.Contains(errs, "S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set") {
				t.Errorf("%s: without keys but %q the program prints %q and %q, %v, want what a deploy says", what, some, out, errs, err)
			}
		}
	}
	if after := d.still(); after != before {
		t.Errorf("without keys it has changed something:\n%s\nand then\n%s", before, after)
	}
}

func TestDeployDryRunIsInTheHelp(t *testing.T) {
	t.Parallel()
	d := &dryRuns{removals: &removals{T: t}}
	if out, errs, _ := d.program(nil, "hosting", "-h"); !strings.Contains(out+errs, "-dry-run") {
		t.Errorf("flyerbase hosting -h doesn't name -dry-run:\n%s%s", out, errs)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "hosting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "-dry-run") {
		t.Error("docs/hosting.md doesn't name -dry-run")
	}
}

func TestDeployDryRunDemo(t *testing.T) {
	d := newDryRuns(t)
	web := d.server()
	page := func() string {
		_, body := d.ask(web, d.at("www", "live"), "/", "")
		return body
	}
	old := map[string]string{"index.html": "<h1>Our shop</h1>", "about.html": "About us", "contact.html": "Write to us", "summer.html": "Summer sale"}
	d.does("deploy", "www", d.folder(old), "-config", d.file(`{"redirects": [{"source": "/sale", "destination": "/summer"}]}`))
	d.until("the site is there", func() string {
		if p := page(); p != old["index.html"] {
			return p
		}
		return ""
	})
	dir := d.folder(map[string]string{"index.html": "<h1>Our shop, warm and dry</h1>", "about.html": "About us", "contact.html": "Write to us", "winter.html": "Winter sale"})
	config := d.file(`{"redirects": [{"source": "/sale", "destination": "/winter"}]}`)
	stderr := os.Stderr
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = null
		defer func() { os.Stderr = stderr; _ = null.Close() }()
	}
	out, err := d.dry("www", dir, "-config", config)
	fmt.Printf("$ flyerbase hosting deploy www ./dist -config firebase.json -dry-run\n%s", out)
	if err != nil {
		fmt.Println(err)
	}
	fmt.Printf("\nhttp://%s/ still shows: %s\n", d.at("www", "live"), page())
	want := changes{release: d.serving("www", "live"), new: []string{"/winter.html"}, changed: []string{"/index.html"}, gone: []string{"/summer.html"},
		rules: []string{"redirects"}, unchanged: 2}
	if err != nil || out != want.text("www", "live") || page() != old["index.html"] {
		t.Errorf("want\n%s", want.text("www", "live"))
	}
}
