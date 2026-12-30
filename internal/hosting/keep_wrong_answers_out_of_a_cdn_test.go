package hosting

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type keepWrongAnswersOutOfACDNResp struct {
	status int
	head   http.Header
	body   []byte
}

func keepWrongAnswersOutOfACDNWord(prefix string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz"
	b := []byte(prefix)
	for range 6 + rand.IntN(5) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

func keepWrongAnswersOutOfACDNClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 16}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport:     tr,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func keepWrongAnswersOutOfACDNUpload(t *testing.T, e Env, siteName string, files map[string]string, cfgJSON string) string {
	t.Helper()
	m, local, err := Scan(site(t, files))
	if err != nil {
		t.Fatal(err)
	}
	if cfgJSON != "" {
		cfg, err := ParseConfig([]byte(cfgJSON))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		m.Config = cfg
	}
	id, _, err := e.Upload(t.Context(), siteName, m, local)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	return id
}

func keepWrongAnswersOutOfACDNStart(t *testing.T, s *Server) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Run(ctx)
	}()
	srv := httptest.NewServer(s)
	t.Cleanup(func() {
		srv.Close()
		cancel()
		<-done
	})
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("hosting server never caught up")
	}
	return srv.URL
}

func keepWrongAnswersOutOfACDNDo(t *testing.T, client *http.Client, method, rawURL, host string, headers ...string) keepWrongAnswersOutOfACDNResp {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s (host %s): %v", method, rawURL, host, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, rawURL, err)
	}
	return keepWrongAnswersOutOfACDNResp{status: res.StatusCode, head: res.Header, body: raw}
}

func keepWrongAnswersOutOfACDNDirectives(h http.Header) []string {
	var out []string
	for _, v := range h.Values("Cache-Control") {
		for part := range strings.SplitSeq(v, ",") {
			if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return out
}

func keepWrongAnswersOutOfACDNCheckDirectives(t *testing.T, label string, h http.Header, want ...string) {
	t.Helper()
	wantSorted := slices.Clone(want)
	slices.Sort(wantSorted)
	got := keepWrongAnswersOutOfACDNDirectives(h)
	if !slices.Equal(got, wantSorted) {
		t.Errorf("%s: Cache-Control = %q (directives %v), want %v", label, h.Values("Cache-Control"), got, wantSorted)
	}
}

func keepWrongAnswersOutOfACDNCheckNoExtraCache(t *testing.T, label string, h http.Header) {
	t.Helper()
	for _, name := range []string{"Expires", "CDN-Cache-Control", "Surrogate-Control"} {
		if vals := h.Values(name); len(vals) > 0 {
			t.Errorf("%s: unexpected %s = %q, want absent", label, name, vals)
		}
	}
}

func keepWrongAnswersOutOfACDNLocalDo(l *Local, method, target string) keepWrongAnswersOutOfACDNResp {
	req := httptest.NewRequest(method, target, nil)
	w := httptest.NewRecorder()
	l.ServeHTTP(w, req)
	res := w.Result()
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return keepWrongAnswersOutOfACDNResp{status: res.StatusCode, head: res.Header, body: raw}
}

// TestKeepWrongAnswersOutOfACDN404 checks that every 404 of a site has
// Cache-Control: no-cache and strips Expires, CDN-Cache-Control and
// Surrogate-Control while keeping other config headers on /404.html, and
// leaves existing static files unchanged.
func TestKeepWrongAnswersOutOfACDN404(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	assetName := keepWrongAnswersOutOfACDNWord("app")
	cssName := keepWrongAnswersOutOfACDNWord("site")
	pageName := keepWrongAnswersOutOfACDNWord("guide")
	missName := keepWrongAnswersOutOfACDNWord("gone")
	siteTag := keepWrongAnswersOutOfACDNWord("tag-")
	assetTag := keepWrongAnswersOutOfACDNWord("atag-")
	assetMaxAge := 100000 + rand.IntN(900000)
	siteMaxAge := 1000 + rand.IntN(9000)
	assetCC := fmt.Sprintf("public, max-age=%d, immutable", assetMaxAge)
	siteCC := fmt.Sprintf("public, max-age=%d", siteMaxAge)
	expiresVal := "Wed, 21 Oct 2037 07:28:00 GMT"
	cdnCC := fmt.Sprintf("public, max-age=%d", assetMaxAge+11)
	surrCC := fmt.Sprintf("max-age=%d", assetMaxAge+22)

	notFoundBody := "<html><body><h1>Not found " + keepWrongAnswersOutOfACDNWord("nf-") + "</h1>" +
		strings.Repeat("<p>This page is missing from the release.</p>", 40) + "</body></html>"
	jsBody := "console.log('" + keepWrongAnswersOutOfACDNWord("js-") + "');"
	cssBody := "body { content: '" + keepWrongAnswersOutOfACDNWord("css-") + "'; }"
	pageBody := "<h1>" + keepWrongAnswersOutOfACDNWord("pg-") + "</h1>"

	cfg := fmt.Sprintf(`{
	  "rewrites": [
	    {"source": "/broken/**", "destination": "/does-not-exist.html"}
	  ],
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "cache-control", "value": %q},
	      {"key": "expires", "value": %q},
	      {"key": "cdn-cache-control", "value": %q},
	      {"key": "SURROGATE-CONTROL", "value": %q},
	      {"key": "X-Frame-Options", "value": "DENY"},
	      {"key": "X-Site-Tag", "value": %q}
	    ]},
	    {"source": "**/*.@(js|css|png)", "headers": [
	      {"key": "CACHE-CONTROL", "value": %q},
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Asset-Tag", "value": %q}
	    ]}
	  ]
	}`, siteCC, expiresVal, cdnCC, surrCC, siteTag, assetCC, expiresVal, cdnCC, surrCC, assetTag)

	cfgOnlyExtra := fmt.Sprintf(`{
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Site-Tag", "value": %q}
	    ]}
	  ]
	}`, expiresVal, cdnCC, surrCC, siteTag)

	relWith404 := keepWrongAnswersOutOfACDNUpload(t, e, "with404", map[string]string{
		"index.html":                  "<h1>home</h1>",
		"404.html":                    notFoundBody,
		"assets/" + assetName + ".js": jsBody,
		"styles/" + cssName + ".css":  cssBody,
		pageName + ".html":            pageBody,
	}, cfg)
	relExtraOnly := keepWrongAnswersOutOfACDNUpload(t, e, "extraonly", map[string]string{
		"index.html": "<h1>home</h1>",
		"404.html":   notFoundBody,
	}, cfgOnlyExtra)
	relPlainCfg := keepWrongAnswersOutOfACDNUpload(t, e, "plaincfg", map[string]string{
		"index.html":                  "<h1>home</h1>",
		"assets/" + assetName + ".js": jsBody,
	}, cfg)
	relPlainNoCfg := keepWrongAnswersOutOfACDNUpload(t, e, "plainnocfg", map[string]string{
		"index.html": "<h1>home</h1>",
	}, "")

	for siteName, rel := range map[string]string{
		"with404":    relWith404,
		"extraonly":  relExtraOnly,
		"plaincfg":   relPlainCfg,
		"plainnocfg": relPlainNoCfg,
	} {
		if _, err := e.Release(t.Context(), siteName, Live, rel, origin); err != nil {
			t.Fatal(err)
		}
	}

	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env: e,
		Hosts: map[string]Target{
			"with404.example.test":    {Site: "with404", Channel: Live},
			"extraonly.example.test":  {Site: "extraonly", Channel: Live},
			"plaincfg.example.test":   {Site: "plaincfg", Channel: Live},
			"plainnocfg.example.test": {Site: "plainnocfg", Channel: Live},
		},
	})

	// 1. Site with /404.html: every 404 is no-cache without CDN/Expires headers, keeping other headers.
	missingPaths := []struct {
		path    string
		isAsset bool
	}{
		{"/assets/" + missName + ".3f2a.js", true},
		{"/styles/" + missName + ".css", true},
		{"/img/" + missName + ".png", true},
		{"/" + missName, false},
		{"/" + missName + ".html", false},
		{"/" + missName + "/", false},
		{"/broken/" + missName + ".js", true},
		{"/broken/" + missName, false},
	}
	for _, tc := range missingPaths {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := keepWrongAnswersOutOfACDNDo(t, client, method, base+tc.path, "with404.example.test")
			label := fmt.Sprintf("with404 %s %s", method, tc.path)
			if r.status != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404", label, r.status)
				continue
			}
			if method == http.MethodGet && string(r.body) != notFoundBody {
				t.Errorf("%s: unexpected 404 body", label)
			}
			if method == http.MethodHead && len(r.body) != 0 {
				t.Errorf("%s: HEAD body len %d, want 0", label, len(r.body))
			}
			keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-cache")
			keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
			if got := r.head.Get("X-Frame-Options"); got != "DENY" {
				t.Errorf("%s: X-Frame-Options = %q, want DENY", label, got)
			}
			if got := r.head.Get("X-Site-Tag"); got != siteTag {
				t.Errorf("%s: X-Site-Tag = %q, want %q", label, got, siteTag)
			}
			if tc.isAsset {
				if got := r.head.Get("X-Asset-Tag"); got != assetTag {
					t.Errorf("%s: X-Asset-Tag = %q, want %q", label, got, assetTag)
				}
			}
		}
	}

	// Gzipped 404.html still enforces no-cache and strips extra cache headers.
	gz := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/assets/"+missName+".gz.js", "with404.example.test", "Accept-Encoding", "gzip")
	if gz.status != http.StatusNotFound {
		t.Fatalf("gzip 404: status %d, want 404", gz.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, "gzip 404", gz.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, "gzip 404", gz.head)
	if gz.head.Get("X-Asset-Tag") != assetTag {
		t.Errorf("gzip 404: X-Asset-Tag = %q, want %q", gz.head.Get("X-Asset-Tag"), assetTag)
	}
	if gz.head.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(gz.body))
		if err != nil {
			t.Fatalf("gzip 404 decode: %v", err)
		}
		unpacked, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil || string(unpacked) != notFoundBody {
			t.Errorf("gzip 404 body mismatch: err=%v", err)
		}
	}

	// Existing files on with404 keep their configured cache headers, status, ETag, and bodies.
	for _, tc := range []struct {
		path, body, wantCC string
	}{
		{"/assets/" + assetName + ".js", jsBody, assetCC},
		{"/styles/" + cssName + ".css", cssBody, assetCC},
		{"/" + pageName + ".html", pageBody, siteCC},
		{"/404.html", notFoundBody, siteCC},
	} {
		r := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+tc.path, "with404.example.test")
		label := "existing " + tc.path
		if r.status != http.StatusOK || string(r.body) != tc.body {
			t.Errorf("%s: status %d body match=%v", label, r.status, string(r.body) == tc.body)
		}
		if got := r.head.Get("Cache-Control"); got != tc.wantCC {
			t.Errorf("%s: Cache-Control = %q, want %q", label, got, tc.wantCC)
		}
		if got := r.head.Get("Expires"); got != expiresVal {
			t.Errorf("%s: Expires = %q, want %q", label, got, expiresVal)
		}
		if got := r.head.Get("CDN-Cache-Control"); got != cdnCC {
			t.Errorf("%s: CDN-Cache-Control = %q, want %q", label, got, cdnCC)
		}
		if got := r.head.Get("Surrogate-Control"); got != surrCC {
			t.Errorf("%s: Surrogate-Control = %q, want %q", label, got, surrCC)
		}
		if etag := r.head.Get("ETag"); etag != "" {
			r304 := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+tc.path, "with404.example.test", "If-None-Match", etag)
			if r304.status != http.StatusNotModified {
				t.Errorf("%s If-None-Match: status %d, want 304", label, r304.status)
			}
		}
	}

	// 1b. Config setting only Expires/CDN-Cache-Control/Surrogate-Control (without Cache-Control) still strips them on 404.
	eo := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/assets/"+missName+".js", "extraonly.example.test")
	if eo.status != http.StatusNotFound || eo.head.Get("X-Site-Tag") != siteTag {
		t.Errorf("extraonly 404: status=%d tag=%q", eo.status, eo.head.Get("X-Site-Tag"))
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, "extraonly 404", eo.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, "extraonly 404", eo.head)

	// 2. Sites without /404.html (with config and without config): plain 404 is no-cache and has no extra cache headers.
	for _, host := range []string{"plaincfg.example.test", "plainnocfg.example.test"} {
		for _, p := range []string{"/assets/" + missName + ".js", "/" + missName, "/" + missName + ".html"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				r := keepWrongAnswersOutOfACDNDo(t, client, method, base+p, host)
				label := fmt.Sprintf("%s %s %s", host, method, p)
				if r.status != http.StatusNotFound {
					t.Errorf("%s: status %d, want 404", label, r.status)
					continue
				}
				keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-cache")
				if r.head.Get("X-Site-Tag") != "" || r.head.Get("X-Asset-Tag") != "" {
					t.Errorf("%s: plain error inherited site headers", label)
				}
				keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
			}
		}
	}
}

