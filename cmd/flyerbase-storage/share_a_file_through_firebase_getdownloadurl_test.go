package main

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // the test store's ETag
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// shareEnv has this test's own binary be flyerbase-storage, so that nothing has to be built.
const shareEnv = "FLYERBASE_TEST_SHARE_FILE_MAIN"

func init() {
	if os.Getenv(shareEnv) != "" {
		main()
		os.Exit(0)
	}
}

func shareID() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// shareObject is what the store holds: the bytes, the type and all metadata.
type shareObject struct {
	data  []byte
	ctype string
	meta  map[string]string // the X-Amz-Meta- headers
	mod   time.Time
}

func (o shareObject) etag() string { return fmt.Sprintf(`"%x"`, md5.Sum(o.data)) } //nolint:gosec // an ETag

// shareStore is a small S3 store, one for all copies of the service.
type shareStore struct {
	mu   sync.Mutex
	objs map[string]shareObject // by /physical/bucket/name
	// before runs once, right before the next GET of an object is answered.
	before func()
	url    string
}

func newShareStore(t *testing.T) *shareStore {
	t.Helper()
	s := &shareStore{objs: map[string]shareObject{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *shareStore) seed(at string, o shareObject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[at] = o
}

func (s *shareStore) has(at string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs[at]
	return ok
}

func (s *shareStore) beforeNextGet(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = f
}

func (s *shareStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	at := r.URL.Path
	if r.Method == http.MethodGet {
		s.mu.Lock()
		f := s.before
		s.before = nil
		s.mu.Unlock()
		if f != nil {
			f()
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, there := s.objs[at]
	if r.Header.Get("If-None-Match") == "*" && there || r.Header.Get("If-Match") != "" && (!there || r.Header.Get("If-Match") != old.etag()) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !there {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", old.ctype)
		w.Header().Set("ETag", old.etag())
		for k, v := range old.meta {
			w.Header().Set(k, v)
		}
		http.ServeContent(w, r, "", old.mod, bytes.NewReader(old.data))
	case http.MethodPut:
		now := shareObject{data: body, ctype: r.Header.Get("Content-Type"), meta: map[string]string{}, mod: time.Now().UTC()}
		for k := range r.Header {
			if strings.HasPrefix(k, "X-Amz-Meta-") {
				now.meta[k] = r.Header.Get(k)
			}
		}
		if from := r.Header.Get("X-Amz-Copy-Source"); from != "" {
			from, _ = url.PathUnescape(from)
			src, ok := s.objs["/"+strings.TrimPrefix(from, "/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if m := r.Header.Get("X-Amz-Copy-Source-If-Match"); m != "" && m != src.etag() {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			now.data = src.data
			if r.Header.Get("X-Amz-Metadata-Directive") != "REPLACE" {
				now.ctype, now.meta = src.ctype, maps.Clone(src.meta)
			}
			s.objs[at] = now
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, "<CopyObjectResult><ETag>%s</ETag></CopyObjectResult>", now.etag())
			return
		}
		s.objs[at] = now
		w.Header().Set("ETag", now.etag())
	case http.MethodDelete:
		delete(s.objs, at)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// shareRules stand in for the rules engine. Ann may do everything, all may read what is under
// pub/, and Ben may upload to drop/, though not read what is there.
type shareRules struct {
	down atomic.Bool
	url  string
}

func (p *shareRules) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Subject  struct{ Type, ID string }
		Resource struct{ ID string }
		Action   struct{ Name string }
	}
	if p.down.Load() || json.NewDecoder(r.Body).Decode(&q) != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	user := q.Subject.Type == "User"
	yes := user && q.Subject.ID == "ann" ||
		q.Action.Name == "readObject" && strings.HasPrefix(q.Resource.ID, "pub/") ||
		user && q.Subject.ID == "ben" && q.Action.Name == "writeObject" && strings.HasPrefix(q.Resource.ID, "drop/")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"decision": yes, "context": map[string]string{"rulesetRevision": "local"}})
}

// shareWorld is what the copies of the service have in common.
type shareWorld struct {
	store          *shareStore
	rules          *shareRules
	js             jetstream.JetStream
	nats, jwks     string
	physical       string
	secret         string
	bucket, alias  string
	bucket2, more  string // a second bucket and its name for the SDK
	ann, ben, late string // Authorization headers; late's time is over
}

func newShareWorld(t *testing.T) *shareWorld {
	t.Helper()
	id := shareID()
	w := &shareWorld{store: newShareStore(t), rules: &shareRules{}, physical: "phys-" + id, secret: "secret-" + shareID() + shareID(),
		bucket: "files-" + id, alias: "shop-" + id + ".appspot.com", bucket2: "more-" + id, more: "depot-" + id + ".firebasestorage.app"}
	policy := httptest.NewServer(w.rules)
	t.Cleanup(policy.Close)
	w.rules.url = policy.URL
	keys, err := auth.EphemeralKeys(id)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(keys.Public())
	}))
	t.Cleanup(jwks.Close)
	w.jwks = jwks.URL
	signer, err := keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(uid string, ends time.Time) string {
		tok, err := jwt.Signed(signer).Claims(map[string]any{"iss": "https://issuer.invalid", "aud": "fb-demo-dev", "kind": "user", "sub": uid, "exp": ends.Unix()}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return "Firebase " + tok
	}
	w.ann, w.ben, w.late = sign("ann", time.Now().Add(time.Hour)), sign("ben", time.Now().Add(time.Hour)), sign("ann", time.Now().Add(-time.Hour))
	nc, js := testenv.NATS(t)
	w.nats, w.js = nc.ConnectedUrl(), js
	return w
}

const shareOrigin = "https://app.example.com"

func (w *shareWorld) args(addr string) []string {
	return []string{"-addr", addr, "-nats", w.nats, "-project", "demo", "-env", "dev", "-live-roles=false", "-rules", w.rules.url,
		"-issuer", "https://issuer.invalid", "-jwks", w.jwks, "-s3-endpoint", w.store.url, "-s3-bucket", w.physical,
		"-cors-origins", shareOrigin, "-firebase-buckets", w.alias + "=" + w.bucket + "," + w.more + "=" + w.bucket2}
}

// start runs one more copy of the service and returns it, and what ends it.
func (w *shareWorld) start(t *testing.T) (*shareService, func()) {
	t.Helper()
	addr := testenv.FreeAddr(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, w.args(addr)...)
	cmd.Env = append(os.Environ(), shareEnv+"=1", "GORACE=atexit_sleep_ms=0", "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY="+w.secret)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	s := &shareService{w: w, base: "http://" + addr}
	s.await(t, done)
	return s, stop
}

// shareService is one copy of flyerbase-storage.
type shareService struct {
	w    *shareWorld
	base string
}

func (s *shareService) await(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		select {
		case <-ended:
			t.Fatal("flyerbase-storage ended at its start")
		default:
		}
		if res, err := http.Get(s.base + "/healthz"); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
	}
	t.Fatal("flyerbase-storage doesn't answer")
}

