package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETag in test store
	"encoding/json"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type nameFreeObj struct {
	data  []byte
	ctype string
	gen   string
	mod   time.Time
}

type nameFreeS3 struct {
	mu                sync.Mutex
	objs              map[string]nameFreeObj
	ignoreIfNone      bool
	failHead          bool
	dropPutOnce       int32 // 1 = store then 503, 2 = store then close conn, 3 = 503 without storing then inject other
	dropCopyOnce      int32 // 1 = copy then 503, 2 = 503 without copying then inject other
	injectOther       nameFreeObj
	putIfNoneHeaders  []string
	copyIfNoneHeaders []string
	putCalls          int
	copyCalls         int
	onMutate          func(op, key string)
}

func newNameFreeS3() *nameFreeS3 {
	return &nameFreeS3{objs: map[string]nameFreeObj{}}
}

func (s *nameFreeS3) setRaw(physical, bucket, name string, data []byte, ctype, gen string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs["/"+physical+"/"+bucket+"/"+name] = nameFreeObj{
		data:  append([]byte(nil), data...),
		ctype: ctype,
		gen:   gen,
		mod:   time.Now().UTC(),
	}
}

func (s *nameFreeS3) getRaw(physical, bucket, name string) (nameFreeObj, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs["/"+physical+"/"+bucket+"/"+name]
	return o, ok
}