// TestKeepWrongAnswersOutOfACDNRewriteHTML checks that HTML rewrites at
// asset-like paths get Cache-Control: no-cache without Expires,
// CDN-Cache-Control or Surrogate-Control (keeping other config headers), while
// non-asset paths, .html paths, non-HTML rewrites, and existing files keep
// config cache headers, including across deploy and rollback.
func TestKeepWrongAnswersOutOfACDNRewriteHTML(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	existingJS := keepWrongAnswersOutOfACDNWord("bundle")
	existingCSS := keepWrongAnswersOutOfACDNWord("theme")
	existingPNG := keepWrongAnswersOutOfACDNWord("logo")
	existingPage := keepWrongAnswersOutOfACDNWord("about")
	miss := keepWrongAnswersOutOfACDNWord("old")
	siteTag := keepWrongAnswersOutOfACDNWord("st-")
	assetTag := keepWrongAnswersOutOfACDNWord("at-")
	assetMaxAge := 200000 + rand.IntN(800000)
	siteMaxAge := 200 + rand.IntN(800)
	assetCC := fmt.Sprintf("public, max-age=%d, immutable", assetMaxAge)
	siteCC := fmt.Sprintf("public, max-age=%d", siteMaxAge)
	expiresVal := "Thu, 22 Oct 2037 08:00:00 GMT"
	cdnCC := fmt.Sprintf("public, max-age=%d", assetMaxAge+33)
	surrCC := fmt.Sprintf("max-age=%d", assetMaxAge+44)

	indexBody := "<!doctype html><h1>SPA " + keepWrongAnswersOutOfACDNWord("idx-") + "</h1>"
	shellBody := "<!doctype html><h1>Shell " + keepWrongAnswersOutOfACDNWord("sh-") + "</h1>"
	jsBody := "export const v = '" + keepWrongAnswersOutOfACDNWord("js-") + "';"
	cssBody := "html { color: red; /* " + keepWrongAnswersOutOfACDNWord("css-") + " */ }"
	pngBody := "fake-png-" + keepWrongAnswersOutOfACDNWord("png-")
	pageBody := "<h1>" + keepWrongAnswersOutOfACDNWord("pg-") + "</h1>"

	cfg := fmt.Sprintf(`{
	  "rewrites": [
	    {"source": "/alias/**", "destination": "/assets/%s.js"},
	    {"source": "/spa/**", "destination": "/shell"},
	    {"source": "/home/**", "destination": "/"},
	    {"source": "**", "destination": "/index.html"}
	  ],
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "Cache-Control", "value": %q},
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Frame-Options", "value": "SAMEORIGIN"},
	      {"key": "X-Site-Tag", "value": %q}
	    ]},
	    {"source": "**/*.@(js|css|png|svg|woff2|map|json|mjs|webp|JS)", "headers": [
	      {"key": "cache-control", "value": %q},
	      {"key": "expires", "value": %q},
	      {"key": "cdn-cache-control", "value": %q},
	      {"key": "surrogate-control", "value": %q},
	      {"key": "X-Asset-Tag", "value": %q}
	    ]}
	  ]
	}`, existingJS, siteCC, expiresVal, cdnCC, surrCC, siteTag, assetCC, expiresVal, cdnCC, surrCC, assetTag)

	r1Files := map[string]string{
		"index.html":                     indexBody,
		"shell.html":                     shellBody,
		"assets/" + existingJS + ".js":   jsBody,
		"styles/" + existingCSS + ".css": cssBody,
		"img/" + existingPNG + ".png":    pngBody,
		"docs/" + existingPage + ".html": pageBody,
	}
	r2Files := map[string]string{
		"index.html":                     indexBody,
		"shell.html":                     shellBody,
		"styles/" + existingCSS + ".css": cssBody,
		"img/" + existingPNG + ".png":    pngBody,
		"docs/" + existingPage + ".html": pageBody,
	}
	rel1 := keepWrongAnswersOutOfACDNUpload(t, e, "spa", r1Files, cfg)
	rel2 := keepWrongAnswersOutOfACDNUpload(t, e, "spa", r2Files, cfg)
	if _, err := e.Release(t.Context(), "spa", Live, rel1, origin); err != nil {
		t.Fatal(err)
	}

	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env:   e,
		Hosts: map[string]Target{"spa.example.test": {Site: "spa", Channel: Live}},
	})

	// 1. HTML rewrites at paths ending like another kind of file -> no-cache, strip extra cache headers, keep other headers.
	assetFallbacks := []struct {
		path, wantBody string
	}{
		{"/assets/" + miss + ".3f2a.js", indexBody},
		{"/styles/" + miss + ".css", indexBody},
		{"/img/" + miss + ".png", indexBody},
		{"/img/" + miss + ".svg", indexBody},
		{"/assets/" + miss + ".mjs", indexBody},
		{"/data/" + miss + ".json", indexBody},
		{"/fonts/" + miss + ".woff2", indexBody},
		{"/assets/" + miss + ".js.map", indexBody},
		{"/img/" + miss + ".webp", indexBody},
		{"/assets/" + miss + ".JS", indexBody},
		{"/assets/" + miss + ".js?v=42", indexBody},
		{"/spa/" + miss + ".js", shellBody},
		{"/home/" + miss + ".css", indexBody},
	}
	for _, tc := range assetFallbacks {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := keepWrongAnswersOutOfACDNDo(t, client, method, base+tc.path, "spa.example.test")
			label := fmt.Sprintf("fallback %s %s", method, tc.path)
			if r.status != http.StatusOK {
				t.Errorf("%s: status %d, want 200", label, r.status)
				continue
			}
			if !strings.HasPrefix(r.head.Get("Content-Type"), "text/html") {
				t.Errorf("%s: Content-Type = %q, want text/html", label, r.head.Get("Content-Type"))
			}
			if method == http.MethodGet && string(r.body) != tc.wantBody {
				t.Errorf("%s: body = %q, want %q", label, r.body, tc.wantBody)
			}
			keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-cache")
			keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
			if got := r.head.Get("X-Frame-Options"); got != "SAMEORIGIN" {
				t.Errorf("%s: X-Frame-Options = %q, want SAMEORIGIN", label, got)
			}
			if got := r.head.Get("X-Site-Tag"); got != siteTag {
				t.Errorf("%s: X-Site-Tag = %q, want %q", label, got, siteTag)
			}
			if got := r.head.Get("X-Asset-Tag"); got != assetTag {
				t.Errorf("%s: X-Asset-Tag = %q, want %q", label, got, assetTag)
			}
		}
	}

	for _, ext := range []string{"jpg", "ICO", "gif", "txt", "wasm", "htm", keepWrongAnswersOutOfACDNWord("bin")} {
		path := "/assets/" + miss + "." + ext + "?page=index.html"
		r := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+path, "spa.example.test")
		if r.status != 200 || string(r.body) != indexBody || r.head.Get("X-Site-Tag") != siteTag {
			t.Errorf("%s: wrong page, status or site tag", path)
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, path, r.head, "no-cache")
		keepWrongAnswersOutOfACDNCheckNoExtraCache(t, path, r.head)
	}
	partial := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/assets/"+miss+".js", "spa.example.test", "Range", "bytes=0-3")
	if partial.status != http.StatusPartialContent || string(partial.body) != indexBody[:4] || partial.head.Get("X-Asset-Tag") != assetTag {
		t.Errorf("partial fallback: %d %q %v", partial.status, partial.body, partial.head)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, "partial fallback", partial.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, "partial fallback", partial.head)
	// 2. Paths where config MUST still decide: non-asset SPA routes, dots in earlier segments, .html, non-HTML rewrite, existing files.
	keepConfigCases := []struct {
		path, wantBody, wantCC string
	}{
		{"/orders/17", indexBody, siteCC},
		{"/" + miss + "/item/42", indexBody, siteCC},
		{"/v1.2/orders/17", indexBody, siteCC},
		{"/assets.js/orders/17", indexBody, siteCC},
		{"/pages/" + miss + ".html", indexBody, siteCC},
		{"/pages/" + miss + ".HTML", indexBody, siteCC},
		{"/pages/" + miss + ".HtMl?theme=dark.js", indexBody, siteCC},
		{"/spa/", shellBody, siteCC},
		{"/alias/" + miss + ".js", jsBody, assetCC},
		{"/assets/" + existingJS + ".js", jsBody, assetCC},
		{"/styles/" + existingCSS + ".css", cssBody, assetCC},
		{"/img/" + existingPNG + ".png", pngBody, assetCC},
		{"/docs/" + existingPage + ".html", pageBody, siteCC},
	}
	for _, tc := range keepConfigCases {
		r := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+tc.path, "spa.example.test")
		label := "keep-config " + tc.path
		if r.status != http.StatusOK || string(r.body) != tc.wantBody {
			t.Errorf("%s: status %d body=%q, want 200 %q", label, r.status, r.body, tc.wantBody)
			continue
		}
		if got := r.head.Get("Cache-Control"); got != tc.wantCC {
			t.Errorf("%s: Cache-Control = %q, want %q", label, got, tc.wantCC)
		}
		if got := r.head.Get("Expires"); got != expiresVal {
			t.Errorf("%s: Expires = %q, want %q", label, got, expiresVal)
		}
		if got := r.head.Get("CDN-Cache-Control"); got != cdnCC {
			t.Errorf("%s: CDN-Cache-Control = %q, want %q", label, got, cdnCC)
		}
		if got := r.head.Get("Surrogate-Control"); got != surrCC {
			t.Errorf("%s: Surrogate-Control = %q, want %q", label, got, surrCC)
		}
		if got := r.head.Get("X-Site-Tag"); got != siteTag {
			t.Errorf("%s: X-Site-Tag = %q, want %q", label, got, siteTag)
		}
	}

	// 3. Release drops the script -> fallback HTML is no-cache; rollback brings the script and its cache headers back.
	if _, err := e.Release(t.Context(), "spa", Live, rel2, origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/", "spa.example.test").head.Get("X-Flyerbase-Release") == rel2
	})
	goneJS := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/assets/"+existingJS+".js", "spa.example.test")
	if goneJS.status != http.StatusOK || string(goneJS.body) != indexBody {
		t.Fatalf("after release2: status %d body=%q, want SPA fallback", goneJS.status, goneJS.body)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, "after release2", goneJS.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, "after release2", goneJS.head)
	if goneJS.head.Get("X-Asset-Tag") != assetTag {
		t.Errorf("after release2: X-Asset-Tag = %q, want %q", goneJS.head.Get("X-Asset-Tag"), assetTag)
	}

	if _, err := e.Rollback(t.Context(), "spa", Live, "", origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/", "spa.example.test").head.Get("X-Flyerbase-Release") == rel1
	})
	backJS := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/assets/"+existingJS+".js", "spa.example.test")
	if backJS.status != http.StatusOK || string(backJS.body) != jsBody {
		t.Fatalf("after rollback: status %d body=%q, want original JS", backJS.status, backJS.body)
	}
	if backJS.head.Get("Cache-Control") != assetCC || backJS.head.Get("CDN-Cache-Control") != cdnCC {
		t.Errorf("after rollback: Cache-Control=%q CDN-Cache-Control=%q, want %q / %q",
			backJS.head.Get("Cache-Control"), backJS.head.Get("CDN-Cache-Control"), assetCC, cdnCC)
	}
}

