package hosting

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
)

// deployServer is a DeployAPI with an issuer of its own.
type deployServer struct {
	t    *testing.T
	env  Env
	url  string
	key  *ecdsa.PrivateKey
	iss  string
	puts atomic.Int32 // files that came in
	// before, if set, may answer a request in the API's place.
	before func(w http.ResponseWriter, r *http.Request) bool
}

const deployAud = "fb-demo-dev#deploy"

func newDeployServer(t *testing.T, e Env) *deployServer {
	t.Helper()
	d := &deployServer{t: t, env: e}
	var err error
	if d.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	pub, err := d.key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	keys := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"EC","crv":"P-256","alg":"ES256","use":"sig","kid":"k","x":%q,"y":%q}]}`, b64(pub[1:33]), b64(pub[33:]))
	}))
	t.Cleanup(keys.Close)
	d.iss = keys.URL
	h := (&DeployAPI{Env: e, TempDir: t.TempDir(), Verifier: &authn.Verifier{Issuer: d.iss, Audience: deploytoken.Audience("fb-demo-dev")}}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.before != nil && d.before(w, r) {
			return
		}
		if r.Method == http.MethodPut {
			d.puts.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	d.url = srv.URL
	return d
}

func (d *deployServer) token(aud, kind string, allow ...string) string {
	d.t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"iss": d.iss, "aud": aud, "sub": "www-ci", "kind": kind, "by": "run 7", "allow": allow,
		"exp": time.Now().Add(time.Minute).Unix()})
	signed := b64([]byte(`{"alg":"ES256","kid":"k"}`)) + "." + b64(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, d.key, sum[:])
	if err != nil {
		d.t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + b64(sig)
}

// remote is the client of somebody who may deploy what allow says.
func (d *deployServer) remote(allow ...string) Remote {
	tok := d.token(deployAud, deploytoken.Kind, allow...)
	return Remote{Client: deploytoken.Client{URL: d.url, HTTP: http.DefaultClient, Wait: time.Millisecond, Token: func(context.Context) (string, error) { return tok, nil }}}
}

func (d *deployServer) do(tok, method, path, body string) (int, string) {
	d.t.Helper()
	req, _ := http.NewRequestWithContext(d.t.Context(), method, d.url+path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

func hashOf(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

func TestDeployOverTheAPI(t *testing.T) {
	e, blobs := setup(t)
	d := newDeployServer(t, e)
	r, ctx := d.remote("hosting:www"), t.Context()
	files := map[string]string{"big.bin": string(bytes.Repeat([]byte("0123456789abcdef"), MaxFile/16)), "empty.txt": "", "index.html": "home", "copy.html": "home"}
	for i := range 2000 {
		files[fmt.Sprintf("p/%d.html", i)] = fmt.Sprint("page ", i)
	}
	m, local, err := Scan(site(t, files))
	if err != nil {
		t.Fatal(err)
	}
	m.Config = &Config{Redirects: []Redirect{{Source: "/old", Destination: "/", Type: 301}}}

	if c, err := r.Compare(ctx, "www", "live", m); err != nil || len(c.New) != 2004 || c.Release != "" {
		t.Fatalf("compare: %+v, %v", c, err)
	}
	if len(blobs.objs) != 0 {
		t.Error("comparing stored something")
	}
	id, n, err := r.Upload(ctx, "www", m, local)
	if err != nil || id != m.ID() || n != 2003 {
		t.Fatalf("upload: %s, %d files, %v", id, n, err)
	}
	if there, err := e.Manifest(ctx, "www", id); err != nil || there.ID() != id || len(there.Config.Redirects) != 1 {
		t.Errorf("the stored release %v, %v", there, err)
	}
	d.puts.Store(0)
	if again, n, err := r.Upload(ctx, "www", m, local); err != nil || again != id || n != 0 || d.puts.Load() != 0 {
		t.Errorf("second upload: %s, %d files, %d sent, %v", again, n, d.puts.Load(), err)
	}

	p, err := r.Release(ctx, "www", "live", id, origin)
	if err != nil || p.Release != id || p.Files != 2004 {
		t.Fatalf("release: %+v, %v", p, err)
	}
	cur, err := e.Current(ctx, "www", "live")
	if err != nil || cur.Event.AuthID != "www-ci" || cur.Event.AuthType != "operator" || cur.Event.Operator != "run 7" {
		t.Fatalf("the move is by %+v, %v", cur, err)
	}
	if p, err := r.Release(ctx, "www", "live", id, origin); p != nil || err != nil {
		t.Errorf("the same again: %+v, %v", p, err)
	}

	m2, local2, _ := Scan(site(t, map[string]string{"index.html": "home 2"}))
	id2, n, err := r.Upload(ctx, "www", m2, local2)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	end := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	if p, err := r.ReleaseUntil(ctx, "www", "pr-1", id2, end, origin); err != nil || !p.Expires.Equal(end) {
		t.Errorf("a preview: %+v, %v", p, err)
	}
	if p, err := r.Release(ctx, "www", "pr-1", id, origin); err != nil || !p.Expires.Equal(end) {
		t.Errorf("the preview's end after a release that names none: %+v, %v", p, err)
	}
	if p, err := r.ReleaseUntil(ctx, "www", "pr-1", id, time.Time{}, origin); err != nil || !p.Expires.IsZero() {
		t.Errorf("a preview without an end: %+v, %v", p, err)
	}
	if _, err := r.Release(ctx, "www", "live", id2, origin); err != nil {
		t.Fatal(err)
	}
	if c, err := r.CompareStored(ctx, "www", "live", ""); err != nil || c.To != id || len(c.Changed) != 1 {
		t.Errorf("what a rollback changes: %+v, %v", c, err)
	}
	if p, err := r.Rollback(ctx, "www", "live", "", origin); err != nil || p.RolledBackTo != id {
		t.Errorf("rollback: %+v, %v", p, err)
	}
	for name, viaAPI := range map[string]bool{"api": true, "direct": false} {
		var s interface {
			Channels(context.Context, string) ([]Pointer, error)
			History(context.Context, string, string) ([]Pointer, error)
		} = e
		if viaAPI {
			s = r
		}
		chs, err := s.Channels(ctx, "www")
		if err != nil || len(chs) != 2 || chs[0].Channel != "live" || chs[0].Event.AuthID != "www-ci" || chs[0].Event.Time.IsZero() {
			t.Errorf("%s: channels %+v, %v", name, chs, err)
		}
		if hist, err := s.History(ctx, "www", "live"); err != nil || len(hist) != 3 || hist[2].RolledBackTo != id {
			t.Errorf("%s: history %+v, %v", name, hist, err)
		}
	}
	if rm, err := r.Remove(ctx, "www", "pr-1", origin); err != nil || rm.PreviousRelease != id {
		t.Errorf("remove: %+v, %v", rm, err)
	}
	for what, tc := range map[string]struct{ got, want error }{
		"remove live":      {second(r.Remove(ctx, "www", "live", origin)), ErrLive},
		"remove nothing":   {second(r.Remove(ctx, "www", "pr-1", origin)), ErrNotFound},
		"live with an end": {second(r.ReleaseUntil(ctx, "www", "live", id, end, origin)), ErrLive},
		"no such release":  {second(r.Release(ctx, "www", "live", "0123456789abcdef", origin)), ErrNotFound},
		"history of none":  {second(r.History(ctx, "www", "pr-9")), ErrNotFound},
	} {
		if !errors.Is(tc.got, tc.want) {
			t.Errorf("%s: %v", what, tc.got)
		}
	}
}

func second[T any](_ T, err error) error { return err }

func TestDeployAPIRefusesWhoMayNot(t *testing.T) {
	e, blobs := setup(t)
	d := newDeployServer(t, e)
	id, _ := deploy(t, e, site(t, map[string]string{"index.html": "home"}))
	for _, ch := range []string{"live", "pr-1"} {
		if _, err := e.Release(t.Context(), "www", ch, id, origin); err != nil {
			t.Fatal(err)
		}
	}
	stored := blobs.puts
	hash := hashOf([]byte("x"))
	type req struct{ method, path, body string }
	all := []req{
		{"PUT", "/v1/sites/www/files/" + hash, "x"}, {"POST", "/v1/sites/www/releases", `{}`}, {"GET", "/v1/sites/www/channels", ""},
		{"GET", "/v1/sites/www/channels/live/history", ""}, {"POST", "/v1/sites/www/channels/live/compare", `{}`},
		{"POST", "/v1/sites/www/channels/live/release", `{"release":"` + id + `"}`}, {"POST", "/v1/sites/www/channels/live/rollback", `{}`},
		{"DELETE", "/v1/sites/www/channels/live", ""},
	}
	for name, tc := range map[string]struct {
		token string
		want  int
	}{
		"no token":                  {"", 401},
		"a user's":                  {d.token("fb-demo-dev", "user"), 401},
		"a user's with the grant":   {d.token("fb-demo-dev", deploytoken.Kind, "hosting:www"), 401},
		"another environment's":     {d.token("fb-demo-prod#deploy", deploytoken.Kind, "hosting:www"), 401},
		"another kind":              {d.token(deployAud, "workload", "hosting:www"), 401},
		"nonsense":                  {"a.b.c", 401},
		"another site's":            {d.token(deployAud, deploytoken.Kind, "hosting:docs"), 403},
		"one that may do nothing":   {d.token(deployAud, deploytoken.Kind), 403},
		"one with a broken pattern": {d.token(deployAud, deploytoken.Kind, "hosting:*"), 403},
	} {
		for _, r := range all {
			if got, body := d.do(tc.token, r.method, r.path, r.body); got != tc.want {
				t.Errorf("%s: %s %s: %d %s", name, r.method, r.path, got, body)
			}
		}
	}
	// Previews only: the site's files and those channels, and nothing about live.
	previews := d.token(deployAud, deploytoken.Kind, "hosting:www/pr-*")
	for _, r := range all[3:] {
		if got, _ := d.do(previews, r.method, r.path, r.body); got != 403 {
			t.Errorf("previews: %s %s: %d", r.method, r.path, got)
		}
	}
	if got, body := d.do(previews, "GET", "/v1/sites/www/channels", ""); got != 200 || strings.Contains(body, "live") || !strings.Contains(body, "pr-1") {
		t.Errorf("previews: channels %d %s", got, body)
	}
	if blobs.puts != stored {
		t.Errorf("%d writes by those who may not", blobs.puts-stored)
	}
	if hist, _ := e.History(t.Context(), "www", "live"); len(hist) != 1 {
		t.Errorf("live moved: %+v", hist)
	}
	if got, _ := d.do(previews, "POST", "/v1/sites/www/channels/pr-2/release", `{"release":"`+id+`"}`); got != 200 {
		t.Errorf("a preview: %d", got)
	}
}

func TestDeployAPIRefusesWhatIsWrong(t *testing.T) {
	e, blobs := setup(t)
	d := newDeployServer(t, e)
	tok, home := d.token(deployAud, deploytoken.Kind, "hosting:www"), hashOf([]byte("home"))
	if got, body := d.do(tok, "PUT", "/v1/sites/www/files/"+home, "homes"); got != 400 {
		t.Errorf("another content: %d %s", got, body)
	}
	if got, _ := d.do(tok, "PUT", "/v1/sites/www/files/"+strings.ToUpper(home), "home"); got != 400 {
		t.Errorf("upper case: %d", got)
	}
	big := strings.Repeat("x", MaxFile+1)
	if got, _ := d.do(tok, "PUT", "/v1/sites/www/files/"+hashOf([]byte(big)), big); got != 413 {
		t.Errorf("too large: %d", got)
	}
	// The same without a length.
	req, _ := http.NewRequestWithContext(t.Context(), "PUT", d.url+"/v1/sites/www/files/"+hashOf([]byte(big)), io.MultiReader(strings.NewReader(big)))
	req.Header.Set("Authorization", "Bearer "+tok)
	if res, err := http.DefaultClient.Do(req); err == nil {
		_ = res.Body.Close()
		if res.StatusCode != 413 {
			t.Errorf("too large, chunked: %d", res.StatusCode)
		}
	}
	if blobs.puts != 0 {
		t.Fatalf("%d writes of what was refused", blobs.puts)
	}
	if got, body := d.do(tok, "PUT", "/v1/sites/www/files/"+home, "home"); got != 200 {
		t.Fatalf("a good file: %d %s", got, body)
	}
	file := func(path, hash string, size int) string {
		raw, _ := json.Marshal(map[string]any{"files": map[string]any{path: map[string]any{"sha256": hash, "size": size, "contentType": "text/html"}}})
		return string(raw)
	}
	good := file("/index.html", home, 4)
	if got, body := d.do(tok, "POST", "/v1/sites/www/releases", good); got != 200 || strings.Contains(body, `"missing":[]`) == false {
		t.Fatalf("a good release: %d %s", got, body)
	}
	for name, body := range map[string]string{
		"no files": `{}`, "no JSON": `{`, "relative": file("index.html", home, 4), "up": file("/../a", home, 4), "twice /": file("//a", home, 4),
		"a directory": file("/a/", home, 4), "the root": file("/", home, 4), "control": file("/a\n", home, 4), "long": file("/"+strings.Repeat("a", 1024), home, 4),
		"hash": file("/a", "../../x", 4), "size": file("/a", home, 5), "negative": file("/a", home, -1), "large": file("/a", home, MaxFile+1),
		"type":   strings.Replace(good, "text/html", `a\r\nb`, 1),
		"config": strings.Replace(good, `{"files"`, `{"config":{"redirects":[{"source":"/a","destination":"/b","type":200}]},"files"`, 1),
	} {
		if got, answer := d.do(tok, "POST", "/v1/sites/www/releases", body); got != 400 {
			t.Errorf("%s: %d %s", name, got, answer)
		}
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	for _, body := range []string{`{"release":"../../x"}`, `{"release":""}`, `{"release":"0123456789abcdef","expires":"soon"}`, `{"release":"0123456789abcdef","expires":"` + past + `"}`} {
		if got, _ := d.do(tok, "POST", "/v1/sites/www/channels/pr-1/release", body); got != 400 && got != 404 {
			t.Errorf("release %s: %d", body, got)
		}
	}

	// A stored release keeps its content, whoever finds another one with its id.
	var m Manifest
	if err := json.Unmarshal([]byte(good), &m); err != nil {
		t.Fatal(err)
	}
	key := e.ManifestKey("www", m.ID())
	theirs := []byte(`{"files":{}}`)
	blobs.objs[key] = theirs
	if got, answer := d.do(tok, "POST", "/v1/sites/www/releases", good); got != 400 || !bytes.Equal(blobs.objs[key], theirs) {
		t.Errorf("a release with a taken id: %d %s", got, answer)
	}
}

func TestDeploysAtTheSameTime(t *testing.T) {
	e, _ := setup(t)
	d := newDeployServer(t, e)
	r := d.remote("hosting:www")
	const n = 8
	ids := make([]string, n)
	for i := range n {
		m, local, _ := Scan(site(t, map[string]string{"index.html": fmt.Sprint("v", i)}))
		var err error
		if ids[i], _, err = r.Upload(t.Context(), "www", m, local); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Release(t.Context(), "www", "live", ids[0], origin); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 1; i < n; i++ {
		wg.Go(func() { _, errs[i] = r.Release(t.Context(), "www", "live", ids[i], origin) })
	}
	wg.Wait()
	won := 1
	for _, err := range errs[1:] {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrConflict) {
			t.Error(err)
		}
	}
	// Each move that was taken says rightly what it replaced.
	hist, err := e.History(t.Context(), "www", "live")
	if err != nil || len(hist) != won {
		t.Fatalf("%d moves in the log, %d were taken, %v", len(hist), won, err)
	}
	for i := 1; i < len(hist); i++ {
		if hist[i].PreviousRelease != hist[i-1].Release {
			t.Errorf("move %d replaced %s, and says %s", i, hist[i-1].Release, hist[i].PreviousRelease)
		}
	}
}

func TestRemoteSendsAgainOnlyWhatItMay(t *testing.T) {
	e, _ := setup(t)
	d := newDeployServer(t, e)
	r := d.remote("hosting:www")
	m, local, _ := Scan(site(t, map[string]string{"index.html": "a", "b.html": "b"}))
	var mu sync.Mutex
	var seen []string
	fail := http.StatusBadGateway
	d.before = func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		k := r.Method + r.URL.Path
		if slices.Contains(seen, k) {
			return false
		}
		seen = append(seen, k)
		w.WriteHeader(fail)
		return true
	}
	id, n, err := r.Upload(t.Context(), "www", m, local)
	if err != nil || n != 2 {
		t.Fatalf("an upload through a gateway that fails each request once: %d, %v", n, err)
	}
	if _, err := r.Release(t.Context(), "www", "live", id, origin); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("a move whose fate is unknown: %v", err)
	}
	seen, fail = nil, http.StatusTooManyRequests
	if _, err := r.Release(t.Context(), "www", "live", id, origin); err != nil {
		t.Errorf("a move that a limit held up: %v", err)
	}
}
