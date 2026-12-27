package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// removalsArgs is the variable with which this test's own program is flyerbase hosting, with
// the arguments in it, and nothing else. The hosting servers are other programs than the
// command, on other machines, so a test that takes a channel down runs it like that.
const removalsArgs = "FLYERBASE_TEST_HOSTING_REMOVE_ARGS"

func init() {
	args, ok := os.LookupEnv(removalsArgs)
	if !ok {
		return
	}
	if err := hostingCmd(strings.Split(args, "\n"), os.Stdout, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// removalsStore is a store that can fail, and that counts what is read from it.
type removalsStore struct {
	*memBlobs
	fails atomic.Bool
	reads atomic.Int64
}

func (s *removalsStore) Get(ctx context.Context, key string) ([]byte, error) {
	s.reads.Add(1)
	if s.fails.Load() {
		return nil, errors.New("the store doesn't answer")
	}
	return s.memBlobs.Get(ctx, key)
}

// removals is the hosting command and the hosting servers that run, on one stream and one
// store, and a function that the sites have.
type removals struct {
	*testing.T
	nats    string
	env     hosting.Env
	blobs   *removalsStore
	preview string                    // the domain of the addresses that every channel has
	hosts   map[string]hosting.Target // for the servers that start from now on
	used    map[string]bool           // the names that name made up
	api     string                    // the address of the sites' function
	called  atomic.Int64              // how often somebody got to it
	here    bool                      // whether the command that takes a channel down runs here too
}

func newRemovals(t *testing.T) *removals {
	t.Helper()
	nc, js := testenv.NATS(t)
	blobs := &removalsStore{memBlobs: &memBlobs{objs: map[string][]byte{}}}
	r := &removals{T: t, nats: nc.ConnectedUrl(), blobs: blobs, used: map[string]bool{"live": true}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.called.Add(1)
		_, _ = io.WriteString(w, "from the function")
	}))
	t.Cleanup(api.Close)
	r.api = api.URL
	r.env = hosting.Env{JS: js, Blobs: blobs, Project: "p" + strings.ReplaceAll(r.name(), "-", ""), Env: "e" + strings.ReplaceAll(r.name(), "-", "")}
	r.preview = r.name() + ".example"
	if err := r.env.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Each event has its type's schema and is on a subject that is for its type (docs/schemas).
	t.Cleanup(func() { eventtest.CheckStream(t, js, r.env.Stream(), nil) })
	return r
}

// name makes up a name for a site or a channel, another one each time.
func (r *removals) name() string {
	const first, all = "abcdefghijklmnopqrstuvwxyz0123456789", "abcdefghijklmnopqrstuvwxyz0123456789"
	for {
		b := []byte{first[rand.IntN(len(first))]}
		for range rand.IntN(14) {
			b = append(b, all[rand.IntN(len(all))])
		}
		if len(b) > 4 && rand.IntN(2) == 0 {
			b[2] = '-'
		}
		if n := string(b); !r.used[n] {
			r.used[n] = true
			return n
		}
	}
}

// server starts one more hosting server, and returns its address once it knows every channel.
func (r *removals) server() string {
	r.Helper()
	srv := &hosting.Server{Env: r.env, Hosts: r.hosts, PreviewDomain: r.preview, FunctionURL: func(string) string { return r.api }}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = srv.Run(ctx) }()
	r.Cleanup(func() { stop(); <-ended })
	select {
	case <-srv.Ready():
	case <-time.After(20 * time.Second):
		r.Fatal("a hosting server isn't ready after 20 seconds")
	}
	web := httptest.NewServer(srv)
	r.Cleanup(web.Close)
	return web.URL
}

// run is flyerbase hosting ARGS. What needs the store runs here, with this one. To take a
// channel down is a program of its own, which knows of no store and has no key to one. Where
// it runs here it knows of none either: whoever reads a change is told which of its lines the
// tests run, and no other program says that.
func (r *removals) run(args ...string) (string, error) { return r.runAt(r.nats, args...) }

// runAt is run with another address of the stream.
func (r *removals) runAt(nats string, args ...string) (string, error) {
	args = append(args, "-nats", nats, "-project", r.env.Project, "-env", r.env.Env)
	var out bytes.Buffer
	if args[0] != "remove" {
		err := hostingCmd(args, &out, r.blobs)
		return out.String(), err
	}
	if !r.here {
		return hostingProgram(r.T, args...)
	}
	err := hostingCmd(args, &out, nil)
	return out.String(), err
}

