package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETag in test store
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const noOverwriteSchema = `entity Team;
entity User in [Team] = {
  roles: Set<String>,
  emailVerified: Bool,
};
entity Guest;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  owner?: User,
  size: Long,
  contentType: String,
};
type RequestContext = {
  now: datetime,
  replaces?: Bool,
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

const noOverwritePolicies = `
@id("evidence-create-only")
permit (
  principal,
  action == Action::"writeObject",
  resource in Folder::"evidence"
)
when {
  context has replaces && !context.replaces
};

@id("patches-update-only")
permit (
  principal,
  action == Action::"writeObject",
  resource in Folder::"patches"
)
when {
  context has replaces && context.replaces
};

@id("open-write-any")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"open"
);

@id("staging-write-any")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"staging"
);

@id("all-read-and-delete")
permit (
  principal,
  action in [Action::"readObject", Action::"deleteObject"],
  resource
);

@id("forbid-replaces-on-read-or-delete")
forbid (
  principal,
  action in [Action::"readObject", Action::"deleteObject"],
  resource
)
when {
  context has replaces
};
`

type noOverwriteObj struct {
	data  []byte
	ctype string
	gen   string
	mod   time.Time
}

type noOverwriteBarrier struct {
	mu      sync.Mutex
	want    int
	arrived int
	ch      chan struct{}
}

func newNoOverwriteBarrier(n int) *noOverwriteBarrier {
	return &noOverwriteBarrier{want: n, ch: make(chan struct{})}
}

func (b *noOverwriteBarrier) wait(timeout time.Duration) {
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.want {
		close(b.ch)
	}
	ch := b.ch
	b.mu.Unlock()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	}
}

type noOverwriteS3 struct {
	mu             sync.Mutex
	objs           map[string]noOverwriteObj
	failHeadFor    func(path string) bool
	headStatusFor  func(path string) int
	onHead         func(path string)
	failAfterWrite func(op, path string) bool
	onMutate       func(op, key string)
}

func newNoOverwriteS3() *noOverwriteS3 {
	return &noOverwriteS3{objs: map[string]noOverwriteObj{}}
}

func (s *noOverwriteS3) setRaw(physical, bucket, name string, data []byte, ctype, gen string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs["/"+physical+"/"+bucket+"/"+name] = noOverwriteObj{
		data:  append([]byte(nil), data...),
		ctype: ctype,
		gen:   gen,
		mod:   time.Now().UTC(),
	}
}

func (s *noOverwriteS3) getRaw(physical, bucket, name string) (noOverwriteObj, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs["/"+physical+"/"+bucket+"/"+name]
	return o, ok
}

func (s *noOverwriteS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("list-type") == "2" {
			s.serveListV2(w, r, k)
			return
		}
		s.mu.Lock()
		o, ok := s.objs[k]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", o.ctype)
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(o.data)

	case http.MethodHead:
		s.mu.Lock()
		onHead := s.onHead
		s.mu.Unlock()
		if onHead != nil {
			onHead(k)
		}
		s.mu.Lock()
		failFn := s.failHeadFor
		statusFn := s.headStatusFor
		o, ok := s.objs[k]
		s.mu.Unlock()
		if statusFn != nil {
			if st := statusFn(k); st != 0 {
				w.WriteHeader(st)
				return
			}
		}
		if failFn != nil && failFn(k) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<Error><Code>InternalError</Code><Message>head failed</Message></Error>`)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.Header().Set("Content-Type", o.ctype)
		if o.gen != "" {
			w.Header().Set("X-Amz-Meta-Fb-Generation", o.gen)
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(o.data))) //nolint:gosec // S3 ETag
		w.Header().Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)

	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			s.serveCopy(w, r, k, copySrc)
			return
		}
		s.servePut(w, r, k)

	case http.MethodDelete:
		s.mu.Lock()
		cb := s.onMutate
		delete(s.objs, k)
		s.mu.Unlock()
		if cb != nil {
			cb("delete", k)
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *noOverwriteS3) servePut(w http.ResponseWriter, r *http.Request, k string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	inm := r.Header.Get("If-None-Match")
	ctype := r.Header.Get("Content-Type")
	gen := r.Header.Get("X-Amz-Meta-Fb-Generation")

	s.mu.Lock()
	cb := s.onMutate
	failAfter := s.failAfterWrite
	if inm == "*" {
		if _, exists := s.objs[k]; exists {
			s.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>already exists</Message></Error>`)
			return
		}
	}
	s.objs[k] = noOverwriteObj{data: body, ctype: ctype, gen: gen, mod: time.Now().UTC()}
	dropAnswer := failAfter != nil && failAfter("put", k)
	s.mu.Unlock()
	if cb != nil {
		cb("put", k)
	}
	if dropAnswer {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>try again</Message></Error>`)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body))) //nolint:gosec // S3 ETag
	w.WriteHeader(http.StatusOK)
}