type shareReply struct {
	code int
	h    http.Header
	data []byte
}

func (r shareReply) String() string { return fmt.Sprintf("%d %.200q", r.code, r.data) }

// shareSame compares two whole answers, but for their Date.
func shareSame(a, b shareReply) bool {
	a.h, b.h = a.h.Clone(), b.h.Clone()
	a.h.Del("Date")
	b.h.Del("Date")
	return a.code == b.code && bytes.Equal(a.data, b.data) &&
		maps.EqualFunc(a.h, b.h, func(x, y []string) bool { return strings.Join(x, "\n") == strings.Join(y, "\n") })
}

// try asks at a path of the service, or at a whole address. Headers are pairs of name and value.
func (s *shareService) try(method, at, who string, body []byte, headers ...string) (shareReply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if strings.HasPrefix(at, "/") {
		at = s.base + at
	}
	var content io.Reader
	if body != nil {
		content = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, at, content)
	if err != nil {
		return shareReply{}, err
	}
	if who != "" {
		req.Header.Set("Authorization", who)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return shareReply{}, err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	return shareReply{res.StatusCode, res.Header, data}, err
}

func (s *shareService) do(t *testing.T, method, at, who string, body []byte, headers ...string) shareReply {
	t.Helper()
	r, err := s.try(method, at, who, body, headers...)
	if err != nil {
		t.Fatalf("%s %s: %v", method, at, err)
	}
	return r
}

// native is a file's address in Flyerbase's own API, which has the token as Bearer.
func (s *shareService) native(t *testing.T, method, bucket, name, query, who string, body []byte, want int, headers ...string) shareReply {
	t.Helper()
	at := (&url.URL{Path: "/v1/buckets/" + bucket + "/objects/" + name}).EscapedPath() + query
	if body != nil {
		headers = append(headers, "Content-Type", "text/plain")
	}
	r := s.do(t, method, at, strings.Replace(who, "Firebase ", "Bearer ", 1), body, headers...)
	if r.code != want {
		t.Fatalf("%s of %q%s over the native API: got %v, want %d", method, name, query, r, want)
	}
	return r
}

func (s *shareService) upload(t *testing.T, name, text string) {
	t.Helper()
	s.native(t, http.MethodPut, s.w.bucket, name, "", s.w.ann, []byte(text), http.StatusCreated)
}

// shareEscape is JavaScript's encodeURIComponent, which the SDK uses.
func shareEscape(s string) string {
	s = strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	return strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(s)
}

func (s *shareService) at(alias, name string) string {
	return "/v0/b/" + shareEscape(alias) + "/o/" + shareEscape(name)
}

func shareTokens(t *testing.T, r shareReply) string {
	t.Helper()
	var m map[string]any
	if r.code != http.StatusOK || json.Unmarshal(r.data, &m) != nil {
		t.Fatalf("metadata: got %v", r)
	}
	tokens, ok := m["downloadTokens"].(string)
	if first, _, _ := strings.Cut(tokens, ","); !ok || first == "" {
		t.Fatalf("the metadata has no downloadTokens that the SDK can make a link of: %s", r.data)
	}
	return tokens
}

// token is the one that the SDK's getDownloadURL takes for Ann.
func (s *shareService) token(t *testing.T, alias, name string) string {
	t.Helper()
	first, _, _ := strings.Cut(shareTokens(t, s.do(t, http.MethodGet, s.at(alias, name), s.w.ann, nil)), ",")
	return first
}

// link is what getDownloadURL gives, without the host, so that each copy of the service can be
// asked for it.
func (s *shareService) link(alias, name, token string) string {
	return s.at(alias, name) + "?alt=media&token=" + shareEscape(token)
}

func (s *shareService) getDownloadURL(t *testing.T, name string) string {
	t.Helper()
	return s.link(s.w.alias, name, s.token(t, s.w.alias, name))
}

// opens wants a link to give a visitor these bytes.
func (s *shareService) opens(t *testing.T, about, link, want string) {
	t.Helper()
	if r := s.do(t, http.MethodGet, link, "", nil); r.code != http.StatusOK || string(r.data) != want {
		t.Errorf("%s: a visitor with the link gets %v, want 200 and %q", about, r, want)
	}
}

// refused wants Firebase's kind of error, for GET, HEAD and a part of the file.
func (s *shareService) refused(t *testing.T, about, link, who string, want int) {
	t.Helper()
	r := s.do(t, http.MethodGet, link, who, nil)
	var e struct {
		Error struct {
			Code    int
			Message string
		}
	}
	if r.code != want || json.Unmarshal(r.data, &e) != nil || e.Error.Code != want || e.Error.Message == "" {
		t.Errorf("%s: got %v, want an error %d", about, r, want)
	}
	if r := s.do(t, http.MethodGet, link, who, nil, "Range", "bytes=0-1"); r.code != want {
		t.Errorf("%s, for a part of the file: got %v, want %d", about, r, want)
	}
	if r := s.do(t, http.MethodHead, link, who, nil); r.code != want {
		t.Errorf("%s, with HEAD: got %v, want %d", about, r, want)
	}
}

func TestShareFileDemo(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	s.upload(t, "flyers/jazz.txt", "Jazz on Friday")
	link := s.link(s.w.alias, "flyers/jazz.txt", "none")
	var m struct{ DownloadTokens string }
	r := s.do(t, http.MethodGet, s.at(s.w.alias, "flyers/jazz.txt"), s.w.ann, nil)
	_ = json.Unmarshal(r.data, &m)
	fmt.Printf("Ann uploads flyers/jazz.txt and asks for a link: %v\n", map[bool]string{true: "she gets one", false: "there is none"}[m.DownloadTokens != ""])
	if m.DownloadTokens != "" {
		first, _, _ := strings.Cut(m.DownloadTokens, ",")
		link = s.link(s.w.alias, "flyers/jazz.txt", first)
	}
	before := s.do(t, http.MethodGet, link, "", nil)
	fmt.Printf("Somebody who isn't signed in opens it: %d\n", before.code)
	s.upload(t, "flyers/jazz.txt", "Jazz on Sunday")
	after := s.do(t, http.MethodGet, link, "", nil)
	fmt.Printf("Ann uploads the file anew, and they open it again: %d\n", after.code)
	if before.code != http.StatusOK || string(before.data) != "Jazz on Friday" || after.code != http.StatusForbidden {
		t.Errorf("got %v and then %v, want the file and then 403", before, after)
	}
}

func TestShareFileLink(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	for i, name := range []string{"plain.txt", "a/b c + #?%2F&=é 雪 (1)!'*~.html", "users/ann/deep/er/x", "empty"} {
		text := "text " + shareID() + " of " + name
		if name == "empty" {
			text = ""
		}
		s.upload(t, name, text)
		first := s.do(t, http.MethodGet, s.at(s.w.alias, name), s.w.ann, nil)
		link := s.getDownloadURL(t, name)
		if again := s.getDownloadURL(t, name); again != link {
			// A second link is fine, as long as the first still opens the file, which follows.
			s.opens(t, name+", a second link", again, text)
		}
		var m map[string]any
		_ = json.Unmarshal(first.data, &m)
		if m["name"] != name || m["bucket"] != s.w.alias || m["size"] != fmt.Sprint(len(text)) || m["contentType"] != "text/plain" {
			t.Errorf("%q: the other metadata changed: %s", name, first.data)
		}
		s.opens(t, name, link, text)
		// Who else asks doesn't matter, nor what the rules would say.
		for who, authz := range map[string]string{"Ann": s.w.ann, "Ben, who may not read it": s.w.ben, "Ann's token that is over": s.w.late, "no token at all": "Bearer nonsense"} {
			if r := s.do(t, http.MethodGet, link, authz, nil); r.code != http.StatusOK || string(r.data) != text {
				t.Errorf("%q with the link and %s: got %v, want the file", name, who, r)
			}
		}
		if i == 0 {
			s.w.rules.down.Store(true)
			s.opens(t, name+", while the rules engine is away", link, text)
			s.w.rules.down.Store(false)
		}
		checkHeaders := func(about string, r shareReply) {
			t.Helper()
			if !strings.HasPrefix(r.h.Get("Content-Type"), "text/plain") || !strings.EqualFold(r.h.Get("X-Content-Type-Options"), "nosniff") ||
				!regexp.MustCompile(`(^|;)\s*sandbox\s*(;|$)`).MatchString(strings.ToLower(r.h.Get("Content-Security-Policy"))) {
				t.Errorf("%q, %s: headers %v", name, about, r.h)
			}
			// A copy in a cache would go on after the link's end.
			if c := r.h.Get("Cache-Control"); !strings.Contains(c, "no-store") {
				t.Errorf("%q, %s: Cache-Control is %q, want no-store", name, about, c)
			}
		}
		got := s.do(t, http.MethodGet, link, "", nil, "Origin", shareOrigin)
		checkHeaders("GET", got)
		if o := got.h.Get("Access-Control-Allow-Origin"); o != shareOrigin {
			t.Errorf("%q: a page of -cors-origins may not read the link: %q", name, o)
		}
		head := s.do(t, http.MethodHead, link, "", nil)
		if head.code != http.StatusOK || head.h.Get("Content-Length") != fmt.Sprint(len(text)) {
			t.Errorf("%q: HEAD got %d with Content-Length %q", name, head.code, head.h.Get("Content-Length"))
		}
		checkHeaders("HEAD", head)
		if n := len(text); n > 0 {
			for header, part := range map[string][2]int{"bytes=0-0": {0, 1}, "bytes=3-": {3, n}, "bytes=-4": {n - 4, n}, "bytes=2-5": {2, 6}, "bytes=1-9999": {1, n}} {
				r := s.do(t, http.MethodGet, link, "", nil, "Range", header)
				if want := fmt.Sprintf("bytes %d-%d/%d", part[0], part[1]-1, n); r.code != http.StatusPartialContent || string(r.data) != text[part[0]:part[1]] || r.h.Get("Content-Range") != want {
					t.Errorf("%q, %s: got %v with Content-Range %q, want 206 and %q", name, header, r, r.h.Get("Content-Range"), want)
				}
				checkHeaders(header, r)
			}
			if r := s.do(t, http.MethodGet, link, "", nil, "Range", fmt.Sprintf("bytes=%d-", n)); r.code != http.StatusRequestedRangeNotSatisfiable {
				t.Errorf("%q, a part behind its end: got %v, want 416", name, r)
			}
		}
	}
	// The second bucket has links of its own.
	s.native(t, http.MethodPut, s.w.bucket2, "plain.txt", "", s.w.ann, []byte("another"), http.StatusCreated)
	s.opens(t, "the second bucket", s.link(s.w.more, "plain.txt", s.token(t, s.w.more, "plain.txt")), "another")
}

// A link answers any GET and HEAD to the letter as the same request without the token does
// for somebody who may read the file: all types and sizes, and all ways to ask for a part.
func TestShareFileAsWithoutToken(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	random := func(n int) []byte {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return b
	}
	for _, f := range []struct {
		name, ctype string
		data        []byte
	}{
		{"none.bin", "application/octet-stream", nil},
		{"one.txt", "text/plain; charset=utf-8", []byte("1")},
		{"flyer.png", "image/png", []byte("8 bytes.")},
		{"page.html", "text/html", []byte("<script>alert(1)</script>")},
		{"song.mp3", "audio/mpeg", random(64<<10 + 1)},
		{"menu.pdf", "application/pdf", random(3<<20 + 17)},
		{"no-type", "", random(700)},
	} {
		if f.ctype == "" {
			s.w.store.seed("/"+s.w.physical+"/"+s.w.bucket+"/"+f.name, shareObject{data: f.data, mod: time.Now().Add(-time.Hour)})
		} else if r := s.do(t, http.MethodPut, "/v1/buckets/"+s.w.bucket+"/objects/"+f.name, strings.Replace(s.w.ann, "Firebase ", "Bearer ", 1), append([]byte{}, f.data...), "Content-Type", f.ctype); r.code != http.StatusCreated {
			t.Fatalf("upload of %s: %v", f.name, r)
		}
		token, n := s.token(t, s.w.alias, f.name), len(f.data)
		links := []string{s.link(s.w.alias, f.name, token), s.at(s.w.alias, f.name) + "?token=" + shareEscape(token) + "&alt=media"}
		if r := s.do(t, http.MethodGet, links[0], "", nil); r.code != http.StatusOK || !bytes.Equal(r.data, f.data) || f.ctype != "" && r.h.Get("Content-Type") != f.ctype {
			t.Errorf("%s: got %d with %d bytes of %q, want 200 with %d of %q", f.name, r.code, len(r.data), r.h.Get("Content-Type"), n, f.ctype)
		}
		for i, ask := range [][]string{
			{}, {"Origin", shareOrigin}, {"Origin", "https://elsewhere.example.com"}, {"If-None-Match", "*"}, {"Range", "bytes=0-0", "If-Range", `"x"`},
			{"Range", "bytes=0-"}, {"Range", "bytes=1-"}, {"Range", "bytes=-1"}, {"Range", "bytes=-5"}, {"Range", "bytes=-0"},
			{"Range", fmt.Sprintf("bytes=-%d", n)}, {"Range", fmt.Sprintf("bytes=-%d", n+91)}, {"Range", fmt.Sprintf("bytes=0-%d", n+91)},
			{"Range", fmt.Sprintf("bytes=%d-", n-1)}, {"Range", fmt.Sprintf("bytes=%d-", n)}, {"Range", fmt.Sprintf("bytes=%d-%d", n+5, n+9)},
			{"Range", fmt.Sprintf("bytes=%d-%d", n/3, n/2)}, {"Range", "bytes=0-0,2-3"}, {"Range", "bytes=5-2"}, {"Range", "lines=1-2"}, {"Range", "BYTES=0-0"},
			{"Range", "bytes=0-99999999999999999999999"}, {"Range", "nonsense"},
		} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				link := links[i%2]
				got, want := s.do(t, method, link, "", nil, ask...), s.do(t, method, s.at(s.w.alias, f.name)+"?alt=media", s.w.ann, nil, ask...)
				if !shareSame(got, want) {
					t.Errorf("%s of the link to %s with %q: got %d with %d bytes and %v, want %d with %d and %v as without the token",
						method, f.name, ask, got.code, len(got.data), got.h, want.code, len(want.data), want.h)
				}
			}
		}
	}
}