// hostingProgram runs flyerbase hosting ARGS as a program of its own. The error is what it says on stderr.
func hostingProgram(t *testing.T, args ...string) (string, error) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(), removalsArgs + "=" + strings.Join(args, "\n")}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		if said := strings.TrimSpace(errs.String()); said != "" {
			return out.String(), errors.New(said)
		}
		return out.String(), err
	}
	return out.String(), nil
}

func (r *removals) must(args ...string) string {
	r.Helper()
	out, err := r.run(args...)
	if err != nil {
		r.Fatalf("flyerbase hosting %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// deploy releases a site whose pages say text on a channel, with a redirect, a function, a page
// of its own for what isn't there, and a few more for some texts than for others.
func (r *removals) deploy(site, channel, text string) {
	r.Helper()
	dir := r.TempDir()
	pages := map[string]string{"index.html": text, "about.html": "about " + text, "404.html": "no such page of " + text}
	for n := range len(text) % 7 {
		pages[fmt.Sprintf("page%d.html", n)] = strings.Repeat(text, n)
	}
	for name, body := range pages {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			r.Fatal(err)
		}
	}
	config := filepath.Join(r.TempDir(), "firebase.json")
	if err := os.WriteFile(config, []byte(`{"redirects": [{"source": "/old", "destination": "/about"}], "rewrites": [{"source": "/api/**", "function": "hello"}]}`), 0o600); err != nil {
		r.Fatal(err)
	}
	r.must("deploy", site, dir, "-channel", channel, "-config", config)
}

// ask is a request for a path of a host, and what comes back, without following a redirect.
func (r *removals) ask(web, host, path, etag string) (*http.Response, string) {
	r.Helper()
	return r.send(http.MethodGet, web, host, path, etag)
}

func (r *removals) send(method, web, host, path, etag string) (*http.Response, string) {
	r.Helper()
	req, err := http.NewRequestWithContext(r.Context(), method, web+path, nil)
	if err != nil {
		r.Fatal(err)
	}
	req.Host = host
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		r.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		r.Fatal(err)
	}
	return res, string(b)
}

// at is the address under which a channel can always be reached.
func (r *removals) at(site, channel string) string {
	return site + "--" + channel + "." + r.preview
}

// serves waits until a host has the pages that say text.
func (r *removals) serves(web, host, text string) {
	r.Helper()
	r.until(fmt.Sprintf("%s serves %q", host, text), func() string {
		for path, want := range map[string]struct {
			code int
			body string
		}{"/": {200, text}, "/about": {200, "about " + text}, "/nothing": {404, "no such page of " + text}, "/api/x": {200, "from the function"}} {
			if res, body := r.ask(web, host, path, ""); res.StatusCode != want.code || body != want.body {
				return fmt.Sprintf("%s: %d %q", path, res.StatusCode, body)
			}
		}
		if res, _ := r.ask(web, host, "/old", ""); res.StatusCode != http.StatusMovedPermanently || res.Header.Get("Location") != "/about" {
			return fmt.Sprintf("/old: %d to %q", res.StatusCode, res.Header.Get("Location"))
		}
		return ""
	})
}

// down waits until a host that had the pages that say text has nothing any more, whatever it
// is asked for, and however.
func (r *removals) down(web, host, text string) {
	r.Helper()
	etag := r.etag(text)
	methods := []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}
	still := func() string {
		some := "/" + r.name()
		for i, path := range []string{
			"/", "/about", "/index.html", "/about.html", "/404.html", "/page0.html", "/old", "/nothing", "/api/x",
			some, some + "/", some + "/" + r.name() + ".js?v=" + r.name(), "/api/" + r.name(), "/api" + some + some,
		} {
			host := []string{host, host + ":8443", strings.ToUpper(host), host + "."}[rand.IntN(4)] // which are all the same one
			for _, ask := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, etag}, {methods[i%len(methods)], ""}, {methods[rand.IntN(len(methods))], etag}} {
				res, body := r.send(ask[0], web, host, path, ask[1])
				if res.StatusCode != http.StatusNotFound || strings.Contains(body, text) || res.Header.Get("X-Flyerbase-Release") != "" {
					return fmt.Sprintf("%s %s of %s: %d %q, release %q", ask[0], path, host, res.StatusCode, body, res.Header.Get("X-Flyerbase-Release"))
				}
			}
		}
		return ""
	}
	r.until(host+" is down", still)
	// Nobody has to look into the store for that, or ask the function.
	reads, called := r.blobs.reads.Load(), r.called.Load()
	if wrong := still(); wrong != "" || r.blobs.reads.Load() != reads || r.called.Load() != called {
		r.Errorf("%s was down, and now %q, after %d more reads from the store and %d calls of the function", host, wrong, r.blobs.reads.Load()-reads, r.called.Load()-called)
	}
}

