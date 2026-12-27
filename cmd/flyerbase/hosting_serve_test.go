package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// One of these tests runs the program itself: this test binary, which is flyerbase when it is
// started with serveSiteEnv.
const serveSiteEnv = "FLYERBASE_TEST_SERVE_SITE"

func init() {
	if os.Getenv(serveSiteEnv) != "" {
		_ = os.Unsetenv(serveSiteEnv)
		main()
		os.Exit(0)
	}
}

// serveSiteWord makes up a word, another one at each call.
func serveSiteWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz"
	b := []byte(begin)
	for range 5 + rand.IntN(6) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

func serveSiteWrite(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// serveSiteDir is a directory with these files.
func serveSiteDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), serveSiteWord("dist-"))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		serveSiteWrite(t, dir, name, body)
	}
	return dir
}

func serveSiteConfig(t *testing.T, config string) string {
	t.Helper()
	dir := t.TempDir()
	serveSiteWrite(t, dir, "firebase.json", config)
	return filepath.Join(dir, "firebase.json")
}

var serveSiteAddress = regexp.MustCompile(`http://[^\s/"']+:[0-9]+`)

// serveSiteOutput is what the command prints, until its address is among it.
type serveSiteOutput struct {
	r    *io.PipeReader
	w    *io.PipeWriter
	at   chan string
	done chan error
}

func newServeSiteOutput() *serveSiteOutput {
	o := &serveSiteOutput{at: make(chan string, 1), done: make(chan error, 1)}
	o.r, o.w = io.Pipe()
	go func() {
		found := false
		for lines := bufio.NewScanner(o.r); lines.Scan(); {
			if a := serveSiteAddress.FindString(lines.Text()); a != "" && !found {
				found = true
				o.at <- a
			}
		}
	}()
	return o
}

// serveSiteStart starts the command in this process, and gives its address or the error that it
// ends with. No NATS and no storage is there for it.
func serveSiteStart(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Setenv("FLYERBASE_NATS_URL", "nats://127.0.0.1:1")
	t.Setenv("FLYERBASE_S3_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("S3_ACCESS_KEY_ID", "")
	t.Setenv("S3_SECRET_ACCESS_KEY", "")
	o := newServeSiteOutput()
	go func() {
		err := hostingCmd(append([]string{"serve"}, args...), o.w, nil)
		if err == nil {
			err = errors.New("the command ended without an error")
		}
		o.done <- err
		_ = o.w.Close()
	}()
	select {
	case at := <-o.at:
		return at, nil
	case err := <-o.done:
		return "", err
	case <-time.After(20 * time.Second):
		t.Fatalf("flyerbase hosting serve %q: no address after 20 seconds, and no error either", args)
	}
	return "", nil
}

// serveSite serves a directory, at a port that is free.
func serveSite(t *testing.T, dir string, flags ...string) string {
	t.Helper()
	args := append([]string{dir, "-addr", "127.0.0.1:0"}, flags...)
	if rand.IntN(2) == 0 {
		args = append(append([]string{"-addr", "127.0.0.1:0"}, flags...), dir)
	}
	at, err := serveSiteStart(t, args...)
	if err != nil {
		t.Fatalf("flyerbase hosting serve %q: %v", args, err)
	}
	return at
}

type serveSiteAnswer struct {
	status int
	header http.Header
	body   string
}

var serveSiteClient = &http.Client{Timeout: 20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// serveSiteAsk asks for a path, as it is written, dots and all.
func serveSiteAsk(t *testing.T, method, at, path string, header ...string) serveSiteAnswer {
	t.Helper()
	u, err := url.Parse(at + path)
	if err != nil {
		t.Fatal(err)
	}
	req := &http.Request{Method: method, URL: u, Header: http.Header{"Accept-Encoding": {"identity"}}}
	if method == http.MethodPost {
		req.Body = io.NopCloser(strings.NewReader("some body"))
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := serveSiteClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return serveSiteAnswer{resp.StatusCode, resp.Header, string(body)}
}

// serveSiteAsHosted deploys the directory and serves it with the hosting server, NATS and all.
func serveSiteAsHosted(t *testing.T, dir, config string) string {
	t.Helper()
	nc, js := testenv.NATS(t)
	blobs := &memBlobs{objs: map[string][]byte{}}
	var out bytes.Buffer
	args := []string{"deploy", "www", dir, "-nats", nc.ConnectedUrl()}
	if config != "" {
		args = append(args, "-config", config)
	}
	if err := hostingCmd(args, &out, blobs); err != nil {
		t.Fatal(err)
	}
	return serveSiteHosted(t, js, blobs)
}

func serveSiteHosted(t *testing.T, js jetstream.JetStream, blobs hosting.Blobs) string {
	t.Helper()
	s := &hosting.Server{Env: hosting.Env{JS: js, Blobs: blobs, Project: "demo", Env: "dev"},
		Hosts: map[string]hosting.Target{"127.0.0.1": {Site: "www", Channel: "live"}}}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { _ = s.Run(ctx); close(ended) }()
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); cancel(); <-ended })
	return srv.URL
}