// TestKeepWrongAnswersOutOfACDNLocalServe checks that flyerbase hosting serve
// (hosting.Local) applies the same file cache rules for 404s, HTML rewrites,
// and existing files.
func TestKeepWrongAnswersOutOfACDNLocalServe(t *testing.T) {
	existingJS := keepWrongAnswersOutOfACDNWord("app")
	miss := keepWrongAnswersOutOfACDNWord("gone")
	siteTag := keepWrongAnswersOutOfACDNWord("ls-")
	assetTag := keepWrongAnswersOutOfACDNWord("la-")
	assetCC := fmt.Sprintf("public, max-age=%d, immutable", 300000+rand.IntN(500000))
	siteCC := fmt.Sprintf("public, max-age=%d", 300+rand.IntN(500))
	expiresVal := "Fri, 23 Oct 2037 09:00:00 GMT"
	cdnCC := "public, max-age=86400"
	surrCC := "max-age=43200"

	indexBody := "<h1>local index " + keepWrongAnswersOutOfACDNWord("i-") + "</h1>"
	shellBody := "<h1>local shell " + keepWrongAnswersOutOfACDNWord("s-") + "</h1>"
	nfBody := "<h1>local 404 " + keepWrongAnswersOutOfACDNWord("n-") + "</h1>"
	jsBody := "window.ok = '" + keepWrongAnswersOutOfACDNWord("j-") + "';"

	writeCfg := func(raw string) string {
		p := filepath.Join(t.TempDir(), "firebase.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. 404 with and without /404.html.
	dir404 := site(t, map[string]string{
		"index.html":                   indexBody,
		"404.html":                     nfBody,
		"assets/" + existingJS + ".js": jsBody,
	})
	cfg404 := writeCfg(fmt.Sprintf(`{"hosting": {
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "Cache-Control", "value": %q},
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Site-Tag", "value": %q}
	    ]},
	    {"source": "**/*.js", "headers": [
	      {"key": "cache-control", "value": %q},
	      {"key": "expires", "value": %q},
	      {"key": "cdn-cache-control", "value": %q},
	      {"key": "surrogate-control", "value": %q},
	      {"key": "X-Asset-Tag", "value": %q}
	    ]}
	  ]
	}}`, siteCC, expiresVal, cdnCC, surrCC, siteTag, assetCC, expiresVal, cdnCC, surrCC, assetTag))

	l404, err := NewLocal(dir404, cfg404)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/assets/" + miss + ".js", "/" + miss, "/" + miss + ".html"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := keepWrongAnswersOutOfACDNLocalDo(l404, method, p)
			label := fmt.Sprintf("local 404.html %s %s", method, p)
			if r.status != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404", label, r.status)
				continue
			}
			keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-cache")
			keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
			if r.head.Get("X-Site-Tag") != siteTag {
				t.Errorf("%s: X-Site-Tag = %q, want %q", label, r.head.Get("X-Site-Tag"), siteTag)
			}
		}
	}
	// Existing JS keeps config cache headers.
	existR := keepWrongAnswersOutOfACDNLocalDo(l404, http.MethodGet, "/assets/"+existingJS+".js")
	if existR.status != http.StatusOK || string(existR.body) != jsBody ||
		existR.head.Get("Cache-Control") != assetCC || existR.head.Get("CDN-Cache-Control") != cdnCC ||
		existR.head.Get("Expires") != expiresVal || existR.head.Get("Surrogate-Control") != surrCC {
		t.Errorf("local existing js: status=%d cc=%q cdn=%q exp=%q surr=%q",
			existR.status, existR.head.Get("Cache-Control"), existR.head.Get("CDN-Cache-Control"),
			existR.head.Get("Expires"), existR.head.Get("Surrogate-Control"))
	}

	// Remove 404.html -> plain 404 is still no-cache without extra cache headers.
	if err := os.Remove(filepath.Join(dir404, "404.html")); err != nil {
		t.Fatal(err)
	}
	plainR := keepWrongAnswersOutOfACDNLocalDo(l404, http.MethodGet, "/assets/"+miss+".js")
	if plainR.status != http.StatusNotFound {
		t.Errorf("local plain 404: status %d, want 404", plainR.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, "local plain 404", plainR.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, "local plain 404", plainR.head)
	if plainR.head.Get("X-Site-Tag") != "" || plainR.head.Get("X-Asset-Tag") != "" {
		t.Error("plain local error inherited site headers")
	}

	// 2. Local SPA rewrites.
	dirSPA := site(t, map[string]string{
		"index.html":                   indexBody,
		"shell.html":                   shellBody,
		"assets/" + existingJS + ".js": jsBody,
	})
	cfgSPA := writeCfg(fmt.Sprintf(`{"hosting": {
	  "rewrites": [
	    {"source": "/alias/**", "destination": "/assets/%s.js"},
	    {"source": "/spa/**", "destination": "/shell"},
	    {"source": "**", "destination": "/index.html"}
	  ],
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "Cache-Control", "value": %q},
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Site-Tag", "value": %q}
	    ]},
	    {"source": "**/*.@(js|css|png|woff2)", "headers": [
	      {"key": "Cache-Control", "value": %q},
	      {"key": "Expires", "value": %q},
	      {"key": "CDN-Cache-Control", "value": %q},
	      {"key": "Surrogate-Control", "value": %q},
	      {"key": "X-Asset-Tag", "value": %q}
	    ]}
	  ]
	}}`, existingJS, siteCC, expiresVal, cdnCC, surrCC, siteTag, assetCC, expiresVal, cdnCC, surrCC, assetTag))

	lSPA, err := NewLocal(dirSPA, cfgSPA)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, wantBody string }{
		{"/assets/" + miss + ".js", indexBody},
		{"/styles/" + miss + ".css", indexBody},
		{"/img/" + miss + ".png", indexBody},
		{"/fonts/" + miss + ".woff2", indexBody},
		{"/spa/" + miss + ".js", shellBody},
	} {
		r := keepWrongAnswersOutOfACDNLocalDo(lSPA, http.MethodGet, tc.path)
		label := "local fallback " + tc.path
		if r.status != http.StatusOK || string(r.body) != tc.wantBody {
			t.Errorf("%s: status=%d body=%q", label, r.status, r.body)
			continue
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-cache")
		keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
		if r.head.Get("X-Site-Tag") != siteTag || r.head.Get("X-Asset-Tag") != assetTag {
			t.Errorf("%s: tags site=%q asset=%q", label, r.head.Get("X-Site-Tag"), r.head.Get("X-Asset-Tag"))
		}
	}
	for _, ext := range []string{"js", "wasm", "ico", "htm", keepWrongAnswersOutOfACDNWord("data")} {
		path := "/assets/" + miss + "." + ext
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, path, nil)
			if method == http.MethodGet {
				req.Header.Set("Range", "bytes=0-3")
			}
			rec := httptest.NewRecorder()
			lSPA.ServeHTTP(rec, req)
			if method == http.MethodGet && (rec.Code != http.StatusPartialContent || rec.Body.String() != indexBody[:4]) {
				t.Errorf("partial %s: %d %q", path, rec.Code, rec.Body.String())
			}
			if method == http.MethodHead && (rec.Code != 200 || rec.Body.Len() != 0) {
				t.Errorf("HEAD %s: %d %q", path, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Site-Tag") != siteTag {
				t.Errorf("%s lost site tag", path)
			}
			keepWrongAnswersOutOfACDNCheckDirectives(t, method+path, rec.Header(), "no-cache")
			keepWrongAnswersOutOfACDNCheckNoExtraCache(t, method+path, rec.Header())
		}
	}
	for _, tc := range []struct{ path, wantBody, wantCC string }{
		{"/orders/17", indexBody, siteCC},
		{"/v1.2/orders/17", indexBody, siteCC},
		{"/assets.js/orders/17", indexBody, siteCC},
		{"/pages/" + miss + ".html", indexBody, siteCC},
		{"/pages/" + miss + ".HTML", indexBody, siteCC},
		{"/pages/" + miss + ".HtMl?theme=dark.js", indexBody, siteCC},
		{"/alias/" + miss + ".js", jsBody, assetCC},
		{"/assets/" + existingJS + ".js", jsBody, assetCC},
	} {
		r := keepWrongAnswersOutOfACDNLocalDo(lSPA, http.MethodGet, tc.path)
		label := "local keep-config " + tc.path
		if r.status != http.StatusOK || string(r.body) != tc.wantBody ||
			r.head.Get("Cache-Control") != tc.wantCC || r.head.Get("CDN-Cache-Control") != cdnCC ||
			r.head.Get("Expires") != expiresVal || r.head.Get("Surrogate-Control") != surrCC {
			t.Errorf("%s: status=%d cc=%q cdn=%q exp=%q surr=%q",
				label, r.status, r.head.Get("Cache-Control"), r.head.Get("CDN-Cache-Control"),
				r.head.Get("Expires"), r.head.Get("Surrogate-Control"))
		}
	}
}