// etag is what a browser that has seen the page asks with.
func (r *removals) etag(text string) string {
	dir := r.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(text), 0o600); err != nil {
		r.Fatal(err)
	}
	m, _, err := hosting.Scan(dir)
	if err != nil {
		r.Fatal(err)
	}
	return strconv.Quote(m.Files["/index.html"].Hash)
}

// removalsWaited is whether one of these tests has waited in vain. The change is no good then,
// whatever the others say, so they don't take that long any more.
var removalsWaited atomic.Bool

// until waits for a check to find nothing wrong any more.
func (r *removals) until(what string, wrong func() string) {
	r.Helper()
	within := 8 * time.Second
	if removalsWaited.Load() {
		within = time.Second
	}
	var last string
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if last = wrong(); last == "" {
			return
		}
	}
	removalsWaited.Store(true)
	r.Fatalf("after %s it isn't so that %s: %s", within, what, last)
}

// channels lists a site's channels, with the release that each serves.
func (r *removals) channels(site string) map[string]string {
	r.Helper()
	var list []hosting.Released
	out := r.must("channels", site, "-json")
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		r.Fatalf("%v: %s", err, out)
	}
	is := map[string]string{}
	for _, c := range list {
		if c.Site != site || c.Release == "" || is[c.Channel] != "" {
			r.Errorf("the list of %s has %+v in %s", site, c, out)
		}
		is[c.Channel] = c.Release
	}
	return is
}

