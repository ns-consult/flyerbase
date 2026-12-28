package hosting

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/storage"
)

// zipClient takes answers as they are sent: Go's own client would ask for gzip and unpack it by itself.
var zipClient = &http.Client{
	Transport:     &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 16},
	Timeout:       time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// zipAnswer is what a server sent: raw is the body on the wire, and text what a browser makes of it.
type zipAnswer struct {
	status int
	head   http.Header
	raw    []byte
	text   string
	zipped bool
}

func (a zipAnswer) etag() string { return a.head.Get("ETag") }

// varies says whether the answer tells caches that it depends on this header of the request.
func (a zipAnswer) varies(name string) bool {
	for _, line := range a.head.Values("Vary") {
		for part := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), name) {
				return true
			}
		}
	}
	return false
}

// zipAsk sends one request. The headers are name, value, name, value and so on.
func zipAsk(t *testing.T, method, url string, headers ...string) zipAnswer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	a, err := zipDo(req)
	if err != nil {
		t.Fatalf("%s %s %q: %v", method, url, headers, err)
	}
	return a
}

func zipDo(req *http.Request) (zipAnswer, error) {
	res, err := zipClient.Do(req)
	if err != nil {
		return zipAnswer{}, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return zipAnswer{}, err
	}
	a := zipAnswer{status: res.StatusCode, head: res.Header, raw: raw, text: string(raw)}
	switch got := res.Header.Values("Content-Encoding"); {
	case len(got) == 0:
	case len(got) == 1 && got[0] == "gzip":
		a.zipped = true
		if len(raw) > 0 {
			r, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				return a, fmt.Errorf("it says gzip and isn't: %w", err)
			}
			text, err := io.ReadAll(r)
			if err != nil {
				return a, fmt.Errorf("unpacking it: %w", err)
			}
			a.text = string(text)
		}
	default:
		return a, nil
	}
	if n := res.Header.Get("Content-Length"); req.Method == http.MethodGet && res.StatusCode != http.StatusNotModified && n != strconv.Itoa(len(raw)) {
		return a, fmt.Errorf("Content-Length is %q, and %d bytes were sent", n, len(raw))
	}
	return a, nil
}

// zipText is a text of n bytes that gets smaller by being compressed, another one for each seed.
func zipText(seed uint64, n int) string {
	r := rand.New(rand.NewPCG(seed, 7)) //nolint:gosec // the same text each time is what is wanted here
	words := make([]string, 400)
	for i := range words {
		words[i] = strconv.FormatUint(r.Uint64(), 36)
	}
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(words[r.IntN(len(words))])
		b.WriteByte(' ')
	}
	return b.String()[:n]
}

// zipDense is a text of n bytes that takes nearly as many when it is compressed, about nine tenths.
func zipDense(seed uint64, n int) string {
	raw := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{byte(seed), 5}).Read(raw)
	for i, b := range raw {
		if i%200 < 20 {
			raw[i] = 'f'
		} else {
			raw[i] = b%200 + 32
		}
	}
	return string(raw)
}

// zipNoise is n bytes that don't get smaller.
func zipNoise(seed uint64, n int) string {
	raw := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{byte(seed), 9}).Read(raw)
	return string(raw)
}

// zipRelease puts files on a channel of the site www. types says which type a file is served with,
// where that isn't left to its name, since not every machine knows the same names.
func zipRelease(t *testing.T, e Env, channel, dir, config string, types map[string]string) {
	t.Helper()
	m, local, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	if config != "" {
		if m.Config, err = ParseConfig([]byte(config)); err != nil {
			t.Fatal(err)
		}
	}
	for name, typ := range types {
		f, ok := m.Files[name]
		if !ok {
			t.Fatalf("no file %s", name)
		}
		f.ContentType = typ
		m.Files[name] = f
	}
	id, _, err := e.Upload(t.Context(), "www", m, local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(t.Context(), "www", channel, id, origin); err != nil {
		t.Fatal(err)
	}
}

// zipServe starts s for the site's live channel at 127.0.0.1 and says where.
func zipServe(t *testing.T, s *Server) string {
	t.Helper()
	s.Hosts = map[string]Target{"127.0.0.1": {"www", "live"}, "localhost": {"www", "next"}}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = s.Run(ctx) }()
	srv := httptest.NewServer(s)
	t.Cleanup(func() {
		zipClient.CloseIdleConnections()
		srv.Close()
		cancel()
		<-ended
	})
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("the server never caught up")
	}
	return srv.URL
}