// TestKeepWrongAnswersOutOfACDNFunctionCache checks that a function's answer
// without Cache-Control gets private, while one that sets Cache-Control (and no
// cookie) goes out as it is.
func TestKeepWrongAnswersOutOfACDNFunctionCache(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	fnTag := keepWrongAnswersOutOfACDNWord("fn-")
	pubMax := 100 + rand.IntN(500)
	sMax := 600 + rand.IntN(500)
	pubCC := fmt.Sprintf("public, max-age=%d, s-maxage=%d", pubMax, sMax)
	privCC := fmt.Sprintf("private, max-age=%d", 30+rand.IntN(90))
	cdnCC := fmt.Sprintf("public, max-age=%d", 1000+rand.IntN(900))
	surrCC := fmt.Sprintf("max-age=%d", 2000+rand.IntN(900))
	expiresVal := "Sat, 24 Oct 2037 10:00:00 GMT"
	bodyToken := keepWrongAnswersOutOfACDNWord("body-")

	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fn-Tag", fnTag)
		switch r.URL.Path {
		case "/api/default":
			_, _ = io.WriteString(w, "default:"+r.Method+":"+bodyToken)
		case "/api/created":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "created:"+bodyToken)
		case "/api/nocontent":
			w.WriteHeader(http.StatusNoContent)
		case "/api/redirect":
			w.Header().Set("Location", "/next/"+bodyToken)
			w.WriteHeader(http.StatusFound)
		case "/api/live500":
			w.WriteHeader(500)
			_, _ = io.WriteString(w, "error:"+bodyToken)
		case "/api/live503":
			w.WriteHeader(503)
			_, _ = io.WriteString(w, "error:"+bodyToken)
		case "/api/notfound":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "fn-404:"+bodyToken)
		case "/api/public":
			w.Header().Set("Cache-Control", pubCC)
			_, _ = io.WriteString(w, "public:"+bodyToken)
		case "/api/public-cdn":
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			_, _ = io.WriteString(w, "public-cdn:"+bodyToken)
		case "/api/nostore":
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, "nostore:"+bodyToken)
		case "/api/privmax":
			w.Header().Set("Cache-Control", privCC)
			_, _ = io.WriteString(w, "privmax:"+bodyToken)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(fn.Close)

	cfg := `{
	  "rewrites": [{"source": "/api/**", "function": "api"}],
	  "headers": [{"source": "**", "headers": [{"key": "Cache-Control", "value": "public, max-age=31536000"}]}]
	}`
	rel := keepWrongAnswersOutOfACDNUpload(t, e, "fnapp", map[string]string{"index.html": "<h1>hi</h1>"}, cfg)
	if _, err := e.Release(t.Context(), "fnapp", Live, rel, origin); err != nil {
		t.Fatal(err)
	}
	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env:         e,
		Hosts:       map[string]Target{"fn.example.test": {Site: "fnapp", Channel: Live}},
		FunctionURL: func(string) string { return fn.URL },
	})

	// Answers without Cache-Control get private across methods and status codes.
	for _, tc := range []struct {
		method, path, wantBody, wantLoc string
		wantStatus                      int
	}{
		{http.MethodGet, "/api/default", "default:GET:" + bodyToken, "", http.StatusOK},
		{http.MethodHead, "/api/default", "", "", http.StatusOK},
		{http.MethodPost, "/api/default", "default:POST:" + bodyToken, "", http.StatusOK},
		{http.MethodPost, "/api/created", "created:" + bodyToken, "", http.StatusCreated},
		{http.MethodDelete, "/api/nocontent", "", "", http.StatusNoContent},
		{http.MethodGet, "/api/redirect", "", "/next/" + bodyToken, http.StatusFound},
		{http.MethodGet, "/api/live500", "error:" + bodyToken, "", 500},
		{http.MethodGet, "/api/live503", "error:" + bodyToken, "", 503},
		{http.MethodGet, "/api/notfound", "fn-404:" + bodyToken, "", http.StatusNotFound},
	} {
		r := keepWrongAnswersOutOfACDNDo(t, client, tc.method, base+tc.path, "fn.example.test")
		label := fmt.Sprintf("fn no-cc %s %s", tc.method, tc.path)
		if r.status != tc.wantStatus || r.head.Get("X-Fn-Tag") != fnTag {
			t.Errorf("%s: status=%d tag=%q", label, r.status, r.head.Get("X-Fn-Tag"))
			continue
		}
		if tc.wantBody != "" && string(r.body) != tc.wantBody {
			t.Errorf("%s: body=%q, want %q", label, r.body, tc.wantBody)
		}
		if tc.wantLoc != "" && r.head.Get("Location") != tc.wantLoc {
			t.Errorf("%s: Location=%q, want %q", label, r.head.Get("Location"), tc.wantLoc)
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "private")
	}

	// Answers with Cache-Control (and no Set-Cookie) go out as they are.
	for _, tc := range []struct {
		path, wantCC string
		checkExtra   bool
	}{
		{"/api/public", pubCC, false},
		{"/api/public-cdn", pubCC, true},
		{"/api/nostore", "no-store", false},
		{"/api/privmax", privCC, false},
	} {
		r := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+tc.path, "fn.example.test")
		label := "fn explicit-cc " + tc.path
		if r.status != http.StatusOK || r.head.Get("Cache-Control") != tc.wantCC || r.head.Get("X-Fn-Tag") != fnTag {
			t.Errorf("%s: status=%d cc=%q (want %q) tag=%q", label, r.status, r.head.Get("Cache-Control"), tc.wantCC, r.head.Get("X-Fn-Tag"))
		}
		if tc.checkExtra {
			if r.head.Get("Expires") != expiresVal || r.head.Get("CDN-Cache-Control") != cdnCC || r.head.Get("Surrogate-Control") != surrCC {
				t.Errorf("%s: extra cache headers altered: exp=%q cdn=%q surr=%q",
					label, r.head.Get("Expires"), r.head.Get("CDN-Cache-Control"), r.head.Get("Surrogate-Control"))
			}
		}
	}
}