// The folder answers as the hosting server does after a deploy.
func TestServeSiteLikeTheHostingServer(t *testing.T) {
	word := func() string { return serveSiteWord("") }
	page, docs, guide, old, app, fn, user := word(), word(), word(), word(), word(), serveSiteWord("fn-"), word()
	moved, late, hour, plain := word(), word(), word(), word()
	deep, sets := word(), "X-"+word()
	text := map[string]string{}
	file := func(name string) string {
		text[name] = "This is " + name + ": " + serveSiteWord("") + "\n"
		return name
	}
	file("index.html")
	file("404.html")
	file(page + ".html")
	file(docs + "/index.html")
	file(docs + "/" + guide + ".html")
	file(page + "/" + guide + ".txt") // a folder beside a page of its name, and no index in it
	file("assets/" + app + ".js")
	file("assets/" + app + ".css")
	file("assets/a " + app + " é.svg")
	file("assets/" + app + ".unheardof")
	file("assets/" + hour + ".js")
	file("plain/" + plain + ".js")
	file("plain/" + plain + ".css")
	file("plain/" + plain + ".json")
	file(deep + ".mjs")
	file("assets/" + docs + "/" + guide + "/" + deep + ".mjs")
	file("assets/" + docs + "/" + guide + "/" + deep + ".woff2")
	file("plain/" + docs + "/" + deep + ".svg")
	file("spa/" + app + ".html")
	file("spa/" + guide + ".html") // a rewrite of /spa/** is only for what isn't there
	file(moved + ".html")          // and these two have a redirect, which goes before the file
	file("moved/" + late + ".txt")
	file("fn/" + page + ".html")
	file(".env")
	file(docs + "/.hidden/" + page + ".html")
	dir := serveSiteDir(t, text)
	serveSiteWrite(t, filepath.Dir(dir), "secret.html", "beside the site")
	serveSiteWrite(t, filepath.Dir(dir), "beside/secret.html", "beside the site")
	// A deploy leaves links out, wherever they lead.
	for link, to := range map[string]string{"link.html": "../secret.html", "within.html": page + ".html", "linked": "../beside", "docs-linked": docs,
		docs + "/link.html": "../../secret.html", docs + "/within.html": guide + ".html", docs + "/linked": "../../beside", "assets/" + docs + "/linked": "../../" + docs, docs + "/lost.html": "nothing.html"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}

	routes := fmt.Sprintf(`"redirects": [
    {"source": "/%[1]s/:slug*", "destination": "/%[2]s/:slug"},
    {"regex": "/u/(?P<id>[0-9]+)", "destination": "https://example.com/%[3]s/:id?from=u", "type": 302},
    {"source": "/%[1]s/never", "destination": "/second-rule"},
    {"source": "/assets/moved.{js,css}", "destination": "/assets/%[4]s.js"},
    {"source": "/%[7]s", "destination": "/%[6]s"},
    {"source": "/by/:year/:id", "destination": "/%[2]s/:id/of/:year"},
    {"source": "/v?/%[4]s", "destination": "/%[6]s", "type": 302},
    {"regex": "/moved/[a-z]+[.]txt", "destination": "/%[2]s", "type": 302}
  ],
  "rewrites": [
    {"source": "/fn/**", "function": "%[5]s"},
    {"source": "/spa/**", "destination": "/spa/%[4]s.html"},
    {"source": "/clean/*", "destination": "/%[6]s"},
    {"regex": "/number/[0-9]+", "destination": "/%[2]s/%[8]s"},
    {"source": "/number/*", "destination": "/%[6]s"},
    {"source": "/shop/**/item-?", "destination": "/%[6]s"},
    {"source": "/user/:id/edit", "destination": "/%[2]s/%[8]s"},
    {"source": "/lost", "destination": "/not-there.html"}
  ],
  "headers": [
    {"source": "/assets/*.@(js|css)", "headers": [{"key": "Cache-Control", "value": "max-age=31536000"}, {"key": "%[10]s", "value": "1"}]},
    {"source": "/assets/%[9]s.js", "headers": [{"key": "Cache-Control", "value": "public, max-age=3600"}]},
    {"source": "/%[2]s/**", "headers": [{"key": "Cache-Control", "value": "public, max-age=3600"}, {"key": "%[10]s", "value": "2"}]},
    {"source": "**/*.@(mjs|woff2)", "headers": [{"key": "cache-control", "value": "max-age=77, immutable"}, {"key": "x-deep", "value": "%[3]s"}]},
    {"source": "/plain/**/*.svg", "headers": [{"key": "CACHE-CONTROL", "value": "no-store"}]},
    {"source": "/user/:id/*", "headers": [{"key": "X-One-User", "value": "%[3]s"}]},
    {"source": "**", "headers": [{"key": "X-Everywhere", "value": "%[3]s"}, {"key": "Content-Language", "value": "en"}]},
    {"regex": "/(clean|number)/.+", "headers": [{"key": "X-Asked-For", "value": "%[3]s"}]},
    {"source": "/%[6]s", "headers": [{"key": "X-Robots-Tag", "value": "%[3]s"}, {"key": "Content-Language", "value": "de"}]},
    {"source": "/nowhere/**", "headers": [{"key": "X-Nowhere", "value": "%[3]s"}]}
  ]`, old, docs, user, app, fn, page, moved, guide, hour, sets)
	// The config is the hosting part alone, or a whole firebase.json.
	for form, raw := range map[string]string{"config": "{" + routes + "}",
		"firebase.json": `{"hosting": {"public": "dist", "ignore": ["**/.*"], "cleanUrls": true, ` + routes + `}, "functions": {"source": "fn"}}`} {
		t.Run(form, func(t *testing.T) {
			config := serveSiteConfig(t, raw)
			local, hosted := serveSite(t, dir, "-config", config), serveSiteAsHosted(t, dir, config)

			// What it has to be, said here once more, so that nothing hangs on the server alone.
			for _, c := range []struct {
				path     string
				status   int
				file     string // whose text it is
				location string
			}{
				{"/", 200, "index.html", ""},
				{"/index.html", 200, "index.html", ""},
				{"/" + page, 200, page + ".html", ""},
				{"/" + page + ".html", 200, page + ".html", ""},
				{"/" + docs, 200, docs + "/index.html", ""},
				{"/" + docs + "/", 200, docs + "/index.html", ""},
				{"/" + docs + "/" + guide, 200, docs + "/" + guide + ".html", ""},
				{"/assets/a%20" + app + "%20%C3%A9.svg", 200, "assets/a " + app + " é.svg", ""},
				{"/assets/" + app + ".js?v=" + user, 200, "assets/" + app + ".js", ""},
				{"/" + old + "/2026/" + guide, 301, "", "/" + docs + "/2026/" + guide},
				{"/" + old + "/never", 301, "", "/" + docs + "/never"},
				{"/u/42", 302, "", "https://example.com/" + user + "/42?from=u"},
				{"/" + old + "/2026?from=" + user, 301, "", "/" + docs + "/2026"},
				{"/u/42?to=" + user, 302, "", "https://example.com/" + user + "/42?from=u"},
				{"/" + moved + "?to=" + user, 301, "", "/" + page},
				{"/by/2026/" + user, 301, "", "/" + docs + "/" + user + "/of/2026"},
				{"/by/2026/" + user + "/more", 404, "404.html", ""},
				{"/v1/" + app, 302, "", "/" + page},
				{"/v12/" + app, 404, "404.html", ""},
				{"/shop/item-1", 200, page + ".html", ""},
				{"/shop/" + user + "/" + docs + "/item-2", 200, page + ".html", ""},
				{"/shop/" + user + "/item-22", 404, "404.html", ""},
				{"/user/" + user + "/edit", 200, docs + "/" + guide + ".html", ""},
				{"/user/" + user + "/more/edit", 404, "404.html", ""},
				{"/" + docs + "/link", 404, "404.html", ""},
				{"/" + docs + "/link.html", 404, "404.html", ""},
				{"/" + docs + "/within", 404, "404.html", ""},
				{"/" + docs + "/lost", 404, "404.html", ""},
				{"/" + docs + "/linked/secret", 404, "404.html", ""},
				{"/assets/" + docs + "/linked/" + guide, 404, "404.html", ""},
				{"/spa/some/where", 200, "spa/" + app + ".html", ""},
				{"/clean/" + user, 200, page + ".html", ""},
				{"/spa/" + guide, 200, "spa/" + guide + ".html", ""},
				{"/number/7", 200, docs + "/" + guide + ".html", ""},
				{"/number/seven", 200, page + ".html", ""},
				{"/" + moved, 301, "", "/" + page},
				{"/moved/" + late + ".txt", 302, "", "/" + docs},
				{"/link", 404, "404.html", ""},
				{"/link.html", 404, "404.html", ""},
				{"/within", 404, "404.html", ""},
				{"/linked/secret", 404, "404.html", ""},
				{"/docs-linked/" + guide, 404, "404.html", ""},
				{"/fn/" + page, 200, "fn/" + page + ".html", ""}, // a file goes before a rewrite
				{"/lost", 404, "404.html", ""},
				{"/" + user, 404, "404.html", ""},
				{"/assets", 404, "404.html", ""},
				{"/assets/", 404, "404.html", ""},
				{"/" + page + "/", 404, "404.html", ""},
				{"/.env", 404, "404.html", ""},
				{"/" + docs + "/.hidden/" + page, 404, "404.html", ""},
				{"/../secret.html", 404, "404.html", ""},
				{"/%2e%2e/secret", 404, "404.html", ""},
				{"/..%2fsecret.html", 404, "404.html", ""},
			} {
				got := serveSiteAsk(t, http.MethodGet, local, c.path)
				if got.status != c.status || got.header.Get("Location") != c.location || c.file != "" && got.body != text[c.file] {
					t.Errorf("GET %s: %d %q to %q, want %d with the text of %q, to %q", c.path, got.status, got.body, got.header.Get("Location"), c.status, c.file, c.location)
				}
			}

			for path, kind := range map[string]string{"/" + page: "text/html", "/assets/" + app + ".js": "text/javascript", "/assets/" + app + ".css": "text/css",
				"/assets/a%20" + app + "%20%C3%A9.svg": "image/svg+xml", "/" + user: "text/html"} {
				get, head := serveSiteAsk(t, http.MethodGet, local, path), serveSiteAsk(t, http.MethodHead, local, path)
				if got := get.header.Get("Content-Type"); !strings.HasPrefix(got, kind) {
					t.Errorf("GET %s has the type %q, want %s", path, got, kind)
				}
				if got := head.header.Get("Content-Length"); head.status != get.status || got != fmt.Sprint(len(get.body)) {
					t.Errorf("HEAD %s: %d with the length %q, and GET gives %d with %d bytes", path, head.status, got, get.status, len(get.body))
				}
			}
			if got := serveSiteAsk(t, http.MethodGet, local, "/"+page).header; got.Get("X-Robots-Tag") != user || got.Get("Content-Language") != "de" {
				t.Errorf("GET /%s has the headers %v, want the two of the config too", page, got)
			}
			// Every rule for headers that matches the path that was asked for counts, and none for the file that a rewrite gives.
			if got := serveSiteAsk(t, http.MethodGet, local, "/clean/"+user).header; got.Get("X-Everywhere") != user || got.Get("X-Asked-For") != user || got.Get("X-Robots-Tag") != "" {
				t.Errorf("GET /clean/%s has the headers %v, want those of its own path", user, got)
			}
			for path, want := range map[string]string{"/" + page: "no-cache", "/plain/" + plain + ".js": "no-cache", "/plain/" + plain + ".css": "no-cache", "/plain/" + plain + ".json": "no-cache",
				"/assets/" + app + ".js": "max-age=31536000", "/assets/" + hour + ".js": "public, max-age=3600", "/" + docs + "/" + guide: "public, max-age=3600",
				"/" + deep + ".mjs": "max-age=77, immutable", "/assets/" + docs + "/" + guide + "/" + deep + ".mjs": "max-age=77, immutable", "/assets/" + docs + "/" + guide + "/" + deep + ".woff2": "max-age=77, immutable",
				"/plain/" + docs + "/" + deep + ".svg": "no-store"} {
				if got := serveSiteAsk(t, http.MethodGet, local, path).header.Get("Cache-Control"); got != want {
					t.Errorf("GET %s: Cache-Control is %q, want %q", path, got, want)
				}
			}
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
				for _, path := range []string{"/" + page, "/assets/" + app + ".js", "/spa/some/where", "/" + user} {
					if got := serveSiteAsk(t, method, local, path); got.status != http.StatusMethodNotAllowed || got.header.Get("Allow") != "GET, HEAD" {
						t.Errorf("%s %s: %d, allowed is %q, want 405 with GET, HEAD", method, path, got.status, got.header.Get("Allow"))
					}
				}
			}
			// Who has the 404 page already is still told that there is nothing.
			gone := serveSiteAsk(t, http.MethodGet, local, "/"+user).header.Get("Etag")
			if got := serveSiteAsk(t, http.MethodGet, local, "/"+user, "If-None-Match", gone); got.status != http.StatusNotFound {
				t.Errorf("GET /%s with the ETag of the 404 page: %d, want 404", user, got.status)
			}

			paths := []string{"", "/%2F", "//" + page, "/" + page + "/" + guide + ".txt", "/" + page + "/" + guide, "/" + strings.ToUpper(page), "/" + docs + "/index", "/./" + page,
				"/" + docs + "/../" + page, "/" + docs + "//" + guide, "/" + docs + "/" + guide + "/", "/assets/moved.js", "/assets/moved.css", "/assets/moved.png",
				"/u/x", "/u/7/", "/" + old, "/" + old + "/", "/spa", "/spa/", "/spa/" + app, "/clean", "/clean/a/b", "/404", "/404.html", "/nowhere/at/all",
				"/index", "/assets/" + app + ".unheardof", "/assets/" + app + ".css", "/assets/" + app, "/" + page + "?" + user, "/" + docs + "/.hidden/", "/lost/",
				"/clean/" + user, "/number/12", "/number/twelve", "/number/", "/spa/" + guide, "/" + moved, "/" + moved + "/", "/moved/", "/plain/" + plain,
				"/" + old + "/2026?a=b", "/u/7?a=b", "/" + moved + "?", "/moved/" + late + ".txt?a=b&c", "/by/1/2", "/by/1", "/by/1/2/", "/by/1/2/3", "/v1/" + app, "/v/" + app, "/shop/item-1", "/shop/a/b/item-1", "/shop/item-", "/user/7/edit", "/user/7/", "/user/7/" + user, "/user/7", "/link", "/within", "/linked/secret", "/docs-linked"}
			for name := range text {
				paths = append(paths, "/"+(&url.URL{Path: name}).EscapedPath())
			}
			for _, path := range paths {
				serveSiteCompareAll(t, local, hosted, path, sets)
			}
		})
	}
}

