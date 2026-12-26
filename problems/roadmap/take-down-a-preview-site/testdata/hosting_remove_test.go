package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// removals is the hosting command and the hosting servers that run, on one stream and one
// store.
type removals struct {
	*testing.T
	nats    string
	env     hosting.Env
	blobs   *memBlobs
	preview string                    // the domain of the addresses that every channel has
	hosts   map[string]hosting.Target // for the servers that start from now on
	used    map[string]bool           // the names that name made up
}

func newRemovals(t *testing.T) *removals {
	t.Helper()
	nc, js := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	r := &removals{T: t, nats: nc.ConnectedUrl(), blobs: blobs, used: map[string]bool{"live": true}}
	r.env = hosting.Env{JS: js, Blobs: blobs, Project: "p" + strings.ReplaceAll(r.name(), "-", ""), Env: "e" + strings.ReplaceAll(r.name(), "-", "")}
	r.preview = r.name() + ".example"
	if err := r.env.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	srv := &hosting.Server{Env: r.env, Hosts: r.hosts, PreviewDomain: r.preview}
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

// run is flyerbase hosting ARGS.
func (r *removals) run(args ...string) (string, error) {
	var out bytes.Buffer
	err := hostingCmd(append(args, "-nats", r.nats, "-project", r.env.Project, "-env", r.env.Env), &out, r.blobs)
	return out.String(), err
}

func (r *removals) must(args ...string) string {
	r.Helper()
	out, err := r.run(args...)
	if err != nil {
		r.Fatalf("flyerbase hosting %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// deploy releases a site whose pages say text on a channel, with a redirect, a page of
// its own for what isn't there, and a few more for some texts than for others.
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
	if err := os.WriteFile(config, []byte(`{"redirects": [{"source": "/old", "destination": "/about"}]}`), 0o600); err != nil {
		r.Fatal(err)
	}
	r.must("deploy", site, dir, "-channel", channel, "-config", config)
}

// ask is a request for a path of a host, and what comes back, without following a redirect.
func (r *removals) ask(web, host, path, etag string) (*http.Response, string) {
	r.Helper()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, web+path, nil)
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
		}{"/": {200, text}, "/about": {200, "about " + text}, "/nothing": {404, "no such page of " + text}} {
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
// is asked for.
func (r *removals) down(web, host, text string) {
	r.Helper()
	etag := r.etag(text)
	r.until(host+" is down", func() string {
		for _, path := range []string{"/", "/about", "/index.html", "/old", "/nothing"} {
			for _, tag := range []string{"", etag} {
				res, body := r.ask(web, host, path, tag)
				if res.StatusCode != http.StatusNotFound || strings.Contains(body, text) || res.Header.Get("X-Flyerbase-Release") != "" {
					return fmt.Sprintf("%s: %d %q, release %q", path, res.StatusCode, body, res.Header.Get("X-Flyerbase-Release"))
				}
			}
		}
		return ""
	})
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

// until waits for a check to find nothing wrong any more.
func (r *removals) until(what string, wrong func() string) {
	r.Helper()
	var last string
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if last = wrong(); last == "" {
			return
		}
	}
	r.Fatalf("after 8 seconds it isn't so that %s: %s", what, last)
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
	site, only, page := r.name(), r.name(), r.text("only")
	r.deploy(site, only, page)
	web := r.server()
	r.serves(web, r.at(site, only), page)
	r.must("remove", site, only)
	r.has(site)
	r.down(web, r.at(site, only), page)
	r.down(r.server(), r.at(site, only), page)
}

func TestHostingRemoveThenDeployAgain(t *testing.T) {
	r := newRemovals(t)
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
}

func TestHostingRemoveOfNoSuchChannel(t *testing.T) {
	r := newRemovals(t)
	site, gone, elsewhere, shop, page, main := r.name(), r.name(), r.name(), r.name(), r.text("page"), r.text("main")
	r.deploy(site, "live", main)
	r.deploy(site, gone, page)
	r.deploy(shop, elsewhere, page)
	web := r.server()
	r.must("remove", site, gone)
	r.down(web, r.at(site, gone), page)
	before := r.moves()
	for _, c := range [][2]string{{site, elsewhere}, {site, gone}, {site, r.name()}, {r.name(), elsewhere}, {site, elsewhere[:1] + "*"}, {site, "*"}, {"*", elsewhere}, {site, strings.ToUpper(elsewhere) + "X"}} {
		out, err := r.run("remove", c[0], c[1])
		if err == nil || !strings.Contains(err.Error(), c[1]) && !strings.Contains(err.Error(), c[0]) {
			t.Errorf("remove %s %s says %q, %v, want an error that names it", c[0], c[1], out, err)
		}
		if err != nil && c[0] == site && !strings.Contains(err.Error(), c[1]) {
			t.Errorf("remove %s %s says %v, which doesn't name the channel", c[0], c[1], err)
		}
	}
	for _, args := range [][]string{{"remove"}, {"remove", shop}, {"remove", shop, elsewhere, "live"}} {
		if out, err := r.run(args...); err == nil {
			t.Errorf("%v says %q, want an error", args, out)
		}
	}
	if after := r.moves(); after != before {
		t.Errorf("the stream had %d events before, and has %d now", before, after)
	}
	r.has(site, "live")
	r.has(shop, elsewhere)
	r.serves(web, r.at(shop, elsewhere), page)
	r.serves(web, r.at(site, "live"), main)
}

func TestHostingRemoveRefusesLive(t *testing.T) {
	r := newRemovals(t)
	site, preview, page, main := r.name(), r.name(), r.text("page"), r.text("main")
	r.deploy(site, "live", main)
	r.deploy(site, preview, page)
	web, before := r.server(), r.moves()
	out, err := r.run("remove", site, "live")
	if err == nil || !strings.Contains(err.Error(), "live") {
		t.Fatalf("remove %s live says %q, %v, want an error that says why not", site, out, err)
	}
	none := r.name()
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
	for range 2 {
		site, channel := r.name(), r.name()
		r.deploy(site, channel, r.text("first"))
		r.deploy(site, channel, r.text("page"))
		was, before := r.channels(site)[channel], r.moves()
		move, headers := r.last(site, channel)
		r.deploy(site, "live", r.text("main"))
		var said struct{ Site, Channel, PreviousRelease string }
		if out := r.must("remove", site, channel, "-json"); json.Unmarshal([]byte(out), &said) != nil ||
			said.Site != site || said.Channel != channel || said.PreviousRelease != was {
			t.Errorf("remove -json says %s, want the site %s, the channel %s and the previousRelease %s", out, site, channel, was)
		}
		ev, header := r.last(site, channel)
		want := map[string]any{"site": site, "channel": channel, "previousRelease": was}
		if ev["type"] != "dev.flyerbase.hosting.v1.removed" || fmt.Sprint(ev["data"]) != fmt.Sprint(want) {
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
		if ev["id"] == move["id"] {
			t.Errorf("the event has the id of the move before it, %v", ev["id"])
		}
		if got := header.Get(jetstream.ExpectedLastSubjSeqHeader); got != strconv.FormatUint(before, 10) {
			t.Errorf("it was published after event %q of the channel, want %d: a release that came in between would be taken down unseen", got, before)
		}
	}
}

// Whoever asks the command what it can do is told.
func TestHostingRemoveIsInTheHelp(t *testing.T) {
	from, to, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = to
	var out bytes.Buffer
	err = hostingCmd([]string{"-h"}, &out, nil)
	os.Stderr = stderr
	_ = to.Close()
	said, _ := io.ReadAll(from)
	if help := out.String() + string(said); !strings.Contains(help, "rollback") || !strings.Contains(help, "remove") {
		t.Errorf("flyerbase hosting -h (%v) doesn't name the command:\n%s", err, help)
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
		out = err.Error()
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
}
