package hosting

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

var playAPartOfAFileClient = &http.Client{
	Transport:     &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 16},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type playAPartOfAFileResp struct {
	status int
	head   http.Header
	body   []byte
}

func playAPartOfAFileBytes(n int) []byte {
	raw := make([]byte, n)
	var seed [32]byte
	for i := range seed {
		seed[i] = byte(rand.IntN(256))
	}
	_, _ = rand.NewChaCha8(seed).Read(raw)
	return raw
}

func playAPartOfAFileRelease(t *testing.T, e Env, channel, dir, cfg string) {
	t.Helper()
	m, local, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg != "" {
		if m.Config, err = ParseConfig([]byte(cfg)); err != nil {
			t.Fatal(err)
		}
	}
	id, _, err := e.Upload(t.Context(), "www", m, local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(t.Context(), "www", channel, id, origin); err != nil {
		t.Fatal(err)
	}
}

func playAPartOfAFileServe(t *testing.T, s *Server) string {
	t.Helper()
	s.Hosts = map[string]Target{"127.0.0.1": {"www", "live"}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	srv := httptest.NewServer(s)
	t.Cleanup(func() {
		playAPartOfAFileClient.CloseIdleConnections()
		srv.Close()
		cancel()
		<-done
	})
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("server never caught up")
	}
	return srv.URL
}

func playAPartOfAFileBoth(t *testing.T, files map[string]string, cfg string) map[string]string {
	t.Helper()
	dir := site(t, files)
	e, _ := setup(t)
	playAPartOfAFileRelease(t, e, "live", dir, cfg)
	cfgFile := ""
	if cfg != "" {
		cfgFile = filepath.Join(t.TempDir(), "firebase.json")
		if err := os.WriteFile(cfgFile, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := NewLocal(dir, cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	lsrv := httptest.NewServer(l)
	t.Cleanup(lsrv.Close)
	return map[string]string{
		"hosting server": playAPartOfAFileServe(t, &Server{Env: e}),
		"hosting serve":  lsrv.URL,
	}
}

func playAPartOfAFileDo(t *testing.T, method, rawURL string, headers ...string) playAPartOfAFileResp {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := playAPartOfAFileClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, rawURL, err)
	}
	return playAPartOfAFileResp{status: res.StatusCode, head: res.Header, body: body}
}

func playAPartOfAFileCheckPartial(t *testing.T, label string, r playAPartOfAFileResp, full []byte, start, end int) {
	t.Helper()
	want := full[start : end+1]
	wantCR := fmt.Sprintf("bytes %d-%d/%d", start, end, len(full))
	if r.status != http.StatusPartialContent {
		t.Errorf("%s: status %d, want 206", label, r.status)
		return
	}
	if got := r.head.Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("%s: Accept-Ranges %q, want %q", label, got, "bytes")
	}
	if got := r.head.Get("Content-Range"); got != wantCR {
		t.Errorf("%s: Content-Range %q, want %q", label, got, wantCR)
	}
	if got := r.head.Get("Content-Length"); got != strconv.Itoa(len(want)) {
		t.Errorf("%s: Content-Length %q, want %d", label, got, len(want))
	}
	if got := r.head.Get("Content-Encoding"); got != "" {
		t.Errorf("%s: Content-Encoding %q, want empty", label, got)
	}
	if !bytes.Equal(r.body, want) {
		t.Errorf("%s: body mismatch (got %d bytes, want %d)", label, len(r.body), len(want))
	}
}

func playAPartOfAFileCheckWhole(t *testing.T, label string, r playAPartOfAFileResp, full []byte) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Errorf("%s: status %d, want 200", label, r.status)
		return
	}
	if got := r.head.Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("%s: Accept-Ranges %q, want %q", label, got, "bytes")
	}
	if got := r.head.Get("Content-Range"); got != "" {
		t.Errorf("%s: unexpected Content-Range %q on 200", label, got)
	}
	if got := r.head.Get("Content-Length"); got != strconv.Itoa(len(full)) {
		t.Errorf("%s: Content-Length %q, want %d", label, got, len(full))
	}
	if !bytes.Equal(r.body, full) {
		t.Errorf("%s: body mismatch (got %d bytes, want %d)", label, len(r.body), len(full))
	}
}