// serveSiteCompareAll asks for a path in every way. A rule of the config that sets the hosting
// server's own Cache-Control sets the header named by sets too.
func serveSiteCompareAll(t *testing.T, local, hosted, path, sets string) {
	t.Helper()
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		serveSiteCompare(t, local, hosted, sets, method, path)
	}
	// Who has the file already asks with its ETag.
	if tag := serveSiteAsk(t, http.MethodGet, hosted, path).header.Get("Etag"); tag != "" {
		serveSiteCompare(t, local, hosted, sets, http.MethodGet, path, "If-None-Match", tag)
		serveSiteCompare(t, local, hosted, sets, http.MethodHead, path, "If-None-Match", tag)
	}
}

// serveSiteCompare asks both servers for the same.
func serveSiteCompare(t *testing.T, local, hosted, sets, method, path string, header ...string) {
	t.Helper()
	got, want := serveSiteAsk(t, method, local, path, header...), serveSiteAsk(t, method, hosted, path, header...)
	where := strings.Join(append([]string{method, path}, header...), " ")
	if got.status != want.status || got.header.Get("Location") != want.header.Get("Location") {
		t.Errorf("%s: %d to %q, and the hosting server answers %d to %q", where, got.status, got.header.Get("Location"), want.status, want.header.Get("Location"))
		return
	}
	if got, want := got.header.Get("Allow"), want.header.Get("Allow"); got != want {
		t.Errorf("%s: allowed is %q, and the hosting server says %q", where, got, want)
	}
	tag := want.header.Get("Etag")
	if tag == "" {
		return // not one of the site's files, so its words are free
	}
	if got.body != want.body {
		t.Errorf("%s: %q, and the hosting server answers %q", where, got.body, want.body)
	}
	// Where the config says nothing, the hosting server lets scripts and the like be kept for an hour.
	cache := want.header.Get("Cache-Control")
	if cache == "public, max-age=3600" && (sets == "" || want.header.Get(sets) == "") {
		cache = "no-cache"
	}
	if got := got.header.Get("Cache-Control"); got != cache {
		t.Errorf("%s: Cache-Control is %q, want %q", where, got, cache)
	}
	for _, k := range slices.Sorted(maps.Keys(want.header)) {
		switch k {
		case "Date", "Cache-Control", "X-Flyerbase-Release":
			continue
		}
		if !slices.Equal(got.header[k], want.header[k]) {
			t.Errorf("%s: %s is %q, and the hosting server's is %q", where, k, got.header[k], want.header[k])
		}
	}
	for k := range got.header {
		if k != "Last-Modified" && k != "Accept-Ranges" && !strings.HasPrefix(k, "X-Flyerbase-") && want.header[k] == nil {
			t.Errorf("%s: a header %s: %q, which the hosting server doesn't send", where, k, got.header[k])
		}
	}
}