// TestKeepWrongAnswersOutOfACDNFunctionCookies checks that any function answer
// setting a cookie is always Cache-Control: private, no-cache without Expires,
// CDN-Cache-Control or Surrogate-Control, while preserving cookies and other
// headers.
func TestKeepWrongAnswersOutOfACDNFunctionCookies(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	fnTag := keepWrongAnswersOutOfACDNWord("ckfn-")
	cookie1 := "sid=" + keepWrongAnswersOutOfACDNWord("v1-") + "; Path=/; HttpOnly"
	cookie2 := "prefs=" + keepWrongAnswersOutOfACDNWord("v2-") + "; Path=/"
	pubCC := fmt.Sprintf("public, max-age=%d, s-maxage=%d", 500+rand.IntN(500), 1000+rand.IntN(900))
	privCC := fmt.Sprintf("private, max-age=%d", 60+rand.IntN(120))
	expiresVal := "Sun, 25 Oct 2037 11:00:00 GMT"
	cdnCC := "public, max-age=86400"
	surrCC := "max-age=43200"

	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Fn-Tag", fnTag)
		switch r.URL.Path {
		case "/api/cookie-nocc":
			w.Header().Add("Set-Cookie", cookie1)
			_, _ = io.WriteString(w, "ok-nocc")
		case "/api/cookie-nocc-cdn":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			_, _ = io.WriteString(w, "ok-nocc-cdn")
		case "/api/cookie-public":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", pubCC)
			_, _ = io.WriteString(w, "ok-pub")
		case "/api/cookie-private":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", privCC)
			_, _ = io.WriteString(w, "ok-priv")
		case "/api/cookie-all":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Add("Set-Cookie", cookie2)
			w.Header().Add("Cache-Control", "public")
			w.Header().Add("Cache-Control", "max-age=31536000")
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			_, _ = io.WriteString(w, "ok-all")
		case "/api/session401":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			w.WriteHeader(401)
			_, _ = io.WriteString(w, "session")
		case "/api/session404":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			w.WriteHeader(404)
			_, _ = io.WriteString(w, "session")
		case "/api/session503":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			w.WriteHeader(503)
			_, _ = io.WriteString(w, "session")
		case "/api/cookie-redirect":
			w.Header().Add("Set-Cookie", cookie1)
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			w.Header().Set("Location", "/dashboard")
			w.WriteHeader(http.StatusFound)
		case "/api/nocookie-public":
			w.Header().Set("Cache-Control", pubCC)
			w.Header().Set("Expires", expiresVal)
			w.Header().Set("CDN-Cache-Control", cdnCC)
			w.Header().Set("Surrogate-Control", surrCC)
			_, _ = io.WriteString(w, "ok-nocookie")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fn.Close)

	rel := keepWrongAnswersOutOfACDNUpload(t, e, "ckapp", map[string]string{"index.html": "<h1>hi</h1>"},
		`{"rewrites": [{"source": "/api/**", "function": "api"}]}`)
	if _, err := e.Release(t.Context(), "ckapp", Live, rel, origin); err != nil {
		t.Fatal(err)
	}
	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env:         e,
		Hosts:       map[string]Target{"ck.example.test": {Site: "ckapp", Channel: Live}},
		FunctionURL: func(string) string { return fn.URL },
	})

	for _, tc := range []struct {
		method, path, wantBody, wantLoc string
		wantStatus                      int
		wantCookies                     []string
	}{
		{http.MethodGet, "/api/cookie-nocc", "ok-nocc", "", http.StatusOK, []string{cookie1}},
		{http.MethodPost, "/api/cookie-nocc", "ok-nocc", "", http.StatusOK, []string{cookie1}},
		{http.MethodGet, "/api/cookie-nocc-cdn", "ok-nocc-cdn", "", http.StatusOK, []string{cookie1}},
		{http.MethodGet, "/api/cookie-public", "ok-pub", "", http.StatusOK, []string{cookie1}},
		{http.MethodGet, "/api/cookie-private", "ok-priv", "", http.StatusOK, []string{cookie1}},
		{http.MethodGet, "/api/cookie-all", "ok-all", "", http.StatusOK, []string{cookie1, cookie2}},
		{http.MethodHead, "/api/cookie-all", "", "", http.StatusOK, []string{cookie1, cookie2}},
		{http.MethodGet, "/api/session401", "session", "", 401, []string{cookie1}},
		{http.MethodGet, "/api/session404", "session", "", 404, []string{cookie1}},
		{http.MethodGet, "/api/session503", "session", "", 503, []string{cookie1}},
		{http.MethodPost, "/api/cookie-redirect", "", "/dashboard", http.StatusFound, []string{cookie1}},
	} {
		r := keepWrongAnswersOutOfACDNDo(t, client, tc.method, base+tc.path, "ck.example.test")
		label := fmt.Sprintf("cookie %s %s", tc.method, tc.path)
		if r.status != tc.wantStatus || r.head.Get("X-Fn-Tag") != fnTag {
			t.Errorf("%s: status=%d tag=%q", label, r.status, r.head.Get("X-Fn-Tag"))
			continue
		}
		if tc.wantBody != "" && string(r.body) != tc.wantBody {
			t.Errorf("%s: body=%q, want %q", label, r.body, tc.wantBody)
		}
		if tc.wantLoc != "" && r.head.Get("Location") != tc.wantLoc {
			t.Errorf("%s: Location=%q, want %q", label, r.head.Get("Location"), tc.wantLoc)
		}
		if !slices.Equal(r.head.Values("Set-Cookie"), tc.wantCookies) {
			t.Errorf("%s: Set-Cookie=%q, want %q", label, r.head.Values("Set-Cookie"), tc.wantCookies)
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "private", "no-cache")
		keepWrongAnswersOutOfACDNCheckNoExtraCache(t, label, r.head)
	}

	// Same function without Set-Cookie keeps its public cache headers.
	noCk := keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/api/nocookie-public", "ck.example.test")
	if noCk.status != http.StatusOK || noCk.head.Get("Cache-Control") != pubCC ||
		noCk.head.Get("Expires") != expiresVal || noCk.head.Get("CDN-Cache-Control") != cdnCC ||
		noCk.head.Get("Surrogate-Control") != surrCC {
		t.Errorf("nocookie-public altered: status=%d cc=%q exp=%q cdn=%q surr=%q",
			noCk.status, noCk.head.Get("Cache-Control"), noCk.head.Get("Expires"),
			noCk.head.Get("CDN-Cache-Control"), noCk.head.Get("Surrogate-Control"))
	}
}