// TestPlayAPartOfAFileDemo shows how a video player asks for parts of a file.
func TestPlayAPartOfAFileDemo(t *testing.T) {
	clip := bytes.Repeat([]byte("0123456789"), 1000) // 10,000 bytes
	e, _ := setup(t)
	playAPartOfAFileRelease(t, e, "live", site(t, map[string]string{"clip.mp4": string(clip)}), "")
	base := playAPartOfAFileServe(t, &Server{Env: e})

	rows := []struct {
		rng string
	}{
		{""},
		{"bytes=0-999"},
		{"bytes=8000-"},
		{"bytes=-500"},
		{"bytes=12000-"},
	}
	var resps []playAPartOfAFileResp
	for _, row := range rows {
		var r playAPartOfAFileResp
		if row.rng == "" {
			r = playAPartOfAFileDo(t, http.MethodGet, base+"/clip.mp4")
			fmt.Printf("GET /clip.mp4 -> %d (Accept-Ranges: %q, %d bytes)\n", r.status, r.head.Get("Accept-Ranges"), len(r.body))
		} else {
			r = playAPartOfAFileDo(t, http.MethodGet, base+"/clip.mp4", "Range", row.rng)
			fmt.Printf("GET /clip.mp4 Range: %s -> %d (Content-Range: %q, %d bytes)\n", row.rng, r.status, r.head.Get("Content-Range"), len(r.body))
		}
		resps = append(resps, r)
	}
	playAPartOfAFileCheckWhole(t, "whole", resps[0], clip)
	playAPartOfAFileCheckPartial(t, "first 1000", resps[1], clip, 0, 999)
	playAPartOfAFileCheckPartial(t, "from 8000", resps[2], clip, 8000, 9999)
	playAPartOfAFileCheckPartial(t, "last 500", resps[3], clip, 9500, 9999)
	if resps[4].status != http.StatusRequestedRangeNotSatisfiable || resps[4].head.Get("Content-Range") != "bytes */10000" {
		t.Errorf("past end: status %d Content-Range %q, want 416 bytes */10000", resps[4].status, resps[4].head.Get("Content-Range"))
	}
}

// TestPlayAPartOfAFileRanges checks valid single ranges, boundary clamping,
// 1-byte files, and odd file paths on both Server and Local.
func TestPlayAPartOfAFileRanges(t *testing.T) {
	// Exercise an open-ended resume spanning several network buffers.
	n := 131072 + rand.IntN(16384)
	middle := 1 + rand.IntN(n-2)
	start := 1024 + rand.IntN(8192)
	tail := 32 + rand.IntN(128)
	clip := playAPartOfAFileBytes(n)
	one := playAPartOfAFileBytes(1)
	oddPath := "media/summer clip café.mp4"
	escPath := "/media/" + url.PathEscape("summer clip café.mp4")

	files := map[string]string{
		oddPath:   string(clip),
		"one.bin": string(one),
	}
	for server, base := range playAPartOfAFileBoth(t, files, "") {
		whole := playAPartOfAFileDo(t, http.MethodGet, base+escPath)
		playAPartOfAFileCheckWhole(t, server+" whole", whole, clip)
		etag := whole.head.Get("ETag")
		ctype := whole.head.Get("Content-Type")

		for _, tc := range []struct {
			rng        string
			start, end int
		}{
			{"bytes=0-0", 0, 0},
			{fmt.Sprintf("bytes=%d-%d", n-1, n-1), n - 1, n - 1},
			{"bytes=100-199", 100, 199},
			{fmt.Sprintf("bytes=%d-%d", middle, middle), middle, middle},
			{fmt.Sprintf("bytes=%d-", start), start, n - 1},
			{fmt.Sprintf("bytes=%09d-%09d", start, start+17), start, start + 17},
			{fmt.Sprintf("bytes=-%08d", tail), n - tail, n - 1},
			{fmt.Sprintf("bytes=0-%d", n-1), 0, n - 1},
			{"bytes=100-", 100, n - 1},
			{"bytes=0-", 0, n - 1},
			{fmt.Sprintf("bytes=%d-", n-1), n - 1, n - 1},
			{"bytes=-500", n - 500, n - 1},
			{"bytes=-1", n - 1, n - 1},
			{fmt.Sprintf("bytes=-%d", n), 0, n - 1},
			{fmt.Sprintf("bytes=-%d", n+500), 0, n - 1},
			{fmt.Sprintf("bytes=%d-%d", n-50, n+500), n - 50, n - 1},
			{"bytes=0-999999999999999999", 0, n - 1},
		} {
			r := playAPartOfAFileDo(t, http.MethodGet, base+escPath, "Range", tc.rng)
			playAPartOfAFileCheckPartial(t, server+" "+tc.rng, r, clip, tc.start, tc.end)
			if cache := r.head.Get("Cache-Control"); cache == "" || cache != whole.head.Get("Cache-Control") {
				t.Errorf("%s %s: cache policy %q, want full response policy %q", server, tc.rng, cache, whole.head.Get("Cache-Control"))
			}
			if r.head.Get("ETag") != etag {
				t.Errorf("%s %s: ETag %q, want %q", server, tc.rng, r.head.Get("ETag"), etag)
			}
			if r.head.Get("Content-Type") != ctype {
				t.Errorf("%s %s: Content-Type %q, want %q", server, tc.rng, r.head.Get("Content-Type"), ctype)
			}
		}

		for _, rng := range []string{"bytes=0-0", "bytes=0-", "bytes=-1", "bytes=-5"} {
			r := playAPartOfAFileDo(t, http.MethodGet, base+"/one.bin", "Range", rng)
			playAPartOfAFileCheckPartial(t, server+" one.bin "+rng, r, one, 0, 0)
		}
	}
}