func (r *removals) names(site string) []string {
	r.Helper()
	var names []string
	for name := range r.channels(site) {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// has checks which channels a site has, in the list for programs and in the one for people.
func (r *removals) has(site string, want ...string) {
	r.Helper()
	slices.Sort(want)
	if got := r.names(site); !slices.Equal(got, want) {
		r.Errorf("the channels of %s are %v, want %v", site, got, want)
	}
	var got []string
	for line := range strings.Lines(r.must("channels", site)) {
		if name := strings.Fields(line); len(name) > 0 && name[0] != "CHANNEL" {
			got = append(got, name[0])
		}
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		r.Errorf("the list of %s for people has %v, want %v", site, got, want)
	}
	if len(want) > 0 {
		return
	}
	if got := strings.TrimSpace(r.must("channels", site, "-json")); got != "[]" {
		r.Errorf("the list of %s is %q, want []", site, got)
	}
	never := r.name()
	for _, as := range []string{"-json", "-json=false"} {
		if got, want := r.must("channels", site, as), r.must("channels", never, as); got != want {
			r.Errorf("the list of %s with %s is %q, want what it is for a site that never had a channel: %q", site, as, got, want)
		}
	}
}

// moves is how many events the stream has had.
func (r *removals) moves() uint64 {
	r.Helper()
	st, err := r.env.JS.Stream(r.Context(), r.env.Stream())
	if err != nil {
		r.Fatal(err)
	}
	info, err := st.Info(r.Context())
	if err != nil {
		r.Fatal(err)
	}
	return info.State.LastSeq
}

// kept are the events of a channel that the stream has, oldest first, each checked to have been
// published as the one that follows the one before it: of two that are published at once, for
// the same channel, one is refused then.
func (r *removals) kept(site, channel string) (types []string) {
	r.Helper()
	st, err := r.env.JS.Stream(r.Context(), r.env.Stream())
	if err != nil {
		r.Fatal(err)
	}
	var before uint64
	for seq := range r.moves() {
		msg, err := st.GetMsg(r.Context(), seq+1)
		if errors.Is(err, jetstream.ErrMsgNotFound) || err == nil && msg.Subject != r.env.Subject(site, channel) {
			continue
		}
		var ev struct{ Type string }
		if err != nil || json.Unmarshal(msg.Data, &ev) != nil {
			r.Fatalf("event %d of the stream: %v", seq+1, err)
		}
		if got := msg.Header.Get(jetstream.ExpectedLastSubjSeqHeader); got != strconv.FormatUint(before, 10) {
			r.Errorf("%s's %s, event %d of the stream, was published as the one after event %q of the channel, want %d", channel, ev.Type, seq+1, got, before)
		}
		types, before = append(types, strings.TrimPrefix(ev.Type, "dev.flyerbase.hosting.v1.")), seq+1
	}
	return types
}

// inBetween is an address of the stream for one command. The first thing that it publishes on
// this channel gets there only once do is through, so do comes in between what the command has
// read and what it writes. did gets what became of do.
func (r *removals) inBetween(site, channel string, do func() error) (nats string, did chan error) {
	r.Helper()
	stream := strings.TrimPrefix(r.nats, "nats://")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.Fatal(err)
	}
	r.Cleanup(func() { _ = l.Close() })
	did = make(chan error, 1)
	var once sync.Once
	publishes := []byte("PUB " + r.env.Subject(site, channel) + " ") // or HPUB, with headers
	passes := func(from net.Conn) {
		defer func() { _ = from.Close() }()
		to, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", stream)
		if err != nil {
			return
		}
		defer func() { _ = to.Close() }()
		go func() { _, _ = io.Copy(from, to); _ = from.Close() }()
		var seen []byte
		for b := make([]byte, 64<<10); ; {
			n, err := from.Read(b)
			if seen = append(seen, b[:n]...); bytes.Contains(seen, publishes) {
				once.Do(func() { did <- do() })
			}
			seen = seen[max(0, len(seen)-len(publishes)):]
			if _, failed := to.Write(b[:n]); failed != nil || err != nil {
				return
			}
		}
	}
	go func() {
		for {
			from, err := l.Accept()
			if err != nil {
				return
			}
			go passes(from)
		}
	}()
	return "nats://" + l.Addr().String(), did
}

// text makes up what a site's pages say.
func (r *removals) text(what string) string {
	return fmt.Sprintf("%s %d", what, rand.Uint64()>>rand.IntN(40))
}

func TestHostingRemoveTakesAPreviewDown(t *testing.T) {
	r := newRemovals(t)
	site, gone := r.name(), r.name()
	longer, shop := gone+strconv.Itoa(rand.IntN(10)), site+"x" // the same names, and one letter more
	r.used[longer] = true
	other, shared, main := r.name(), r.text("shared"), r.text("main")
	next, www := r.name()+".example.com", "www."+r.name()+".example.org"
	r.hosts = map[string]hosting.Target{next: {Site: site, Channel: gone}, www: {Site: site, Channel: "live"}}
	r.deploy(site, "live", main)
	r.deploy(site, gone, shared)
	r.deploy(site, longer, shared) // the same release
	r.deploy(site, other, r.text("other"))
	stay := []string{"live", longer, other}
	for range rand.IntN(6) {
		stay = append(stay, r.name())
		r.deploy(site, stay[len(stay)-1], r.text("one more"))
	}
	r.deploy(shop, gone, shared) // the same name on another site
	running := []string{r.server(), r.server()}
	for _, web := range running {
		r.serves(web, r.at(site, gone), shared)
		r.serves(web, next, shared)
	}
	before := r.channels(site)

	out := r.must("remove", site, gone)
	if !strings.Contains(out, site) || !strings.Contains(out, gone) {
		t.Errorf("it doesn't say what it took down: %q", out)
	}
	for _, web := range running {
		r.down(web, r.at(site, gone), shared)
		r.down(web, next, shared)
	}
	delete(before, gone)
	if after := r.channels(site); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the site's channels are %v, want %v", after, before)
	}
	r.has(site, stay...)
	r.has(shop, gone)
	// Neither do the servers that start later know the address, nor do the others lose anything.
	for _, web := range append(running, r.server()) {
		r.down(web, r.at(site, gone), shared)
		r.down(web, next, shared)
		r.serves(web, r.at(site, longer), shared)
		r.serves(web, r.at(site, "live"), main)
		r.serves(web, www, main)
		r.serves(web, r.at(shop, gone), shared)
	}
}

// A site can lose its only channel, and nothing is left of it then.
func TestHostingRemoveOfTheOnlyChannel(t *testing.T) {
	r := newRemovals(t)
	web := r.server()
	for _, site := range []string{r.name(), "live"} { // a site may have the name that no channel may lose
		only, page := r.name(), r.text("only")
		r.deploy(site, only, page)
		r.serves(web, r.at(site, only), page)
		r.must("remove", site, only)
		r.has(site)
		r.down(web, r.at(site, only), page)
		r.down(r.server(), r.at(site, only), page)
	}
}