// Without a config and without a 404 page there is still a site.
func TestServeSiteWithoutConfig(t *testing.T) {
	name, body := serveSiteWord(""), serveSiteWord("Hello ")
	at := serveSite(t, serveSiteDir(t, map[string]string{"index.html": body, name + ".html": body + "2", "sub/" + name + ".css": body + "3"}))
	for path, want := range map[string]string{"/": body, "/" + name: body + "2", "/sub/" + name + ".css": body + "3"} {
		if got := serveSiteAsk(t, http.MethodGet, at, path); got.status != http.StatusOK || got.body != want {
			t.Errorf("GET %s: %d %q, want %q", path, got.status, got.body, want)
		}
	}
	for _, path := range []string{"/sub", "/sub/", "/" + name + "x"} {
		if got := serveSiteAsk(t, http.MethodGet, at, path); got.status != http.StatusNotFound || strings.Contains(got.body, name+".css") {
			t.Errorf("GET %s: %d %q, want 404", path, got.status, got.body)
		}
	}
}

// Nor does a site need a config to answer as it would after a deploy.
func TestServeSiteWithoutConfigLikeTheHostingServer(t *testing.T) {
	name := serveSiteWord("")
	files := map[string]string{}
	for _, f := range []string{"index.html", "404.html", name + ".html", name + ".css", name + ".js", name + ".png", "sub/index.html", "sub/" + name + ".html", ".env", ".git/" + name + ".html"} {
		files[f] = serveSiteWord(f + " ")
	}
	dir := serveSiteDir(t, files)
	serveSiteWrite(t, filepath.Dir(dir), "secret.html", "beside the site")
	if err := os.Symlink("../secret.html", filepath.Join(dir, "link.html")); err != nil {
		t.Fatal(err)
	}
	local, hosted := serveSite(t, dir), serveSiteAsHosted(t, dir, "")
	for path, want := range map[string]string{"/.env": "404.html", "/link": "404.html", "/" + name + "x": "404.html", "/sub": "sub/index.html"} {
		if got := serveSiteAsk(t, http.MethodGet, local, path); got.body != files[want] {
			t.Errorf("GET %s: %d %q, want the text of %s", path, got.status, got.body, want)
		}
	}
	for _, path := range []string{"/", "/index", "/404", "/404.html", "/" + name, "/" + name + ".html", "/" + name + ".css", "/" + name + ".js", "/" + name + ".png", "/" + name + "/", "/sub", "/sub/",
		"/sub/" + name, "/.env", "/.git/" + name, "/link", "/link.html", "/../secret.html", "/" + serveSiteWord("no")} {
		serveSiteCompareAll(t, local, hosted, path, "")
	}
}