// TestPlayAPartOfAFileOutOfBounds checks 416 with Content-Range: bytes */SIZE
// for ranges past EOF, bytes=-0, and empty files.
func TestPlayAPartOfAFileOutOfBounds(t *testing.T) {
	n := 1000 + rand.IntN(200)
	clip := playAPartOfAFileBytes(n)
	files := map[string]string{
		"clip.bin":  string(clip),
		"empty.bin": "",
	}
	for server, base := range playAPartOfAFileBoth(t, files, "") {
		wantCR := fmt.Sprintf("bytes */%d", n)
		for _, rng := range []string{
			fmt.Sprintf("bytes=%d-", n),
			fmt.Sprintf("bytes=%d-%d", n, n+10),
			fmt.Sprintf("bytes=%d-%d", n+500, n+600),
			"bytes=-0",
		} {
			r := playAPartOfAFileDo(t, http.MethodGet, base+"/clip.bin", "Range", rng)
			if r.status != http.StatusRequestedRangeNotSatisfiable {
				t.Errorf("%s %s: status %d, want 416", server, rng, r.status)
			}
			if got := r.head.Get("Content-Range"); got != wantCR {
				t.Errorf("%s %s: Content-Range %q, want %q", server, rng, got, wantCR)
			}
			if bytes.Contains(r.body, clip[:min(len(clip), 64)]) {
				t.Errorf("%s %s: 416 response leaked file bytes", server, rng)
			}
		}

		// Empty file: plain GET is 200 with Accept-Ranges; any valid range is 416 bytes */0.
		emptyWhole := playAPartOfAFileDo(t, http.MethodGet, base+"/empty.bin")
		playAPartOfAFileCheckWhole(t, server+" empty whole", emptyWhole, nil)
		for _, rng := range []string{"bytes=0-0", "bytes=0-", "bytes=-1", "bytes=-0"} {
			r := playAPartOfAFileDo(t, http.MethodGet, base+"/empty.bin", "Range", rng)
			if r.status != http.StatusRequestedRangeNotSatisfiable || r.head.Get("Content-Range") != "bytes */0" {
				t.Errorf("%s empty %s: status %d Content-Range %q, want 416 bytes */0", server, rng, r.status, r.head.Get("Content-Range"))
			}
		}
	}
}