func (s *nameFreeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Path
	switch r.Method {
	case http.MethodHead:
		s.mu.Lock()
		failHead := s.failHead
		o, ok := s.objs[k]
		s.mu.Unlock()
		if failHead {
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

func (s *nameFreeS3) servePut(w http.ResponseWriter, r *http.Request, k string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	inm := r.Header.Get("If-None-Match")
	ctype := r.Header.Get("Content-Type")
	gen := r.Header.Get("X-Amz-Meta-Fb-Generation")

	s.mu.Lock()
	s.putCalls++
	s.putIfNoneHeaders = append(s.putIfNoneHeaders, inm)
	cb := s.onMutate
	dropMode := atomic.SwapInt32(&s.dropPutOnce, 0)
	if dropMode == 3 {
		// Simulate attempt 1 failing before storing, while another writer wins before retry.
		s.objs[k] = s.injectOther
		s.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>lost before store</Message></Error>`)
		return
	}
	if !s.ignoreIfNone && inm == "*" {
		if _, exists := s.objs[k]; exists {
			s.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>At least one of the pre-conditions you specified did not hold</Message></Error>`)
			return
		}
	}
	s.objs[k] = nameFreeObj{data: body, ctype: ctype, gen: gen, mod: time.Now().UTC()}
	s.mu.Unlock()
	if cb != nil {
		cb("put", k)
	}

	switch dropMode {
	case 1:
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>answer lost after store</Message></Error>`)
		return
	case 2:
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, herr := hj.Hijack()
			if herr == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body))) //nolint:gosec // S3 ETag
	w.WriteHeader(http.StatusOK)
}

func (s *nameFreeS3) serveCopy(w http.ResponseWriter, r *http.Request, k, copySrc string) {
	inm := r.Header.Get("If-None-Match")
	srcPath, err := url.PathUnescape(copySrc)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	srcKey := "/" + strings.TrimPrefix(srcPath, "/")

	s.mu.Lock()
	s.copyCalls++
	s.copyIfNoneHeaders = append(s.copyIfNoneHeaders, inm)
	cb := s.onMutate
	dropMode := atomic.SwapInt32(&s.dropCopyOnce, 0)
	if dropMode == 2 {
		s.objs[k] = s.injectOther
		s.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>lost before copy</Message></Error>`)
		return
	}
	src, found := s.objs[srcKey]
	if !found {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
		return
	}
	if !s.ignoreIfNone && inm == "*" {
		if _, exists := s.objs[k]; exists {
			s.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>At least one of the pre-conditions you specified did not hold</Message></Error>`)
			return
		}
	}
	dst := nameFreeObj{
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
	s.mu.Unlock()
	if cb != nil {
		cb("copy", k)
	}

	if dropMode == 1 {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Error><Code>ServiceUnavailable</Code><Message>answer lost after copy</Message></Error>`)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>"%x"</ETag></CopyObjectResult>`, md5.Sum(dst.data)) //nolint:gosec // S3 ETag
}

type nameFreeEnv struct {
	t        *testing.T
	s3       *nameFreeS3
	s3Srv    *httptest.Server
	api      *API
	srv      *httptest.Server
	physical string
	bucket   string
	user     string
}

func nameFreeWord(prefix string) string {
	return prefix + strconv.FormatUint(10000+rand.Uint64N(900000), 10)
}

func newNameFreeEnv(t *testing.T, az Authorizer) *nameFreeEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	s3fake := newNameFreeS3()
	s3Srv := httptest.NewServer(s3fake)
	t.Cleanup(s3Srv.Close)

	physical := nameFreeWord("phys-")
	bucket := nameFreeWord("bkt-")
	user := nameFreeWord("u")
	if az == nil {
		rs, err := rules.LoadDir("../rules/testdata/ruleset")
		if err != nil {
			t.Fatal(err)
		}
		rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
		t.Cleanup(rsrv.Close)
		az = &rules.Client{BaseURL: rsrv.URL}
	}
	blobs := NewS3(S3Config{
		Endpoint:  s3Srv.URL,
		Bucket:    physical,
		AccessKey: "test",
		SecretKey: "test",
	})
	api := &API{
		Blobs:   blobs,
		Rules:   az,
		JS:      js,
		Project: "demo",
		Env:     "dev",
		Auth:    caller.Authenticator{TrustPayloadHeader: true},
		Source:  "//flyerbase/projects/demo/envs/dev/storage",
		MaxSize: 8 << 20,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := api.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &nameFreeEnv{
		t: t, s3: s3fake, s3Srv: s3Srv, api: api, srv: srv,
		physical: physical, bucket: bucket, user: user,
	}
}

func (e *nameFreeEnv) objURL(name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return e.srv.URL + "/v1/buckets/" + url.PathEscape(e.bucket) + "/objects/" + strings.Join(segs, "/")
}

func (e *nameFreeEnv) doPut(who, name, ctype string, body []byte, ifNoneMatch ...string) (int, map[string]any) {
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
	for _, h := range ifNoneMatch {
		req.Header.Add("If-None-Match", h)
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

func (e *nameFreeEnv) doCopy(who, src, dst string, move bool, ifNoneMatch ...string) (int, map[string]any) {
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
	for _, h := range ifNoneMatch {
		req.Header.Add("If-None-Match", h)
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

func (e *nameFreeEnv) events() []event.Event {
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

type nameFreeAllowAll struct {
	mu      sync.Mutex
	actions []string
	deny    map[string]bool
}

func (a *nameFreeAllowAll) Evaluate(_ context.Context, r rules.Request) (rules.Decision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actions = append(a.actions, r.Action)
	if a.deny != nil && a.deny[r.Action] {
		return rules.Decision{Allow: false, Revision: "r1"}, nil
	}
	return rules.Decision{Allow: true, Revision: "r1"}, nil
}

// TestNameFreeUploadAndConcurrency checks single uploads, unregistered files,
// zero-byte files, odd names, and 20 concurrent uploads of one name with
// If-None-Match: *.
func TestNameFreeUploadAndConcurrency(t *testing.T) {
	e := newNameFreeEnv(t, nil)

	// 1. Upload with If-None-Match: * on a free name (including odd characters) succeeds with 201.
	name := "users/" + e.user + "/dir/report +1% " + nameFreeWord("f") + ".png"
	first := []byte("\x89PNG\r\n\x1a\nfirst-" + nameFreeWord("b"))
	code, out := e.doPut(e.user, name, "image/png", first, "*")
	if code != http.StatusCreated {
		t.Fatalf("first upload with If-None-Match: *: got %d %v, want 201", code, out)
	}
	e.s3.mu.Lock()
	gotHeaders := append([]string(nil), e.s3.putIfNoneHeaders...)
	e.s3.mu.Unlock()
	if len(gotHeaders) == 0 || gotHeaders[len(gotHeaders)-1] != "*" {
		t.Errorf("PutObject did not receive If-None-Match: *, got %q", gotHeaders)
	}
	origObj, ok := e.s3.getRaw(e.physical, e.bucket, name)
	if !ok || !bytes.Equal(origObj.data, first) {
		t.Fatalf("stored object after first upload = (%v, %q), want %q", ok, origObj.data, first)
	}
	if evs := e.events(); len(evs) != 1 {
		t.Fatalf("events after first upload = %d, want 1", len(evs))
	}

	// 2. Second upload of same name with If-None-Match: * gets 412 with message, leaves file and events unchanged.
	second := []byte("\x89PNG\r\n\x1a\nsecond-overwrite")
	code, out = e.doPut(e.user, name, "image/png", second, "*")
	if code != http.StatusPreconditionFailed {
		t.Fatalf("second upload with If-None-Match: *: got %d %v, want 412", code, out)
	}
	if msg, _ := out["error"].(string); strings.TrimSpace(msg) == "" {
		t.Errorf("412 response has empty error message: %v", out)
	}
	afterObj, _ := e.s3.getRaw(e.physical, e.bucket, name)
	if !bytes.Equal(afterObj.data, first) || afterObj.gen != origObj.gen {
		t.Errorf("stored file changed after 412: got %q gen=%q, want %q gen=%q", afterObj.data, afterObj.gen, first, origObj.gen)
	}
	if evs := e.events(); len(evs) != 1 {
		t.Errorf("events after 412 = %d, want still 1", len(evs))
	}

	// 3. Zero-byte upload boundary: free gets 201, taken gets 412.
	emptyName := "users/" + e.user + "/" + nameFreeWord("empty-") + ".png"
	if code, out := e.doPut(e.user, emptyName, "image/png", nil, "*"); code != http.StatusCreated {
		t.Fatalf("empty file upload: got %d %v, want 201", code, out)
	}
	if code, out := e.doPut(e.user, emptyName, "image/png", []byte("x"), "*"); code != http.StatusPreconditionFailed {
		t.Fatalf("upload over empty file: got %d %v, want 412", code, out)
	}

	// 4. Unregistered file copied directly into the store counts as taken (412).
	unregName := "users/" + e.user + "/" + nameFreeWord("unreg-") + ".png"
	unregData := []byte("copied-directly-" + nameFreeWord("u"))
	e.s3.setRaw(e.physical, e.bucket, unregName, unregData, "image/png", "")
	beforeEvents := len(e.events())
	code, out = e.doPut(e.user, unregName, "image/png", []byte("replacement"), "*")
	if code != http.StatusPreconditionFailed {
		t.Fatalf("upload over unregistered file: got %d %v, want 412", code, out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, unregName); !ok || !bytes.Equal(o.data, unregData) || o.gen != "" {
		t.Errorf("unregistered file changed after 412: %+v", o)
	}
	if len(e.events()) != beforeEvents {
		t.Errorf("event emitted on 412 over unregistered file")
	}

	// 5. Twenty concurrent uploads of one free name: exactly one 201, nineteen 412, one event.
	raceName := "users/" + e.user + "/" + nameFreeWord("race-") + ".png"
	beforeRace := len(e.events())
	const workers = 20
	start := make(chan struct{})
	type result struct {
		code int
		body []byte
		id   string
	}
	results := make([]result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("\x89PNG-worker-%02d-%s", idx, nameFreeWord("p")))
			<-start
			c, resp := e.doPut(e.user, raceName, "image/png", payload, "*")
			evID, _ := resp["eventId"].(string)
			results[idx] = result{code: c, body: payload, id: evID}
		}(i)
	}
	close(start)
	wg.Wait()

	created, preconditions := 0, 0
	var winner result
	for _, r := range results {
		switch r.code {
		case http.StatusCreated:
			created++
			winner = r
		case http.StatusPreconditionFailed:
			preconditions++
		default:
			t.Errorf("concurrent upload got unexpected status %d", r.code)
		}
	}
	if created != 1 || preconditions != workers-1 {
		t.Fatalf("concurrent uploads: got %d x 201 and %d x 412, want 1 x 201 and %d x 412", created, preconditions, workers-1)
	}
	stored, ok := e.s3.getRaw(e.physical, e.bucket, raceName)
	if !ok || !bytes.Equal(stored.data, winner.body) {
		t.Errorf("stored bytes %q do not match 201 winner %q", stored.data, winner.body)
	}
	evs := e.events()
	if len(evs) != beforeRace+1 {
		t.Fatalf("events added by 20 concurrent uploads = %d, want 1", len(evs)-beforeRace)
	}
	if evs[len(evs)-1].ID != winner.id {
		t.Errorf("finalized event id %q != winner event id %q", evs[len(evs)-1].ID, winner.id)
	}
}

// TestNameFreeCopyAndRename checks copying and renaming (?copyFrom=, &move=true)
// with If-None-Match: *, including unregistered destinations, preserving the old
// file on 412, and concurrent copies/renames to one name.
func TestNameFreeCopyAndRename(t *testing.T) {
	e := newNameFreeEnv(t, nil)

	src := "users/" + e.user + "/" + nameFreeWord("src-") + ".png"
	srcData := []byte("\x89PNG-source-" + nameFreeWord("s"))
	if code, out := e.doPut(e.user, src, "image/png", srcData); code != http.StatusCreated {
		t.Fatalf("seed src: %d %v", code, out)
	}

	// 1. Copy to free destination with If-None-Match: * succeeds and forwards header to CopyObject.
	dst := "users/" + e.user + "/" + nameFreeWord("dst-") + ".png"
	code, out := e.doCopy(e.user, src, dst, false, "*")
	if code != http.StatusCreated {
		t.Fatalf("copy to free dst with If-None-Match: *: got %d %v, want 201", code, out)
	}
	e.s3.mu.Lock()
	copyHeaders := append([]string(nil), e.s3.copyIfNoneHeaders...)
	e.s3.mu.Unlock()
	if len(copyHeaders) == 0 || copyHeaders[len(copyHeaders)-1] != "*" {
		t.Errorf("CopyObject did not receive If-None-Match: *, got %q", copyHeaders)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, dst); !ok || !bytes.Equal(o.data, srcData) {
		t.Fatalf("copied object mismatch: %v %q", ok, o.data)
	}

	// 2. Copy to already-taken destination with If-None-Match: * gets 412; src and dst stay untouched.
	otherSrc := "users/" + e.user + "/" + nameFreeWord("other-") + ".png"
	otherData := []byte("\x89PNG-other-" + nameFreeWord("o"))
	if code, out := e.doPut(e.user, otherSrc, "image/png", otherData); code != http.StatusCreated {
		t.Fatalf("seed otherSrc: %d %v", code, out)
	}
	beforeEvs := len(e.events())
	code, out = e.doCopy(e.user, otherSrc, dst, false, "*")
	if code != http.StatusPreconditionFailed {
		t.Fatalf("copy to taken dst: got %d %v, want 412", code, out)
	}
	if msg, _ := out["error"].(string); strings.TrimSpace(msg) == "" {
		t.Errorf("copy 412 has empty error message: %v", out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, dst); !ok || !bytes.Equal(o.data, srcData) {
		t.Errorf("taken dst changed after copy 412: %q", o.data)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, otherSrc); !ok || !bytes.Equal(o.data, otherData) {
		t.Errorf("src missing after copy 412")
	}
	if len(e.events()) != beforeEvs {
		t.Errorf("events changed after copy 412: got %d, want %d", len(e.events()), beforeEvs)
	}

	// 3. Rename (move=true) to taken destination (registered and unregistered) gets 412 and leaves old file intact!
	unregDst := "users/" + e.user + "/" + nameFreeWord("unregdst-") + ".png"
	unregData := []byte("raw-unreg-" + nameFreeWord("r"))
	e.s3.setRaw(e.physical, e.bucket, unregDst, unregData, "image/png", "")
	for _, tc := range []struct {
		label string
		dest  string
		want  []byte
	}{
		{"registered destination", dst, srcData},
		{"unregistered destination", unregDst, unregData},
	} {
		before := len(e.events())
		code, out = e.doCopy(e.user, otherSrc, tc.dest, true, "*")
		if code != http.StatusPreconditionFailed {
			t.Fatalf("rename to %s: got %d %v, want 412", tc.label, code, out)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, otherSrc); !ok || !bytes.Equal(o.data, otherData) {
			t.Errorf("old file missing or changed after rename 412 to %s", tc.label)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, tc.dest); !ok || !bytes.Equal(o.data, tc.want) {
			t.Errorf("%s changed after rename 412", tc.label)
		}
		if len(e.events()) != before {
			t.Errorf("events emitted after rename 412 to %s", tc.label)
		}
	}

	// 4. Rename to free destination succeeds, deletes old file, emits finalized + deleted.
	freeDst := "users/" + e.user + "/" + nameFreeWord("moved-") + ".png"
	before := len(e.events())
	code, out = e.doCopy(e.user, otherSrc, freeDst, true, "*")
	if code != http.StatusCreated {
		t.Fatalf("rename to free dst: got %d %v, want 201", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, otherSrc); ok {
		t.Errorf("old file still present after successful rename")
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, freeDst); !ok || !bytes.Equal(o.data, otherData) {
		t.Errorf("renamed destination mismatch")
	}
	if len(e.events()) != before+2 {
		t.Errorf("events after rename = %d, want +2", len(e.events())-before)
	}

	// 5. Concurrent renames from 10 distinct sources to one free destination: 1 wins, 9 get 412 with their sources intact.
	const n = 10
	srcs := make([]string, n)
	for i := range n {
		srcs[i] = "users/" + e.user + "/" + nameFreeWord(fmt.Sprintf("msrc%d-", i)) + ".png"
		if code, out := e.doPut(e.user, srcs[i], "image/png", []byte(fmt.Sprintf("body-%d", i))); code != http.StatusCreated {
			t.Fatalf("seed %s: %d %v", srcs[i], code, out)
		}
	}
	raceDst := "users/" + e.user + "/" + nameFreeWord("mrace-") + ".png"
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			codes[idx], _ = e.doCopy(e.user, srcs[idx], raceDst, true, "*")
		}(i)
	}
	close(start)
	wg.Wait()
	wins, losses := 0, 0
	for i, c := range codes {
		switch c {
		case http.StatusCreated:
			wins++
			if _, ok := e.s3.getRaw(e.physical, e.bucket, srcs[i]); ok {
				t.Errorf("winning rename source %s still exists", srcs[i])
			}
		case http.StatusPreconditionFailed:
			losses++
			if _, ok := e.s3.getRaw(e.physical, e.bucket, srcs[i]); !ok {
				t.Errorf("losing rename source %s was deleted after 412", srcs[i])
			}
		default:
			t.Errorf("concurrent rename %d got unexpected status %d", i, c)
		}
	}
	if wins != 1 || losses != n-1 {
		t.Fatalf("concurrent renames: got %d wins and %d 412s, want 1 win and %d 412s", wins, losses, n-1)
	}
}

// TestNameFreeRulesBeforePrecondition checks that rules are evaluated first:
// an unauthorized caller gets 403 whether the name is free or already taken,
// for uploads, copies, and renames.
func TestNameFreeRulesBeforePrecondition(t *testing.T) {
	// 1. Real Cedar ruleset: alice owns users/alice/* for image/* only; bob and guests cannot write there.
	e := newNameFreeEnv(t, nil)
	taken := "users/" + e.user + "/" + nameFreeWord("taken-") + ".png"
	free := "users/" + e.user + "/" + nameFreeWord("free-") + ".png"
	orig := []byte("\x89PNG-orig-" + nameFreeWord("a"))
	if code, out := e.doPut(e.user, taken, "image/png", orig); code != http.StatusCreated {
		t.Fatalf("seed taken: %d %v", code, out)
	}
	otherUser := nameFreeWord("other")
	beforeEvs := len(e.events())

	for _, tc := range []struct {
		label string
		who   string
		name  string
		ctype string
	}{
		{"guest on free", "", free, "image/png"},
		{"guest on taken", "", taken, "image/png"},
		{"other user on free", otherUser, free, "image/png"},
		{"other user on taken", otherUser, taken, "image/png"},
		{"owner disallowed type on free", e.user, free, "application/pdf"},
		{"owner disallowed type on taken", e.user, taken, "application/pdf"},
	} {
		code, out := e.doPut(tc.who, tc.name, tc.ctype, []byte("denied"), "*")
		if code != http.StatusForbidden {
			t.Errorf("PUT %s with If-None-Match: *: got %d %v, want 403", tc.label, code, out)
		}
	}

	// 2. Copy and rename with denied readObject, writeObject, or deleteObject still get 403 even when dst is taken.
	for _, denyAction := range []string{"readObject", "writeObject", "deleteObject"} {
		az := &nameFreeAllowAll{deny: map[string]bool{denyAction: true}}
		e2 := newNameFreeEnv(t, az)
		src := "users/" + e2.user + "/src.png"
		dst := "users/" + e2.user + "/dst.png"
		e2.s3.setRaw(e2.physical, e2.bucket, src, []byte("src"), "image/png", "g1")
		e2.s3.setRaw(e2.physical, e2.bucket, dst, []byte("dst"), "image/png", "g2")

		mutated := false
		e2.s3.onMutate = func(string, string) { mutated = true }

		move := denyAction == "deleteObject"
		code, out := e2.doCopy(e2.user, src, dst, move, "*")
		if code != http.StatusForbidden {
			t.Errorf("copy/move with denied %s and taken dst: got %d %v, want 403", denyAction, code, out)
		}
		if mutated {
			t.Errorf("store was mutated despite denied %s", denyAction)
		}
	}

	if o, ok := e.s3.getRaw(e.physical, e.bucket, taken); !ok || !bytes.Equal(o.data, orig) {
		t.Errorf("taken object changed after denied uploads")
	}
	if len(e.events()) != beforeEvs {
		t.Errorf("events emitted on denied requests")
	}
	// Contrast: the authorized owner on the same taken name gets 412 (not 201).
	if code, out := e.doPut(e.user, taken, "image/png", []byte("owner-overwrite"), "*"); code != http.StatusPreconditionFailed {
		t.Errorf("authorized PUT on taken with If-None-Match: *: got %d %v, want 412", code, out)
	}
}

// TestNameFreeRetryAfterLostAnswer checks that when the store loses its answer
// after storing a file (or copying one) and the retry gets 412 from the store,
// the service recognizes its own file and returns 201 — whereas if another
// writer won the name before the retry, the caller still gets 412.
func TestNameFreeRetryAfterLostAnswer(t *testing.T) {
	e := newNameFreeEnv(t, nil)

	// 1. Upload: attempt 1 stores the file then returns 503 -> retry gets 412 from S3 -> service returns 201.
	for _, tc := range []struct {
		label string
		mode  int32
	}{
		{"503 after store", 1},
		{"connection dropped after store", 2},
	} {
		name := "users/" + e.user + "/" + nameFreeWord("lost-") + ".png"
		data := []byte("\x89PNG-lost-" + nameFreeWord("d"))
		before := len(e.events())
		atomic.StoreInt32(&e.s3.dropPutOnce, tc.mode)
		code, out := e.doPut(e.user, name, "image/png", data, "*")
		if code != http.StatusCreated {
			t.Fatalf("upload (%s): got %d %v, want 201", tc.label, code, out)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, name); !ok || !bytes.Equal(o.data, data) {
			t.Errorf("upload (%s): stored data mismatch", tc.label)
		}
		if len(e.events()) != before+1 {
			t.Errorf("upload (%s): events added = %d, want 1", tc.label, len(e.events())-before)
		}
	}

	// 2. Upload: attempt 1 fails BEFORE storing while another writer stores a different file -> retry gets 412 -> MUST return 412.
	for _, otherGen := range []string{"other-generation-999", ""} {
		name := "users/" + e.user + "/" + nameFreeWord("stolen-") + ".png"
		winnerData := []byte("someone-elses-file-" + nameFreeWord("w"))
		e.s3.mu.Lock()
		e.s3.injectOther = nameFreeObj{data: winnerData, ctype: "image/png", gen: otherGen, mod: time.Now().UTC()}
		e.s3.mu.Unlock()
		atomic.StoreInt32(&e.s3.dropPutOnce, 3)

		before := len(e.events())
		code, out := e.doPut(e.user, name, "image/png", []byte("my-upload"), "*")
		if code != http.StatusPreconditionFailed {
			t.Fatalf("upload stolen before retry (otherGen=%q): got %d %v, want 412", otherGen, code, out)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, name); !ok || !bytes.Equal(o.data, winnerData) {
			t.Errorf("other writer's file was overwritten")
		}
		if len(e.events()) != before {
			t.Errorf("event emitted for lost race (otherGen=%q)", otherGen)
		}
	}

	// 3. Copy/rename with lost answer after storing -> 201; stolen before retry -> 412 with old file intact.
	src := "users/" + e.user + "/" + nameFreeWord("csrc-") + ".png"
	srcData := []byte("\x89PNG-copy-retry-" + nameFreeWord("c"))
	if code, out := e.doPut(e.user, src, "image/png", srcData); code != http.StatusCreated {
		t.Fatalf("seed csrc: %d %v", code, out)
	}
	dst1 := "users/" + e.user + "/" + nameFreeWord("cdst1-") + ".png"
	atomic.StoreInt32(&e.s3.dropCopyOnce, 1)
	if code, out := e.doCopy(e.user, src, dst1, false, "*"); code != http.StatusCreated {
		t.Fatalf("copy with lost answer: got %d %v, want 201", code, out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, dst1); !ok || !bytes.Equal(o.data, srcData) {
		t.Errorf("copy with lost answer: dst bytes mismatch")
	}

	dst2 := "users/" + e.user + "/" + nameFreeWord("cdst2-") + ".png"
	e.s3.mu.Lock()
	e.s3.injectOther = nameFreeObj{data: []byte("other-copy-winner"), ctype: "image/png", gen: "other-copy-gen", mod: time.Now().UTC()}
	e.s3.mu.Unlock()
	atomic.StoreInt32(&e.s3.dropCopyOnce, 2)
	if code, out := e.doCopy(e.user, src, dst2, true, "*"); code != http.StatusPreconditionFailed {
		t.Fatalf("rename stolen before retry: got %d %v, want 412", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok {
		t.Errorf("old file deleted after rename 412 on retry")
	}
}

// TestNameFreeHeaderValidationAndStoreFallback checks:
// - a store that ignores If-None-Match still returns 412 when a file exists,
// - a store error during existence check fails instead of overwriting,
// - any If-None-Match value other than "*" returns 400 on upload, copy, and rename,
// - omitting If-None-Match keeps existing overwrite behavior unchanged.
func TestNameFreeHeaderValidationAndStoreFallback(t *testing.T) {
	// 1. Store that does not understand If-None-Match (ignores the header and overwrites on PUT/Copy).
	e := newNameFreeEnv(t, nil)
	e.s3.ignoreIfNone = true

	name := "users/" + e.user + "/" + nameFreeWord("nohdr-") + ".png"
	first := []byte("\x89PNG-first-" + nameFreeWord("n"))
	if code, out := e.doPut(e.user, name, "image/png", first, "*"); code != http.StatusCreated {
		t.Fatalf("upload to free name on header-ignorant store: got %d %v, want 201", code, out)
	}
	before := len(e.events())
	if code, out := e.doPut(e.user, name, "image/png", []byte("overwrite"), "*"); code != http.StatusPreconditionFailed {
		t.Fatalf("upload to taken name on header-ignorant store: got %d %v, want 412", code, out)
	}
	if o, ok := e.s3.getRaw(e.physical, e.bucket, name); !ok || !bytes.Equal(o.data, first) {
		t.Errorf("header-ignorant store overwrote existing file on 412")
	}
	if len(e.events()) != before {
		t.Errorf("event emitted on 412 with header-ignorant store")
	}

	// Copy and rename on header-ignorant store also return 412 when dst exists and keep src intact.
	src := "users/" + e.user + "/" + nameFreeWord("src2-") + ".png"
	e.s3.setRaw(e.physical, e.bucket, src, []byte("src2"), "image/png", "g-src2")
	if code, out := e.doCopy(e.user, src, name, true, "*"); code != http.StatusPreconditionFailed {
		t.Fatalf("rename to taken name on header-ignorant store: got %d %v, want 412", code, out)
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok {
		t.Errorf("source deleted on header-ignorant store after 412")
	}
	if o, _ := e.s3.getRaw(e.physical, e.bucket, name); !bytes.Equal(o.data, first) {
		t.Errorf("destination overwritten on header-ignorant store after 412")
	}

	// Unregistered object on header-ignorant store also counts as taken.
	unreg := "users/" + e.user + "/" + nameFreeWord("unreg2-") + ".png"
	e.s3.setRaw(e.physical, e.bucket, unreg, []byte("raw"), "image/png", "")
	if code, out := e.doPut(e.user, unreg, "image/png", []byte("new"), "*"); code != http.StatusPreconditionFailed {
		t.Fatalf("upload over unregistered file on header-ignorant store: got %d %v, want 412", code, out)
	}

	// 2. Store error on pre-check fails instead of overwriting.
	e.s3.mu.Lock()
	e.s3.failHead = true
	e.s3.mu.Unlock()
	if code, out := e.doPut(e.user, name, "image/png", []byte("should-not-overwrite"), "*"); code != http.StatusInternalServerError {
		t.Errorf("upload when Head fails: got %d %v, want 500", code, out)
	}
	e.s3.mu.Lock()
	e.s3.failHead = false
	e.s3.mu.Unlock()
	if o, _ := e.s3.getRaw(e.physical, e.bucket, name); !bytes.Equal(o.data, first) {
		t.Errorf("file overwritten when Head failed")
	}

	// 3. Invalid If-None-Match header values return 400 on upload, copy, and rename.
	e.s3.ignoreIfNone = false
	badHeaders := [][]string{
		{`"abc"`},
		{`W/"abc"`},
		{"foo"},
		{`*, "abc"`},
		{"**"},
		{""},
		{"*", `"etag"`},
	}
	free := "users/" + e.user + "/" + nameFreeWord("badhdr-") + ".png"
	for _, hdrs := range badHeaders {
		if code, out := e.doPut(e.user, free, "image/png", []byte("x"), hdrs...); code != http.StatusBadRequest {
			t.Errorf("PUT free with If-None-Match=%q: got %d %v, want 400", hdrs, code, out)
		}
		if code, out := e.doPut(e.user, name, "image/png", []byte("x"), hdrs...); code != http.StatusBadRequest {
			t.Errorf("PUT taken with If-None-Match=%q: got %d %v, want 400", hdrs, code, out)
		}
		if code, out := e.doCopy(e.user, src, free, false, hdrs...); code != http.StatusBadRequest {
			t.Errorf("copy with If-None-Match=%q: got %d %v, want 400", hdrs, code, out)
		}
		if code, out := e.doCopy(e.user, src, free, true, hdrs...); code != http.StatusBadRequest {
			t.Errorf("rename with If-None-Match=%q: got %d %v, want 400", hdrs, code, out)
		}
	}
	if _, ok := e.s3.getRaw(e.physical, e.bucket, free); ok {
		t.Errorf("bad If-None-Match stored an object at %s", free)
	}

	// 4. Without If-None-Match header: upload, copy, and rename overwrite as before and send no If-None-Match to S3.
	e.s3.mu.Lock()
	e.s3.putIfNoneHeaders = nil
	e.s3.copyIfNoneHeaders = nil
	e.s3.mu.Unlock()

	replaced := []byte("\x89PNG-replaced-" + nameFreeWord("r"))
	if code, out := e.doPut(e.user, name, "image/png", replaced); code != http.StatusCreated {
		t.Fatalf("PUT overwrite without header: got %d %v, want 201", code, out)
	}
	if o, _ := e.s3.getRaw(e.physical, e.bucket, name); !bytes.Equal(o.data, replaced) {
		t.Errorf("PUT without header did not overwrite")
	}
	if code, out := e.doCopy(e.user, src, name, true); code != http.StatusCreated {
		t.Fatalf("rename overwrite without header: got %d %v, want 201", code, out)
	}
	if o, _ := e.s3.getRaw(e.physical, e.bucket, name); string(o.data) != "src2" {
		t.Errorf("rename without header did not overwrite")
	}
	e.s3.mu.Lock()
	for _, h := range e.s3.putIfNoneHeaders {
		if h != "" {
			t.Errorf("PUT without header sent If-None-Match=%q to S3", h)
		}
	}
	for _, h := range e.s3.copyIfNoneHeaders {
		if h != "" {
			t.Errorf("CopyObject without header sent If-None-Match=%q to S3", h)
		}
	}
	e.s3.mu.Unlock()
}

// TestNameFreeDocs checks that docs/storage.md documents If-None-Match: *, 412,
// -new, and the caveat for stores that do not support the header.
func TestNameFreeDocs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "storage.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	low := strings.ToLower(text)
	if !strings.Contains(low, "if-none-match") {
		t.Error("docs/storage.md does not document If-None-Match")
	}
	if !strings.Contains(text, "412") {
		t.Error("docs/storage.md does not document status 412")
	}
	if !strings.Contains(text, "-new") {
		t.Error("docs/storage.md does not document flyerbase storage put -new")
	}
	hasCaveat := (strings.Contains(low, "same moment") || strings.Contains(low, "same time") || strings.Contains(low, "concurrent") || strings.Contains(low, "both")) &&
		(strings.Contains(low, "store") && (strings.Contains(low, "don't") || strings.Contains(low, "do not") || strings.Contains(low, "without") || strings.Contains(low, "support") || strings.Contains(low, "know") || strings.Contains(low, "ignore")))
	if !hasCaveat {
		t.Error("docs/storage.md does not note that on stores without If-None-Match support two concurrent uploads can still both go through")
	}
}

// TestNameFreeDemo prints what a person sees when uploading and renaming with
// and without If-None-Match: *.
func TestNameFreeDemo(t *testing.T) {
	e := newNameFreeEnv(t, nil)
	name := "users/" + e.user + "/report.png"
	other := "users/" + e.user + "/draft.png"

	c1, _ := e.doPut(e.user, name, "image/png", []byte("v1"), "*")
	fmt.Printf("PUT %s (If-None-Match: *, free)  -> %d\n", "report.png", c1)

	c2, o2 := e.doPut(e.user, name, "image/png", []byte("v2"), "*")
	fmt.Printf("PUT %s (If-None-Match: *, taken) -> %d (%s)\n", "report.png", c2, o2["error"])

	_, _ = e.doPut(e.user, other, "image/png", []byte("draft"))
	c3, o3 := e.doCopy(e.user, other, name, true, "*")
	_, draftKept := e.s3.getRaw(e.physical, e.bucket, other)
	fmt.Printf("MOVE draft.png -> report.png (If-None-Match: *, taken) -> %d (%s), draft kept=%v\n", c3, o3["error"], draftKept)

	c4, _ := e.doPut(e.user, name, "image/png", []byte("v3"))
	after, _ := e.s3.getRaw(e.physical, e.bucket, name)
	fmt.Printf("PUT %s (no header)               -> %d (body=%s)\n", "report.png", c4, string(after.data))

	if c1 != http.StatusCreated {
		t.Fatalf("first upload: got %d, want 201", c1)
	}
	if c2 != http.StatusPreconditionFailed {
		t.Fatalf("second upload: got %d, want 412", c2)
	}
	if c3 != http.StatusPreconditionFailed || !draftKept {
		t.Fatalf("rename to taken: got %d draftKept=%v, want 412 true", c3, draftKept)
	}
	if c4 != http.StatusCreated || string(after.data) != "v3" {
		t.Fatalf("overwrite without header: got %d body=%q, want 201 v3", c4, after.data)
	}
}