// Whatever changes in the folder shows on the next reload.
func TestServeSiteShowsChanges(t *testing.T) {
	page, style, late := serveSiteWord(""), serveSiteWord("")+".css", serveSiteWord("")
	first, second := serveSiteWord("v1 "), ""
	for range first {
		second += "x" // as long as the first
	}
	sub, target := serveSiteWord("")+"/"+serveSiteWord(""), serveSiteWord("")
	dir := serveSiteDir(t, map[string]string{"index.html": first, page + ".html": first, style: first, sub + "/index.html": first, sub + "/" + page + ".html": first, sub + "/" + style: first,
		"shells/" + target + ".html": first})
	at := serveSite(t, dir, "-config", serveSiteConfig(t, `{"rewrites": [{"source": "/app/**", "destination": "/`+late+`.html"}, {"source": "/shell/**", "destination": "/shells/`+target+`"}]}`))
	want := func(path string, status int, body string, header ...string) serveSiteAnswer {
		t.Helper()
		got := serveSiteAsk(t, http.MethodGet, at, path, header...)
		if got.status != status || body != "" && got.body != body {
			t.Errorf("GET %s: %d %q, want %d %q", path, got.status, got.body, status, body)
		}
		return got
	}
	for _, path := range []string{"/", "/" + page, "/" + style, "/" + sub, "/" + sub + "/" + page, "/" + sub + "/" + style, "/shell/" + late} {
		want(path, http.StatusOK, first)
	}
	want("/"+late, http.StatusNotFound, "")
	want("/app/x", http.StatusNotFound, "")

	for name, path := range map[string]string{"index.html": "/", page + ".html": "/" + page, style: "/" + style,
		sub + "/index.html": "/" + sub, sub + "/" + page + ".html": "/" + sub + "/" + page, sub + "/" + style: "/" + sub + "/" + style, "shells/" + target + ".html": "/shell/" + late} {
		// A browser has the first text, and asks whether that is still the one.
		tag := want(path, http.StatusOK, first).header.Get("Etag")
		if tag == "" {
			t.Fatalf("GET %s has no ETag", path)
		}
		if got := serveSiteAsk(t, http.MethodGet, at, path).header.Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET %s has Cache-Control %q, want no-cache", path, got)
		}
		want(path, http.StatusNotModified, "", "If-None-Match", tag)
		// Some tools give what they write the same time each time.
		file := filepath.Join(dir, name)
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		serveSiteWrite(t, dir, name, second)
		if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		want(path, http.StatusOK, second, "If-None-Match", tag)
		want(path, http.StatusOK, second)
		// And longer.
		serveSiteWrite(t, dir, name, second+first)
		want(path, http.StatusOK, second+first)
	}
	// A new page, also one that a rewrite was waiting for, and a new 404 page.
	serveSiteWrite(t, dir, late+".html", second)
	want("/"+late, http.StatusOK, second)
	want("/app/x", http.StatusOK, second)
	serveSiteWrite(t, dir, "404.html", first)
	want("/"+serveSiteWord(""), http.StatusNotFound, first)
	serveSiteWrite(t, dir, "new/"+late+"/index.html", first)
	want("/new/"+late, http.StatusOK, first)
	serveSiteWrite(t, dir, sub+"/"+late+".html", first)
	want("/"+sub+"/"+late, http.StatusOK, first)
	// A file takes the place of a rewrite, and gives it back.
	serveSiteWrite(t, dir, "shell/"+late+".html", first)
	want("/shell/"+late, http.StatusOK, first)
	if err := os.Remove(filepath.Join(dir, "shell", late+".html")); err != nil {
		t.Fatal(err)
	}
	want("/shell/"+late, http.StatusOK, second+first)
	// What a deploy leaves out is left out when it comes later too, in a folder as well.
	serveSiteWrite(t, filepath.Dir(dir), "secret.html", "beside the site")
	for _, in := range []string{"", sub + "/"} {
		if err := os.Symlink(filepath.Join(filepath.Dir(dir), "secret.html"), filepath.Join(dir, in+"link.html")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(dir), filepath.Join(dir, in+"linked")); err != nil {
			t.Fatal(err)
		}
		serveSiteWrite(t, dir, in+".late.html", second)
		serveSiteWrite(t, dir, in+".late/"+late+".html", second)
		for _, path := range []string{"link", "link.html", "linked/secret", ".late", ".late.html", ".late/" + late} {
			want("/"+in+path, http.StatusNotFound, first)
		}
	}
	for _, in := range []string{"", sub + "/"} {
		large := filepath.Join(dir, in+"large.bin")
		serveSiteWrite(t, dir, in+"large.bin", first)
		want("/"+in+"large.bin", http.StatusOK, first)
		if err := os.Truncate(large, hosting.MaxFile+1); err != nil {
			t.Fatal(err)
		}
		if got := serveSiteAsk(t, http.MethodGet, at, "/"+in+"large.bin"); got.status < 400 {
			t.Errorf("GET /%slarge.bin, over the limit by now: %d with %d bytes, want an error", in, got.status, len(got.body))
		}
		if err := os.Remove(large); err != nil {
			t.Fatal(err)
		}
		want("/"+in+"large.bin", http.StatusNotFound, first)
		want("/", http.StatusOK, second+first)
	}
	if err := os.Remove(filepath.Join(dir, sub, page+".html")); err != nil {
		t.Fatal(err)
	}
	want("/"+sub+"/"+page, http.StatusNotFound, first)
	if err := os.RemoveAll(filepath.Join(dir, sub)); err != nil {
		t.Fatal(err)
	}
	want("/"+sub, http.StatusNotFound, first)
	// And one that goes.
	if err := os.Remove(filepath.Join(dir, page+".html")); err != nil {
		t.Fatal(err)
	}
	want("/"+page, http.StatusNotFound, first)
	// The 404 page is a file like any other.
	serveSiteWrite(t, dir, "404.html", second)
	want("/"+page, http.StatusNotFound, second)
	if err := os.Remove(filepath.Join(dir, "404.html")); err != nil {
		t.Fatal(err)
	}
	if got := want("/"+page, http.StatusNotFound, ""); strings.Contains(got.body, second) {
		t.Errorf("GET /%s gives the 404 page that is gone: %q", page, got.body)
	}
	// A build often clears the folder, or deletes it, and then writes it again.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
	want("/", http.StatusNotFound, "")
	want("/"+style, http.StatusNotFound, "")
	serveSiteWrite(t, dir, "index.html", second)
	want("/", http.StatusOK, second)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if got := serveSiteAsk(t, http.MethodGet, at, "/"); got.status < 400 {
		t.Errorf("GET / without the folder: %d %q, want an error", got.status, got.body)
	}
	serveSiteWrite(t, dir, "index.html", first)
	want("/", http.StatusOK, first)
}