// zipBoth serves the same files from the hosting server and as flyerbase hosting serve does.
func zipBoth(t *testing.T, files map[string]string, config string) map[string]string {
	t.Helper()
	dir := site(t, files)
	e, _ := setup(t)
	zipRelease(t, e, "live", dir, config, nil)
	file := ""
	if config != "" {
		file = filepath.Join(t.TempDir(), "firebase.json")
		if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := NewLocal(dir, file)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l)
	t.Cleanup(srv.Close)
	return map[string]string{"hosting server": zipServe(t, &Server{Env: e}), "hosting serve": srv.URL}
}

// zipWant checks that an answer to GET is this file in this form.
func zipWant(t *testing.T, what string, a zipAnswer, status int, body string, zipped bool) {
	t.Helper()
	form := map[bool]string{true: "compressed", false: "as it is"}
	switch {
	case a.status != status:
		t.Errorf("%s: status %d, want %d", what, a.status, status)
	case a.zipped != zipped || !zipped && a.head.Get("Content-Encoding") != "":
		t.Errorf("%s: came %s (Content-Encoding %q), want it %s", what, form[a.zipped], a.head.Get("Content-Encoding"), form[zipped])
	case a.text != body:
		t.Errorf("%s: %d bytes that aren't the file's %d", what, len(a.text), len(body))
	case zipped && len(a.raw) >= len(body):
		t.Errorf("%s: %d bytes were sent for a file of %d", what, len(a.raw), len(body))
	}
}

// What a browser gets that takes gzip, and what every other one gets.
func TestCompressedSite(t *testing.T) {
	page := "<!doctype html>\n<title>Flyers</title>\n" + strings.Repeat("<li class=\"flyer\">A flyer for the summer fair</li>\n", 900)
	script := strings.Repeat("export function flyer(id) { return fetch('/flyers/' + id) }\n", 1500)
	files := map[string]string{"index.html": page, "app.js": script, "photo.png": zipNoise(1, 20000), "robots.txt": "User-agent: *\n"}
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, files), "", nil)
	url := zipServe(t, &Server{Env: e})

	type row struct {
		path, body string
		zipped     bool
	}
	rows := []row{{"/", page, true}, {"/app.js", script, true}, {"/photo.png", files["photo.png"], false}, {"/robots.txt", files["robots.txt"], false}}
	fmt.Println("file          has      a browser with gzip gets      any other gets")
	var with, without []zipAnswer
	for _, r := range rows {
		a, b := zipAsk(t, "GET", url+r.path, "Accept-Encoding", "gzip, deflate, br"), zipAsk(t, "GET", url+r.path)
		with, without = append(with, a), append(without, b)
		how := ""
		if a.zipped {
			how = "gzip"
		}
		fmt.Printf("%-12s %6d %14d bytes %-4s %17d bytes\n", r.path, len(r.body), len(a.raw), how, len(b.raw))
	}
	for i, r := range rows {
		zipWant(t, r.path+" with gzip", with[i], http.StatusOK, r.body, r.zipped)
		zipWant(t, r.path+" without", without[i], http.StatusOK, r.body, false)
	}
}