// TestPlayAPartOfAFileIfRange checks If-Range with matching, mismatched, weak,
// and non-ETag values, and across a release change / local file edit.
func TestPlayAPartOfAFileIfRange(t *testing.T) {
	first := playAPartOfAFileBytes(2000)
	second := playAPartOfAFileBytes(2200)
	dir := site(t, map[string]string{"video.bin": string(first)})
	e, _ := setup(t)
	playAPartOfAFileRelease(t, e, "live", dir, "")
	srvURL := playAPartOfAFileServe(t, &Server{Env: e})

	l, err := NewLocal(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	locSrv := httptest.NewServer(l)
	defer locSrv.Close()

	for server, base := range map[string]string{"hosting server": srvURL, "hosting serve": locSrv.URL} {
		whole := playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin")
		playAPartOfAFileCheckWhole(t, server+" initial", whole, first)
		etag := whole.head.Get("ETag")

		// Matching ETag + valid range -> 206.
		r := playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", "bytes=100-199", "If-Range", etag)
		playAPartOfAFileCheckPartial(t, server+" matching If-Range", r, first, 100, 199)

		tail := 1 + rand.IntN(len(first)-1)
		suffix := fmt.Sprintf("bytes=-%d", tail)
		r = playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", suffix, "If-Range", etag)
		playAPartOfAFileCheckPartial(t, server+" matching suffix", r, first, len(first)-tail, len(first)-1)
		// Matching ETag + out-of-bounds range -> 416.
		r = playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", "bytes=9999-", "If-Range", etag)
		if r.status != http.StatusRequestedRangeNotSatisfiable || r.head.Get("Content-Range") != "bytes */2000" {
			t.Errorf("%s matching If-Range past end: %d %q", server, r.status, r.head.Get("Content-Range"))
		}

		// Mismatched, weak, unquoted, or HTTP-date If-Range -> 200 whole file (even if range is past EOF!).
		for _, bad := range []string{`"other"`, "W/" + etag, strings.Trim(etag, `"`), "Wed, 21 Oct 2015 07:28:00 GMT"} {
			r = playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", "bytes=100-199", "If-Range", bad)
			playAPartOfAFileCheckWhole(t, server+" If-Range "+bad, r, first)
			r = playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", "bytes=9999-", "If-Range", bad)
			playAPartOfAFileCheckWhole(t, server+" If-Range past-end "+bad, r, first)
			r = playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", suffix, "If-Range", bad)
			playAPartOfAFileCheckWhole(t, server+" stale suffix "+bad, r, first)
		}
	}

	// After a new release on Server, old ETag in If-Range returns 200 with full new bytes, new ETag returns 206.
	oldTag := playAPartOfAFileDo(t, http.MethodGet, srvURL+"/video.bin").head.Get("ETag")
	playAPartOfAFileRelease(t, e, "live", site(t, map[string]string{"video.bin": string(second)}), "")
	var updated playAPartOfAFileResp
	waitFor(t, func() bool {
		updated = playAPartOfAFileDo(t, http.MethodGet, srvURL+"/video.bin", "Range", "bytes=100-199", "If-Range", oldTag)
		return bytes.Equal(updated.body, second)
	})
	playAPartOfAFileCheckWhole(t, "server after release with old If-Range", updated, second)
	newTag := updated.head.Get("ETag")
	playAPartOfAFileCheckPartial(t, "server after release with new If-Range",
		playAPartOfAFileDo(t, http.MethodGet, srvURL+"/video.bin", "Range", "bytes=100-199", "If-Range", newTag), second, 100, 199)

	// After modifying the file on disk in Local, old ETag returns 200 full new bytes, new ETag returns 206.
	if err := os.WriteFile(filepath.Join(dir, "video.bin"), second, 0o600); err != nil {
		t.Fatal(err)
	}
	locUpdated := playAPartOfAFileDo(t, http.MethodGet, locSrv.URL+"/video.bin", "Range", "bytes=100-199", "If-Range", oldTag)
	playAPartOfAFileCheckWhole(t, "local after edit with old If-Range", locUpdated, second)
	playAPartOfAFileCheckPartial(t, "local after edit with new If-Range",
		playAPartOfAFileDo(t, http.MethodGet, locSrv.URL+"/video.bin", "Range", "bytes=100-199", "If-Range", locUpdated.head.Get("ETag")), second, 100, 199)
	for _, base := range []string{srvURL, locSrv.URL} {
		changed := playAPartOfAFileDo(t, http.MethodGet, base+"/video.bin", "Range", "bytes=-32", "If-Range", oldTag)
		playAPartOfAFileCheckWhole(t, "suffix after changing file", changed, second)
	}
}

// TestPlayAPartOfAFileWholeFallback checks that malformed ranges, multi-ranges,
// non-bytes units, HEAD, POST, and 404.html do not return 206 or 416.
func TestPlayAPartOfAFileWholeFallback(t *testing.T) {
	clip := playAPartOfAFileBytes(1500)
	notFoundPage := playAPartOfAFileBytes(800)
	files := map[string]string{
		"clip.bin": string(clip),
		"404.html": string(notFoundPage),
	}
	for server, base := range playAPartOfAFileBoth(t, files, "") {
		// Unreadable, reversed, multi-range, and non-bytes units -> 200 whole file.
		for _, rng := range []string{
			"bytes=", "bytes=-", "bytes=abc", "bytes=abc-10", "bytes=0-abc",
			"bytes=1-2-3", "bytes=--5", "bytes=+0-10", "bytes=0-+10", "nonsense",
			"bytes=500-200", "bytes=12", "bytes=0", "bytes=999999",
			"bytes=0-9, 20-29", "bytes=0-9,20-29", "bytes=5-,8-", "bytes=-+5", "bytes=-+0", "bytes=0-9, 9999-10000",
			"items=0-5", "chars=0-10", "kilobytes=0-1",
		} {
			r := playAPartOfAFileDo(t, http.MethodGet, base+"/clip.bin", "Range", rng)
			playAPartOfAFileCheckWhole(t, server+" fallback "+rng, r, clip)
		}
		// Multiple Range header lines -> 200 whole file.
		multiHdr := playAPartOfAFileDo(t, http.MethodGet, base+"/clip.bin", "Range", "bytes=0-9", "Range", "bytes=20-29")
		playAPartOfAFileCheckWhole(t, server+" two Range headers", multiHdr, clip)

		// HEAD with Range -> 200 with full Content-Length, Accept-Ranges, no Content-Range, no body.
		for _, rng := range []string{"bytes=0-9", "bytes=9999-"} {
			h := playAPartOfAFileDo(t, http.MethodHead, base+"/clip.bin", "Range", rng)
			if h.status != http.StatusOK || len(h.body) != 0 ||
				h.head.Get("Content-Length") != strconv.Itoa(len(clip)) ||
				h.head.Get("Accept-Ranges") != "bytes" ||
				h.head.Get("Content-Range") != "" {
				t.Errorf("%s HEAD %s: status=%d len=%d cl=%q ar=%q cr=%q",
					server, rng, h.status, len(h.body), h.head.Get("Content-Length"), h.head.Get("Accept-Ranges"), h.head.Get("Content-Range"))
			}
		}

		// POST with Range -> 405 as today.
		post := playAPartOfAFileDo(t, http.MethodPost, base+"/clip.bin", "Range", "bytes=0-9")
		if allow := post.head.Get("Allow"); !strings.Contains(allow, "GET") || !strings.Contains(allow, "HEAD") {
			t.Errorf("%s POST: missing GET or HEAD in Allow: %q", server, allow)
		}
		if post.status != http.StatusMethodNotAllowed {
			t.Errorf("%s POST with Range: status %d, want 405", server, post.status)
		}

		// 404.html with Range -> 404 with full 404.html body, no Content-Range.
		for _, rng := range []string{"bytes=0-9", "bytes=9999-"} {
			nf := playAPartOfAFileDo(t, http.MethodGet, base+"/missing", "Range", rng)
			if nf.status != http.StatusNotFound || !bytes.Equal(nf.body, notFoundPage) || nf.head.Get("Content-Range") != "" {
				t.Errorf("%s 404.html %s: status=%d len=%d cr=%q", server, rng, nf.status, len(nf.body), nf.head.Get("Content-Range"))
			}
		}
	}
}

// TestPlayAPartOfAFileNeverCompressed checks that Range slices the deployed
// bytes, never a compressed form, even when the client sends Accept-Encoding: gzip.
func TestPlayAPartOfAFileNeverCompressed(t *testing.T) {
	script := []byte(strings.Repeat("export const flyer = 'summer-fair-range-test';\n", 400))
	for server, base := range playAPartOfAFileBoth(t, map[string]string{"app.js": string(script)}, "") {
		r1 := playAPartOfAFileDo(t, http.MethodGet, base+"/app.js", "Range", "bytes=100-599", "Accept-Encoding", "gzip")
		playAPartOfAFileCheckPartial(t, server+" gzip+range mid", r1, script, 100, 599)

		r2 := playAPartOfAFileDo(t, http.MethodGet, base+"/app.js", "Range", "bytes=5000-", "Accept-Encoding", "gzip")
		playAPartOfAFileCheckPartial(t, server+" gzip+range tail", r2, script, 5000, len(script)-1)

		r3 := playAPartOfAFileDo(t, http.MethodGet, base+"/app.js", "Range", "bytes=999999-", "Accept-Encoding", "gzip")
		wantCR := fmt.Sprintf("bytes */%d", len(script))
		if r3.status != http.StatusRequestedRangeNotSatisfiable || r3.head.Get("Content-Range") != wantCR || r3.head.Get("Content-Encoding") != "" {
			t.Errorf("%s gzip+range past end: status=%d cr=%q ce=%q", server, r3.status, r3.head.Get("Content-Range"), r3.head.Get("Content-Encoding"))
		}
	}
}

// TestPlayAPartOfAFileWithConfigAnd304 checks rewrites, clean URLs, custom
// headers, redirects, and 304 Not Modified alongside Range.
func TestPlayAPartOfAFileWithConfigAnd304(t *testing.T) {
	clip := playAPartOfAFileBytes(2000)
	about := []byte("<!doctype html>\n" + strings.Repeat("<p>about flyerbase</p>\n", 100))
	files := map[string]string{
		"clip.mp4":   string(clip),
		"about.html": string(about),
	}
	cfg := `{"hosting": {
		"redirects": [{"source": "/old", "destination": "/about", "type": 302}],
		"rewrites": [{"source": "/watch/**", "destination": "/clip.mp4"}],
		"headers": [
			{"source": "/clip.mp4", "headers": [{"key": "X-Custom", "value": "kept"}, {"key": "Cache-Control", "value": "max-age=120"}]},
			{"source": "/watch/**", "headers": [{"key": "X-Custom", "value": "rewritten"}]}
		]
	}}`
	for server, base := range playAPartOfAFileBoth(t, files, cfg) {
		// Direct file with custom headers.
		r := playAPartOfAFileDo(t, http.MethodGet, base+"/clip.mp4", "Range", "bytes=100-299")
		playAPartOfAFileCheckPartial(t, server+" direct", r, clip, 100, 299)
		if r.head.Get("X-Custom") != "kept" || r.head.Get("Cache-Control") != "max-age=120" {
			t.Errorf("%s direct headers: X-Custom=%q Cache-Control=%q", server, r.head.Get("X-Custom"), r.head.Get("Cache-Control"))
		}

		// Rewrite to static file.
		rw := playAPartOfAFileDo(t, http.MethodGet, base+"/watch/intro", "Range", "bytes=300-499")
		playAPartOfAFileCheckPartial(t, server+" rewrite", rw, clip, 300, 499)
		if rw.head.Get("X-Custom") != "rewritten" {
			t.Errorf("%s rewrite header: X-Custom=%q, want rewritten", server, rw.head.Get("X-Custom"))
		}

		// Clean URL.
		cl := playAPartOfAFileDo(t, http.MethodGet, base+"/about", "Range", "bytes=0-99")
		playAPartOfAFileCheckPartial(t, server+" clean URL", cl, about, 0, 99)

		// Redirect ignores Range and adds neither Content-Range nor Accept-Ranges.
		rd := playAPartOfAFileDo(t, http.MethodGet, base+"/old", "Range", "bytes=0-9")
		if rd.status != http.StatusFound || rd.head.Get("Location") != "/about" ||
			rd.head.Get("Content-Range") != "" || rd.head.Get("Accept-Ranges") != "" {
			t.Errorf("%s redirect: status=%d loc=%q cr=%q ar=%q", server, rd.status, rd.head.Get("Location"), rd.head.Get("Content-Range"), rd.head.Get("Accept-Ranges"))
		}

		// If-None-Match wins over Range -> 304 with no body and no Content-Range.
		etag := r.head.Get("ETag")
		nm := playAPartOfAFileDo(t, http.MethodGet, base+"/clip.mp4", "If-None-Match", etag, "Range", "bytes=0-9")
		if nm.status != http.StatusNotModified || len(nm.body) != 0 || nm.head.Get("ETag") != etag || nm.head.Get("Content-Range") != "" {
			t.Errorf("%s 304: status=%d len=%d etag=%q cr=%q", server, nm.status, len(nm.body), nm.head.Get("ETag"), nm.head.Get("Content-Range"))
		}
	}
}

// TestPlayAPartOfAFileFunctionsAndErrors checks that function rewrites pass
// through unchanged with Range/If-Range intact, and missing blobs return 502.
func TestPlayAPartOfAFileFunctionsAndErrors(t *testing.T) {
	clip := playAPartOfAFileBytes(2000)
	fnBody := []byte("function-response-body-unchanged")
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Range", r.Header.Get("Range"))
		w.Header().Set("X-Got-If-Range", r.Header.Get("If-Range"))
		if r.URL.Path == "/api/partial" {
			w.Header().Set("Content-Range", "bytes 10-19/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("0123456789"))
			return
		}
		_, _ = w.Write(fnBody)
	}))
	defer fn.Close()

	dir := site(t, map[string]string{"clip.mp4": string(clip)})
	e, blobs := setup(t)
	cfg := `{"hosting": {"rewrites": [{"source": "/api/**", "function": "api"}]}}`
	playAPartOfAFileRelease(t, e, "live", dir, cfg)
	base := playAPartOfAFileServe(t, &Server{Env: e, FunctionURL: func(string) string { return fn.URL }})

	// Static file still serves 206.
	playAPartOfAFileCheckPartial(t, "static beside function",
		playAPartOfAFileDo(t, http.MethodGet, base+"/clip.mp4", "Range", "bytes=0-99"), clip, 0, 99)

	// Function 200 passes through unchanged without Accept-Ranges or slicing.
	r := playAPartOfAFileDo(t, http.MethodGet, base+"/api/plain", "Range", "bytes=0-5", "If-Range", `"fn-etag"`)
	if r.status != http.StatusOK || !bytes.Equal(r.body, fnBody) ||
		r.head.Get("X-Got-Range") != "bytes=0-5" || r.head.Get("X-Got-If-Range") != `"fn-etag"` ||
		r.head.Get("Accept-Ranges") != "" || r.head.Get("Content-Range") != "" {
		t.Errorf("function plain: status=%d body=%q range=%q ifRange=%q ar=%q cr=%q",
			r.status, r.body, r.head.Get("X-Got-Range"), r.head.Get("X-Got-If-Range"), r.head.Get("Accept-Ranges"), r.head.Get("Content-Range"))
	}

	// Function 206 passes through unchanged.
	p := playAPartOfAFileDo(t, http.MethodGet, base+"/api/partial", "Range", "bytes=10-19")
	if p.status != http.StatusPartialContent || string(p.body) != "0123456789" || p.head.Get("Content-Range") != "bytes 10-19/100" {
		t.Errorf("function partial: status=%d body=%q cr=%q", p.status, p.body, p.head.Get("Content-Range"))
	}

	// Missing blob in store -> 502 Bad Gateway even with Range, then 206 once restored.
	m, _, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := e.BlobKey("www", m.Files["/clip.mp4"].Hash)
	blobs.mu.Lock()
	saved := blobs.objs[key]
	delete(blobs.objs, key)
	blobs.mu.Unlock()

	// Fresh server so cache is empty.
	base2 := playAPartOfAFileServe(t, &Server{Env: e})
	bad := playAPartOfAFileDo(t, http.MethodGet, base2+"/clip.mp4", "Range", "bytes=0-99")
	if bad.status != http.StatusBadGateway || bad.head.Get("Content-Range") != "" {
		t.Errorf("missing blob with Range: status=%d cr=%q, want 502", bad.status, bad.head.Get("Content-Range"))
	}
	blobs.mu.Lock()
	blobs.objs[key] = saved
	blobs.mu.Unlock()
	playAPartOfAFileCheckPartial(t, "restored blob",
		playAPartOfAFileDo(t, http.MethodGet, base2+"/clip.mp4", "Range", "bytes=0-99"), clip, 0, 99)
}