var serveSiteTag = regexp.MustCompile(`(?i)<[a-z][a-z0-9]*[^>]*>`)

// Nothing is there to call for a function, so its name is on the page.
func TestServeSiteNamesTheFunction(t *testing.T) {
	one, two := serveSiteWord("fn-"), serveSiteWord("other-")
	dir := serveSiteDir(t, map[string]string{"index.html": "home", "404.html": "gone", "api/there.html": "a file"})
	at := serveSite(t, dir, "-config", serveSiteConfig(t, `{"hosting": {"rewrites": [
		{"source": "/api/**", "function": "`+one+`"}, {"regex": "/hook/[a-z]+", "function": "`+two+`"}, {"source": "/api/late", "function": "too-late"}],
		"headers": [{"source": "**", "headers": [{"key": "X-Of-A-File", "value": "yes"}, {"key": "Cache-Control", "value": "max-age=60"}]}]}}`))
	for _, c := range []struct{ method, path, names, not string }{
		{http.MethodGet, "/api/" + serveSiteWord(""), one, two},
		{http.MethodGet, "/api", one, two},
		{http.MethodGet, "/api/late?x=1", one, "too-late"},
		{http.MethodPost, "/api/save", one, two},
		{http.MethodDelete, "/api/save/1", one, two},
		{http.MethodGet, "/hook/" + serveSiteWord(""), two, one},
		{http.MethodPut, "/hook/" + serveSiteWord(""), two, one},
		{http.MethodPatch, "/api/save/1", one, two},
		{http.MethodOptions, "/api/save", one, two},
		{http.MethodHead, "/api/save", "", two},
		{http.MethodHead, "/hook/" + serveSiteWord(""), "", one},
	} {
		got := serveSiteAsk(t, c.method, at, c.path)
		if got.status != http.StatusBadGateway || !strings.Contains(got.body, c.names) || strings.Contains(got.body, c.not) {
			t.Errorf("%s %s: %d %q, want 502 and a page that names %s", c.method, c.path, got.status, got.body, c.names)
		}
		if c.method != http.MethodHead && !serveSiteTag.MatchString(got.body) {
			t.Errorf("%s %s: %q, want HTML", c.method, c.path, got.body)
		}
		if h := got.header; h.Get("X-Of-A-File") != "" || h.Get("Cache-Control") == "max-age=60" {
			t.Errorf("%s %s has the headers %v, and those of the config are for the site's files", c.method, c.path, h)
		}
		if kind := got.header.Get("Content-Type"); !strings.HasPrefix(kind, "text/html") {
			t.Errorf("%s %s has the type %q, want a page", c.method, c.path, kind)
		}
	}
	if got := serveSiteAsk(t, http.MethodGet, at, "/api/there"); got.status != http.StatusOK || got.body != "a file" || got.header.Get("X-Of-A-File") != "yes" {
		t.Errorf("GET /api/there: %d %q, want the file", got.status, got.body)
	}
	if got := serveSiteAsk(t, http.MethodGet, at, "/hook/7"); got.status != http.StatusNotFound || got.body != "gone" {
		t.Errorf("GET /hook/7: %d %q, want the 404 page", got.status, got.body)
	}
}