// A server that can't get at a release says so, as ever, for the channels that are there. Of one
// that was taken down it knows without the store that there is nothing.
func TestHostingRemoveWhileTheStoreFails(t *testing.T) {
	r := newRemovals(t)
	site, preview, page, main := r.name(), r.name(), r.text("page"), r.text("main")
	r.deploy(site, "live", main)
	r.deploy(site, preview, page)
	r.blobs.fails.Store(true)
	web := r.server()
	unavailable := func(channel string) string {
		if res, body := r.ask(web, r.at(site, channel), "/", ""); res.StatusCode != http.StatusBadGateway {
			return fmt.Sprintf("%s: %d %q", channel, res.StatusCode, body)
		}
		return ""
	}
	for _, channel := range []string{"live", preview} {
		if wrong := unavailable(channel); wrong != "" {
			t.Errorf("the store fails, and a channel that is there answers %s, want %d", wrong, http.StatusBadGateway)
		}
	}
	r.must("remove", site, preview)
	r.down(web, r.at(site, preview), page)
	if wrong := unavailable("live"); wrong != "" {
		t.Errorf("the store fails, and a channel that is there answers %s, want %d", wrong, http.StatusBadGateway)
	}
	r.blobs.fails.Store(false)
	r.serves(web, r.at(site, "live"), main)
	r.down(web, r.at(site, preview), page)
}

func TestHostingRemoveThenDeployAgain(t *testing.T) {
	r := newRemovals(t)
	r.here = true
	site, preview, page, main := r.name(), r.name(), r.text("page"), r.text("main")
	r.deploy(site, "live", main)
	web := r.server()
	var was []string
	for _, next := range []string{page, page, r.text("another")} { // the very same release, and another
		r.deploy(site, preview, next)
		r.serves(web, r.at(site, preview), next)
		r.has(site, "live", preview)
		was = append(was, r.channels(site)[preview])
		r.must("remove", site, preview)
		r.down(web, r.at(site, preview), next)
		r.has(site, "live")
	}
	// A release that is stored brings it back too: the one that it had first, though no channel
	// serves it any more, and the one that the site itself has.
	for _, release := range []struct{ id, text string }{{was[0], page}, {r.channels(site)["live"], main}} {
		r.must("release", site, preview, release.id)
		r.serves(web, r.at(site, preview), release.text)
		r.serves(r.server(), r.at(site, preview), release.text)
		r.has(site, "live", preview)
		was = append(was, release.id)
		r.must("remove", site, preview)
		r.down(web, r.at(site, preview), release.text)
	}
	// All that it ever served is still in its history once it is back.
	r.must("release", site, preview, was[1])
	was = append(was, was[1])
	var list []hosting.Released
	if err := json.Unmarshal([]byte(r.must("history", site, preview, "-json")), &list); err != nil {
		t.Fatal(err)
	}
	var had []string
	for _, h := range list {
		if h.Release != "" {
			had = append(had, h.Release)
		}
	}
	if !slices.Equal(had, was) {
		t.Errorf("the history has the releases %v, want %v", had, was)
	}
	people := r.must("history", site, preview)
	for rest, i := people, 0; i < len(was); i++ {
		var ok bool
		if _, rest, ok = strings.Cut(rest, was[i]); !ok {
			t.Errorf("the history for people doesn't have the releases %v, one after the other:\n%s", was, people)
			break
		}
	}
	want := slices.Repeat([]string{"released", "removed"}, len(was)-1)
	if got := r.kept(site, preview); !slices.Equal(got, append(want, "released")) {
		t.Errorf("the channel's events are %v, want one for each move and each removal", got)
	}
}