// TestKeepWrongAnswersOutOfACDNErrors checks that unreachable functions and
// hosts with no site or active release answer with Cache-Control: no-store.
func TestKeepWrongAnswersOutOfACDNErrors(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	// Closed server for deterministic connection refused.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	// Server that drops the connection without writing headers.
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}))
	t.Cleanup(drop.Close)

	cfg := `{
	  "rewrites": [
	    {"source": "/dead/**", "function": "dead"},
	    {"source": "/badurl/**", "function": "badurl"},
	    {"source": "/drop/**", "function": "drop"}
	  ],
	  "headers": [
	    {"source": "**", "headers": [{"key": "Cache-Control", "value": "public, max-age=31536000"}]}
	  ]
	}`
	rel := keepWrongAnswersOutOfACDNUpload(t, e, "errsite", map[string]string{"index.html": "<h1>ok</h1>"}, cfg)
	if _, err := e.Release(t.Context(), "errsite", Live, rel, origin); err != nil {
		t.Fatal(err)
	}
	removedCh := "pr-" + strconv.Itoa(100+rand.IntN(800))
	expiredCh := "pr-" + strconv.Itoa(1000+rand.IntN(800))
	missingCh := "pr-" + strconv.Itoa(2000+rand.IntN(800))
	if _, err := e.Release(t.Context(), "errsite", removedCh, rel, origin); err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if _, err := e.ReleaseUntil(t.Context(), "errsite", expiredCh, rel, past, origin); err != nil {
		t.Fatal(err)
	}

	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env: e,
		Hosts: map[string]Target{
			"errsite.example.test": {Site: "errsite", Channel: Live},
			"empty.example.test":   {Site: "empty", Channel: Live},
		},
		PreviewDomain: "preview.example.test",
		FunctionURL: func(name string) string {
			switch name {
			case "dead":
				return deadURL
			case "badurl":
				return "://bad url"
			case "drop":
				return drop.URL
			default:
				return deadURL
			}
		},
	})

	// Wait for removedCh to be served, then remove it and wait until it is gone.
	removedHost := "errsite--" + removedCh + ".preview.example.test"
	waitFor(t, func() bool {
		return keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/", removedHost).status == http.StatusOK
	})
	if _, err := e.Remove(t.Context(), "errsite", removedCh, origin); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return keepWrongAnswersOutOfACDNDo(t, client, http.MethodGet, base+"/", removedHost).status == http.StatusNotFound
	})

	// 1. Unknown host, unreleased host, unreleased preview, removed preview, expired preview -> 404 with no-store.
	unknownHost := keepWrongAnswersOutOfACDNWord("unknown-") + ".example.test"
	for _, host := range []string{
		unknownHost,
		"empty.example.test",
		"errsite--" + missingCh + ".preview.example.test",
		removedHost,
		"errsite--" + expiredCh + ".preview.example.test",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			r := keepWrongAnswersOutOfACDNDo(t, client, method, base+"/assets/app.js", host)
			label := fmt.Sprintf("no-site-or-release %s %s", method, host)
			if r.status != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404", label, r.status)
				continue
			}
			keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-store")
		}
	}

	// 2. Unreachable functions (refused, bad URL, dropped connection) -> 502 with no-store.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/dead/" + keepWrongAnswersOutOfACDNWord("p")},
		{http.MethodPost, "/dead/" + keepWrongAnswersOutOfACDNWord("p")},
		{http.MethodGet, "/badurl/" + keepWrongAnswersOutOfACDNWord("p")},
		{http.MethodGet, "/drop/" + keepWrongAnswersOutOfACDNWord("p")},
	} {
		r := keepWrongAnswersOutOfACDNDo(t, client, tc.method, base+tc.path, "errsite.example.test")
		label := fmt.Sprintf("fn-unreachable %s %s", tc.method, tc.path)
		if r.status != http.StatusBadGateway {
			t.Errorf("%s: status %d, want 502", label, r.status)
			continue
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-store")
	}

	// 3. Server with FunctionURL == nil -> 502 with no-store.
	baseNoFn := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env:   e,
		Hosts: map[string]Target{"errsite.example.test": {Site: "errsite", Channel: Live}},
	})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		r := keepWrongAnswersOutOfACDNDo(t, client, method, baseNoFn+"/dead/x", "errsite.example.test")
		label := fmt.Sprintf("fn-unconfigured %s", method)
		if r.status != http.StatusBadGateway {
			t.Errorf("%s: status %d, want 502", label, r.status)
			continue
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, label, r.head, "no-store")
	}
}