// Which files are compressed: the type that a file is served with and its size decide.
func TestCompressedTypes(t *testing.T) {
	text := zipText(1, 3000)
	types := map[string]string{}
	files := map[string]string{}
	add := func(kind string, all ...string) {
		for i, typ := range all {
			name := fmt.Sprintf("%s%02d", kind, i)
			files[name], types["/"+name] = text+name, typ
		}
	}
	add("yes", "text/html; charset=utf-8", "text/html", "text/css; charset=utf-8", "text/css", "text/javascript; charset=utf-8", "text/javascript",
		"application/javascript", "application/json", "application/json; charset=utf-8", "application/ld+json", "application/manifest+json",
		"text/xml; charset=utf-8", "application/xml", "application/rss+xml", "image/svg+xml", "application/wasm",
		"image/svg+xml; charset=utf-8", "application/problem+json; charset=utf-8", "application/vnd.flyers.v2+json", "application/atom+xml;charset=utf-8",
		"Text/HTML; Charset=UTF-8", "Application/JSON", "image/SVG+XML", "text/plain; charset=utf-8", "text/plain")
	add("no", "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/x-icon", "video/mp4", "audio/mpeg", "font/woff2", "font/ttf",
		"application/pdf", "application/zip", "application/gzip", "application/octet-stream")
	// The same bytes under two types: each goes by its own.
	files["same.png"], files["same.txt"], files["same2.png"] = text, text, text
	types["/same.png"], types["/same.txt"], types["/same2.png"] = "image/png", "text/plain", "image/png"

	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, files), "", types)
	url := zipServe(t, &Server{Env: e})
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		zipped := strings.HasPrefix(name, "yes") || name == "same.txt"
		what := name + " as " + types["/"+name]
		plain := zipAsk(t, "GET", url+"/"+name)
		zipWant(t, what+" without gzip", plain, http.StatusOK, files[name], false)
		a := zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip")
		zipWant(t, what, a, http.StatusOK, files[name], zipped)
		if got := a.head.Get("Content-Type"); got != types["/"+name] {
			t.Errorf("%s: came as %q", what, got)
		}
		if !zipped && a.etag() != plain.etag() {
			t.Errorf("%s: goes out as it is, and its ETag is %s for one browser and %s for the other", what, a.etag(), plain.etag())
		}
	}
}

// flyerbase hosting serve goes by the types that it gives the files itself.
func TestCompressedLocalTypes(t *testing.T) {
	text := zipText(31, 3000)
	files := map[string]string{}
	for _, end := range []string{"html", "css", "js", "json", "svg", "xml", "wasm", "png", "jpg", "webp", "pdf"} {
		files["a."+end] = text + end
	}
	l, err := NewLocal(site(t, files), "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l)
	defer srv.Close()
	for name, body := range files {
		a := zipAsk(t, "GET", srv.URL+"/"+name, "Accept-Encoding", "gzip")
		zipWant(t, name+" as "+a.head.Get("Content-Type"), a, http.StatusOK, body, !slices.Contains([]string{"a.png", "a.jpg", "a.webp", "a.pdf"}, name))
	}
}

// From 1,024 bytes on, and only what gets smaller.
func TestCompressedFromWhichSize(t *testing.T) {
	files := map[string]string{
		"below.txt": strings.Repeat("a", 1023), "at.txt": strings.Repeat("a", 1024), "above.txt": strings.Repeat("a", 1025),
		"empty.txt": "", "accents.txt": strings.Repeat("é", 600), // 1,200 bytes
		"noise.txt": zipNoise(2, 5000), "large.css": zipText(3, 700000),
	}
	zipped := []string{"at.txt", "above.txt", "accents.txt", "large.css"}
	for server, url := range zipBoth(t, files, "") {
		for name, body := range files {
			want := slices.Contains(zipped, name)
			for range 2 {
				a := zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip")
				zipWant(t, server+": "+name, a, http.StatusOK, body, want)
				if again := zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip", "If-None-Match", a.etag()); again.status != http.StatusNotModified {
					t.Errorf("%s: %s: a browser that has it gets %d, want 304", server, name, again.status)
				}
			}
		}
	}
}

// Who gets it compressed: whoever names gzip and doesn't refuse it.
func TestCompressedForWhom(t *testing.T) {
	body := zipText(4, 4000)
	urls := zipBoth(t, map[string]string{"app.js": body}, "")
	for server, url := range urls {
		for _, c := range []struct {
			asks   []string
			zipped bool
		}{
			{[]string{"gzip"}, true}, {[]string{"gzip, deflate, br, zstd"}, true}, {[]string{"br, gzip"}, true}, {[]string{"br,gzip"}, true}, {[]string{"GZip"}, true},
			{[]string{"gzip;q=1"}, true}, {[]string{"gzip;q=0.001"}, true}, {[]string{"gzip ; q=0.5"}, true}, {[]string{"br;q=0, gzip"}, true},
			{[]string{"gzip;q=1.0, *;q=0"}, true}, {[]string{"*;q=0, gzip"}, true}, {[]string{"identity;q=0, gzip"}, true}, {[]string{"br", "gzip"}, true},
			{nil, false}, {[]string{""}, false}, {[]string{"br"}, false}, {[]string{"deflate, br"}, false}, {[]string{"identity"}, false},
			{[]string{"gzip;q=0"}, false}, {[]string{"gzip; q=0"}, false}, {[]string{"gzip;q=0.0"}, false}, {[]string{"gzip;q=0.00"}, false}, {[]string{"gzip;Q=0"}, false},
			{[]string{"GZIP; Q=0.0"}, false}, {[]string{"gzip;Q=0.5"}, true}, {[]string{"gzip;q=0.000"}, false},
			{[]string{"gzip;q=0, br"}, false}, {[]string{"br;q=1, gzip;q=0"}, false}, {[]string{"gzip;q=0, *"}, false}, {[]string{"br", "gzip;q=0"}, false},
			{[]string{"notgzip"}, false}, {[]string{"gzipped"}, false},
		} {
			var headers []string
			for _, a := range c.asks {
				headers = append(headers, "Accept-Encoding", a)
			}
			a := zipAsk(t, "GET", url+"/app.js", headers...)
			zipWant(t, fmt.Sprintf("%s: Accept-Encoding %q", server, c.asks), a, http.StatusOK, body, c.zipped)
			if !a.varies("Accept-Encoding") {
				t.Errorf("%s: Accept-Encoding %q: Vary is %q, and a cache would give this answer to everybody", server, c.asks, a.head.Values("Vary"))
			}
		}
	}
}