func TestShareFileWhoGetsLinks(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	s.upload(t, "private/a", "for Ann")
	s.upload(t, "pub/a", "for all")
	private, public := s.token(t, s.w.alias, "private/a"), s.token(t, s.w.alias, "pub/a")
	// Whoever may read a file may share it, also without an account.
	for who, authz := range map[string]string{"a visitor": "", "Ben": s.w.ben} {
		tokens := shareTokens(t, s.do(t, http.MethodGet, s.at(s.w.alias, "pub/a"), authz, nil))
		first, _, _ := strings.Cut(tokens, ",")
		s.opens(t, "a link by "+who, s.link(s.w.alias, "pub/a", first), "for all")
		for _, query := range []string{"", "?token=", "?token=wrong", "?token=" + shareEscape(private)} {
			// The link opens the file. It doesn't answer for the rules elsewhere.
			at := s.at(s.w.alias, "private/a") + query
			s.refused(t, "metadata"+query+" for "+who, at, authz, http.StatusForbidden)
			if r := s.do(t, http.MethodGet, at, authz, nil); bytes.Contains(r.data, []byte(private)) || strings.Contains(fmt.Sprint(r.h), private) {
				t.Errorf("%s learns the token from a refusal: %v %v", who, r, r.h)
			}
		}
		// Nor does the token open or change anything over other addresses.
		for method, want := range map[string]int{http.MethodGet: http.StatusForbidden, http.MethodDelete: http.StatusForbidden, http.MethodPut: http.StatusForbidden} {
			var body []byte
			if method == http.MethodPut {
				body = []byte("changed")
			}
			s.native(t, method, s.w.bucket, "private/a", "?alt=media&token="+shareEscape(private), authz, body, want)
		}
		for _, method := range []string{http.MethodDelete, http.MethodPost, http.MethodPut, http.MethodPatch} {
			if r := s.do(t, method, s.link(s.w.alias, "private/a", private), authz, []byte("{}")); r.code/100 != 4 {
				t.Errorf("%s at the link by %s: got %v, want it refused", method, who, r)
			}
		}
	}
	s.opens(t, "after all that", s.link(s.w.alias, "private/a", private), "for Ann")

	// Ben may upload to a folder whose files he may not read, so his upload tells him no token.
	r := s.native(t, http.MethodPut, s.w.bucket, "drop/letter", "", s.w.ben, []byte("a letter"), http.StatusCreated)
	letter := s.token(t, s.w.alias, "drop/letter")
	if bytes.Contains(r.data, []byte(letter)) || strings.Contains(fmt.Sprint(r.h), letter) {
		t.Errorf("the answer to an upload tells the token to who may not read the file: %s", r.data)
	}
	var up map[string]any
	if err := json.Unmarshal(r.data, &up); err != nil {
		t.Fatal(err)
	}
	for k, v := range up {
		s.refused(t, "the upload's "+k+" as the token", s.link(s.w.alias, "drop/letter", fmt.Sprint(v)), s.w.ben, http.StatusForbidden)
	}
	// Nor do the events, which functions get that may not read it either.
	stream, err := s.w.js.Stream(t.Context(), subject.EnvStream("demo", "dev", "STORAGE"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(t.Context())
	if err != nil || info.State.Msgs < 3 {
		t.Fatalf("the uploads' events: %v, %+v", err, info)
	}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		msg, err := stream.GetMsg(t.Context(), seq)
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range []string{private, public, letter} {
			if bytes.Contains(msg.Data, []byte(token)) {
				t.Errorf("an event has the token of a file: %s", msg.Data)
			}
		}
	}
}

// Two services that have nothing in common but what others can know of a file, down to its
// generation, have different tokens for it. Else anybody could work the token out.
func TestShareFileSecret(t *testing.T) {
	one := newShareWorld(t)
	other := *one
	other.store, other.secret = newShareStore(t), "secret-"+shareID()+shareID()
	when := time.Now().Add(-time.Hour).UTC()
	var tokens [2][]string
	for i, w := range []*shareWorld{one, &other} {
		for name, meta := range map[string]map[string]string{"pub/uploaded": {"X-Amz-Meta-Fb-Generation": "0197-same"}, "pub/copied": {}} {
			w.store.seed("/"+w.physical+"/"+w.bucket+"/"+name, shareObject{data: []byte("same"), ctype: "text/plain", meta: meta, mod: when})
		}
		s, _ := w.start(t)
		for _, name := range []string{"pub/uploaded", "pub/copied"} {
			token := s.token(t, w.alias, name)
			if len(token) < 20 {
				t.Errorf("the token %q is short enough to be guessed", token)
			}
			s.opens(t, name, s.link(w.alias, name, token), "same")
			tokens[i] = append(tokens[i], token)
		}
	}
	for i, token := range tokens[0] {
		if token == tokens[1][i] {
			t.Errorf("another service with other keys and another store has the same token %q", token)
		}
	}
}

func TestShareFileEveryCopy(t *testing.T) {
	w := newShareWorld(t)
	a, stopA := w.start(t)
	b, stopB := w.start(t)
	copied := "/" + w.physical + "/" + w.bucket + "/copied"
	a.upload(t, "x", "first")
	w.store.seed(copied, shareObject{data: []byte("copied"), ctype: "text/plain", mod: time.Now().Add(-time.Hour)})
	// Many people ask both for the first link of a file at the same moment. All links work.
	texts := map[string]string{"x": "first", "copied": "copied"}
	links := map[string]string{}
	for name, text := range texts {
		var wg sync.WaitGroup
		got := make([]shareReply, 16)
		for i := range got {
			wg.Go(func() { got[i], _ = []*shareService{a, b}[i%2].try(http.MethodGet, a.at(w.alias, name), w.ann, nil) })
		}
		wg.Wait()
		for i, r := range got {
			first, _, _ := strings.Cut(shareTokens(t, r), ",")
			links[name] = a.link(w.alias, name, first)
			a.opens(t, fmt.Sprintf("%s, link %d on one copy of the service", name, i), links[name], text)
			b.opens(t, fmt.Sprintf("%s, link %d on the other", name, i), links[name], text)
		}
	}
	// Both stop, and new ones take their place.
	stopA()
	stopB()
	a, _ = w.start(t)
	b, _ = w.start(t)
	for name, text := range texts {
		a.opens(t, name+", after a restart", links[name], text)
		b.opens(t, name+", after a restart", links[name], text)
	}
	// What ends the link in one ends it in the other at once.
	a.upload(t, "x", "second")
	b.refused(t, "replaced over the other copy", links["x"], "", http.StatusForbidden)
	a.refused(t, "replaced", links["x"], "", http.StatusForbidden)
	link := b.getDownloadURL(t, "x")
	a.opens(t, "the new link", link, "second")
	b.native(t, http.MethodDelete, w.bucket, "x", "", w.ann, nil, http.StatusOK)
	a.refused(t, "deleted over the other copy", link, "", http.StatusForbidden)
}

func TestShareFileEnds(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	w := s.w
	del := func(name string) { s.native(t, http.MethodDelete, w.bucket, name, "", w.ann, nil, http.StatusOK) }
	for _, folder := range []string{"private/", "pub/"} {
		// A link that is over counts as none: the rules decide.
		noFile, noLink := http.StatusForbidden, http.StatusForbidden
		if folder == "pub/" {
			noFile, noLink = http.StatusNotFound, http.StatusOK
		}
		s.upload(t, folder+"other", "other")
		for about, c := range map[string]struct {
			end   func(name string)
			there string // the file's text after it, or none
		}{
			"other bytes":                 {func(n string) { s.upload(t, n, "two") }, "two"},
			"the same bytes":              {func(n string) { s.upload(t, n, "one") }, "one"},
			"deleted":                     {del, ""},
			"deleted, and the same again": {func(n string) { del(n); s.upload(t, n, "one") }, "one"},
			"another file copied over it": {func(n string) {
				s.native(t, http.MethodPost, w.bucket, n, "?copyFrom="+url.QueryEscape(folder+"other"), w.ann, nil, http.StatusCreated)
			}, "other"},
			"renamed": {func(n string) {
				s.native(t, http.MethodPost, w.bucket, n+"-new", "?move=true&copyFrom="+url.QueryEscape(n), w.ann, nil, http.StatusCreated)
			}, ""},
			"renamed there and back": {func(n string) {
				s.native(t, http.MethodPost, w.bucket, n+"-new", "?move=true&copyFrom="+url.QueryEscape(n), w.ann, nil, http.StatusCreated)
				s.native(t, http.MethodPost, w.bucket, n, "?move=true&copyFrom="+url.QueryEscape(n+"-new"), w.ann, nil, http.StatusCreated)
			}, "one"},
		} {
			name := folder + shareID()
			s.upload(t, name, "one")
			old := s.token(t, w.alias, name)
			link := s.link(w.alias, name, old)
			s.opens(t, "before "+about, link, "one")
			c.end(name)
			switch {
			case c.there == "":
				s.refused(t, folder+" "+about, link, "", noFile)
				s.refused(t, folder+" "+about+", for Ann", link, w.ann, http.StatusNotFound)
			case noLink == http.StatusOK:
				s.opens(t, folder+" "+about+", which everybody may read", link, c.there)
			default:
				s.refused(t, folder+" "+about, link, "", noLink)
				if r := s.do(t, http.MethodGet, link, w.ann, nil); r.code != http.StatusOK || string(r.data) != c.there {
					t.Errorf("%s: Ann, who may read it, gets %v with the old link, want %q", about, r, c.there)
				}
			}
			if strings.HasPrefix(about, "renamed") && c.there == "" && folder == "private/" {
				s.refused(t, "the old token at the new name", s.link(w.alias, name+"-new", old), "", http.StatusForbidden)
				s.opens(t, "the new name's own link", s.getDownloadURL(t, name+"-new"), "one")
			}
			if c.there != "" {
				tokens := shareTokens(t, s.do(t, http.MethodGet, s.at(w.alias, name), w.ann, nil))
				if strings.Contains(","+tokens+",", ","+old+",") {
					t.Errorf("%s: the new file has the old one's token", about)
				}
				s.opens(t, "the new link after "+about, s.getDownloadURL(t, name), c.there)
			}
		}
	}
}

// Copies made in the store itself, as by rclone, aren't known to the service yet.
func TestShareFileCopiedIn(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	w := s.w
	seed := func(bucket, name, text string, meta map[string]string) {
		w.store.seed("/"+w.physical+"/"+bucket+"/"+name, shareObject{data: []byte(text), ctype: "text/plain", meta: meta, mod: time.Unix(1790000000, 0).UTC()})
	}
	for _, end := range []string{"upload", "delete", "delete and upload"} {
		name := "in/" + shareID()
		seed(w.bucket, name, "copied", nil)
		link := s.getDownloadURL(t, name)
		s.opens(t, "a file that was copied in", link, "copied")
		if strings.HasPrefix(end, "delete") {
			s.native(t, http.MethodDelete, w.bucket, name, "", w.ann, nil, http.StatusOK)
		}
		if strings.HasSuffix(end, "upload") {
			s.upload(t, name, "copied")
		}
		s.refused(t, "a file that was copied in, after "+end, link, "", http.StatusForbidden)
	}
	// So does another file that is copied in at the name.
	seed(w.bucket, "in/again", "copied", nil)
	link := s.getDownloadURL(t, "in/again")
	w.store.seed("/"+w.physical+"/"+w.bucket+"/in/again", shareObject{data: []byte("NEW"), ctype: "text/plain", mod: time.Unix(1790009999, 0).UTC()})
	s.refused(t, "another file was copied in", link, "", http.StatusForbidden)
	s.opens(t, "the link of the file that was copied in after it", s.getDownloadURL(t, "in/again"), "NEW")
	// Twins, with the same bytes, time and generation, are different files all the same.
	for _, meta := range []map[string]string{nil, {"X-Amz-Meta-Fb-Generation": "0197-twin"}} {
		seed(w.bucket, "twin/a", "twins", meta)
		seed(w.bucket, "twin/b", "twins", meta)
		seed(w.bucket2, "twin/a", "twins", meta)
		a := s.token(t, w.alias, "twin/a")
		s.opens(t, "a twin", s.link(w.alias, "twin/a", a), "twins")
		s.refused(t, "a's token for its twin b", s.link(w.alias, "twin/b", a), "", http.StatusForbidden)
		s.refused(t, "a's token in the other bucket", s.link(w.more, "twin/a", a), "", http.StatusForbidden)
	}
}

func TestShareFileGoesOn(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	w := s.w
	s.upload(t, "x", "still here")
	link := s.getDownloadURL(t, "x")
	for _, c := range []struct {
		about string
		do    func()
	}{
		{"an upload that was refused", func() {
			s.native(t, http.MethodPut, w.bucket, "x", "", w.ben, []byte("no"), http.StatusForbidden)
		}},
		{"an upload that wanted a free name", func() {
			s.native(t, http.MethodPut, w.bucket, "x", "", w.ann, []byte("no"), http.StatusPreconditionFailed, "If-None-Match", "*")
		}},
		{"a delete that was refused", func() { s.native(t, http.MethodDelete, w.bucket, "x", "", w.ben, nil, http.StatusForbidden) }},
		{"a copy of it", func() {
			s.native(t, http.MethodPost, w.bucket, "x-copy", "?copyFrom=x", w.ann, nil, http.StatusCreated)
		}},
		{"registering it once more", func() { s.native(t, http.MethodPost, w.bucket, "x", "", w.ann, nil, http.StatusOK) }},
		{"changes to its neighbors", func() {
			s.upload(t, "x/y", "neighbor")
			s.upload(t, "X", "neighbor")
			s.native(t, http.MethodDelete, w.bucket, "X", "", w.ann, nil, http.StatusOK)
			s.native(t, http.MethodPut, w.bucket2, "x", "", w.ann, []byte("neighbor"), http.StatusCreated)
		}},
		{"another link", func() { s.getDownloadURL(t, "x") }},
	} {
		c.do()
		s.opens(t, "after "+c.about, link, "still here")
	}
}

func TestShareFileWrongTokens(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	w := s.w
	s.upload(t, "private/a", "for Ann")
	s.upload(t, "private/b", "for Ann too")
	s.upload(t, "pub/a", "for all")
	s.native(t, http.MethodPut, w.bucket2, "private/a", "", w.ann, []byte("for Ann"), http.StatusCreated)
	right := s.token(t, w.alias, "private/a")
	swapped := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		if r >= 'A' && r <= 'Z' {
			return r - 'A' + 'a'
		}
		return r
	}, right)
	var m map[string]any
	_ = json.Unmarshal(s.do(t, http.MethodGet, s.at(w.alias, "private/a"), w.ann, nil).data, &m)
	last := "x"
	if strings.HasSuffix(right, "x") {
		last = "y"
	}
	first := last + right[1:]
	if first == right {
		first = "z" + right[1:]
	}
	wrong := map[string]string{
		"empty": "", "a comma": ",", "undefined": "undefined", "null": "null", "a star": "*",
		"another file's": s.token(t, w.alias, "private/b"), "a public file's": s.token(t, w.alias, "pub/a"),
		"the other bucket's": s.token(t, w.more, "private/a"),
		"its beginning":      right[:len(right)-1], "its first half": right[:len(right)/2], "its end": right[1:],
		"with more behind it": right + "0", "with more in front": "0" + right, "another first letter": first,
		"the generation": fmt.Sprint(m["generation"]), "the MD5": fmt.Sprint(m["md5Hash"]), "the name": "private/a",
	}
	if swapped != right {
		wrong["in the other letter case"] = swapped
	}
	for about, token := range wrong {
		link := s.link(w.alias, "private/a", token)
		for who, authz := range map[string]string{"a visitor": "", "Ben": w.ben, "Ann": w.ann, "Ann, whose time is over": w.late} {
			for _, name := range []string{"private/a", "private/none", "pub/a", "pub/none"} {
				if name == "pub/a" && about == "a public file's" {
					continue // there it is the right one
				}
				got := s.do(t, http.MethodGet, s.link(w.alias, name, token), authz, nil)
				want := s.do(t, http.MethodGet, s.at(w.alias, name)+"?alt=media", authz, nil)
				if !shareSame(got, want) {
					t.Errorf("%s, at %s for %s: got %v %v, want %v %v as without a token", about, name, who, got, got.h, want, want.h)
				}
			}
		}
		s.refused(t, about+", a visitor", link, "", http.StatusForbidden)
		s.refused(t, about+", Ben", link, w.ben, http.StatusForbidden)
		s.refused(t, about+", with an Authorization that is over", link, w.late, http.StatusUnauthorized)
		if r := s.do(t, http.MethodGet, link, w.ann, nil); r.code != http.StatusOK || string(r.data) != "for Ann" {
			t.Errorf("%s: Ann gets %v, want the file as without a token", about, r)
		}
		s.opens(t, about+", at a file for all", s.link(w.alias, "pub/a", token), "for all")
		s.refused(t, about+", at no file", s.link(w.alias, "pub/none", token), "", http.StatusNotFound)
		s.refused(t, about+", at no file that they may know of", s.link(w.alias, "private/none", token), "", http.StatusForbidden)
		s.refused(t, about+", at a bucket that isn't there", s.link("none.appspot.com", "private/a", token), "", http.StatusNotFound)
	}
	s.opens(t, "the right one", s.link(w.alias, "private/a", right), "for Ann")
}

