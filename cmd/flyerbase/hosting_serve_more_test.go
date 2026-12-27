package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/hosting"
)

// The config is read anew for each answer. What is wrong with it shows in the browser, and
// mending it brings the site back.
func TestServeFollowsItsConfig(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "home", "a.js": "js"})
	config := serveSiteConfig(t, `{"redirects":[{"source":"/old","destination":"/"}]}`)
	at := serveSite(t, dir, "-config", config)
	asks := func(path string, status int, says, header string) {
		t.Helper()
		got := serveSiteAsk(t, "GET", at, path)
		if got.status != status || !strings.Contains(got.body, says) || got.header.Get("X-A") != header {
			t.Errorf("%s: %d, X-A %q, %.300q; want %d, %q and %q in it", path, got.status, got.header.Get("X-A"), got.body, status, header, says)
		}
	}
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	asks("/old", 301, "", "")
	write(`{"redirects":[{"source":"/older","destination":"/"}],"headers":[{"source":"**","headers":[{"key":"X-A","value":"b"}]}]}`)
	asks("/old", 404, "", "")
	asks("/older", 301, "", "")
	asks("/a.js", 200, "js", "b")

	write(`{"redirects":[{"source":"/older"}]}`)
	asks("/a.js", 500, "redirects[0]: destination is required", "")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	asks("/a.js", 500, "no such file", "")
	write(`{}`)
	asks("/a.js", 200, "js", "")
}

// A file that a deploy refuses is an error here too, and the other pages go on.
func TestServeFileTooLarge(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "home", "big.bin": ""})
	at := serveSite(t, dir)
	if err := os.Truncate(filepath.Join(dir, "big.bin"), hosting.MaxFile+1); err != nil {
		t.Fatal(err)
	}
	if got := serveSiteAsk(t, "GET", at, "/big.bin"); got.status != 500 || !strings.Contains(got.body, "larger than") {
		t.Errorf("%d %.300q", got.status, got.body)
	}
	if got := serveSiteAsk(t, "GET", at, "/"); got.status != 200 || got.body != "home" {
		t.Errorf("%d %.300q", got.status, got.body)
	}
}

// A shell's <(command) is a pipe, which gives its text only once.
func TestServeConfigFromAPipe(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{"index.html": "home"})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	go func() {
		_, _ = io.WriteString(w, `{"redirects":[{"source":"/old","destination":"/"}]}`)
		_ = w.Close()
	}()
	at := serveSite(t, dir, "-config", "/dev/fd/"+strconv.Itoa(int(r.Fd())))
	for i := range 3 {
		if got := serveSiteAsk(t, "GET", at, "/old"); got.status != 301 {
			t.Errorf("answer %d: %d %.300q", i+1, got.status, got.body)
		}
	}
}

// localhost has two addresses on most computers, and a browser may take either.
func TestServeAddresses(t *testing.T) {
	loopback := []string{"127.0.0.1"}
	if l, err := net.Listen("tcp", "[::1]:0"); err == nil {
		_ = l.Close()
		loopback = append(loopback, "[::1]")
	}
	dir := serveSiteDir(t, map[string]string{"index.html": "home"})
	at, err := serveSiteStart(t, dir, "-addr", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(strings.TrimPrefix(at, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range append([]string{"localhost"}, loopback...) {
		resp, err := http.Get("http://" + host + ":" + port + "/")
		if err != nil {
			t.Errorf("%s: %v", host, err)
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(b) != "home" {
			t.Errorf("%s: %q", host, b)
		}
	}

	for _, host := range loopback {
		l, err := net.Listen("tcp", host+":0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(l.Addr().String())
		if at, err := serveSiteStart(t, dir, "-addr", "localhost:"+port); err == nil || !strings.Contains(err.Error(), "-addr") {
			t.Errorf("the port is taken at %s: it serves at %q and says %v", host, at, err)
		}
		_ = l.Close()
	}
	for _, host := range append([]string{"", "0.0.0.0"}, loopback...) {
		at, err := serveSiteStart(t, dir, "-addr", host+":0")
		if err != nil {
			t.Errorf("-addr %s:0: %v", host, err)
		} else if got := serveSiteAsk(t, "GET", at, "/"); got.body != "home" {
			t.Errorf("-addr %s:0: %d %.300q", host, got.status, got.body)
		}
	}
	// None of these needs a name server. Where none answers, as in a check's pod, a lookup takes
	// longer than serveSiteStart waits.
	for _, addr := range []string{"5001", "localhost", "127.0.0.256:80", "localhost:http9"} {
		if at, err := serveSiteStart(t, dir, "-addr", addr); err == nil {
			t.Errorf("-addr %s: it serves at %s", addr, at)
		}
	}
}

// Odd names and odd paths get the answer that they get on a published site.
func TestServeOddPaths(t *testing.T) {
	dir := serveSiteDir(t, map[string]string{
		"index.html": "home", "About.html": "about", "sp ace/x y.html": "xy", "a:b.html": "colon",
		"sub.html/index.html": "a directory with a file's name", "deep/a/b/c.html": "c",
	})
	at := serveSite(t, dir)
	hosted := serveSiteAsHosted(t, dir, "")
	for _, path := range []string{
		"/about", "/About", "/sp%20ace/x%20y", "/a:b", "/sub", "/sub.html", "/sub.html/", "/deep/a/b/c", "/deep/a/b", "/deep//a/b/c",
		"/%00", "/a%5Cb", "/deep/a/b/c.html/", "/deep/a/b/c.html/x", "/index.html/", "/%FF",
	} {
		serveSiteCompareAll(t, at, hosted, path, "")
	}
}