// HEAD says what GET would, also when nobody has asked for the file before.
func TestCompressedHead(t *testing.T) {
	files := map[string]string{"first.html": zipText(5, 6000), "second.html": zipText(6, 6000), "404.html": zipText(7, 6000), "pic.png": zipText(8, 6000)}
	for server, url := range zipBoth(t, files, "") {
		for _, p := range []string{"/first.html", "/second", "/nobody", "/pic.png"} {
			for _, asks := range []string{"gzip", "br"} {
				head := zipAsk(t, "HEAD", url+p, "Accept-Encoding", asks)
				a := zipAsk(t, "GET", url+p, "Accept-Encoding", asks)
				if want := p != "/pic.png" && asks == "gzip"; a.zipped != want {
					t.Errorf("%s: %s for %s: compressed %v, want %v", server, p, asks, a.zipped, want)
				}
				if len(head.raw) != 0 || head.status != a.status {
					t.Errorf("%s: HEAD %s: %d with %d bytes, and GET is %d", server, p, head.status, len(head.raw), a.status)
				}
				for _, h := range []string{"Content-Length", "Content-Encoding", "Content-Type", "ETag", "Vary", "Cache-Control"} {
					if got, want := head.head.Values(h), a.head.Values(h); !slices.Equal(got, want) {
						t.Errorf("%s: HEAD %s for %s has %s %q, and GET %q", server, p, asks, h, got, want)
					}
				}
			}
		}
	}
}