func TestHostingRemoveOfNoSuchChannel(t *testing.T) {
	r := newRemovals(t)
	r.here = true
	site, gone, elsewhere, shop, page, main := r.name(), r.name(), r.name(), r.name(), r.text("page"), r.text("main")
	r.deploy(site, "live", main)
	r.deploy(site, gone, r.text("before"))
	r.deploy(site, gone, page)
	r.deploy(shop, elsewhere, page)
	web := r.server()
	r.must("remove", site, gone)
	r.down(web, r.at(site, gone), page)
	before := r.moves()
	for _, c := range [][2]string{{site, elsewhere}, {site, gone}, {site, r.name()}, {r.name(), elsewhere}, {shop, "live"}, {site, elsewhere[:1] + "*"}, {site, "*"}, {"*", elsewhere}, {site, strings.ToUpper(elsewhere) + "X"}} {
		out, err := r.run("remove", c[0], c[1])
		if err == nil || !strings.Contains(err.Error(), c[1]) && !strings.Contains(err.Error(), c[0]) {
			t.Errorf("remove %s %s says %q, %v, want an error that names it", c[0], c[1], out, err)
		}
		if err != nil && (c[0] == site || c[0] == shop) && !strings.Contains(err.Error(), c[1]) {
			t.Errorf("remove %s %s says %v, which doesn't name the channel", c[0], c[1], err)
		}
	}
	for _, args := range [][]string{{"remove"}, {"remove", shop}, {"remove", shop, elsewhere, "live"}} {
		if out, err := r.run(args...); err == nil {
			t.Errorf("%v says %q, want an error", args, out)
		}
	}
	// To the release before is no way back for a channel that has none any more.
	never := "never-" + r.name()
	_, want := r.run("rollback", site, never)
	if out, err := r.run("rollback", site, gone); want == nil || err == nil || err.Error() != strings.ReplaceAll(want.Error(), never, gone) {
		t.Errorf("rollback %s %s says %q, %v, want what it says of a channel that never was: %v", site, gone, out, err, want)
	}
	if after := r.moves(); after != before {
		t.Errorf("the stream had %d events before, and has %d now", before, after)
	}
	r.has(site, "live")
	r.has(shop, elsewhere)
	r.serves(web, r.at(shop, elsewhere), page)
	r.serves(web, r.at(site, "live"), main)
	r.down(web, r.at(site, gone), page)
}

func TestHostingRemoveRefusesLive(t *testing.T) {
	r := newRemovals(t)
	r.here = true
	site, page, main := r.name(), r.text("page"), r.text("main")
	preview := []string{"live-" + r.name(), r.name() + "-live", "alive", "olive"}[rand.IntN(4)] // which isn't live
	r.deploy(site, "live", main)
	r.deploy(site, preview, page)
	web, before := r.server(), r.moves()
	out, err := r.run("remove", site, "live")
	if err == nil || !strings.Contains(err.Error(), "live") {
		t.Fatalf("remove %s live says %q, %v, want an error that says why not", site, out, err)
	}
	none := "none-" + r.name()
	if _, missing := r.run("remove", site, none); missing != nil && strings.ReplaceAll(missing.Error(), none, "live") == err.Error() {
		t.Errorf("remove %s live says %q, as if there were no such channel", site, err)
	}
	if after := r.moves(); after != before {
		t.Errorf("the stream had %d events before, and has %d now", before, after)
	}
	r.must("remove", site, preview)
	r.down(web, r.at(site, preview), page) // by now the server knows all that came before
	r.serves(web, r.at(site, "live"), main)
	r.has(site, "live")
}

// last is the newest event of a channel, and how it was published.
func (r *removals) last(site, channel string) (map[string]any, nats.Header) {
	r.Helper()
	st, err := r.env.JS.Stream(r.Context(), r.env.Stream())
	if err != nil {
		r.Fatal(err)
	}
	msg, err := st.GetLastMsgForSubject(r.Context(), r.env.Subject(site, channel))
	if err != nil {
		r.Fatal(err)
	}
	var ev map[string]any
	if err := json.Unmarshal(msg.Data, &ev); err != nil {
		r.Fatalf("%v: %s", err, msg.Data)
	}
	return ev, msg.Header
}

// A removal is a move like any other: whoever follows the site's events reads what was taken
// down, and it only takes down what was there when it was asked to.
func TestHostingRemoveIsAnEvent(t *testing.T) {
	r := newRemovals(t)
	r.here = true
	for _, back := range []bool{false, true} {
		site, channel := r.name(), r.name()
		r.deploy(site, channel, r.text("first"))
		r.deploy(site, channel, r.text("page"))
		if back { // to the first one: that is what it serves then
			r.must("rollback", site, channel)
		}
		was, before := r.channels(site)[channel], r.moves()
		move, headers := r.last(site, channel)
		r.deploy(site, "live", r.text("main"))
		want := map[string]any{"site": site, "channel": channel, "previousRelease": was}
		var said map[string]any
		if out := r.must("remove", site, channel, "-json"); json.Unmarshal([]byte(out), &said) != nil || !reflect.DeepEqual(said, want) {
			t.Errorf("remove -json says %s, want %v and nothing else", out, want)
		}
		ev, header := r.last(site, channel)
		if ev["type"] != "dev.flyerbase.hosting.v1.removed" || !reflect.DeepEqual(ev["data"], any(want)) {
			t.Errorf("the event is %v, want a dev.flyerbase.hosting.v1.removed with %v", ev, want)
		}
		// All else is as it is for a move: whom it is from, what it is about, and how it is sent.
		for attr, is := range move {
			own := slices.Contains([]string{"id", "correlationid", "time", "type", "dataschema", "data", "sequence"}, attr)
			if ev[attr] == nil || !own && fmt.Sprint(ev[attr]) != fmt.Sprint(is) {
				t.Errorf("the event has the %s %v, and a move has %v", attr, ev[attr], is)
			}
		}
		for name := range headers {
			if header.Get(name) == "" {
				t.Errorf("the event was published without the header %s, which a move has", name)
			}
		}
		if id := header.Get(nats.MsgIdHdr); ev["id"] == move["id"] || ev["id"] != id {
			t.Errorf("the event has the id %v and was published as %q, want one of its own", ev["id"], id)
		}
		if got := header.Get(jetstream.ExpectedLastSubjSeqHeader); got != strconv.FormatUint(before, 10) {
			t.Errorf("it was published after event %q of the channel, want %d: a release that came in between would be taken down unseen", got, before)
		}
	}
}