// What a deploy refuses is refused here as it starts, in the same words.
func TestServeSiteRefusesWhatADeployDoes(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "home"})
	if _, err := serveSiteStart(t, dir, "-addr", "127.0.0.1:0", "-config", serveSiteConfig(t, `{"rewrites": [{"source": "**", "destination": "/index.html"}]}`)); err != nil {
		t.Fatalf("a config without a mistake: %v", err)
	}
	word := serveSiteWord("")
	for _, c := range []struct{ config, words string }{
		{`{"redirects": [{"source": "/a", "destination": "/b"}, {"source": "/` + word + `", "destination": "/b", "type": 307}]}`, "redirects[1]: type must be 301 or 302"},
		{`{"redirects": [{"source": "/a"}]}`, "redirects[0]: destination is required"},
		{`{"hosting": {"rewrites": [{"source": "/{` + word + `", "destination": "/b"}]}}`, `source "/{` + word + `": unclosed { or @(`},
		{`{"rewrites": [{"source": "/a", "destination": "/b", "function": "` + word + `"}]}`, "rewrites[0]: set exactly one of destination or function"},
		{`{"rewrites": [{"source": "/a", "function": "Not A Name"}]}`, `function name "Not A Name"`},
		{`{"rewrites": [{"source": "/a", "run": {"serviceId": "` + word + `"}}]}`, `unknown field "run"`},
		{`{"headers": [{"source": "/a", "headers": [{"key": "ETag", "value": "` + word + `"}]}]}`, `header "ETag" can't be set`},
		{`{"headers": [{"regex": "(` + word + `", "headers": [{"key": "X", "value": "y"}]}]}`, "missing closing )"},
		{`{"` + word + `": 1}`, word},
		{`{"redirects": [`, "unexpected EOF"},
	} {
		file := serveSiteConfig(t, c.config)
		at, err := serveSiteStart(t, dir, "-addr", "127.0.0.1:0", "-config", file)
		if err == nil {
			t.Errorf("it serves at %s with the config %s, want an error", at, c.config)
			continue
		}
		raw, _ := os.ReadFile(file)
		_, deploy := hosting.ParseConfig(raw)
		if deploy == nil || !strings.Contains(err.Error(), c.words) || !strings.Contains(err.Error(), deploy.Error()) {
			t.Errorf("the config %s: %q, want the words of a deploy, %v", c.config, err, deploy)
		}
	}
	// A deploy of nothing is refused too, and so is a config that isn't there.
	empty, gone := serveSiteDir(t, map[string]string{".env": "x"}), filepath.Join(dir, serveSiteWord("gone-"))
	for _, c := range []struct {
		words string
		args  []string
	}{
		{"has no files", []string{empty}}, {filepath.Base(gone), []string{gone}}, {filepath.Base(gone), []string{dir, "-config", gone}},
		{"arguments", nil}, {"arguments", []string{dir, dir}},
	} {
		if at, err := serveSiteStart(t, append(c.args, "-addr", "127.0.0.1:0")...); err == nil || !strings.Contains(err.Error(), c.words) {
			t.Errorf("flyerbase hosting serve %q: at %q, %v, want an error with %q", c.args, at, err, c.words)
		}
	}
	// And one of a file that is too large, which takes no room on the disk here.
	large := serveSiteDir(t, map[string]string{"index.html": "home", "sub/large.bin": ""})
	if err := os.Truncate(filepath.Join(large, "sub", "large.bin"), hosting.MaxFile+1); err != nil {
		t.Fatal(err)
	}
	_, _, deploy := hosting.Scan(large)
	if at, err := serveSiteStart(t, large, "-addr", "127.0.0.1:0"); deploy == nil || err == nil || !strings.Contains(err.Error(), deploy.Error()) {
		t.Errorf("a file of more than %d bytes: at %q, %v, want the words of a deploy, %v", hosting.MaxFile, at, err, deploy)
	}
	// Somebody else has the port.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if at, err := serveSiteStart(t, dir, "-addr", l.Addr().String()); err == nil {
		t.Errorf("it serves at %s, where somebody else is", at)
	}
}