func (s *noOverwriteS3) serveCopy(w http.ResponseWriter, r *http.Request, k, copySrc string) {
	inm := r.Header.Get("If-None-Match")
	srcPath, err := url.PathUnescape(copySrc)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	srcKey := "/" + strings.TrimPrefix(srcPath, "/")

	s.mu.Lock()
	cb := s.onMutate
	failAfter := s.failAfterWrite
	src, found := s.objs[srcKey]
	if !found {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
		return
	}
	if inm == "*" {
		if _, exists := s.objs[k]; exists {
			s.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>already exists</Message></Error>`)
			return
		}
	}
	dst := noOverwriteObj{
		data:  append([]byte(nil), src.data...),
		ctype: src.ctype,
		gen:   src.gen,
		mod:   time.Now().UTC(),
	}
	if r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			dst.ctype = ct
		}
		dst.gen = r.Header.Get("X-Amz-Meta-Fb-Generation")
	}
	s.objs[k] = dst
	dropAnswer := failAfter != nil && failAfter("copy", k)
	s.mu.Unlock()
	if cb != nil {
		cb("copy", k)
	}
	if dropAnswer {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>try again</Message></Error>`)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>"%x"</ETag></CopyObjectResult>`, md5.Sum(dst.data)) //nolint:gosec // S3 ETag
}

func (s *noOverwriteS3) serveListV2(w http.ResponseWriter, r *http.Request, bucketPath string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delim := q.Get("delimiter")
	startAfter := q.Get("start-after")
	maxKeys := 1000
	if mk := q.Get("max-keys"); mk != "" {
		if n, err := strconv.Atoi(mk); err == nil && n > 0 {
			maxKeys = n
		}
	}
	base := strings.TrimSuffix(bucketPath, "/") + "/"

	s.mu.Lock()
	var keys []string
	for full := range s.objs {
		if !strings.HasPrefix(full, base) {
			continue
		}
		rel := strings.TrimPrefix(full, base)
		if !strings.HasPrefix(rel, prefix) {
			continue
		}
		if startAfter != "" && rel <= startAfter {
			continue
		}
		keys = append(keys, rel)
	}
	slices.Sort(keys)
	type xmlObj struct {
		Key          string `xml:"Key"`
		Size         int    `xml:"Size"`
		ETag         string `xml:"ETag"`
		LastModified string `xml:"LastModified"`
	}
	type xmlPrefix struct {
		Prefix string `xml:"Prefix"`
	}
	var contents []xmlObj
	var prefixes []xmlPrefix
	seenPrefix := map[string]bool{}
	count := 0
	for _, rel := range keys {
		if count >= maxKeys {
			break
		}
		if delim != "" {
			rest := strings.TrimPrefix(rel, prefix)
			if i := strings.Index(rest, delim); i >= 0 {
				cp := prefix + rest[:i+len(delim)]
				if !seenPrefix[cp] {
					seenPrefix[cp] = true
					prefixes = append(prefixes, xmlPrefix{Prefix: cp})
					count++
				}
				continue
			}
		}
		o := s.objs[base+rel]
		contents = append(contents, xmlObj{
			Key:          rel,
			Size:         len(o.data),
			ETag:         fmt.Sprintf(`"%x"`, md5.Sum(o.data)), //nolint:gosec // S3 ETag
			LastModified: o.mod.UTC().Format(time.RFC3339),
		})
		count++
	}
	s.mu.Unlock()

	type listResp struct {
		XMLName        xml.Name    `xml:"ListBucketResult"`
		IsTruncated    bool        `xml:"IsTruncated"`
		Contents       []xmlObj    `xml:"Contents"`
		CommonPrefixes []xmlPrefix `xml:"CommonPrefixes"`
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(listResp{Contents: contents, CommonPrefixes: prefixes})
}

type noOverwriteRecorded struct {
	Action      string
	ResourceID  string
	HasReplaces bool
	Replaces    any
	Allow       bool
}

type noOverwriteRecorder struct {
	inner Authorizer
	mu    sync.Mutex
	calls []noOverwriteRecorded
}

func (r *noOverwriteRecorder) Evaluate(ctx context.Context, req rules.Request) (rules.Decision, error) {
	d, err := r.inner.Evaluate(ctx, req)
	val, has := req.Context["replaces"]
	r.mu.Lock()
	r.calls = append(r.calls, noOverwriteRecorded{
		Action:      req.Action,
		ResourceID:  req.Resource.ID,
		HasReplaces: has,
		Replaces:    val,
		Allow:       err == nil && d.Allow,
	})
	r.mu.Unlock()
	return d, err
}

func (r *noOverwriteRecorder) drain() []noOverwriteRecorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]noOverwriteRecorded(nil), r.calls...)
	r.calls = nil
	return out
}

type noOverwriteEnv struct {
	t        *testing.T
	s3       *noOverwriteS3
	rec      *noOverwriteRecorder
	api      *API
	srv      *httptest.Server
	physical string
	bucket   string
	user     string
}

func noOverwriteWord(prefix string) string {
	return prefix + strconv.FormatUint(10000+rand.Uint64N(900000), 10)
}

func newNoOverwriteRuleset(t *testing.T, schema, policies string) *rules.RuleSet {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01-storage.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	return rs
}

func newNoOverwriteEnv(t *testing.T, rs *rules.RuleSet) *noOverwriteEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	s3fake := newNoOverwriteS3()
	s3Srv := httptest.NewServer(s3fake)
	t.Cleanup(s3Srv.Close)

	if rs == nil {
		rs = newNoOverwriteRuleset(t, noOverwriteSchema, noOverwritePolicies)
	}
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)
	rec := &noOverwriteRecorder{inner: &rules.Client{BaseURL: rsrv.URL}}

	physical := noOverwriteWord("phys-")
	bucket := noOverwriteWord("bkt-")
	user := noOverwriteWord("u")
	blobs := NewS3(S3Config{
		Endpoint:  s3Srv.URL,
		Bucket:    physical,
		AccessKey: "test",
		SecretKey: "test",
	})
	api := &API{
		Blobs:   blobs,
		Rules:   rec,
		JS:      js,
		Project: "demo",
		Env:     "dev",
		Auth:    caller.Authenticator{TrustPayloadHeader: true},
		Source:  "//flyerbase/projects/demo/envs/dev/storage",
		MaxSize: 8 << 20,
		PageKey: []byte("0123456789abcdef0123456789abcdef"),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := api.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &noOverwriteEnv{
		t: t, s3: s3fake, rec: rec, api: api, srv: srv,
		physical: physical, bucket: bucket, user: user,
	}
}

func (e *noOverwriteEnv) objURL(name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return e.srv.URL + "/v1/buckets/" + url.PathEscape(e.bucket) + "/objects/" + strings.Join(segs, "/")
}

func (e *noOverwriteEnv) doPut(who, name, ctype string, body []byte) (int, map[string]any) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, e.objURL(name), bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Type", ctype)
	if who != "" {
		req.Header.Set(caller.PayloadHeader, claims(who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *noOverwriteEnv) doCopy(who, src, dst string, move bool) (int, map[string]any) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	q := url.Values{"copyFrom": {src}}
	if move {
		q.Set("move", "true")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.objURL(dst)+"?"+q.Encode(), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if who != "" {
		req.Header.Set(caller.PayloadHeader, claims(who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *noOverwriteEnv) doRegister(who, name string) (int, map[string]any) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.objURL(name), strings.NewReader(`{}`))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if who != "" {
		req.Header.Set(caller.PayloadHeader, claims(who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *noOverwriteEnv) doReq(method, who, rawURL string) int {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if who != "" {
		req.Header.Set(caller.PayloadHeader, claims(who))
	}
	cli := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := cli.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (e *noOverwriteEnv) events() []event.Event {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	st, err := e.api.JS.Stream(ctx, "FB_DEMO_DEV_STORAGE")
	if err != nil {
		e.t.Fatal(err)
	}
	info, err := st.Info(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []event.Event
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil {
			continue
		}
		var ev event.Event
		if json.Unmarshal(m.Data, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

// TestNoOverwriteUploadRules checks context.replaces=false on new uploads and
// context.replaces=true on overwrites across create-only, update-only, and
// write-any Cedar rules, including 0-byte files, unregistered files, and odd names.
func TestNoOverwriteUploadRules(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	// 1. Create-only folder (evidence/): first upload with odd characters succeeds with replaces=false.
	name := "evidence/case +1% " + noOverwriteWord("doc-") + ".pdf"
	first := []byte("%PDF-first-" + noOverwriteWord("v"))
	e.rec.drain()
	code, out := e.doPut(e.user, name, "application/pdf", first)
	if code != http.StatusCreated {
		t.Fatalf("create-only new upload: got %d %v, want 201", code, out)
	}
	calls := e.rec.drain()
	if len(calls) != 1 || !calls[0].HasReplaces || calls[0].Replaces != false {
		t.Errorf("new upload rules call = %+v, want single writeObject with replaces=false", calls)
	}
	origObj, ok := e.s3.getRaw(e.physical, e.bucket, name)
	if !ok || !bytes.Equal(origObj.data, first) {
		t.Fatalf("stored bytes after first upload mismatch")
	}

	// 2. Overwrite in evidence/ gets 403 with replaces=true; stored file and events stay untouched.
	beforeEvs := len(e.events())
	code, out = e.doPut(e.user, name, "application/pdf", []byte("%PDF-overwrite"))
	if code != http.StatusForbidden {
		t.Fatalf("create-only overwrite: got %d %v, want 403", code, out)
	}
	calls = e.rec.drain()
	if len(calls) != 1 || !calls[0].HasReplaces || calls[0].Replaces != true {
		t.Errorf("overwrite rules call = %+v, want single writeObject with replaces=true", calls)
	}
	afterObj, _ := e.s3.getRaw(e.physical, e.bucket, name)
	if !bytes.Equal(afterObj.data, first) || afterObj.gen != origObj.gen {
		t.Errorf("stored file changed after 403 overwrite")
	}
	if len(e.events()) != beforeEvs {
		t.Errorf("events changed after 403 overwrite")
	}

	// 3. Zero-byte file boundary: create succeeds (201), overwrite refused (403).
	emptyName := "evidence/" + noOverwriteWord("empty-") + ".txt"
	if code, out := e.doPut(e.user, emptyName, "text/plain", nil); code != http.StatusCreated {
		t.Fatalf("empty create: got %d %v, want 201", code, out)
	}
	if code, out := e.doPut(e.user, emptyName, "text/plain", []byte("x")); code != http.StatusForbidden {
		t.Fatalf("overwrite empty file: got %d %v, want 403", code, out)
	}

	// 4. Unregistered file copied directly into the store counts as replacing (replaces=true -> 403).
	unreg := "evidence/" + noOverwriteWord("unreg-") + ".pdf"
	unregData := []byte("copied-directly-" + noOverwriteWord("u"))
	e.s3.setRaw(e.physical, e.bucket, unreg, unregData, "application/pdf", "")
	e.rec.drain()
	if code, out := e.doPut(e.user, unreg, "application/pdf", []byte("new")); code != http.StatusForbidden {
		t.Fatalf("upload over unregistered file in create-only folder: got %d %v, want 403", code, out)
	}
	calls = e.rec.drain()
	if len(calls) != 1 || calls[0].Replaces != true {
		t.Errorf("unregistered overwrite rules call = %+v, want replaces=true", calls)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, unreg); !ok || !bytes.Equal(o.data, unregData) || o.gen != "" {
		t.Errorf("unregistered file mutated after 403")
	}

	// 5. Update-only folder (patches/): create is refused (403, replaces=false), overwrite succeeds (201, replaces=true).
	patchName := "patches/" + noOverwriteWord("p-") + ".txt"
	e.rec.drain()
	if code, out := e.doPut(e.user, patchName, "text/plain", []byte("create")); code != http.StatusForbidden {
		t.Fatalf("update-only create: got %d %v, want 403", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, patchName); ok {
		t.Errorf("file stored despite 403 on update-only create")
	}
	e.s3.setRaw(e.physical, e.bucket, patchName, []byte("seed"), "text/plain", "gen-seed")
	e.rec.drain()
	updated := []byte("updated-" + noOverwriteWord("x"))
	if code, out := e.doPut(e.user, patchName, "text/plain", updated); code != http.StatusCreated {
		t.Fatalf("update-only overwrite: got %d %v, want 201", code, out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, patchName); !ok || !bytes.Equal(o.data, updated) {
		t.Errorf("update-only overwrite did not store new bytes")
	}

	// 6. Write-any folder (open/): both create and overwrite succeed.
	openName := "open/" + noOverwriteWord("o-") + ".txt"
	if code, out := e.doPut(e.user, openName, "text/plain", []byte("v1")); code != http.StatusCreated {
		t.Fatalf("open create: got %d %v, want 201", code, out)
	}
	if code, out := e.doPut(e.user, openName, "text/plain", []byte("v2")); code != http.StatusCreated {
		t.Fatalf("open overwrite: got %d %v, want 201", code, out)
	}
}

// TestNoOverwriteConcurrentUploads checks that when several uploads of one new
// name arrive at the same moment, at most one is decided with replaces=false
// and stored, while the others are decided with replaces=true (refused under
// create-only, or stored cleanly with full body under allow-both).
func TestNoOverwriteConcurrentUploads(t *testing.T) {
	// Subcase A: create-only rule — 16 concurrent uploads -> 1 x 201 + 1 event, 15 x 403.
	e := newNoOverwriteEnv(t, nil)
	raceName := "evidence/" + noOverwriteWord("race-") + ".pdf"
	beforeEvs := len(e.events())
	e.rec.drain()

	const workers = 16
	type res struct {
		code int
		body []byte
		id   string
	}
	results := make([]res, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("evidence-worker-%02d-%s", idx, noOverwriteWord("p")))
			<-start
			code, out := e.doPut(e.user, raceName, "application/pdf", payload)
			evID, _ := out["eventId"].(string)
			results[idx] = res{code: code, body: payload, id: evID}
		}(i)
	}
	close(start)
	wg.Wait()

	created, forbidden := 0, 0
	var winner res
	for _, r := range results {
		switch r.code {
		case http.StatusCreated:
			created++
			winner = r
		case http.StatusForbidden:
			forbidden++
		default:
			t.Errorf("concurrent create-only upload got unexpected status %d", r.code)
		}
	}
	if created != 1 || forbidden != workers-1 {
		t.Fatalf("concurrent create-only uploads: got %d x 201 and %d x 403, want 1 x 201 and %d x 403", created, forbidden, workers-1)
	}
	stored, ok := e.s3.getRaw(e.physical, e.bucket, raceName)
	if !ok || !bytes.Equal(stored.data, winner.body) {
		t.Errorf("stored bytes do not match single 201 winner")
	}
	evs := e.events()
	if len(evs) != beforeEvs+1 {
		t.Fatalf("events added = %d, want 1", len(evs)-beforeEvs)
	}
	if evs[len(evs)-1].ID != winner.id {
		t.Errorf("finalized event id %q != winner %q", evs[len(evs)-1].ID, winner.id)
	}
	calls := e.rec.drain()
	replacesTrueDenied := 0
	for _, c := range calls {
		if c.Action == "writeObject" && c.HasReplaces && c.Replaces == true && !c.Allow {
			replacesTrueDenied++
		}
	}
	if replacesTrueDenied != workers-1 {
		t.Errorf("expected %d denied decisions with replaces=true, got %d", workers-1, replacesTrueDenied)
	}

	// Subcase B: allow-both rule requiring `context has replaces` — all 12 concurrent uploads
	// succeed with full bodies, and the losers of the create race are re-decided with replaces=true.
	allowBothPolicies := `
@id("allow-both-with-replaces")
permit (principal is User, action == Action::"writeObject", resource in Folder::"both")
when { context has replaces };
`
	e2 := newNoOverwriteEnv(t, newNoOverwriteRuleset(t, noOverwriteSchema, allowBothPolicies))
	bothName := "both/" + noOverwriteWord("race-") + ".bin"
	e2.rec.drain()

	const nBoth = 12
	payloads := make([][]byte, nBoth)
	codes := make([]int, nBoth)
	sizes := make([]float64, nBoth)
	start2 := make(chan struct{})
	for i := range nBoth {
		payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 4096+i*17)
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start2
			c, out := e2.doPut(e2.user, bothName, "application/octet-stream", payloads[idx])
			codes[idx] = c
			sizes[idx], _ = out["size"].(float64)
		}(i)
	}
	close(start2)
	wg.Wait()

	for i := range nBoth {
		if codes[i] != http.StatusCreated {
			t.Errorf("allow-both concurrent upload %d: got %d, want 201", i, codes[i])
		}
		if int(sizes[i]) != len(payloads[i]) {
			t.Errorf("allow-both concurrent upload %d: size=%v, want %d", i, sizes[i], len(payloads[i]))
		}
	}
	finalObj, ok := e2.s3.getRaw(e2.physical, e2.bucket, bothName)
	matchedFull := false
	for _, p := range payloads {
		if ok && bytes.Equal(finalObj.data, p) {
			matchedFull = true
			break
		}
	}
	if !matchedFull {
		t.Errorf("final stored object len=%d does not match any full uploaded payload", len(finalObj.data))
	}
	trueAllowed := 0
	for _, c := range e2.rec.drain() {
		if c.Action == "writeObject" && c.HasReplaces && c.Replaces == true && c.Allow {
			trueAllowed++
		}
	}
	if trueAllowed != nBoth-1 {
		t.Errorf("allow-both concurrent uploads: got %d decisions with replaces=true, want %d (at most 1 stored with replaces=false)", trueAllowed, nBoth-1)
	}

	// Subcase C: update-only rule — 8 concurrent uploads of one new name all get 403.
	patchRace := "patches/" + noOverwriteWord("race-") + ".txt"
	const nPatch = 8
	pCodes := make([]int, nPatch)
	start3 := make(chan struct{})
	for i := range nPatch {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start3
			pCodes[idx], _ = e.doPut(e.user, patchRace, "text/plain", []byte("x"))
		}(i)
	}
	close(start3)
	wg.Wait()
	for i, c := range pCodes {
		if c != http.StatusForbidden {
			t.Errorf("update-only concurrent upload %d on new name: got %d, want 403", i, c)
		}
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, patchRace); ok {
		t.Errorf("update-only new name was stored")
	}
}

// TestNoOverwriteCopyAndRename checks that copy and rename (?copyFrom=,
// &move=true) pass context.replaces for the destination name, leave the old
// file untouched on 403, and serialize concurrent renames to one new name.
func TestNoOverwriteCopyAndRename(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	src := "staging/" + noOverwriteWord("src-") + ".pdf"
	srcData := []byte("%PDF-src-" + noOverwriteWord("s"))
	if code, out := e.doPut(e.user, src, "application/pdf", srcData); code != http.StatusCreated {
		t.Fatalf("seed src: %d %v", code, out)
	}

	// 1. Copy to free name in create-only folder succeeds (replaces=false).
	dst := "evidence/" + noOverwriteWord("dst-") + ".pdf"
	e.rec.drain()
	if code, out := e.doCopy(e.user, src, dst, false); code != http.StatusCreated {
		t.Fatalf("copy to free evidence: got %d %v, want 201", code, out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, dst); !ok || !bytes.Equal(o.data, srcData) {
		t.Fatalf("copied dst mismatch")
	}

	// 2. Copy and rename to taken destination (registered and unregistered) get 403; src and dst stay untouched.
	src2 := "staging/" + noOverwriteWord("src2-") + ".pdf"
	src2Data := []byte("%PDF-src2-" + noOverwriteWord("t"))
	if code, out := e.doPut(e.user, src2, "application/pdf", src2Data); code != http.StatusCreated {
		t.Fatalf("seed src2: %d %v", code, out)
	}
	unregDst := "evidence/" + noOverwriteWord("unregdst-") + ".pdf"
	unregData := []byte("unreg-" + noOverwriteWord("r"))
	e.s3.setRaw(e.physical, e.bucket, unregDst, unregData, "application/pdf", "")

	for _, tc := range []struct {
		label string
		dest  string
		move  bool
		want  []byte
	}{
		{"copy to registered dst", dst, false, srcData},
		{"rename to registered dst", dst, true, srcData},
		{"rename to unregistered dst", unregDst, true, unregData},
	} {
		beforeEvs := len(e.events())
		if code, out := e.doCopy(e.user, src2, tc.dest, tc.move); code != http.StatusForbidden {
			t.Fatalf("%s: got %d %v, want 403", tc.label, code, out)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, src2); !ok || !bytes.Equal(o.data, src2Data) {
			t.Errorf("%s: source file changed or deleted after 403", tc.label)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, tc.dest); !ok || !bytes.Equal(o.data, tc.want) {
			t.Errorf("%s: destination file changed after 403", tc.label)
		}
		if len(e.events()) != beforeEvs {
			t.Errorf("%s: event emitted on 403", tc.label)
		}
	}

	// 3. Rename to free name in update-only folder (patches/) is refused (403, replaces=false) and keeps src2;
	// once patches/ target exists, rename overwrites it (201, replaces=true) and deletes src2.
	patchDst := "patches/" + noOverwriteWord("pdst-") + ".pdf"
	if code, out := e.doCopy(e.user, src2, patchDst, true); code != http.StatusForbidden {
		t.Fatalf("rename to free patches/: got %d %v, want 403", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src2); !ok {
		t.Fatalf("src2 deleted after 403 rename to patches/")
	}
	e.s3.setRaw(e.physical, e.bucket, patchDst, []byte("old-patch"), "application/pdf", "g-old")
	if code, out := e.doCopy(e.user, src2, patchDst, true); code != http.StatusCreated {
		t.Fatalf("rename to existing patches/: got %d %v, want 201", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src2); ok {
		t.Errorf("src2 still exists after successful rename")
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, patchDst); !ok || !bytes.Equal(o.data, src2Data) {
		t.Errorf("patchDst did not get src2 bytes")
	}

	// 4. Concurrent renames from 10 distinct sources to 1 free evidence/ name: 1 gets 201, 9 get 403 with sources intact.
	const n = 10
	srcs := make([]string, n)
	for i := range n {
		srcs[i] = "staging/" + noOverwriteWord(fmt.Sprintf("r%d-", i)) + ".pdf"
		if code, out := e.doPut(e.user, srcs[i], "application/pdf", []byte(fmt.Sprintf("body-%d", i))); code != http.StatusCreated {
			t.Fatalf("seed %s: %d %v", srcs[i], code, out)
		}
	}
	raceDst := "evidence/" + noOverwriteWord("crace-") + ".pdf"
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			codes[idx], _ = e.doCopy(e.user, srcs[idx], raceDst, true)
		}(i)
	}
	close(start)
	wg.Wait()

	wins, denied := 0, 0
	for i, c := range codes {
		switch c {
		case http.StatusCreated:
			wins++
			if _, ok := e.s3.getRaw(e.physical, e.bucket, srcs[i]); ok {
				t.Errorf("winning rename source %s still exists", srcs[i])
			}
		case http.StatusForbidden:
			denied++
			if _, ok := e.s3.getRaw(e.physical, e.bucket, srcs[i]); !ok {
				t.Errorf("denied rename source %s was deleted after 403", srcs[i])
			}
		default:
			t.Errorf("concurrent rename %d got unexpected status %d", i, c)
		}
	}
	if wins != 1 || denied != n-1 {
		t.Fatalf("concurrent renames: got %d x 201 and %d x 403, want 1 x 201 and %d x 403", wins, denied, n-1)
	}
}

// TestNoOverwriteRegisterAndImport checks that registering an unregistered file
// copied into the store (both via Register and API.Import) passes replaces=false
// as long as the file is not yet registered, and replaces=true once registered.
func TestNoOverwriteRegisterAndImport(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	// 1. Unregistered file in create-only folder (evidence/) -> Register gets replaces=false -> 201.
	evFile := "evidence/" + noOverwriteWord("copied-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, evFile, []byte("%PDF-copied"), "application/pdf", "")
	e.rec.drain()
	code, out := e.doRegister(e.user, evFile)
	if code != http.StatusCreated || out["registered"] != true {
		t.Fatalf("register unregistered evidence file: got %d %v, want 201 registered=true", code, out)
	}
	calls := e.rec.drain()
	if len(calls) != 1 || !calls[0].HasReplaces || calls[0].Replaces != false {
		t.Errorf("register unregistered call = %+v, want replaces=false", calls)
	}

	// 2. Once registered, registering again passes replaces=true -> create-only rule denies (403).
	code, out = e.doRegister(e.user, evFile)
	if code != http.StatusForbidden {
		t.Fatalf("re-register already-registered evidence file: got %d %v, want 403", code, out)
	}
	calls = e.rec.drain()
	if len(calls) != 1 || !calls[0].HasReplaces || calls[0].Replaces != true {
		t.Errorf("re-register call = %+v, want replaces=true", calls)
	}

	// 3. Unregistered file in update-only folder (patches/) -> Register gets replaces=false -> 403.
	patchUnreg := "patches/" + noOverwriteWord("unreg-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, patchUnreg, []byte("%PDF-p"), "application/pdf", "")
	if code, out := e.doRegister(e.user, patchUnreg); code != http.StatusForbidden {
		t.Fatalf("register unregistered patches file: got %d %v, want 403", code, out)
	}
	if o, _ := e.s3.getRaw(e.physical, e.bucket, patchUnreg); o.gen != "" {
		t.Errorf("denied register marked generation %q", o.gen)
	}

	// 4. Already-registered file in update-only folder (patches/) -> Register gets replaces=true -> 200.
	patchReg := "patches/" + noOverwriteWord("reg-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, patchReg, []byte("%PDF-pr"), "application/pdf", "gen-existing")
	if code, out := e.doRegister(e.user, patchReg); code != http.StatusOK {
		t.Fatalf("register already-registered patches file: got %d %v, want 200", code, out)
	}

	// 5. Missing file: evidence/ (allows replaces=false) returns 404; patches/ (denies replaces=false) returns 403.
	if code, out := e.doRegister(e.user, "evidence/"+noOverwriteWord("missing-")+".pdf"); code != http.StatusNotFound {
		t.Errorf("register missing evidence file: got %d %v, want 404", code, out)
	}
	if code, out := e.doRegister(e.user, "patches/"+noOverwriteWord("missing-")+".pdf"); code != http.StatusForbidden {
		t.Errorf("register missing patches file: got %d %v, want 403", code, out)
	}

	// 6. API.Import over evidence/ registers unregistered files with replaces=false and skips known ones.
	imp1 := "evidence/" + noOverwriteWord("imp1-") + ".pdf"
	imp2 := "evidence/" + noOverwriteWord("imp2-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, imp1, []byte("a"), "application/pdf", "")
	e.s3.setRaw(e.physical, e.bucket, imp2, []byte("b"), "application/pdf", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	op := caller.Principal{AuthType: event.AuthOperator, ID: "flyerbase-cli"}
	rep, err := e.api.Import(ctx, op, e.bucket, "evidence/", ImportOptions{})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if rep.Registered != 2 || rep.Known != 1 || rep.Failed != 0 {
		t.Errorf("Import report = %+v, want registered=2 known=1 failed=0", rep)
	}
}

// TestNoOverwriteStoreErrorAndOldSchema checks that:
//  1. When the store cannot say whether a file exists, upload and copy fail and
//     the rules engine is not asked for writeObject.
//  2. A ruleset whose schema does not declare replaces decides as before,
//     including when two or more uploads of one new name arrive at once.
func TestNoOverwriteStoreErrorAndOldSchema(t *testing.T) {
	// 1. Store Head/Stat fails -> upload fails (500) and rules are NEVER asked.
	e := newNoOverwriteEnv(t, nil)
	badName := "evidence/" + noOverwriteWord("err-") + ".pdf"
	e.s3.mu.Lock()
	e.s3.failHeadFor = func(p string) bool { return strings.HasSuffix(p, "/"+badName) }
	e.s3.mu.Unlock()
	mutated := false
	e.s3.mu.Lock()
	e.s3.onMutate = func(string, string) { mutated = true }
	e.s3.mu.Unlock()
	beforeEvs := len(e.events())
	e.rec.drain()

	code, out := e.doPut(e.user, badName, "application/pdf", []byte("payload"))
	if code != http.StatusInternalServerError {
		t.Fatalf("upload when store Head fails: got %d %v, want 500", code, out)
	}
	if calls := e.rec.drain(); len(calls) != 0 {
		t.Errorf("rules were asked when store could not check existence: %+v", calls)
	}
	if mutated {
		t.Errorf("store was mutated after Head failure")
	}
	if len(e.events()) != beforeEvs {
		t.Errorf("event emitted after Head failure")
	}

	// Copy when store Head fails on destination (source succeeds) -> 500 and writeObject is NOT asked.
	e.s3.mu.Lock()
	e.s3.onMutate = nil
	e.s3.mu.Unlock()
	src := "staging/" + noOverwriteWord("src-") + ".pdf"
	if code, out := e.doPut(e.user, src, "application/pdf", []byte("src")); code != http.StatusCreated {
		t.Fatalf("seed src: %d %v", code, out)
	}
	badDst := "evidence/" + noOverwriteWord("baddst-") + ".pdf"
	e.s3.mu.Lock()
	e.s3.failHeadFor = func(p string) bool { return strings.HasSuffix(p, "/"+badDst) }
	e.s3.onMutate = func(string, string) { mutated = true }
	e.s3.mu.Unlock()
	e.rec.drain()

	code, out = e.doCopy(e.user, src, badDst, true)
	if code != http.StatusInternalServerError {
		t.Fatalf("copy when destination Head fails: got %d %v, want 500", code, out)
	}
	for _, c := range e.rec.drain() {
		if c.Action == "writeObject" {
			t.Errorf("writeObject rule was asked despite destination Head failure: %+v", c)
		}
	}
	if mutated {
		t.Errorf("store was mutated despite destination Head failure")
	}

	// 2. Old Cedar schema WITHOUT `replaces` decides as before, including concurrent uploads of one new name.
	oldRS, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatalf("load old ruleset: %v", err)
	}
	oldEnv := newNoOverwriteEnv(t, oldRS)

	// Single create + overwrite + denied caller under old schema.
	f1 := "users/" + oldEnv.user + "/" + noOverwriteWord("old-") + ".png"
	if code, out := oldEnv.doPut(oldEnv.user, f1, "image/png", []byte("v1")); code != http.StatusCreated {
		t.Fatalf("old schema create: got %d %v, want 201", code, out)
	}
	if code, out := oldEnv.doPut(oldEnv.user, f1, "image/png", []byte("v2")); code != http.StatusCreated {
		t.Fatalf("old schema overwrite: got %d %v, want 201", code, out)
	}
	if code, out := oldEnv.doPut("", f1, "image/png", []byte("guest")); code != http.StatusForbidden {
		t.Fatalf("old schema guest denied: got %d %v, want 403", code, out)
	}

	// Two and then ten concurrent uploads of one new name under the old schema: ALL succeed with 201 and full body!
	for _, workers := range []int{2, 10} {
		raceOld := "users/" + oldEnv.user + "/" + noOverwriteWord(fmt.Sprintf("oldrace%d-", workers)) + ".png"
		payloads := make([][]byte, workers)
		codes := make([]int, workers)
		sizes := make([]float64, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			payloads[i] = bytes.Repeat([]byte{byte('A' + i)}, 2048+i*13)
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				c, resp := oldEnv.doPut(oldEnv.user, raceOld, "image/png", payloads[idx])
				codes[idx] = c
				sizes[idx], _ = resp["size"].(float64)
			}(i)
		}
		close(start)
		wg.Wait()
		for i := range workers {
			if codes[i] != http.StatusCreated {
				t.Errorf("old schema %d-way concurrent upload %d: got %d, want 201", workers, i, codes[i])
			}
			if int(sizes[i]) != len(payloads[i]) {
				t.Errorf("old schema %d-way concurrent upload %d: size=%v, want %d", workers, i, sizes[i], len(payloads[i]))
			}
		}
		o, ok := oldEnv.s3.getRaw(oldEnv.physical, oldEnv.bucket, raceOld)
		full := false
		for _, p := range payloads {
			if ok && bytes.Equal(o.data, p) {
				full = true
				break
			}
		}
		if !full {
			t.Errorf("old schema %d-way concurrent upload left truncated/unexpected bytes len=%d", workers, len(o.data))
		}
	}
}

// TestNoOverwriteReadListDeleteUnchanged checks that downloads (readObject),
// listings (readObject), and deletes (deleteObject) never receive context.replaces.
func TestNoOverwriteReadListDeleteUnchanged(t *testing.T) {
	// The default test policies explicitly FORBID readObject and deleteObject if `context has replaces`.
	e := newNoOverwriteEnv(t, nil)

	name := "evidence/" + noOverwriteWord("item-") + ".pdf"
	data := []byte("%PDF-read-list-del-" + noOverwriteWord("x"))
	if code, out := e.doPut(e.user, name, "application/pdf", data); code != http.StatusCreated {
		t.Fatalf("seed upload: got %d %v, want 201", code, out)
	}
	// Positive contrast (fails on base): overwrite in evidence/ gets 403.
	if code, out := e.doPut(e.user, name, "application/pdf", []byte("overwrite")); code != http.StatusForbidden {
		t.Fatalf("overwrite contrast: got %d %v, want 403", code, out)
	}
	e.rec.drain()

	// 1. Download existing (redirect, ?alt=url, ?download=1) and missing (404).
	if code := e.doReq(http.MethodGet, e.user, e.objURL(name)); code != http.StatusTemporaryRedirect {
		t.Errorf("GET download: got %d, want 307", code)
	}
	if code := e.doReq(http.MethodGet, e.user, e.objURL(name)+"?alt=url"); code != http.StatusOK {
		t.Errorf("GET ?alt=url: got %d, want 200", code)
	}
	if code := e.doReq(http.MethodGet, e.user, e.objURL(name)+"?download=1"); code != http.StatusTemporaryRedirect {
		t.Errorf("GET ?download=1: got %d, want 307", code)
	}
	if code := e.doReq(http.MethodGet, e.user, e.objURL("evidence/missing-"+noOverwriteWord("m")+".pdf")); code != http.StatusNotFound {
		t.Errorf("GET missing: got %d, want 404", code)
	}

	// 2. Listing folder.
	listURL := e.srv.URL + "/v1/buckets/" + url.PathEscape(e.bucket) + "/objects?folder=evidence"
	if code := e.doReq(http.MethodGet, e.user, listURL); code != http.StatusOK {
		t.Errorf("GET list: got %d, want 200", code)
	}

	// 3. Delete existing (200) and missing (404).
	if code := e.doReq(http.MethodDelete, e.user, e.objURL(name)); code != http.StatusOK {
		t.Errorf("DELETE existing: got %d, want 200", code)
	}
	if code := e.doReq(http.MethodDelete, e.user, e.objURL(name)); code != http.StatusNotFound {
		t.Errorf("DELETE missing: got %d, want 404", code)
	}

	calls := e.rec.drain()
	sawRead, sawDelete := 0, 0
	for _, c := range calls {
		switch c.Action {
		case "readObject":
			sawRead++
		case "deleteObject":
			sawDelete++
		}
		if (c.Action == "readObject" || c.Action == "deleteObject") && c.HasReplaces {
			t.Errorf("%s on %s unexpectedly received context.replaces=%v", c.Action, c.ResourceID, c.Replaces)
		}
	}
	if sawRead == 0 || sawDelete == 0 {
		t.Errorf("expected readObject and deleteObject calls, got read=%d delete=%d", sawRead, sawDelete)
	}
}

// TestNoOverwriteDocs checks that docs/storage.md documents context.replaces
// and shows how Firebase's create, update, and write are written with it.
func TestNoOverwriteDocs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "storage.md"))
	if err != nil {
		t.Fatalf("read docs/storage.md: %v", err)
	}
	doc := string(raw)
	low := strings.ToLower(doc)
	for _, want := range []string{"replaces", "!context.replaces", "context.replaces", "create", "update", "write"} {
		if !strings.Contains(low, strings.ToLower(want)) {
			t.Errorf("docs/storage.md does not mention %q", want)
		}
	}
}

// TestNoOverwriteDemo shows a create-only Cedar rule allowing a new upload and
// refusing an overwrite and rename over an existing file, while allowing
// registration of an unregistered file copied into the store.
func TestNoOverwriteDemo(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}

	say(`rule: permit (principal, action == Action::"writeObject", resource in Folder::"evidence") when { context has replaces && !context.replaces };`)

	c1, _ := e.doPut(e.user, "evidence/contract.pdf", "application/pdf", []byte("signed-v1"))
	say("PUT evidence/contract.pdf (new)       -> %d", c1)

	c2, _ := e.doPut(e.user, "evidence/contract.pdf", "application/pdf", []byte("tampered-v2"))
	o, _ := e.s3.getRaw(e.physical, e.bucket, "evidence/contract.pdf")
	say("PUT evidence/contract.pdf (overwrite) -> %d (stored=%s)", c2, string(o.data))

	_, _ = e.doPut(e.user, "staging/draft.pdf", "application/pdf", []byte("draft"))
	c3, _ := e.doCopy(e.user, "staging/draft.pdf", "evidence/contract.pdf", true)
	_, draftKept := e.s3.getRaw(e.physical, e.bucket, "staging/draft.pdf")
	say("MOVE staging/draft.pdf -> evidence/contract.pdf -> %d (draft kept=%v)", c3, draftKept)

	e.s3.setRaw(e.physical, e.bucket, "evidence/scanned.pdf", []byte("scan"), "application/pdf", "")
	c4, regOut := e.doRegister(e.user, "evidence/scanned.pdf")
	say("POST evidence/scanned.pdf (register)  -> %d (registered=%v)", c4, regOut["registered"])

	if c1 != http.StatusCreated {
		t.Fatalf("new upload: got %d, want 201", c1)
	}
	if c2 != http.StatusForbidden || string(o.data) != "signed-v1" {
		t.Fatalf("overwrite: got %d stored=%q, want 403 signed-v1", c2, string(o.data))
	}
	if c3 != http.StatusForbidden || !draftKept {
		t.Fatalf("rename over existing: got %d draftKept=%v, want 403 true", c3, draftKept)
	}
	if c4 != http.StatusCreated || regOut["registered"] != true {
		t.Fatalf("register unregistered: got %d %v, want 201 registered=true", c4, regOut)
	}
}

// TestNoOverwriteBigUploadRaces checks concurrent uploads just under and just
// above the 16 MB client retry buffer under both create-only and allow-both rules.
func TestNoOverwriteBigUploadRaces(t *testing.T) {
	allowBothPolicies := `
@id("allow-both-with-replaces")
permit (principal is User, action == Action::"writeObject", resource in Folder::"both")
when { context has replaces };
`
	eCreate := newNoOverwriteEnv(t, nil)
	eCreate.api.MaxSize = 32 << 20
	eBoth := newNoOverwriteEnv(t, newNoOverwriteRuleset(t, noOverwriteSchema, allowBothPolicies))
	eBoth.api.MaxSize = 32 << 20

	sizes := []struct {
		label string
		n     int
	}{
		{"under-16MB", (16 << 20) - 4096},
		{"over-16MB", (16 << 20) + 4096},
	}

	for _, sz := range sizes {
		// Create-only folder (evidence/): 2 concurrent big uploads -> 1 x 201 + 1 event, 1 x 403.
		name := "evidence/" + noOverwriteWord("big-") + ".bin"
		p0 := bytes.Repeat([]byte{'A'}, sz.n)
		p1 := bytes.Repeat([]byte{'B'}, sz.n)
		p0[0], p0[sz.n-1] = '0', '0'
		p1[0], p1[sz.n-1] = '1', '1'
		payloads := [][]byte{p0, p1}

		bar := newNoOverwriteBarrier(2)
		eCreate.s3.mu.Lock()
		eCreate.s3.onHead = func(path string) {
			if strings.HasSuffix(path, "/"+name) {
				bar.wait(200 * time.Millisecond)
			}
		}
		eCreate.s3.mu.Unlock()
		beforeEvs := len(eCreate.events())
		eCreate.rec.drain()

		codes := make([]int, 2)
		ids := make([]string, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				c, out := eCreate.doPut(eCreate.user, name, "application/octet-stream", payloads[idx])
				codes[idx] = c
				ids[idx], _ = out["eventId"].(string)
			}(i)
		}
		close(start)
		wg.Wait()
		eCreate.s3.mu.Lock()
		eCreate.s3.onHead = nil
		eCreate.s3.mu.Unlock()

		wins, denied, winIdx := 0, 0, -1
		for i, c := range codes {
			switch c {
			case http.StatusCreated:
				wins++
				winIdx = i
			case http.StatusForbidden:
				denied++
			default:
				t.Errorf("%s create-only upload %d: got %d, want 201 or 403", sz.label, i, c)
			}
		}
		if wins != 1 || denied != 1 {
			t.Fatalf("%s create-only race: got %d x 201 and %d x 403, want 1 and 1", sz.label, wins, denied)
		}
		if o, ok := eCreate.s3.getRaw(eCreate.physical, eCreate.bucket, name); !ok || !bytes.Equal(o.data, payloads[winIdx]) {
			t.Errorf("%s create-only race: stored bytes do not match single winner (len=%d want=%d)", sz.label, len(o.data), sz.n)
		}
		evs := eCreate.events()
		if len(evs) != beforeEvs+1 {
			t.Errorf("%s create-only race: added %d events, want 1", sz.label, len(evs)-beforeEvs)
		} else if evs[len(evs)-1].ID != ids[winIdx] {
			t.Errorf("%s create-only race: event id %q != winner %q", sz.label, evs[len(evs)-1].ID, ids[winIdx])
		}
		trueDenied := 0
		for _, c := range eCreate.rec.drain() {
			if c.Action == "writeObject" && c.HasReplaces && c.Replaces == true && !c.Allow {
				trueDenied++
			}
		}
		if trueDenied < 1 {
			t.Errorf("%s create-only race: expected denied writeObject with replaces=true, got %d", sz.label, trueDenied)
		}

		// Allow-both folder (both/): 2 concurrent big uploads -> both 201 with full body, loser re-decided with replaces=true.
		bothName := "both/" + noOverwriteWord("big-") + ".bin"
		bar2 := newNoOverwriteBarrier(2)
		eBoth.s3.mu.Lock()
		eBoth.s3.onHead = func(path string) {
			if strings.HasSuffix(path, "/"+bothName) {
				bar2.wait(200 * time.Millisecond)
			}
		}
		eBoth.s3.mu.Unlock()
		eBoth.rec.drain()

		bCodes := make([]int, 2)
		bSizes := make([]float64, 2)
		start2 := make(chan struct{})
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start2
				c, out := eBoth.doPut(eBoth.user, bothName, "application/octet-stream", payloads[idx])
				bCodes[idx] = c
				bSizes[idx], _ = out["size"].(float64)
			}(i)
		}
		close(start2)
		wg.Wait()
		eBoth.s3.mu.Lock()
		eBoth.s3.onHead = nil
		eBoth.s3.mu.Unlock()

		for i := range 2 {
			if bCodes[i] != http.StatusCreated {
				t.Errorf("%s allow-both upload %d: got %d, want 201", sz.label, i, bCodes[i])
			}
			if int(bSizes[i]) != sz.n {
				t.Errorf("%s allow-both upload %d: size=%v, want %d", sz.label, i, bSizes[i], sz.n)
			}
		}
		if o, ok := eBoth.s3.getRaw(eBoth.physical, eBoth.bucket, bothName); !ok || (!bytes.Equal(o.data, p0) && !bytes.Equal(o.data, p1)) {
			t.Errorf("%s allow-both race: stored bytes (len=%d) do not match either full payload", sz.label, len(o.data))
		}
		trueAllowed := 0
		for _, c := range eBoth.rec.drain() {
			if c.Action == "writeObject" && c.HasReplaces && c.Replaces == true && c.Allow {
				trueAllowed++
			}
		}
		if trueAllowed < 1 {
			t.Errorf("%s allow-both race: expected at least 1 allowed writeObject with replaces=true, got %d", sz.label, trueAllowed)
		}
	}
}

// TestNoOverwriteCopyAndUploadRaces checks that concurrent plain copies (without
// move=true) and a plain copy racing an upload to one new name allow at most one
// decision with replaces=false and decide the others with replaces=true.
func TestNoOverwriteCopyAndUploadRaces(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	// Subcase A: 6 concurrent plain copies (move=false) to one free name in evidence/.
	const nCopy = 6
	srcs := make([]string, nCopy)
	bodies := make([][]byte, nCopy)
	for i := range nCopy {
		srcs[i] = "staging/" + noOverwriteWord(fmt.Sprintf("cp%d-", i)) + ".pdf"
		bodies[i] = []byte(fmt.Sprintf("plain-copy-body-%02d-%s", i, noOverwriteWord("b")))
		if code, out := e.doPut(e.user, srcs[i], "application/pdf", bodies[i]); code != http.StatusCreated {
			t.Fatalf("seed %s: %d %v", srcs[i], code, out)
		}
	}
	copyDst := "evidence/" + noOverwriteWord("cprace-") + ".pdf"
	bar := newNoOverwriteBarrier(nCopy)
	e.s3.mu.Lock()
	e.s3.onHead = func(path string) {
		if strings.HasSuffix(path, "/"+copyDst) {
			bar.wait(200 * time.Millisecond)
		}
	}
	e.s3.mu.Unlock()
	beforeEvs := len(e.events())
	e.rec.drain()

	codes := make([]int, nCopy)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range nCopy {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			codes[idx], _ = e.doCopy(e.user, srcs[idx], copyDst, false)
		}(i)
	}
	close(start)
	wg.Wait()
	e.s3.mu.Lock()
	e.s3.onHead = nil
	e.s3.mu.Unlock()

	wins, denied, winIdx := 0, 0, -1
	for i, c := range codes {
		switch c {
		case http.StatusCreated:
			wins++
			winIdx = i
		case http.StatusForbidden:
			denied++
		default:
			t.Errorf("concurrent plain copy %d: got %d, want 201 or 403", i, c)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, srcs[i]); !ok || !bytes.Equal(o.data, bodies[i]) {
			t.Errorf("plain copy source %s was changed or deleted", srcs[i])
		}
	}
	if wins != 1 || denied != nCopy-1 {
		t.Fatalf("concurrent plain copies: got %d x 201 and %d x 403, want 1 and %d", wins, denied, nCopy-1)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, copyDst); !ok || !bytes.Equal(o.data, bodies[winIdx]) {
		t.Errorf("concurrent plain copies: destination bytes do not match single winner")
	}
	if gotEvs := len(e.events()) - beforeEvs; gotEvs != 1 {
		t.Errorf("concurrent plain copies: added %d events, want 1", gotEvs)
	}

	// Subcase B: Plain copy racing an upload to one new name in evidence/ (3 rounds).
	for round := range 3 {
		src := "staging/" + noOverwriteWord(fmt.Sprintf("mix%d-", round)) + ".pdf"
		copyBody := []byte(fmt.Sprintf("from-copy-%d-%s", round, noOverwriteWord("c")))
		putBody := []byte(fmt.Sprintf("from-put-%d-%s", round, noOverwriteWord("p")))
		if code, out := e.doPut(e.user, src, "application/pdf", copyBody); code != http.StatusCreated {
			t.Fatalf("seed %s: %d %v", src, code, out)
		}
		mixDst := "evidence/" + noOverwriteWord(fmt.Sprintf("mixdst%d-", round)) + ".pdf"
		barMix := newNoOverwriteBarrier(2)
		e.s3.mu.Lock()
		e.s3.onHead = func(path string) {
			if strings.HasSuffix(path, "/"+mixDst) {
				barMix.wait(200 * time.Millisecond)
			}
		}
		e.s3.mu.Unlock()
		beforeMixEvs := len(e.events())

		var putCode, copyCode int
		startMix := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startMix
			putCode, _ = e.doPut(e.user, mixDst, "application/pdf", putBody)
		}()
		go func() {
			defer wg.Done()
			<-startMix
			copyCode, _ = e.doCopy(e.user, src, mixDst, false)
		}()
		close(startMix)
		wg.Wait()
		e.s3.mu.Lock()
		e.s3.onHead = nil
		e.s3.mu.Unlock()

		var wantBody []byte
		switch {
		case putCode == http.StatusCreated && copyCode == http.StatusForbidden:
			wantBody = putBody
		case copyCode == http.StatusCreated && putCode == http.StatusForbidden:
			wantBody = copyBody
		default:
			t.Fatalf("round %d copy-vs-upload race: put=%d copy=%d, want one 201 and one 403", round, putCode, copyCode)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, mixDst); !ok || !bytes.Equal(o.data, wantBody) {
			t.Errorf("round %d copy-vs-upload race: stored bytes do not match single winner", round)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok || !bytes.Equal(o.data, copyBody) {
			t.Errorf("round %d copy-vs-upload race: source was mutated", round)
		}
		if gotEvs := len(e.events()) - beforeMixEvs; gotEvs != 1 {
			t.Errorf("round %d copy-vs-upload race: added %d events, want 1", round, gotEvs)
		}
	}

	// Subcase C: Allow-both folder — concurrent plain copies and copy-vs-upload all get 201.
	allowBothPolicies := `
@id("allow-both-with-replaces")
permit (principal is User, action == Action::"writeObject", resource in Folder::"both")
when { context has replaces };
@id("staging-write-and-read")
permit (principal is User, action in [Action::"readObject", Action::"writeObject"], resource in Folder::"staging");
`
	eBoth := newNoOverwriteEnv(t, newNoOverwriteRuleset(t, noOverwriteSchema, allowBothPolicies))
	bSrc := "staging/" + noOverwriteWord("bsrc-") + ".pdf"
	bCopyBody := []byte("allow-both-copy-" + noOverwriteWord("c"))
	bPutBody := []byte("allow-both-put-" + noOverwriteWord("p"))
	if code, out := eBoth.doPut(eBoth.user, bSrc, "application/pdf", bCopyBody); code != http.StatusCreated {
		t.Fatalf("seed bSrc: %d %v", code, out)
	}
	bDst := "both/" + noOverwriteWord("bmix-") + ".pdf"
	barBoth := newNoOverwriteBarrier(2)
	eBoth.s3.mu.Lock()
	eBoth.s3.onHead = func(path string) {
		if strings.HasSuffix(path, "/"+bDst) {
			barBoth.wait(200 * time.Millisecond)
		}
	}
	eBoth.s3.mu.Unlock()
	eBoth.rec.drain()

	var bPutCode, bCopyCode int
	startBoth := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startBoth
		bPutCode, _ = eBoth.doPut(eBoth.user, bDst, "application/pdf", bPutBody)
	}()
	go func() {
		defer wg.Done()
		<-startBoth
		bCopyCode, _ = eBoth.doCopy(eBoth.user, bSrc, bDst, false)
	}()
	close(startBoth)
	wg.Wait()
	eBoth.s3.mu.Lock()
	eBoth.s3.onHead = nil
	eBoth.s3.mu.Unlock()

	if bPutCode != http.StatusCreated || bCopyCode != http.StatusCreated {
		t.Errorf("allow-both copy-vs-upload: put=%d copy=%d, want 201 and 201", bPutCode, bCopyCode)
	}
	if o, ok := eBoth.s3.getRaw(eBoth.physical, eBoth.bucket, bDst); !ok || (!bytes.Equal(o.data, bPutBody) && !bytes.Equal(o.data, bCopyBody)) {
		t.Errorf("allow-both copy-vs-upload: stored bytes do not match either full body")
	}
}

// TestNoOverwriteLostAnswerRetry checks that when the store takes a new PUT or
// copy but drops its answer once with 503, the client's retry recognizes its
// own file and returns 201 with one event instead of mistaking it for another
// writer's overwrite.
func TestNoOverwriteLostAnswerRetry(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	// 1. Upload (PUT) to create-only folder evidence/ where first PUT stores then answers 503.
	putName := "evidence/" + noOverwriteWord("retry-put-") + ".pdf"
	putBody := []byte("%PDF-lost-answer-" + noOverwriteWord("p"))
	droppedPut := false
	e.s3.mu.Lock()
	e.s3.failAfterWrite = func(op, path string) bool {
		if op == "put" && strings.HasSuffix(path, "/"+putName) && !droppedPut {
			droppedPut = true
			return true
		}
		return false
	}
	e.s3.mu.Unlock()
	beforeEvs := len(e.events())

	code, out := e.doPut(e.user, putName, "application/pdf", putBody)
	if code != http.StatusCreated {
		t.Fatalf("PUT after one lost answer: got %d %v, want 201", code, out)
	}
	if !droppedPut {
		t.Fatalf("test hook did not fire for PUT")
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, putName); !ok || !bytes.Equal(o.data, putBody) {
		t.Errorf("stored bytes mismatch after PUT retry")
	}
	evs := e.events()
	if len(evs) != beforeEvs+1 {
		t.Errorf("events after PUT retry: added %d, want 1", len(evs)-beforeEvs)
	} else if id, _ := out["eventId"].(string); evs[len(evs)-1].ID != id {
		t.Errorf("event id %q != response eventId %q", evs[len(evs)-1].ID, id)
	}

	// 2. Plain copy (move=false) to evidence/ where first CopyObject stores then answers 503.
	src := "staging/" + noOverwriteWord("retry-src-") + ".pdf"
	srcBody := []byte("%PDF-copy-retry-" + noOverwriteWord("s"))
	if c, o := e.doPut(e.user, src, "application/pdf", srcBody); c != http.StatusCreated {
		t.Fatalf("seed src: %d %v", c, o)
	}
	copyDst := "evidence/" + noOverwriteWord("retry-copy-") + ".pdf"
	droppedCopy := false
	e.s3.mu.Lock()
	e.s3.failAfterWrite = func(op, path string) bool {
		if op == "copy" && strings.HasSuffix(path, "/"+copyDst) && !droppedCopy {
			droppedCopy = true
			return true
		}
		return false
	}
	e.s3.mu.Unlock()
	beforeEvs = len(e.events())

	code, out = e.doCopy(e.user, src, copyDst, false)
	if code != http.StatusCreated {
		t.Fatalf("copy after one lost answer: got %d %v, want 201", code, out)
	}
	if !droppedCopy {
		t.Fatalf("test hook did not fire for copy")
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, copyDst); !ok || !bytes.Equal(o.data, srcBody) {
		t.Errorf("copied bytes mismatch after retry")
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok {
		t.Errorf("source missing after plain copy retry")
	}
	if got := len(e.events()) - beforeEvs; got != 1 {
		t.Errorf("events after copy retry: added %d, want 1", got)
	}

	// 3. Rename (move=true) to evidence/ where first CopyObject stores then answers 503.
	moveDst := "evidence/" + noOverwriteWord("retry-move-") + ".pdf"
	droppedMove := false
	e.s3.mu.Lock()
	e.s3.failAfterWrite = func(op, path string) bool {
		if op == "copy" && strings.HasSuffix(path, "/"+moveDst) && !droppedMove {
			droppedMove = true
			return true
		}
		return false
	}
	e.s3.mu.Unlock()
	beforeEvs = len(e.events())

	code, out = e.doCopy(e.user, src, moveDst, true)
	if code != http.StatusCreated {
		t.Fatalf("rename after one lost answer: got %d %v, want 201", code, out)
	}
	if !droppedMove {
		t.Fatalf("test hook did not fire for rename")
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, moveDst); !ok || !bytes.Equal(o.data, srcBody) {
		t.Errorf("renamed bytes mismatch after retry")
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src); ok {
		t.Errorf("source still exists after rename retry")
	}
	added := e.events()[beforeEvs:]
	finCount := 0
	for _, ev := range added {
		if ev.Type == event.ObjectFinalized {
			finCount++
		}
	}
	if finCount != 1 {
		t.Errorf("finalized events after rename retry: got %d, want 1", finCount)
	}
}

// TestNoOverwriteStoreRefusedAndMissingSource checks that:
//  1. A 403 from the store on existence lookup fails the write without asking
//     writeObject rules (never treating 403 as a free name).
//  2. Copying or renaming a missing source asks writeObject with the real
//     context.replaces of the destination, refusing with 403 instead of 404
//     when the caller may not replace (or create) the destination.
func TestNoOverwriteStoreRefusedAndMissingSource(t *testing.T) {
	e := newNoOverwriteEnv(t, nil)

	// 1. Store answers 403 to HEAD -> upload, copy, and register fail (500) without asking writeObject.
	forbidPut := "evidence/" + noOverwriteWord("head403-") + ".pdf"
	mutated := false
	e.s3.mu.Lock()
	e.s3.headStatusFor = func(path string) int {
		if strings.HasSuffix(path, "/"+forbidPut) {
			return http.StatusForbidden
		}
		return 0
	}
	e.s3.onMutate = func(string, string) { mutated = true }
	e.s3.mu.Unlock()
	beforeEvs := len(e.events())
	e.rec.drain()

	if code, out := e.doPut(e.user, forbidPut, "application/pdf", []byte("x")); code != http.StatusInternalServerError {
		t.Fatalf("PUT when store HEAD returns 403: got %d %v, want 500", code, out)
	}
	if calls := e.rec.drain(); len(calls) != 0 {
		t.Errorf("writeObject rules asked despite 403 HEAD on upload: %+v", calls)
	}
	if mutated || len(e.events()) != beforeEvs {
		t.Errorf("store or events changed despite 403 HEAD on upload")
	}

	// Register when HEAD returns 403 -> 500 without asking writeObject.
	if code, out := e.doRegister(e.user, forbidPut); code != http.StatusInternalServerError {
		t.Fatalf("register when store HEAD returns 403: got %d %v, want 500", code, out)
	}
	if calls := e.rec.drain(); len(calls) != 0 {
		t.Errorf("writeObject rules asked despite 403 HEAD on register: %+v", calls)
	}

	// Copy & rename when destination HEAD returns 403 -> 500 without asking writeObject.
	e.s3.mu.Lock()
	e.s3.onMutate = nil
	e.s3.mu.Unlock()
	src := "staging/" + noOverwriteWord("oksrc-") + ".pdf"
	if code, out := e.doPut(e.user, src, "application/pdf", []byte("ok")); code != http.StatusCreated {
		t.Fatalf("seed src: %d %v", code, out)
	}
	for _, move := range []bool{false, true} {
		mutated = false
		e.s3.mu.Lock()
		e.s3.onMutate = func(string, string) { mutated = true }
		e.s3.mu.Unlock()
		e.rec.drain()
		if code, out := e.doCopy(e.user, src, forbidPut, move); code != http.StatusInternalServerError {
			t.Fatalf("copy(move=%v) when dst HEAD returns 403: got %d %v, want 500", move, code, out)
		}
		for _, c := range e.rec.drain() {
			if c.Action == "writeObject" {
				t.Errorf("writeObject asked despite 403 dst HEAD (move=%v): %+v", move, c)
			}
		}
		if mutated {
			t.Errorf("store mutated despite 403 dst HEAD (move=%v)", move)
		}
	}
	e.s3.mu.Lock()
	e.s3.onMutate = nil
	e.s3.mu.Unlock()

	// 2. Copy and rename from a missing source must check real replaces of the destination.
	existingEv := "evidence/" + noOverwriteWord("taken-") + ".pdf"
	if code, out := e.doPut(e.user, existingEv, "application/pdf", []byte("keep-me")); code != http.StatusCreated {
		t.Fatalf("seed existingEv: %d %v", code, out)
	}
	unregEv := "evidence/" + noOverwriteWord("unreg-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, unregEv, []byte("unreg"), "application/pdf", "")
	existingPatch := "patches/" + noOverwriteWord("taken-") + ".pdf"
	e.s3.setRaw(e.physical, e.bucket, existingPatch, []byte("patch"), "application/pdf", "gen-1")

	missingSrc := "staging/" + noOverwriteWord("absent-") + ".pdf"
	cases := []struct {
		label string
		dst   string
		want  int
	}{
		{"missing src over registered evidence (replaces=true -> 403)", existingEv, http.StatusForbidden},
		{"missing src over unregistered evidence (replaces=true -> 403)", unregEv, http.StatusForbidden},
		{"missing src to free evidence (replaces=false -> 404)", "evidence/" + noOverwriteWord("free-") + ".pdf", http.StatusNotFound},
		{"missing src to free patches (replaces=false -> 403)", "patches/" + noOverwriteWord("free-") + ".pdf", http.StatusForbidden},
		{"missing src over existing patches (replaces=true -> 404)", existingPatch, http.StatusNotFound},
		{"missing src with 403 dst HEAD (-> 500)", forbidPut, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		for _, move := range []bool{false, true} {
			e.rec.drain()
			code, out := e.doCopy(e.user, missingSrc, tc.dst, move)
			if code != tc.want {
				t.Errorf("%s (move=%v): got %d %v, want %d", tc.label, move, code, out, tc.want)
			}
			if tc.want == http.StatusInternalServerError {
				for _, c := range e.rec.drain() {
					if c.Action == "writeObject" {
						t.Errorf("%s (move=%v): writeObject asked despite 403 dst HEAD: %+v", tc.label, move, c)
					}
				}
			}
		}
	}
}