// Each form has an ETag of its own, the same on every server, and 304 is for whoever has the form that they would get.
func TestCompressedETag(t *testing.T) {
	files := map[string]string{"a.css": zipText(9, 5000), "b.css": zipText(10, 5000), "404.html": zipText(11, 5000)}
	e, _ := setup(t)
	dir := site(t, files)
	zipRelease(t, e, "live", dir, "", nil)
	first, second := zipServe(t, &Server{Env: e}), zipServe(t, &Server{Env: e})
	l, err := NewLocal(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l)
	defer srv.Close()

	seen := map[string]string{}
	for _, name := range []string{"a.css", "b.css"} {
		plain := zipAsk(t, "GET", first+"/"+name)
		zipped := zipAsk(t, "GET", first+"/"+name, "Accept-Encoding", "gzip")
		zipWant(t, name, zipped, http.StatusOK, files[name], true)
		for form, tag := range map[string]string{"as it is": plain.etag(), "compressed": zipped.etag()} {
			if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' || strings.Contains(tag[1:len(tag)-1], `"`) {
				t.Errorf("%s %s: %s is no ETag in quotes", name, form, tag)
			}
			if other, ok := seen[tag]; ok {
				t.Errorf("%s %s has the ETag of %s", name, form, other)
			}
			seen[tag] = name + " " + form
		}
		for _, url := range []string{first, second, srv.URL} {
			if got := zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip").etag(); got != zipped.etag() {
				t.Errorf("%s: another server has the ETag %s for the same bytes, this one %s", name, got, zipped.etag())
			}
			if got := zipAsk(t, "GET", url+"/"+name).etag(); got != plain.etag() {
				t.Errorf("%s as it is: the ETag is %s on one server and %s on another", name, got, plain.etag())
			}
			for _, method := range []string{"GET", "HEAD"} {
				for _, c := range []struct {
					tag, asks string
					status    int
				}{{zipped.etag(), "gzip", 304}, {plain.etag(), "br", 304}, {zipped.etag(), "br", 200}, {zipped.etag(), "gzip;q=0", 200}, {`"other"`, "gzip", 200}} {
					a := zipAsk(t, method, url+"/"+name, "Accept-Encoding", c.asks, "If-None-Match", c.tag)
					if a.status != c.status {
						t.Errorf("%s %s for %s with If-None-Match %s: %d, want %d", method, name, c.asks, c.tag, a.status, c.status)
						continue
					}
					if !a.varies("Accept-Encoding") {
						t.Errorf("%s %s: a %d has Vary %q", method, name, a.status, a.head.Values("Vary"))
					}
					if a.status == 200 && c.tag == zipped.etag() {
						if method == "GET" {
							zipWant(t, name+" for "+c.asks+" with the ETag of the compressed one", a, http.StatusOK, files[name], false)
						}
						if a.etag() != plain.etag() {
							t.Errorf("%s %s for %s: the ETag is %s, want %s", method, name, c.asks, a.etag(), plain.etag())
						}
					}
					if a.status == 304 && (len(a.raw) > 0 || a.etag() != c.tag) {
						t.Errorf("%s %s: a 304 with %d bytes and the ETag %s, want none and %s", method, name, len(a.raw), a.etag(), c.tag)
					}
				}
			}
		}
	}
	// The page for 404 says so also to a browser that has it.
	lost := zipAsk(t, "GET", first+"/nobody", "Accept-Encoding", "gzip")
	zipWant(t, "the page for 404", lost, http.StatusNotFound, files["404.html"], true)
	again := zipAsk(t, "GET", first+"/nobody", "Accept-Encoding", "gzip", "If-None-Match", lost.etag())
	zipWant(t, "the page for 404 again", again, http.StatusNotFound, files["404.html"], true)
}

// Pages by their clean addresses, a rewrite's file, the page for 404, and what the site's own config says.
func TestCompressedWithConfig(t *testing.T) {
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	_, _ = io.WriteString(w, zipText(32, 90000))
	_ = w.Close()
	files := map[string]string{
		"gzip.js": packed.String(), "zstd.js": zipText(33, 5000), "index.html": zipText(12, 5000), "docs/index.html": zipText(13, 5000), "about.html": zipText(14, 5000), "404.html": zipText(15, 5000),
		"packed.js": zipText(16, 5000), "lower.js": zipText(17, 5000), "app.js": zipText(18, 5000),
	}
	config := `{"hosting": {
		"redirects": [{"source": "/old", "destination": "/about", "type": 302}],
		"rewrites": [{"source": "/app/**", "destination": "/index.html"}],
		"headers": [
			{"source": "/app.js", "headers": [{"key": "Vary", "value": "Cookie"}, {"key": "Cache-Control", "value": "max-age=60"}]},
			{"source": "/gzip.js", "headers": [{"key": "Content-Encoding", "value": "gzip"}]},
			{"source": "/zstd.js", "headers": [{"key": "Content-Encoding", "value": "zstd"}]},
			{"source": "/packed.js", "headers": [{"key": "Content-Encoding", "value": "br"}]},
			{"source": "/lower.js", "headers": [{"key": "content-encoding", "value": "br"}]}]}}`
	for server, url := range zipBoth(t, files, config) {
		for _, c := range []struct {
			path, name string
			status     int
		}{
			{"/", "index.html", 200}, {"/docs/", "docs/index.html", 200}, {"/docs", "docs/index.html", 200}, {"/about", "about.html", 200},
			{"/app/any/page", "index.html", 200}, {"/nobody", "404.html", 404}, {"/app.js", "app.js", 200},
		} {
			a := zipAsk(t, "GET", url+c.path, "Accept-Encoding", "gzip")
			zipWant(t, server+": "+c.path, a, c.status, files[c.name], true)
			b := zipAsk(t, "GET", url+c.path)
			zipWant(t, server+": "+c.path+" without gzip", b, c.status, files[c.name], false)
			for _, x := range []zipAnswer{a, b} {
				if !x.varies("Accept-Encoding") {
					t.Errorf("%s: %s: Vary is %q", server, c.path, x.head.Values("Vary"))
				}
				if c.path == "/app.js" && (!x.varies("Cookie") || x.head.Get("Cache-Control") != "max-age=60") {
					t.Errorf("%s: the config's headers are gone: Vary %q, Cache-Control %q", server, x.head.Values("Vary"), x.head.Get("Cache-Control"))
				}
			}
		}
		have := zipAsk(t, "GET", url+"/app.js", "Accept-Encoding", "gzip")
		if a := zipAsk(t, "GET", url+"/app.js", "Accept-Encoding", "gzip", "If-None-Match", have.etag()); a.status != http.StatusNotModified ||
			!a.varies("Cookie") || !a.varies("Accept-Encoding") || a.head.Get("Cache-Control") != "max-age=60" {
			t.Errorf("%s: a browser that has /app.js: %d, Vary %q, Cache-Control %q", server, a.status, a.head.Values("Vary"), a.head.Get("Cache-Control"))
		}
		for name, coding := range map[string]string{"packed.js": "br", "lower.js": "br", "gzip.js": "gzip", "zstd.js": "zstd"} {
			plain := zipAsk(t, "GET", url+"/"+name)
			a := zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip, br, zstd")
			if got := a.head.Values("Content-Encoding"); !slices.Equal(got, []string{coding}) || string(a.raw) != files[name] || a.etag() != plain.etag() {
				t.Errorf("%s: %s, which its config says is packed already: Content-Encoding %q, ETag %s (without gzip %s), %d bytes that are the file's: %v",
					server, name, got, a.etag(), plain.etag(), len(a.raw), string(a.raw) == files[name])
			}
		}
		if a := zipAsk(t, "GET", url+"/old", "Accept-Encoding", "gzip"); a.status != 302 || a.head.Get("Location") != "/about" || a.head.Get("Content-Encoding") != "" {
			t.Errorf("%s: a redirect: %d to %q, Content-Encoding %q", server, a.status, a.head.Get("Location"), a.head.Get("Content-Encoding"))
		}
	}
}