// The file is replaced or deleted between the look at its metadata and at its bytes.
func TestShareFileReplacedMeanwhile(t *testing.T) {
	s, _ := newShareWorld(t).start(t)
	w := s.w
	name := "private/x"
	at := "/" + w.physical + "/" + w.bucket + "/" + name
	for _, header := range [][]string{nil, {"Range", "bytes=0-2"}} {
		for about, text := range map[string]string{"replaced by one of the same length": "NEW TEXT", "replaced by a longer one": "NEW TEXT, longer", "replaced by a shorter one": "NEW", "deleted": ""} {
			s.upload(t, name, "old text")
			link := s.getDownloadURL(t, name)
			var ran atomic.Bool
			swap := func() {
				ran.Store(true)
				if text == "" {
					s.native(t, http.MethodDelete, w.bucket, name, "", w.ann, nil, http.StatusOK)
				} else {
					s.upload(t, name, text)
				}
			}
			w.store.beforeNextGet(swap)
			r := s.do(t, http.MethodGet, link, "", nil, header...)
			if !ran.Load() || !w.store.has(at) != (text == "") {
				t.Fatalf("%s: the store wasn't asked for the bytes: %v", about, r)
			}
			if r.code != http.StatusForbidden || bytes.Contains(r.data, []byte("NEW")) {
				t.Errorf("%s during a visitor's download: got %v, want 403", about, r)
			}
			s.refused(t, about+", afterwards", link, "", http.StatusForbidden)
			if text == "" {
				continue
			}
			// Ann may read whatever is there by then, as before.
			s.upload(t, name, "old text")
			link = s.getDownloadURL(t, name)
			w.store.beforeNextGet(swap)
			want := text
			if header != nil {
				want = text[:3]
			}
			if r := s.do(t, http.MethodGet, link, w.ann, nil, header...); r.code/100 != 2 || string(r.data) != want {
				t.Errorf("%s during Ann's download: got %v, want %q", about, r, want)
			}
		}
	}
}