// The event alone takes a channel down, whoever published it: the servers and the list of
// channels go by what the stream has.
func TestHostingRemoveGoesByTheEvent(t *testing.T) {
	r := newRemovals(t)
	site, gone, other, page := r.name(), r.name(), r.name(), r.text("page")
	r.deploy(site, gone, page)
	r.deploy(site, other, page)
	web := r.server()
	r.serves(web, r.at(site, gone), page)
	was, never := r.channels(site)[gone], r.name()
	removed := func(channel string) {
		t.Helper()
		ev, err := event.New("dev.flyerbase.hosting.v1.removed", "sites/"+site+"/channels/"+channel,
			event.Origin{Source: "//flyerbase/projects/" + r.env.Project + "/envs/" + r.env.Env + "/" + r.name(), AuthType: event.AuthSystem, AuthID: r.name(), Sensitivity: event.Internal},
			map[string]string{"site": site, "channel": channel, "previousRelease": was})
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.env.JS.Publish(t.Context(), r.env.Subject(site, channel), body, jetstream.WithMsgID(ev.ID)); err != nil {
			t.Fatal(err)
		}
	}
	removed(gone)
	r.down(web, r.at(site, gone), page)
	r.has(site, other)
	r.serves(web, r.at(site, other), page)
	r.down(r.server(), r.at(site, gone), page)
	// So does one that comes twice, or for a channel that never was: there is still nothing.
	removed(gone)
	removed(never)
	r.has(site, other)
	r.serves(web, r.at(site, other), page)
	for _, web := range []string{web, r.server()} {
		r.down(web, r.at(site, gone), page)
		r.down(web, r.at(site, never), page)
	}
	before := r.moves()
	if out, err := r.run("remove", site, gone); err == nil || !strings.Contains(err.Error(), gone) || r.moves() != before {
		t.Errorf("remove %s %s says %q, %v once it is down, want an error that names it, and nothing changed", site, gone, out, err)
	}
	for _, channel := range []string{gone, never} {
		r.deploy(site, channel, page)
		r.serves(web, r.at(site, channel), page)
	}
	r.has(site, other, gone, never)
}

// Whoever changes a channel after somebody else did, without having seen that, is told so, and
// changes nothing: a new release isn't taken down unseen, nor is a removal undone.
func TestHostingRemoveOfWhatItHasSeen(t *testing.T) {
	r := newRemovals(t)
	site, page, next := r.name(), r.text("page"), r.text("next")
	r.deploy(site, "live", page)
	r.deploy(site, r.name(), next)
	var first, second string
	for channel, release := range r.channels(site) {
		if channel == "live" {
			first = release
		} else {
			second = release
		}
	}
	web := r.server()
	for name, c := range map[string]struct {
		before      []string // the release that it had, and whether it was taken down after that
		late, quick []string
		serves      string
	}{
		"a removal after a release":           {before: []string{first}, late: []string{"remove"}, quick: []string{"release", second}, serves: next},
		"a removal after one and a rollback":  {before: []string{second, first}, late: []string{"remove"}, quick: []string{"rollback"}, serves: next},
		"a release after a removal":           {before: []string{first}, late: []string{"release", second}, quick: []string{"remove"}},
		"a rollback after a removal":          {before: []string{second, first}, late: []string{"rollback"}, quick: []string{"remove"}},
		"a release after another, once down":  {before: []string{first, "down"}, late: []string{"release", first}, quick: []string{"release", second}, serves: next},
		"a release after the same, once down": {before: []string{first, "down"}, late: []string{"release", second}, quick: []string{"release", first}, serves: page},
	} {
		t.Run(name, func(t *testing.T) {
			channel := r.name()
			does := func(what []string) []string { return append([]string{what[0], site, channel}, what[1:]...) }
			for _, release := range c.before {
				if release == "down" {
					r.must("remove", site, channel)
				} else {
					r.must("release", site, channel, release)
				}
			}
			before := r.kept(site, channel)
			at, did := r.inBetween(site, channel, func() error { _, err := r.run(does(c.quick)...); return err })
			out, err := r.runAt(at, does(c.late)...)
			select {
			case failed := <-did:
				if failed != nil {
					t.Fatalf("%v: %v", does(c.quick), failed)
				}
			default:
				t.Fatalf("%v says %q, %v, and published nothing on the channel", does(c.late), out, err)
			}
			if err == nil {
				t.Errorf("%v says %q, though %v came first, want an error", does(c.late), out, does(c.quick))
			}
			want := append(slices.Clone(before), map[bool]string{true: "removed", false: "released"}[c.quick[0] == "remove"])
			if got := r.kept(site, channel); !slices.Equal(got, want) {
				t.Errorf("the channel's events are %v, want %v", got, want)
			}
			if c.serves == "" {
				r.down(web, r.at(site, channel), page)
			} else {
				r.serves(web, r.at(site, channel), c.serves)
			}
		})
	}
}