// TestKeepWrongAnswersOutOfACDNDocs checks that docs/hosting.md has a section
// on putting a CDN in front covering which answers it may keep and keeping
// host, path and query apart.
func TestKeepWrongAnswersOutOfACDNDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/hosting.md")
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(raw), "")
	shown = strings.ReplaceAll(shown, "\r\n", "\n")

	headingRe := regexp.MustCompile(`(?m)^(#{2,4})\s+(.+)$`)
	cdnTitleRe := regexp.MustCompile(`(?i)\bcdn\b`)
	matches := headingRe.FindAllStringSubmatchIndex(shown, -1)

	section := ""
	for i, m := range matches {
		title := shown[m[4]:m[5]]
		if !cdnTitleRe.MatchString(title) {
			continue
		}
		level := m[3] - m[2]
		start := m[1]
		end := len(shown)
		for _, next := range matches[i+1:] {
			if next[3]-next[2] <= level {
				end = next[0]
				break
			}
		}
		section = shown[start:end]
		break
	}
	if section == "" {
		t.Fatal("docs/hosting.md has no section (## or ### heading) about putting a CDN in front")
	}

	checks := []struct {
		desc string
		re   *regexp.Regexp
	}{
		{"cacheable existing files", regexp.MustCompile(`(?i)(static|existing|real|deployed|assets?|files?).{0,80}(cache|keep|store|public)|(cache|keep|store|public).{0,80}(static|existing|real|assets?|files?)`)},
		{"HTML rewrites", regexp.MustCompile(`(?i)html|fallback|rewrite`)},
		{"no-cache (for 404s and HTML fallbacks)", regexp.MustCompile(`(?i)\bno-cache\b`)},
		{"private (for function answers)", regexp.MustCompile(`(?i)\bprivate\b`)},
		{"no-store (for errors / unknown hosts)", regexp.MustCompile(`(?i)\bno-store\b`)},
		{"404 responses", regexp.MustCompile(`\b404\b`)},
		{"cookies / Set-Cookie", regexp.MustCompile(`(?i)\b(set-cookie|cookies?)\b`)},
		{"cache key includes host", regexp.MustCompile(`(?i)\bhosts?\b`)},
		{"cache key includes path", regexp.MustCompile(`(?i)\bpaths?\b`)},
		{"cache key includes query", regexp.MustCompile(`(?i)\bquer(y|ies)\b`)},
	}
	for _, c := range checks {
		if !c.re.MatchString(section) {
			t.Errorf("docs/hosting.md CDN section does not mention %s", c.desc)
		}
	}
}