// A function's answer goes through as it is, and the function sees what the browser takes.
func TestCompressedNotFunctions(t *testing.T) {
	text := zipText(19, 5000)
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	_, _ = io.WriteString(w, text)
	_ = w.Close()
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Asked", strings.Join(r.Header.Values("Accept-Encoding"), "|"))
		w.Header().Set("ETag", `"mine"`)
		if r.URL.Path == "/api/packed" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(packed.Len()))
			_, _ = w.Write(packed.Bytes())
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(text)))
		_, _ = io.WriteString(w, text)
	}))
	defer fn.Close()
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, map[string]string{"index.html": text}), `{"hosting": {"rewrites": [{"source": "/api/**", "function": "api"}]}}`, nil)
	url := zipServe(t, &Server{Env: e, FunctionURL: func(string) string { return fn.URL }})

	zipWant(t, "a page of the site", zipAsk(t, "GET", url+"/", "Accept-Encoding", "gzip"), http.StatusOK, text, true)
	for _, asks := range []string{"gzip", "br, gzip", "gzip;q=0"} {
		a := zipAsk(t, "GET", url+"/api/plain", "Accept-Encoding", asks)
		zipWant(t, "a function's answer for "+asks, a, http.StatusOK, text, false)
		if a.head.Get("X-Asked") != asks || a.etag() != `"mine"` || len(a.head.Values("Vary")) > 0 {
			t.Errorf("a function was asked with Accept-Encoding %q, want %q, and its answer has the ETag %s and Vary %q",
				a.head.Get("X-Asked"), asks, a.etag(), a.head.Values("Vary"))
		}
	}
	a := zipAsk(t, "GET", url+"/api/packed", "Accept-Encoding", "gzip")
	if !a.zipped || !bytes.Equal(a.raw, packed.Bytes()) || a.etag() != `"mine"` {
		t.Errorf("what a function has packed itself came changed: Content-Encoding %q, ETag %s, %d bytes of %d", a.head.Get("Content-Encoding"), a.etag(), len(a.raw), packed.Len())
	}
}