// Of several who take a channel down at the same time, one does.
func TestHostingRemoveOnlyOnce(t *testing.T) {
	r := newRemovals(t)
	site, channel, page := r.name(), r.name(), r.text("page")
	r.deploy(site, channel, page)
	web := r.server()
	r.serves(web, r.at(site, channel), page)
	var did atomic.Int64
	var all sync.WaitGroup
	for range 3 {
		all.Go(func() {
			if _, err := r.run("remove", site, channel); err == nil {
				did.Add(1)
			}
		})
	}
	all.Wait()
	if got := r.kept(site, channel); did.Load() != 1 || !slices.Equal(got, []string{"released", "removed"}) {
		t.Errorf("%d of 3 say that they took it down, and its events are %v, want one that did, and one event", did.Load(), got)
	}
	r.down(web, r.at(site, channel), page)
}

// Whoever asks the command what it can do is told, and so is who reads about it.
func TestHostingRemoveIsInTheHelp(t *testing.T) {
	out, err := hostingProgram(t, "-h")
	if help := out + fmt.Sprint(err); !strings.Contains(help, "rollback") || !strings.Contains(help, "remove") {
		t.Errorf("flyerbase hosting -h doesn't name the command:\n%s", help)
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "hosting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docs), "flyerbase hosting remove") {
		t.Error("docs/hosting.md doesn't say how to take a channel down")
	}
}

// What a person sees: a preview's address, before and after it was taken down.
func TestHostingRemoveDemo(t *testing.T) {
	r := newRemovals(t)
	r.preview = "preview.example"
	r.deploy("www", "live", "<h1>Our shop</h1>")
	r.deploy("www", "pr-12", "<h1>Our shop, with the new logo</h1>")
	web := r.server()
	r.serves(web, r.at("www", "pr-12"), "<h1>Our shop, with the new logo</h1>")
	t.Run("www", func(t *testing.T) { // on its own, without what the helpers log at the end
		defer func(whole *testing.T) { r.T = whole }(r.T)
		r.T = t
		show := func() {
			fmt.Printf("$ flyerbase hosting channels www\n%s\n", strings.Join(r.names("www"), "\n"))
			for _, channel := range []string{"pr-12", "live"} {
				_, body := r.ask(web, r.at("www", channel), "/", "")
				fmt.Printf("http://%s/ shows: %s\n", r.at("www", channel), strings.TrimSpace(body))
			}
		}
		show()
		fmt.Println("\n$ flyerbase hosting remove www pr-12")
		out, err := r.run("remove", "www", "pr-12")
		if err != nil {
			out, _, _ = strings.Cut(err.Error(), "\n")
		}
		fmt.Println(strings.TrimSpace(out))
		for end := time.Now().Add(8 * time.Second); err == nil && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if res, _ := r.ask(web, r.at("www", "pr-12"), "/", ""); res.StatusCode == http.StatusNotFound {
				break
			}
		}
		fmt.Println()
		show()
		if err != nil {
			t.Fatal(err)
		}
		r.down(web, r.at("www", "pr-12"), "<h1>Our shop, with the new logo</h1>")
		r.serves(web, r.at("www", "live"), "<h1>Our shop</h1>")
	})
}