// TestKeepWrongAnswersOutOfACDNDemo prints fixed representative requests and
// their cache headers before checking them, so the before and after are clear.
func TestKeepWrongAnswersOutOfACDNDemo(t *testing.T) {
	e, _ := setup(t)
	client := keepWrongAnswersOutOfACDNClient(t)

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_, _ = io.WriteString(w, `{"user":"alice"}`)
		case "/api/login":
			w.Header().Set("Set-Cookie", "session=demo; Path=/; HttpOnly")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Header().Set("CDN-Cache-Control", "public, max-age=3600")
			_, _ = io.WriteString(w, "signed in")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fn.Close)

	const longCC = "public, max-age=31536000, immutable"
	const pageCC = "public, max-age=300"
	const expVal = "Wed, 21 Oct 2037 07:28:00 GMT"
	const cdnVal = "public, max-age=31536000"

	cfg404 := `{
	  "rewrites": [
	    {"source": "/api/down", "function": "down"},
	    {"source": "/api/**", "function": "api"}
	  ],
	  "headers": [
	    {"source": "**/*.js", "headers": [
	      {"key": "Cache-Control", "value": "` + longCC + `"},
	      {"key": "Expires", "value": "` + expVal + `"},
	      {"key": "CDN-Cache-Control", "value": "` + cdnVal + `"},
	      {"key": "X-Frame-Options", "value": "DENY"}
	    ]}
	  ]
	}`
	cfgSPA := `{
	  "rewrites": [
	    {"source": "**", "destination": "/index.html"}
	  ],
	  "headers": [
	    {"source": "**", "headers": [
	      {"key": "Cache-Control", "value": "` + pageCC + `"}
	    ]},
	    {"source": "**/*.js", "headers": [
	      {"key": "Cache-Control", "value": "` + longCC + `"},
	      {"key": "CDN-Cache-Control", "value": "` + cdnVal + `"}
	    ]}
	  ]
	}`

	r404 := keepWrongAnswersOutOfACDNUpload(t, e, "shop", map[string]string{
		"index.html":         "<h1>Shop</h1>",
		"404.html":           "<h1>Not found</h1>",
		"assets/app.3f2a.js": "console.log('ok');",
	}, cfg404)
	rSPA := keepWrongAnswersOutOfACDNUpload(t, e, "app", map[string]string{
		"index.html":         "<h1>App</h1>",
		"assets/app.3f2a.js": "console.log('ok');",
	}, cfgSPA)
	if _, err := e.Release(t.Context(), "shop", Live, r404, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(t.Context(), "app", Live, rSPA, origin); err != nil {
		t.Fatal(err)
	}

	base := keepWrongAnswersOutOfACDNStart(t, &Server{
		Env: e,
		Hosts: map[string]Target{
			"shop.example.test": {Site: "shop", Channel: Live},
			"app.example.test":  {Site: "app", Channel: Live},
		},
		FunctionURL: func(name string) string {
			if name == "api" {
				return fn.URL
			}
			return deadURL
		},
	})

	type demoRow struct {
		label, method, host, path string
		resp                      keepWrongAnswersOutOfACDNResp
	}
	rows := []demoRow{
		{label: "existing script", method: http.MethodGet, host: "shop.example.test", path: "/assets/app.3f2a.js"},
		{label: "missing script (404 page)", method: http.MethodGet, host: "shop.example.test", path: "/assets/old.1a2b.js"},
		{label: "missing script (SPA fallback)", method: http.MethodGet, host: "app.example.test", path: "/assets/old.1a2b.js"},
		{label: "SPA route", method: http.MethodGet, host: "app.example.test", path: "/orders/17"},
		{label: "function without Cache-Control", method: http.MethodGet, host: "shop.example.test", path: "/api/me"},
		{label: "function setting a cookie", method: http.MethodPost, host: "shop.example.test", path: "/api/login"},
		{label: "unreachable function", method: http.MethodGet, host: "shop.example.test", path: "/api/down"},
		{label: "unknown host", method: http.MethodGet, host: "unknown.example.test", path: "/"},
	}

	// Print every response before checking, so base shows the "before".
	for i := range rows {
		rows[i].resp = keepWrongAnswersOutOfACDNDo(t, client, rows[i].method, base+rows[i].path, rows[i].host)
		h := rows[i].resp.head
		fmt.Printf("%-30s %s %-20s -> %d  Cache-Control: %q  CDN-Cache-Control: %q  Expires: %q\n",
			rows[i].label, rows[i].method, rows[i].path, rows[i].resp.status,
			h.Get("Cache-Control"), h.Get("CDN-Cache-Control"), h.Get("Expires"))
	}

	if rows[0].resp.status != http.StatusOK || rows[0].resp.head.Get("Cache-Control") != longCC || rows[0].resp.head.Get("CDN-Cache-Control") != cdnVal {
		t.Errorf("existing script changed: %d cc=%q cdn=%q", rows[0].resp.status, rows[0].resp.head.Get("Cache-Control"), rows[0].resp.head.Get("CDN-Cache-Control"))
	}
	if rows[1].resp.status != http.StatusNotFound || rows[1].resp.head.Get("X-Frame-Options") != "DENY" {
		t.Errorf("404 page: status=%d xfo=%q", rows[1].resp.status, rows[1].resp.head.Get("X-Frame-Options"))
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[1].label, rows[1].resp.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, rows[1].label, rows[1].resp.head)

	if rows[2].resp.status != http.StatusOK {
		t.Errorf("SPA fallback: status=%d", rows[2].resp.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[2].label, rows[2].resp.head, "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, rows[2].label, rows[2].resp.head)

	if rows[3].resp.status != http.StatusOK || rows[3].resp.head.Get("Cache-Control") != pageCC {
		t.Errorf("SPA route: status=%d cc=%q, want 200 %q", rows[3].resp.status, rows[3].resp.head.Get("Cache-Control"), pageCC)
	}

	if rows[4].resp.status != http.StatusOK {
		t.Errorf("function without Cache-Control: status=%d", rows[4].resp.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[4].label, rows[4].resp.head, "private")

	if rows[5].resp.status != http.StatusOK || rows[5].resp.head.Get("Set-Cookie") == "" {
		t.Errorf("function setting a cookie: status=%d set-cookie=%q", rows[5].resp.status, rows[5].resp.head.Get("Set-Cookie"))
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[5].label, rows[5].resp.head, "private", "no-cache")
	keepWrongAnswersOutOfACDNCheckNoExtraCache(t, rows[5].label, rows[5].resp.head)

	if rows[6].resp.status != http.StatusBadGateway {
		t.Errorf("unreachable function: status=%d, want 502", rows[6].resp.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[6].label, rows[6].resp.head, "no-store")

	if rows[7].resp.status != http.StatusNotFound {
		t.Errorf("unknown host: status=%d, want 404", rows[7].resp.status)
	}
	keepWrongAnswersOutOfACDNCheckDirectives(t, rows[7].label, rows[7].resp.head, "no-store")
}

// Simulated time lets the startup timeout expire without sleeping ten seconds.
func TestKeepWrongAnswersOutOfACDNUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := httptest.NewRecorder()
		new(Server).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("starting: got %d", w.Code)
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, "starting", w.Header(), "no-store")
	})
	b := backend{zipped: &zipper{files: newLRU(4096)}, body: func(File) ([]byte, error) { return nil, os.ErrNotExist }}
	for _, span := range []string{"", "bytes=0-3"} {
		req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
		if span != "" {
			req.Header.Set("Range", span)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Cache-Control", "public, max-age=31536000")
		b.send(w, req, File{Hash: keepWrongAnswersOutOfACDNWord("hash"), Size: 80, ContentType: "text/javascript"}, http.StatusOK)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("file read failure: got %d", w.Code)
		}
		keepWrongAnswersOutOfACDNCheckDirectives(t, "missing file "+span, w.Header(), "no-store")
	}
}