// A new release at the same address, and another channel, get their own bytes.
func TestCompressedAfterARelease(t *testing.T) {
	first, second, other := zipText(20, 5000), zipText(21, 5000), zipText(22, 5000)
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, map[string]string{"index.html": first}), "", nil)
	zipRelease(t, e, "next", site(t, map[string]string{"index.html": other}), "", nil)
	url := zipServe(t, &Server{Env: e})
	old := zipAsk(t, "GET", url+"/", "Accept-Encoding", "gzip")
	zipWant(t, "the first release", old, http.StatusOK, first, true)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/", nil)
	req.Host = "localhost"
	req.Header.Set("Accept-Encoding", "gzip")
	a, err := zipDo(req)
	if err != nil {
		t.Fatal(err)
	}
	zipWant(t, "the other channel", a, http.StatusOK, other, true)

	zipRelease(t, e, "live", site(t, map[string]string{"index.html": second}), "", nil)
	var now zipAnswer
	waitFor(t, func() bool {
		now = zipAsk(t, "GET", url+"/", "Accept-Encoding", "gzip", "If-None-Match", old.etag())
		return now.status != http.StatusNotModified
	})
	zipWant(t, "the second release", now, http.StatusOK, second, true)
}

// What changes in the directory shows on the next request.
func TestCompressedLocalChange(t *testing.T) {
	dir := site(t, map[string]string{"index.html": zipText(23, 5000)})
	l, err := NewLocal(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l)
	defer srv.Close()
	before := zipAsk(t, "GET", srv.URL+"/", "Accept-Encoding", "gzip")
	zipWant(t, "before", before, http.StatusOK, zipText(23, 5000), true)
	for i, body := range []string{zipText(24, 5000), "short", zipText(25, 5000)} {
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		a := zipAsk(t, "GET", srv.URL+"/", "Accept-Encoding", "gzip", "If-None-Match", before.etag())
		zipWant(t, fmt.Sprintf("change %d", i+1), a, http.StatusOK, body, len(body) >= 1024)
	}
}

// A file that can't be read is an error that a browser can read, and works again once it is there.
func TestCompressedFileMissing(t *testing.T) {
	body := zipText(26, 5000)
	e, blobs := setup(t)
	dir := site(t, map[string]string{"index.html": body})
	zipRelease(t, e, "live", dir, "", nil)
	m, _, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := e.BlobKey("www", m.Files["/index.html"].Hash)
	take := func(raw []byte) (was []byte) {
		blobs.mu.Lock()
		defer blobs.mu.Unlock()
		if was = blobs.objs[key]; raw == nil {
			delete(blobs.objs, key)
		} else {
			blobs.objs[key] = raw
		}
		return was
	}
	raw := take(nil)
	if string(raw) != body {
		t.Fatalf("the page isn't at %s", key)
	}
	url := zipServe(t, &Server{Env: e})
	for range 2 {
		a := zipAsk(t, "GET", url+"/", "Accept-Encoding", "gzip")
		if a.status != http.StatusBadGateway || a.head.Get("Content-Encoding") != "" || !strings.Contains(string(a.raw), "unavailable") {
			t.Errorf("a file that isn't there: %d, Content-Encoding %q, %q", a.status, a.head.Get("Content-Encoding"), a.raw)
		}
	}
	take(raw)
	zipWant(t, "once it is there", zipAsk(t, "GET", url+"/", "Accept-Encoding", "gzip"), http.StatusOK, body, true)
}

// A file is compressed once, and one that didn't get smaller isn't tried again either.
func TestCompressedOnce(t *testing.T) {
	const size = 8 << 20
	files := map[string]string{"large.json": zipText(27, size), "noise.txt": zipNoise(28, size)}
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, files), "", nil)
	url := zipServe(t, &Server{Env: e})
	for _, name := range []string{"large.json", "noise.txt"} {
		began := time.Now()
		w, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, files[name])
		_ = w.Close()
		once := time.Since(began)

		zipWant(t, name, zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip"), http.StatusOK, files[name], name == "large.json")
		const asks = 15
		for _, method := range []string{"HEAD", "GET"} {
			if method == "GET" && name == "noise.txt" {
				continue // sending it takes as long as finding out that it doesn't get smaller
			}
			began = time.Now()
			for range asks {
				req, err := http.NewRequestWithContext(t.Context(), method, url+"/"+name, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Encoding", "gzip")
				res, err := zipClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if took := time.Since(began); took > once*asks/2 {
				t.Errorf("%s: %d times %s more took %s, and compressing it once, as quickly as it goes, %s: it is compressed again for each request", name, asks, method, took, once)
			}
		}
		zipWant(t, name+" again", zipAsk(t, "GET", url+"/"+name, "Accept-Encoding", "gzip"), http.StatusOK, files[name], name == "large.json")
	}
}

// zipDisk is an object store that keeps nothing in memory.
type zipDisk struct{ dir string }

func (d zipDisk) at(key string) string { return filepath.Join(d.dir, hex.EncodeToString([]byte(key))) }

func (d zipDisk) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return os.WriteFile(d.at(key), raw, 0o600)
}