// The program itself: it says where the site is, serves it on this computer alone, and ends
// when it is told to.
func TestServeSiteProgram(t *testing.T) {
	body := serveSiteWord("Hello ")
	dir := serveSiteDir(t, map[string]string{"dist/index.html": body, "firebase.json": `{"hosting": {"public": "dist", "redirects": [{"source": "/old", "destination": "/"}]}}`})
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func(args ...string) (string, *exec.Cmd, *bytes.Buffer) {
		t.Helper()
		cmd := exec.Command(self, append([]string{"hosting", "serve", "./dist", "-config", "firebase.json"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), serveSiteEnv+"=1", "FLYERBASE_NATS_URL=nats://127.0.0.1:1", "S3_ACCESS_KEY_ID=", "S3_SECRET_ACCESS_KEY=")
		o, stderr := newServeSiteOutput(), &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = o.w, stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { o.done <- cmd.Wait(); _ = o.w.Close() }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		select {
		case at := <-o.at:
			t.Cleanup(func() {
				_ = cmd.Process.Signal(os.Interrupt)
				select {
				case err := <-o.done:
					t.Logf("it ended after Ctrl-C: %v", err)
				case <-time.After(20 * time.Second):
					t.Error("it goes on after Ctrl-C")
				}
			})
			return at, cmd, stderr
		case err := <-o.done:
			return "", cmd, bytes.NewBufferString(fmt.Sprint(err, " ", stderr))
		case <-time.After(20 * time.Second):
			t.Fatal("no address after 20 seconds")
		}
		return "", nil, nil
	}
	check := func(at string) {
		t.Helper()
		if got := serveSiteAsk(t, http.MethodGet, at, "/"); got.status != http.StatusOK || got.body != body {
			t.Errorf("GET %s/: %d %q, want %q", at, got.status, got.body, body)
		}
		if got := serveSiteAsk(t, http.MethodGet, at, "/old"); got.status != http.StatusMovedPermanently || got.header.Get("Location") != "/" {
			t.Errorf("GET %s/old: %d to %q, want 301 to /", at, got.status, got.header.Get("Location"))
		}
	}
	at, _, said := start("-addr", "127.0.0.1:0")
	if at == "" {
		t.Fatalf("it ends with %s", said)
	}
	check(at)

	// It is where it is told to be.
	for _, host := range []string{"127.0.0.1", "localhost"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(l.Addr().String())
		_ = l.Close()
		if at, _, said = start("-addr", host+":"+port); at == "" {
			t.Fatalf("with -addr %s:%s it ends with %s", host, port, said)
		}
		check(at)
		if u, err := url.Parse(at); err != nil || u.Port() != port || !slices.Contains([]string{"localhost", "127.0.0.1"}, u.Hostname()) {
			t.Errorf("with -addr %s:%s it is at %s", host, port, at)
		}
	}
	if at, _, said = start("-addr", "localhost:0"); at == "" {
		t.Fatalf("with -addr localhost:0 it ends with %s", said)
	}
	check(at)

	// Without -addr it is at port 5000. Another run of these tests may be there for a moment.
	free := func() error {
		for _, host := range []string{"127.0.0.1", ""} {
			l, err := net.Listen("tcp", host+":5000")
			if err != nil {
				return err
			}
			_ = l.Close()
		}
		return nil
	}
	taken := free()
	for until := time.Now().Add(30 * time.Second); taken != nil && time.Now().Before(until); taken = free() {
		time.Sleep(100 * time.Millisecond)
	}
	if taken != nil {
		t.Logf("another program has the port, so this isn't tried here: %v", taken)
		return
	}
	if at, _, said = start(); at == "" {
		t.Fatalf("it ends with %s", said)
	}
	check(at)
	if u, err := url.Parse(at); err != nil || u.Port() != "5000" || !slices.Contains([]string{"localhost", "127.0.0.1"}, u.Hostname()) {
		t.Errorf("it is at %s, want localhost:5000", at)
	}
	// On Linux, all of 127.0.0.0/8 is this computer, so this one tells whether others get in.
	if c, err := net.DialTimeout("tcp", "127.0.0.2:5000", 5*time.Second); err == nil {
		_ = c.Close()
		t.Error("it listens to more than localhost, so others in the network can see the site")
	}
}

// What a person sees: where the site is, and what its pages answer.
func TestServeSiteDemo(t *testing.T) {
	t.Chdir(serveSiteDir(t, map[string]string{"dist/about.html": "<h1>About us</h1>", "dist/404.html": "<h1>Nothing here</h1>",
		"firebase.json": `{"hosting": {"public": "dist", "redirects": [{"source": "/team", "destination": "/about"}],
			"rewrites": [{"source": "/api/**", "function": "orders"}]}}`}))
	stderr := os.Stderr
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = null // the usage, before there is such a command
		t.Cleanup(func() { os.Stderr = stderr; _ = null.Close() })
	}
	fmt.Println("$ flyerbase hosting serve ./dist -config firebase.json")
	at, err := serveSiteStart(t, "./dist", "-config", "firebase.json", "-addr", "127.0.0.1:0")
	if err != nil {
		fmt.Println("flyerbase hosting:", err)
		t.Fatal("there is no site")
	}
	var wrong []string
	for _, c := range []struct {
		path   string
		status int
		has    string
	}{{"/about", 200, "About us"}, {"/team", 301, "/about"}, {"/nowhere", 404, "Nothing here"}, {"/api/orders", 502, "orders"}} {
		got := serveSiteAsk(t, http.MethodGet, at, c.path)
		said := strings.Join(strings.Fields(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(got.body, " ")), " ")
		if to := got.header.Get("Location"); to != "" {
			said = "goes to " + to
		}
		fmt.Printf("> GET %s\n%d %s\n", c.path, got.status, said)
		if got.status != c.status || !strings.Contains(said, c.has) {
			wrong = append(wrong, fmt.Sprintf("GET %s: want %d and %q", c.path, c.status, c.has))
		}
	}
	serveSiteWrite(t, ".", "dist/about.html", "<h1>About all of us</h1>")
	got := serveSiteAsk(t, http.MethodGet, at, "/about")
	fmt.Printf("Now somebody changes dist/about.html.\n> GET /about\n%d %s\n", got.status, strings.NewReplacer("<h1>", "", "</h1>", "").Replace(got.body))
	if !strings.Contains(got.body, "About all of us") {
		wrong = append(wrong, "the change doesn't show")
	}
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