// TestShareFileInThisProcess runs the program once inside the test, from its flags to a
// signal, so that what it does shows in the tests' coverage.
func TestShareFileInThisProcess(t *testing.T) {
	w := newShareWorld(t)
	addr := testenv.FreeAddr(t)
	for k, v := range map[string]string{"S3_ACCESS_KEY_ID": "test", "S3_SECRET_ACCESS_KEY": w.secret, "KUBERNETES_SERVICE_HOST": ""} {
		t.Setenv(k, v)
	}
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	flag.CommandLine = flag.NewFlagSet("flyerbase-storage", flag.ContinueOnError)
	os.Args = append([]string{"flyerbase-storage"}, w.args(addr)...)
	done := make(chan struct{})
	var ended error
	go func() { ended = run(); close(done) }()
	s := &shareService{w: w, base: "http://" + addr}
	s.await(t, done)
	s.upload(t, "x", "one")
	link := s.getDownloadURL(t, "x")
	s.opens(t, "in this process", link, "one")
	s.refused(t, "a wrong token", s.link(w.alias, "x", "wrong"), "", http.StatusForbidden)
	w.store.beforeNextGet(func() { s.upload(t, "x", "two") })
	s.refused(t, "replaced", link, "", http.StatusForbidden)
	w.store.seed("/"+w.physical+"/"+w.bucket+"/y", shareObject{data: []byte("copied"), ctype: "text/plain", mod: time.Now()})
	s.opens(t, "a file that was copied in", s.getDownloadURL(t, "y"), "copied")
	// Another copy, with the same keys, takes the same links.
	other, _ := w.start(t)
	other.opens(t, "another copy of the service", s.getDownloadURL(t, "x"), "two")
	http.DefaultClient.CloseIdleConnections()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if ended != nil {
			t.Errorf("the program ended with %v", ended)
		}
	case <-time.After(20 * time.Second):
		t.Error("the program doesn't end")
	}
}

func TestShareFileGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	guide := string(raw)
	row := false
	for line := range strings.SplitSeq(guide, "\n") {
		// Its line in the table of the SDK's calls.
		calls, here, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "|"), "|")
		row = row || strings.HasPrefix(line, "|") && strings.Contains(calls, "`getDownloadURL`") && regexp.MustCompile(`(?i)\bworks?\b`).MatchString(here)
		if strings.Contains(line, "getDownloadURL") && strings.Contains(strings.ToLower(line), "not yet") {
			t.Errorf("the guide still says that getDownloadURL doesn't work: %s", line)
		}
	}
	if !row {
		t.Error("the table of the SDK's calls doesn't say that `getDownloadURL` works")
	}
	// One section says how to share a file, who can open the link and what ends it.
	found := false
	for _, section := range regexp.MustCompile(`(?m)^#{1,6} `).Split(guide, -1) {
		low := strings.ToLower(section)
		found = found || strings.Contains(section, "getDownloadURL") && regexp.MustCompile(`any(one|body)|every(one|body)|whoever|without sign`).MatchString(low) &&
			regexp.MustCompile(`delet`).MatchString(low) && regexp.MustCompile(`replac|overwr|anew|upload(ed|s)? (it )?again|new upload`).MatchString(low) &&
			regexp.MustCompile(`link`).MatchString(low)
	}
	if !found {
		t.Error("no section of the guide says what getDownloadURL's link does, for whom, and that it ends when the file is replaced or deleted")
	}
}