func (d zipDisk) Head(_ context.Context, key string) (int64, string, error) {
	info, err := os.Stat(d.at(key))
	if err != nil {
		return 0, "", storage.ErrNotFound
	}
	return info.Size(), "", nil
}

func (d zipDisk) Get(_ context.Context, key string) ([]byte, error) {
	raw, err := os.ReadFile(d.at(key))
	if err != nil {
		return nil, storage.ErrNotFound
	}
	return raw, nil
}

// Both forms together stay within the limit for files in memory.
func TestCompressedWithinTheMemory(t *testing.T) {
	const files, size, limit, spare = 16, 1 << 20, 8 << 20, 4 << 20
	all := map[string]string{}
	for i := range files {
		all[fmt.Sprintf("f%02d.json", i)] = ""
	}
	dir := site(t, all)
	for i := range files {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.json", i)), []byte(zipDense(uint64(100+i), size)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := setup(t)
	e.Blobs = zipDisk{t.TempDir()}
	zipRelease(t, e, "live", dir, "", nil)
	url := zipServe(t, &Server{Env: e, CacheBytes: limit})
	zipAsk(t, "GET", url+"/nobody")
	used := func() int64 {
		zipClient.CloseIdleConnections()
		for range 3 {
			runtime.GC()
			time.Sleep(20 * time.Millisecond)
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc) //nolint:gosec // far below 2^63
	}
	before := used()
	for _, asks := range []string{"gzip", "br"} {
		for i := range files {
			p := fmt.Sprintf("/f%02d.json", i)
			if a := zipAsk(t, "HEAD", url+p, "Accept-Encoding", asks); a.zipped != (asks == "gzip") {
				t.Fatalf("%s for %s: Content-Encoding %q", p, asks, a.head.Get("Content-Encoding"))
			}
		}
		if more := used() - before; more > limit+spare {
			t.Errorf("after %d files of 1 MiB for %s, %d KiB more are in memory, and the limit is %d KiB", files, asks, more>>10, limit>>10)
		}
	}
	zipWant(t, "one that made way", zipAsk(t, "GET", url+"/f00.json", "Accept-Encoding", "gzip"), http.StatusOK, zipDense(100, size), true)
}

// A server that has no room to keep anything answers just the same.
func TestCompressedWithoutRoom(t *testing.T) {
	files := map[string]string{"a.html": zipText(29, 5000), "b.txt": zipNoise(30, 5000)}
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, files), "", nil)
	url := zipServe(t, &Server{Env: e, CacheBytes: 1})
	for range 3 {
		zipWant(t, "a.html", zipAsk(t, "GET", url+"/a.html", "Accept-Encoding", "gzip"), http.StatusOK, files["a.html"], true)
		zipWant(t, "a.html without gzip", zipAsk(t, "GET", url+"/a.html"), http.StatusOK, files["a.html"], false)
		zipWant(t, "b.txt", zipAsk(t, "GET", url+"/b.txt", "Accept-Encoding", "gzip"), http.StatusOK, files["b.txt"], false)
	}
}

// Many browsers at once, each with its own wish, on a server that has just started.
func TestCompressedAtOnce(t *testing.T) {
	files := map[string]string{"a.html": zipText(31, 60000), "b.css": zipText(32, 60000), "c.txt": zipNoise(33, 60000)}
	e, _ := setup(t)
	zipRelease(t, e, "live", site(t, files), "", nil)
	url := zipServe(t, &Server{Env: e, CacheBytes: 150000})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			for j := range 12 {
				name := []string{"a.html", "b.css", "c.txt"}[(i+j)%3]
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/"+name, nil)
				want := (i+j/3)%2 == 0
				if want {
					req.Header.Set("Accept-Encoding", "gzip")
				}
				a, err := zipDo(req)
				if err != nil {
					t.Error(err)
					return
				}
				zipWant(t, name, a, http.StatusOK, files[name], want && name != "c.txt")
			}
		})
	}
	wg.Wait()
}
