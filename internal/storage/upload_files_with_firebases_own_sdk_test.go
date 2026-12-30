package storage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash parity in tests, not security
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const fbSDKUploadSchema = `entity Team;
entity User in [Team] = {
  roles: Set<String>,
  emailVerified: Bool,
};
entity Guest;
entity Agent = {
  roles: Set<String>,
};
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  owner?: User,
  size: Long,
  contentType: String,
};
type RequestContext = {
  now: datetime,
  bucket?: String,
  replaces?: Bool,
  listing?: Bool,
  params?: {
    tenantId?: String,
    file?: String,
  },
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

const fbSDKUploadPolicies = `
@id("users-own-folder")
permit (
  principal is User,
  action in [Action::"readObject", Action::"writeObject", Action::"deleteObject"],
  resource in Folder::"users"
)
when {
  resource has owner && resource.owner == principal
};

@id("public-all")
permit (
  principal,
  action in [Action::"readObject", Action::"writeObject"],
  resource in Folder::"public"
);

@id("drop-write-only")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"drop"
);

@id("small-only")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"small"
)
when {
  resource.size <= 500
};

@id("small-read")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"small"
);

@id("images-only")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"images"
)
when {
  resource.contentType like "image/*"
};

@id("images-read")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"images"
);

@id("evidence-create-only")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"evidence"
)
when {
  context has replaces && !context.replaces
};

@id("evidence-read")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"evidence"
);

@id("patches-overwrite-only")
permit (
  principal is User,
  action == Action::"writeObject",
  resource in Folder::"patches"
)
when {
  context has replaces && context.replaces
};

@id("patches-read")
permit (
  principal is User,
  action == Action::"readObject",
  resource in Folder::"patches"
);

@id("open-all")
permit (
  principal is User,
  action in [Action::"readObject", Action::"writeObject", Action::"deleteObject"],
  resource in Folder::"open"
);

@id("tenant-alpha")
permit (
  principal is User,
  action in [Action::"readObject", Action::"writeObject"],
  resource in Folder::"tenants"
)
when {
  context has params && context.params has tenantId && context.params.tenantId == "alpha"
};

@id("flyers-all")
permit (
  principal is User,
  action in [Action::"readObject", Action::"writeObject"],
  resource in Folder::"flyers"
);

@id("large-all")
permit (
  principal is User,
  action in [Action::"readObject", Action::"writeObject"],
  resource in Folder::"large"
);
`

func fbSDKUploadID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func fbSDKUploadRandBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func fbSDKUploadMD5(data []byte) string {
	sum := md5.Sum(data) //nolint:gosec // GCS md5Hash
	return base64.StdEncoding.EncodeToString(sum[:])
}

// fbSDKUploadEscape matches JavaScript's encodeURIComponent.
func fbSDKUploadEscape(s string) string {
	s = strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	return strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(s)
}

// fbSDKUploadObj holds one object in the in-process test store.
type fbSDKUploadObj struct {
	data    []byte
	size    int64
	ctype   string
	md5Hash string
	etag    string
	gen     string
	written time.Time
}

// fbSDKUploadStore implements Blobs, Registry, Opener, Deleter, Copier in-process
// without binding any network port. When discardData is true, Put/PutGeneration
// streams the body into an MD5 hasher in 32 KiB chunks without retaining bytes in memory.
type fbSDKUploadStore struct {
	mu          sync.Mutex
	objs        map[string]fbSDKUploadObj
	discardData bool
	beforePut   func(ctx context.Context, key string)
	onPutStart  func(key string, size int64)
}

var (
	_ Blobs    = (*fbSDKUploadStore)(nil)
	_ Registry = (*fbSDKUploadStore)(nil)
	_ Opener   = (*fbSDKUploadStore)(nil)
	_ Deleter  = (*fbSDKUploadStore)(nil)
	_ Copier   = (*fbSDKUploadStore)(nil)
)

func newFBSDKUploadStore() *fbSDKUploadStore {
	return &fbSDKUploadStore{objs: map[string]fbSDKUploadObj{}}
}

func (s *fbSDKUploadStore) Put(ctx context.Context, k string, body io.Reader, size int64, contentType string) error {
	return s.PutGeneration(ctx, k, body, size, contentType, "")
}

func (s *fbSDKUploadStore) PutGeneration(ctx context.Context, k string, body io.Reader, size int64, contentType, generation string) error {
	s.mu.Lock()
	hook := s.beforePut
	onStart := s.onPutStart
	discard := s.discardData
	s.mu.Unlock()

	if onStart != nil {
		onStart(k, size)
	}
	if hook != nil {
		hook(ctx, k)
	}

	var (
		data    []byte
		written int64
		sum     [md5.Size]byte
	)
	if discard {
		h := md5.New() //nolint:gosec // GCS md5Hash
		buf := make([]byte, 32<<10)
		n, err := io.CopyBuffer(h, body, buf)
		if err != nil {
			return err
		}
		written = n
		copy(sum[:], h.Sum(nil))
	} else {
		b, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		data = b
		written = int64(len(b))
		sum = md5.Sum(b) //nolint:gosec // GCS md5Hash
	}
	if written != size {
		return fmt.Errorf("%w: body was %d bytes, Content-Length %d", ErrBadInput, written, size)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if IsOnlyNew(ctx) {
		if _, exists := s.objs[k]; exists {
			return ErrTaken
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	s.objs[k] = fbSDKUploadObj{
		data:    data,
		size:    written,
		ctype:   contentType,
		md5Hash: base64.StdEncoding.EncodeToString(sum[:]),
		etag:    fmt.Sprintf(`"%x"`, sum),
		gen:     generation,
		written: now,
	}
	return nil
}

func (s *fbSDKUploadStore) Head(_ context.Context, k string) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[k]
	if !ok {
		return 0, "", ErrNotFound
	}
	return o.size, o.ctype, nil
}

func (s *fbSDKUploadStore) Stat(_ context.Context, k string) (Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[k]
	if !ok {
		return Info{}, ErrNotFound
	}
	return Info{
		Size:        o.size,
		ContentType: o.ctype,
		MD5Hash:     o.md5Hash,
		Generation:  o.gen,
		Modified:    o.written,
		ETag:        o.etag,
		Written:     o.written,
	}, nil
}

func (s *fbSDKUploadStore) Open(_ context.Context, k string, info Info, start, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	o, ok := s.objs[k]
	s.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	if o.etag != info.ETag || o.gen != info.Generation {
		return nil, errChanged
	}
	if length == 0 {
		return http.NoBody, nil
	}
	if start < 0 || start+length > int64(len(o.data)) {
		return nil, errChanged
	}
	return io.NopCloser(bytes.NewReader(o.data[start : start+length])), nil
}

func (s *fbSDKUploadStore) Mark(_ context.Context, k, ctype, gen string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[k]
	if !ok {
		return ErrNotFound
	}
	o.ctype, o.gen = ctype, gen
	s.objs[k] = o
	return nil
}

func (s *fbSDKUploadStore) ListPage(_ context.Context, prefix, startAfter string, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.objs {
		if strings.HasPrefix(k, prefix) && k > startAfter {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys[:min(limit, len(keys))], nil
}

func (s *fbSDKUploadStore) Delete(_ context.Context, k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, k)
	return nil
}

func (s *fbSDKUploadStore) Copy(ctx context.Context, srcKey, dstKey, ctype, gen string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.objs[srcKey]
	if !ok {
		return ErrNotFound
	}
	if IsOnlyNew(ctx) {
		if _, exists := s.objs[dstKey]; exists {
			return ErrTaken
		}
	}
	dst := src
	dst.data = append([]byte(nil), src.data...)
	dst.ctype = ctype
	dst.gen = gen
	dst.written = time.Now().UTC().Truncate(time.Millisecond)
	s.objs[dstKey] = dst
	return nil
}

func (s *fbSDKUploadStore) SignGet(_ context.Context, k string, _ time.Duration) (string, error) {
	return "https://blobs.example/" + k + "?sig=test", nil
}

func (s *fbSDKUploadStore) get(k string) (fbSDKUploadObj, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[k]
	return o, ok
}

func (s *fbSDKUploadStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objs)
}

func (s *fbSDKUploadStore) seed(k, ctype, gen string, data []byte) {
	sum := md5.Sum(data) //nolint:gosec // GCS md5Hash
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[k] = fbSDKUploadObj{
		data:    append([]byte(nil), data...),
		size:    int64(len(data)),
		ctype:   ctype,
		md5Hash: base64.StdEncoding.EncodeToString(sum[:]),
		etag:    fmt.Sprintf(`"%x"`, sum),
		gen:     gen,
		written: time.Now().UTC().Truncate(time.Millisecond),
	}
}

// fbSDKUploadPublished is one recorded JetStream publish call.
type fbSDKUploadPublished struct {
	subject string
	raw     []byte
	ev      event.Event
	data    event.ObjectData
}

// fbSDKUploadJS records JetStream Publish calls in memory.
type fbSDKUploadJS struct {
	jetstream.JetStream
	mu     sync.Mutex
	seq    uint64
	events []fbSDKUploadPublished
}

func (j *fbSDKUploadJS) Publish(_ context.Context, subj string, payload []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	var ev event.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, err
	}
	var data event.ObjectData
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		return nil, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seq++
	j.events = append(j.events, fbSDKUploadPublished{
		subject: subj,
		raw:     append([]byte(nil), payload...),
		ev:      ev,
		data:    data,
	})
	return &jetstream.PubAck{Stream: "FB_DEMO_DEV_STORAGE", Sequence: j.seq}, nil
}

func (j *fbSDKUploadJS) len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.events)
}

func (j *fbSDKUploadJS) last() fbSDKUploadPublished {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.events[len(j.events)-1]
}

// fbSDKUploadAuthorizer wraps the real Cedar rules.Engine and records every request.
type fbSDKUploadAuthorizer struct {
	engine   *rules.Engine
	mu       sync.Mutex
	requests []rules.Request
	onEval   func(rules.Request)
	failErr  error
}

func (a *fbSDKUploadAuthorizer) setErr(err error) {
	a.mu.Lock()
	a.failErr = err
	a.mu.Unlock()
}

func (a *fbSDKUploadAuthorizer) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	a.mu.Lock()
	a.requests = append(a.requests, r)
	cb := a.onEval
	failErr := a.failErr
	a.mu.Unlock()
	if cb != nil {
		cb(r)
	}
	if failErr != nil {
		return rules.Decision{}, failErr
	}
	return a.engine.Evaluate(ctx, r)
}

func (a *fbSDKUploadAuthorizer) last() rules.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[len(a.requests)-1]
}

// fbSDKUploadJWKSRoundTripper serves a static JWKS JSON without opening any TCP socket.
type fbSDKUploadJWKSRoundTripper struct {
	body []byte
}

func (rt fbSDKUploadJWKSRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(rt.body)),
	}, nil
}

type fbSDKUploadEnv struct {
	api     *API
	handler http.Handler
	store   *fbSDKUploadStore
	js      *fbSDKUploadJS
	authz   *fbSDKUploadAuthorizer
	bucket  string
	alias   string
	bucket2 string
	alias2  string
	alice   string // raw JWT
	bob     string // raw JWT
	expired string // expired JWT
}

func newFBSDKUploadEnv(t *testing.T, maxSize int64, enableFirebase bool) *fbSDKUploadEnv {
	t.Helper()
	id := fbSDKUploadID()
	rulesDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rulesDir, "schema.cedarschema"), []byte(fbSDKUploadSchema), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "storage.cedar"), []byte(fbSDKUploadPolicies), 0o600); err != nil {
		t.Fatalf("write policies: %v", err)
	}
	rs, err := rules.LoadDir(rulesDir)
	if err != nil {
		t.Fatalf("load rules: %v", err)
	}
	paths, err := ParsePaths("/tenants/{tenantId}/{file}")
	if err != nil {
		t.Fatalf("parse paths: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	jwk := jose.JSONWebKey{Key: priv, KeyID: "k-" + id, Algorithm: string(jose.ES256), Use: "sig"}
	jwksJSON, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk.Public()}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jwk},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	sign := func(sub string, exp time.Time) string {
		tok, err := jwt.Signed(signer).Claims(map[string]any{
			"iss":  "https://issuer.invalid",
			"aud":  "fb-demo-dev",
			"kind": "user",
			"sub":  sub,
			"exp":  exp.Unix(),
		}).Serialize()
		if err != nil {
			t.Fatalf("sign jwt: %v", err)
		}
		return tok
	}

	store := newFBSDKUploadStore()
	js := &fbSDKUploadJS{}
	authz := &fbSDKUploadAuthorizer{engine: rules.New(rs)}
	bucket := "uploads-" + id
	alias := "shop-" + id + ".appspot.com"
	bucket2 := "extra-" + id
	alias2 := "depot-" + id + ".firebasestorage.app"

	verifier := &authn.Verifier{
		Issuer:   "https://issuer.invalid",
		Audience: "fb-demo-dev",
		JWKSURL:  "https://issuer.invalid/.well-known/jwks.json",
		Client:   &http.Client{Transport: fbSDKUploadJWKSRoundTripper{body: jwksJSON}},
	}
	api := &API{
		Blobs:   store,
		Rules:   authz,
		Auth:    caller.Authenticator{Verifier: verifier},
		JS:      js,
		Project: "demo",
		Env:     "dev",
		Source:  "//flyerbase/projects/demo/envs/dev/storage",
		MaxSize: maxSize,
		Paths:   paths,
		PageKey: []byte("page-key-" + id),
	}
	if enableFirebase {
		api.FirebaseBuckets = map[string]string{alias: bucket, alias2: bucket2}
	}
	return &fbSDKUploadEnv{
		api:     api,
		handler: api.Handler(),
		store:   store,
		js:      js,
		authz:   authz,
		bucket:  bucket,
		alias:   alias,
		bucket2: bucket2,
		alias2:  alias2,
		alice:   sign("alice", time.Now().Add(time.Hour)),
		bob:     sign("bob", time.Now().Add(time.Hour)),
		expired: sign("alice", time.Now().Add(-time.Hour)),
	}
}

func (e *fbSDKUploadEnv) do(method, target, authz string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://files.example"+target, body)
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// fbSDKUploadMultipartBody constructs a multipart/related body matching Firebase's web SDK.
func fbSDKUploadMultipartBody(boundary, metaPartType, metaJSON, filePartType string, fileBytes []byte) []byte {
	return fbSDKUploadMultipartBodyTail(boundary, metaPartType, metaJSON, filePartType, fileBytes, "\r\n")
}

// fbSDKUploadMultipartBodyTail constructs a multipart/related body with an explicit trailer after the closing dashes.
func fbSDKUploadMultipartBodyTail(boundary, metaPartType, metaJSON, filePartType string, fileBytes []byte, afterClose string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	if metaPartType != "" {
		fmt.Fprintf(&b, "Content-Type: %s\r\n", metaPartType)
	}
	b.WriteString("\r\n")
	b.WriteString(metaJSON)
	fmt.Fprintf(&b, "\r\n--%s\r\n", boundary)
	if filePartType != "" {
		fmt.Fprintf(&b, "Content-Type: %s\r\n", filePartType)
	}
	b.WriteString("\r\n")
	b.Write(fileBytes)
	fmt.Fprintf(&b, "\r\n--%s--%s", boundary, afterClose)
	return b.Bytes()
}

func (e *fbSDKUploadEnv) upload(alias, name, authz, metaJSON, filePartType string, fileBytes []byte) *httptest.ResponseRecorder {
	boundary := "fb-bound-" + fbSDKUploadID()
	body := fbSDKUploadMultipartBody(boundary, "application/json; charset=utf-8", metaJSON, filePartType, fileBytes)
	target := "/v0/b/" + fbSDKUploadEscape(alias) + "/o?name=" + fbSDKUploadEscape(name)
	return e.do(http.MethodPost, target, authz, bytes.NewReader(body), map[string]string{
		"X-Goog-Upload-Protocol": "multipart",
		"Content-Type":           "multipart/related; boundary=" + boundary,
	})
}

func (e *fbSDKUploadEnv) wantFirebaseError(t *testing.T, rec *httptest.ResponseRecorder, wantCode int) string {
	t.Helper()
	var parsed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	body := rec.Body.Bytes()
	if rec.Code != wantCode || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") ||
		json.Unmarshal(body, &parsed) != nil || parsed.Error.Code != wantCode || strings.TrimSpace(parsed.Error.Message) == "" {
		t.Fatalf("wanted Firebase JSON error %d, got status %d Content-Type %q body %q",
			wantCode, rec.Code, rec.Header().Get("Content-Type"), body)
	}
	all := fmt.Sprintf("%s %v", body, rec.Header())
	if strings.Contains(all, e.bucket) || strings.Contains(all, e.bucket2) {
		t.Errorf("error %d leaked internal bucket name: %s", wantCode, all)
	}
	return parsed.Error.Message
}

func (e *fbSDKUploadEnv) parseJSON(t *testing.T, rec *httptest.ResponseRecorder, wantCode int) map[string]any {
	t.Helper()
	if rec.Code != wantCode {
		t.Fatalf("got HTTP %d %q, want %d", rec.Code, rec.Body.String(), wantCode)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("got Content-Type %q, want application/json", rec.Header().Get("Content-Type"))
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode JSON %q: %v", rec.Body.String(), err)
	}
	return m
}

func (e *fbSDKUploadEnv) checkDownloadToken(t *testing.T, alias, name, tokens, wantType string, wantBytes []byte) string {
	t.Helper()
	first, _, _ := strings.Cut(tokens, ",")
	if first == "" {
		t.Fatalf("empty downloadTokens %q for %s", tokens, name)
	}
	link := "/v0/b/" + fbSDKUploadEscape(alias) + "/o/" + fbSDKUploadEscape(name) + "?alt=media&token=" + fbSDKUploadEscape(first)
	rec := e.do(http.MethodGet, link, "", nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), wantBytes) {
		t.Fatalf("visitor download via token link %s: got %d (%d bytes), want 200 (%d bytes)",
			link, rec.Code, rec.Body.Len(), len(wantBytes))
	}
	if gotType := rec.Header().Get("Content-Type"); gotType != wantType {
		t.Errorf("visitor download Content-Type = %q, want %q", gotType, wantType)
	}
	if !strings.EqualFold(rec.Header().Get("X-Content-Type-Options"), "nosniff") {
		t.Errorf("visitor download missing nosniff: %v", rec.Header())
	}
	if !strings.Contains(strings.ToLower(rec.Header().Get("Content-Security-Policy")), "sandbox") {
		t.Errorf("visitor download missing CSP sandbox: %v", rec.Header())
	}
	return link
}

func (e *fbSDKUploadEnv) checkFinalizedEvent(t *testing.T, pub fbSDKUploadPublished, bucket, name string, size int64, ctype, md5Hash, gen string, authType event.AuthType, authID string) {
	t.Helper()
	eventtest.CheckRaw(t, pub.raw)
	wantSubj, err := subject.Object("demo", "dev", bucket, name)
	if err != nil {
		t.Fatalf("subject.Object: %v", err)
	}
	if pub.subject != wantSubj {
		t.Errorf("event NATS subject = %q, want %q", pub.subject, wantSubj)
	}
	if pub.ev.Type != event.ObjectFinalized {
		t.Errorf("event type = %q, want %q", pub.ev.Type, event.ObjectFinalized)
	}
	if pub.ev.Subject != "buckets/"+bucket+"/objects/"+name {
		t.Errorf("CloudEvents subject = %q, want %q", pub.ev.Subject, "buckets/"+bucket+"/objects/"+name)
	}
	if pub.ev.AuthType != authType || pub.ev.AuthID != authID {
		t.Errorf("event auth = (%q, %q), want (%q, %q)", pub.ev.AuthType, pub.ev.AuthID, authType, authID)
	}
	if pub.ev.PartitionKey != bucket+"/"+name {
		t.Errorf("event partitionKey = %q, want %q", pub.ev.PartitionKey, bucket+"/"+name)
	}
	if pub.ev.RulesetRevision == "" {
		t.Errorf("event missing rulesetRevision")
	}
	if pub.ev.ID != gen || pub.data.Generation != gen {
		t.Errorf("event generation = (%q, %q), want %q", pub.ev.ID, pub.data.Generation, gen)
	}
	if pub.data.Bucket != bucket || pub.data.Name != name || pub.data.Size != size ||
		pub.data.ContentType != ctype || pub.data.MD5Hash != md5Hash {
		t.Errorf("event data = %+v, want bucket=%q name=%q size=%d type=%q md5=%q",
			pub.data, bucket, name, size, ctype, md5Hash)
	}
}

func TestUploadFilesWithFirebaseSDKMultipartAndMetadata(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()
	md5Name := "users/alice/with-md5-" + id + ".txt"
	md5Data := []byte("checksummed payload " + id)

	cases := []struct {
		label       string
		alias       string
		bucket      string
		name        string
		authz       string
		authType    event.AuthType
		authID      string
		metaJSON    string
		part2Type   string
		wantType    string
		data        []byte
		quotedBnd   bool
		mixedCType  bool
		noTrailCRLF bool
		chunked     bool
	}{
		{
			label:     "Firebase auth binary uploadBytes",
			alias:     e.alias,
			bucket:    e.bucket,
			name:      "users/alice/photos/" + id + ".png",
			authz:     "Firebase " + e.alice,
			authType:  event.AuthUser,
			authID:    "alice",
			metaJSON:  `{"contentType":"image/png"}`,
			part2Type: "image/png",
			wantType:  "image/png",
			data:      append([]byte("\x89PNG\r\n\x1a\n"), fbSDKUploadRandBytes(321)...),
		},
		{
			label:      "Bearer auth UTF-8 uploadString with quoted boundary and special name",
			alias:      e.alias,
			bucket:     e.bucket,
			name:       "users/alice/notes/" + id + "/hello + #?%2F 雪 (1)!'*~.txt",
			authz:      "Bearer " + e.alice,
			authType:   event.AuthUser,
			authID:     "alice",
			metaJSON:   `{"contentType":"text/plain; charset=utf-8"}`,
			part2Type:  "text/plain",
			wantType:   "text/plain; charset=utf-8",
			data:       []byte("hello 世界 " + id + "\nline 2"),
			quotedBnd:  true,
			mixedCType: true,
		},
		{
			label:       "closing boundary at EOF without trailing CRLF and chunked body",
			alias:       e.alias,
			bucket:      e.bucket,
			name:        "users/alice/eof-" + id + ".bin",
			authz:       "Firebase " + e.alice,
			authType:    event.AuthUser,
			authID:      "alice",
			metaJSON:    `{"contentType":"application/octet-stream"}`,
			part2Type:   "application/octet-stream",
			wantType:    "application/octet-stream",
			data:        fbSDKUploadRandBytes(213),
			noTrailCRLF: true,
			chunked:     true,
		},
		{
			label:     "visitor upload to public folder",
			alias:     e.alias,
			bucket:    e.bucket,
			name:      "public/drop-" + id + ".txt",
			authz:     "",
			authType:  event.AuthUnauthenticated,
			authID:    "",
			metaJSON:  `{"contentType":"text/plain"}`,
			part2Type: "",
			wantType:  "text/plain",
			data:      []byte("visitor payload " + id),
		},
		{
			label:     "SDK metadata with name, contentType, and md5Hash",
			alias:     e.alias,
			bucket:    e.bucket,
			name:      md5Name,
			authz:     "Firebase " + e.alice,
			authType:  event.AuthUser,
			authID:    "alice",
			metaJSON:  fmt.Sprintf(`{"name":%q,"contentType":"text/plain","md5Hash":%q}`, md5Name, fbSDKUploadMD5(md5Data)),
			part2Type: "text/plain",
			wantType:  "text/plain",
			data:      md5Data,
		},
		{
			label:     "second mapped bucket",
			alias:     e.alias2,
			bucket:    e.bucket2,
			name:      "users/alice/second-" + id + ".bin",
			authz:     "Firebase " + e.alice,
			authType:  event.AuthUser,
			authID:    "alice",
			metaJSON:  `{}`,
			part2Type: "application/pdf",
			wantType:  "application/pdf",
			data:      fbSDKUploadRandBytes(187),
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			beforeEvents := e.js.len()
			boundary := "sdkBnd-" + fbSDKUploadID()
			afterClose := "\r\n"
			if tc.noTrailCRLF {
				afterClose = ""
			}
			body := fbSDKUploadMultipartBodyTail(boundary, "application/json; charset=utf-8", tc.metaJSON, tc.part2Type, tc.data, afterClose)
			ctype := "multipart/related; boundary=" + boundary
			if tc.quotedBnd {
				ctype = `multipart/related; boundary="` + boundary + `"`
			}
			if tc.mixedCType {
				ctype = `Multipart/Related; Type="application/json"; Boundary="` + boundary + `"`
			}
			target := "/v0/b/" + fbSDKUploadEscape(tc.alias) + "/o?name=" + fbSDKUploadEscape(tc.name)
			var bodyReader io.Reader = bytes.NewReader(body)
			if tc.chunked {
				bodyReader = struct{ io.Reader }{bytes.NewReader(body)}
			}
			rec := e.do(http.MethodPost, target, tc.authz, bodyReader, map[string]string{
				"X-Goog-Upload-Protocol": "multipart",
				"Content-Type":           ctype,
			})
			up := e.parseJSON(t, rec, http.StatusOK)

			if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
				t.Errorf("upload Cache-Control = %q, want no-store", cc)
			}
			if strings.Contains(rec.Body.String(), tc.bucket) {
				t.Errorf("upload response leaked internal bucket %q: %s", tc.bucket, rec.Body.String())
			}

			// Compare against GET metadata for the uploaded file.
			getAuth := tc.authz
			if getAuth == "" {
				getAuth = "Firebase " + e.alice
			}
			getRec := e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(tc.alias)+"/o/"+fbSDKUploadEscape(tc.name), getAuth, nil, nil)
			got := e.parseJSON(t, getRec, http.StatusOK)

			wantMD5 := fbSDKUploadMD5(tc.data)
			for _, field := range []struct{ k, want string }{
				{"name", tc.name},
				{"bucket", tc.alias},
				{"contentType", tc.wantType},
				{"size", strconv.Itoa(len(tc.data))},
				{"md5Hash", wantMD5},
				{"metageneration", "1"},
			} {
				if up[field.k] != field.want {
					t.Errorf("upload %s = %#v, want %q", field.k, up[field.k], field.want)
				}
				if got[field.k] != up[field.k] {
					t.Errorf("GET %s = %#v, upload had %#v", field.k, got[field.k], up[field.k])
				}
			}

			gen, _ := up["generation"].(string)
			if gen == "" || got["generation"] != gen {
				t.Errorf("generation upload=%#v GET=%#v", up["generation"], got["generation"])
			}
			for _, k := range []string{"timeCreated", "updated"} {
				upTS, _ := up[k].(string)
				getTS, _ := got[k].(string)
				t1, err1 := time.Parse(time.RFC3339Nano, upTS)
				t2, err2 := time.Parse(time.RFC3339Nano, getTS)
				if err1 != nil || err2 != nil || t1.IsZero() || !t1.Equal(t2) {
					t.Errorf("%s mismatch: upload=%q GET=%q", k, upTS, getTS)
				}
			}
			tokens, _ := up["downloadTokens"].(string)
			if tokens == "" || got["downloadTokens"] != tokens {
				t.Errorf("downloadTokens mismatch: upload=%#v GET=%#v", up["downloadTokens"], got["downloadTokens"])
			}

			// The downloadTokens from the upload response must open the file for a visitor.
			e.checkDownloadToken(t, tc.alias, tc.name, tokens, tc.wantType, tc.data)

			// Verify media GET with auth returns the exact bytes.
			mediaRec := e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(tc.alias)+"/o/"+fbSDKUploadEscape(tc.name)+"?alt=media", getAuth, nil, nil)
			if mediaRec.Code != http.StatusOK || !bytes.Equal(mediaRec.Body.Bytes(), tc.data) {
				t.Errorf("GET ?alt=media got %d (%d bytes), want 200 (%d bytes)", mediaRec.Code, mediaRec.Body.Len(), len(tc.data))
			}

			// Verify finalized event matches native upload event.
			if e.js.len() != beforeEvents+1 {
				t.Fatalf("events published = %d, want %d", e.js.len()-beforeEvents, 1)
			}
			e.checkFinalizedEvent(t, e.js.last(), tc.bucket, tc.name, int64(len(tc.data)), tc.wantType, wantMD5, gen, tc.authType, tc.authID)
		})
	}

	// Second bucket object must not appear under the first bucket alias.
	miss := e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape("users/alice/second-"+id+".bin"), "Firebase "+e.alice, nil, nil)
	e.wantFirebaseError(t, miss, http.StatusNotFound)
}

func TestUploadFilesWithFirebaseSDKContentType(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	cases := []struct {
		label     string
		name      string
		metaJSON  string
		part2Type string
		wantType  string
	}{
		{
			label:     "metadata wins over second part header",
			name:      "users/alice/ct-1-" + id + ".txt",
			metaJSON:  `{"contentType":"image/png"}`,
			part2Type: "text/plain",
			wantType:  "image/png",
		},
		{
			label:     "metadata without second part header",
			name:      "users/alice/ct-2-" + id + ".bin",
			metaJSON:  `{"contentType":"image/webp"}`,
			part2Type: "",
			wantType:  "image/webp",
		},
		{
			label:     "second part header used when metadata omits contentType",
			name:      "users/alice/ct-3-" + id + ".dat",
			metaJSON:  `{}`,
			part2Type: "application/pdf",
			wantType:  "application/pdf",
		},
		{
			label:     "second part header used when metadata contentType is empty",
			name:      "users/alice/ct-4-" + id + ".dat",
			metaJSON:  `{"contentType":""}`,
			part2Type: "text/csv",
			wantType:  "text/csv",
		},
		{
			label:     "second part header used when metadata contentType is null",
			name:      "users/alice/ct-4n-" + id + ".dat",
			metaJSON:  `{"contentType":null}`,
			part2Type: "text/csv",
			wantType:  "text/csv",
		},
		{
			label:     "second part header preserves parameters when metadata omits contentType",
			name:      "users/alice/ct-4b-" + id + ".txt",
			metaJSON:  `{}`,
			part2Type: "text/plain; charset=iso-8859-1",
			wantType:  "text/plain; charset=iso-8859-1",
		},
		{
			label:     "second part header preserves parameters when metadata contentType is empty",
			name:      "users/alice/ct-4c-" + id + ".txt",
			metaJSON:  `{"contentType":""}`,
			part2Type: "text/plain; charset=utf-8",
			wantType:  "text/plain; charset=utf-8",
		},
		{
			label:     "fallback to application/octet-stream without guessing from extension",
			name:      "users/alice/ct-5-" + id + ".png",
			metaJSON:  `{}`,
			part2Type: "",
			wantType:  "application/octet-stream",
		},
		{
			label:     "fallback to application/octet-stream when both empty",
			name:      "users/alice/ct-6-" + id + ".html",
			metaJSON:  `{"contentType":""}`,
			part2Type: "",
			wantType:  "application/octet-stream",
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			data := fbSDKUploadRandBytes(64)
			rec := e.upload(e.alias, tc.name, "Firebase "+e.alice, tc.metaJSON, tc.part2Type, data)
			up := e.parseJSON(t, rec, http.StatusOK)

			if up["contentType"] != tc.wantType {
				t.Errorf("upload response contentType = %#v, want %q", up["contentType"], tc.wantType)
			}
			// Rules must have received the resolved contentType.
			req := e.authz.last()
			if req.Action != "writeObject" {
				t.Errorf("rules action = %q, want writeObject", req.Action)
			}
			if got := req.Resource.Properties["contentType"]; got != tc.wantType {
				t.Errorf("rules resource.contentType = %#v, want %q", got, tc.wantType)
			}
			// Store and GET must carry the resolved contentType.
			stored, ok := e.store.get(key(e.bucket, tc.name))
			if !ok || stored.ctype != tc.wantType {
				t.Errorf("stored contentType = %q (ok=%v), want %q", stored.ctype, ok, tc.wantType)
			}
			media := e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(tc.name)+"?alt=media", "Firebase "+e.alice, nil, nil)
			if media.Code != http.StatusOK || media.Header().Get("Content-Type") != tc.wantType {
				t.Errorf("GET ?alt=media Content-Type = %q (code %d), want %q", media.Header().Get("Content-Type"), media.Code, tc.wantType)
			}
			getMeta := e.parseJSON(t, e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(tc.name), "Firebase "+e.alice, nil, nil), http.StatusOK)
			if getMeta["contentType"] != tc.wantType {
				t.Errorf("GET metadata contentType = %#v, want %q", getMeta["contentType"], tc.wantType)
			}
			e.checkDownloadToken(t, e.alias, tc.name, fmt.Sprint(up["downloadTokens"]), tc.wantType, data)
			// Event must carry the resolved contentType.
			if got := e.js.last().data.ContentType; got != tc.wantType {
				t.Errorf("event contentType = %q, want %q", got, tc.wantType)
			}
		})
	}
}

func TestUploadFilesWithFirebaseSDKRulesAndAuth(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// 1. Rules check real file size (<= 500), NOT the multipart HTTP envelope size (> 500).
	exact500 := fbSDKUploadRandBytes(500)
	rec := e.upload(e.alias, "small/ok-"+id+".bin", "Firebase "+e.alice, `{"contentType":"application/octet-stream"}`, "", exact500)
	e.parseJSON(t, rec, http.StatusOK)
	rreq := e.authz.last()
	if rreq.Action != "writeObject" || rreq.Resource.ID != "small/ok-"+id+".bin" ||
		rreq.Resource.Properties["size"] != int64(500) || rreq.Context["bucket"] != e.bucket {
		t.Errorf("rules request = %+v, want writeObject size=500 bucket=%q", rreq, e.bucket)
	}

	// 501 bytes violates resource.size <= 500 -> 403, nothing stored, no event.
	beforeCount, beforeEvents := e.store.count(), e.js.len()
	rec = e.upload(e.alias, "small/too-big-"+id+".bin", "Firebase "+e.alice, `{"contentType":"application/octet-stream"}`, "", fbSDKUploadRandBytes(501))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("denied 501-byte upload modified store (%d->%d) or events (%d->%d)", beforeCount, e.store.count(), beforeEvents, e.js.len())
	}

	// 2. Rules check resolved content type on images/.
	rec = e.upload(e.alias, "images/ok-"+id+".png", "Firebase "+e.alice, `{"contentType":"image/png"}`, "text/plain", fbSDKUploadRandBytes(40))
	e.parseJSON(t, rec, http.StatusOK)

	beforeCount, beforeEvents = e.store.count(), e.js.len()
	// Metadata overrides part2 image/png with text/plain -> must be denied by images-only rule.
	rec = e.upload(e.alias, "images/bad-"+id+".png", "Firebase "+e.alice, `{"contentType":"text/plain"}`, "image/png", fbSDKUploadRandBytes(40))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("denied contentType upload modified store or events")
	}

	// 3. Owner and principal checks.
	beforeCount, beforeEvents = e.store.count(), e.js.len()
	for _, tc := range []struct {
		who   string
		authz string
	}{
		{"other user bob", "Firebase " + e.bob},
		{"visitor", ""},
	} {
		rec = e.upload(e.alias, "users/alice/private-"+id+".txt", tc.authz, `{"contentType":"text/plain"}`, "", []byte("nope"))
		e.wantFirebaseError(t, rec, http.StatusForbidden)
	}
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("denied user/visitor upload modified store or events")
	}

	// 4. Write-only user can upload to drop/ even without readObject.
	beforeEvents = e.js.len()
	dropData := []byte("from bob")
	rec = e.upload(e.alias, "drop/note-"+id+".txt", "Firebase "+e.bob, `{"contentType":"text/plain"}`, "", dropData)
	upDrop := e.parseJSON(t, rec, http.StatusOK)
	if _, ok := e.store.get(key(e.bucket, "drop/note-"+id+".txt")); !ok || e.js.len() != beforeEvents+1 {
		t.Errorf("write-only upload did not store or publish event")
	}
	e.checkDownloadToken(t, e.alias, "drop/note-"+id+".txt", fmt.Sprint(upDrop["downloadTokens"]), "text/plain", dropData)

	// 5. Path params (-paths) work for SDK uploads.
	rec = e.upload(e.alias, "tenants/alpha/doc-"+id+".txt", "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("ok"))
	e.parseJSON(t, rec, http.StatusOK)
	beforeCount, beforeEvents = e.store.count(), e.js.len()
	rec = e.upload(e.alias, "tenants/beta/doc-"+id+".txt", "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("no"))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("denied path-param upload modified store or events")
	}

	// 6. Invalid / expired tokens return 401 and store nothing.
	beforeCount, beforeEvents = e.store.count(), e.js.len()
	for _, badAuth := range []string{"Firebase not-a-jwt", "Bearer not-a-jwt", "Firebase " + e.expired, "Bearer " + e.expired} {
		rec = e.upload(e.alias, "public/bad-auth-"+id+".txt", badAuth, `{"contentType":"text/plain"}`, "", []byte("no"))
		e.wantFirebaseError(t, rec, http.StatusUnauthorized)
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("401 missing WWW-Authenticate for %q", badAuth)
		}
	}
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("unauthenticated upload modified store or events")
	}

	// 7. When the rules engine is unavailable, SDK upload returns 503 and stores nothing or leaves existing files intact.
	availName := "open/rules-down-keep-" + id + ".txt"
	availData := []byte("existing before outage " + id)
	upAvail := e.parseJSON(t, e.upload(e.alias, availName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", availData), http.StatusOK)
	availLink := e.checkDownloadToken(t, e.alias, availName, fmt.Sprint(upAvail["downloadTokens"]), "text/plain", availData)

	beforeCount, beforeEvents = e.store.count(), e.js.len()
	e.authz.setErr(fmt.Errorf("%w: rules engine down", rules.ErrUnavailable))
	for _, targetName := range []string{"open/rules-down-new-" + id + ".txt", availName} {
		rec = e.upload(e.alias, targetName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("during outage"))
		e.wantFirebaseError(t, rec, http.StatusServiceUnavailable)
	}
	e.authz.setErr(nil)
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("unavailable rules upload modified store (%d->%d) or events (%d->%d)",
			beforeCount, e.store.count(), beforeEvents, e.js.len())
	}
	if r := e.do(http.MethodGet, availLink, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), availData) {
		t.Errorf("unavailable rules overwrite damaged existing file/link: %d", r.Code)
	}
	// Once rules recover, the same upload succeeds.
	rec = e.upload(e.alias, "open/rules-down-new-"+id+".txt", "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("after outage"))
	e.parseJSON(t, rec, http.StatusOK)
}

func TestUploadFilesWithFirebaseSDKOverwriteAndLinks(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// 1. Create-only folder (evidence/: !context.replaces).
	evName := "evidence/log-" + id + ".txt"
	v1 := []byte("original evidence " + id)
	up1 := e.parseJSON(t, e.upload(e.alias, evName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", v1), http.StatusOK)
	link1 := e.checkDownloadToken(t, e.alias, evName, fmt.Sprint(up1["downloadTokens"]), "text/plain", v1)

	beforeEvents := e.js.len()
	rec := e.upload(e.alias, evName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("tampered"))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if e.js.len() != beforeEvents {
		t.Errorf("refused overwrite emitted an event")
	}
	// Original bytes and link still work.
	if r := e.do(http.MethodGet, link1, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), v1) {
		t.Errorf("after refused overwrite, old link got %d %q, want 200 %q", r.Code, r.Body.String(), v1)
	}

	// 2. Overwrite-only folder (patches/: context.replaces).
	patchName := "patches/cfg-" + id + ".txt"
	beforeCount, beforeEvents := e.store.count(), e.js.len()
	rec = e.upload(e.alias, patchName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("new"))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("refused create on overwrite-only folder changed store or events")
	}
	// Seed existing file, verify its link, then overwrite via SDK.
	seedV1 := []byte("seeded-v1-" + id)
	e.store.seed(key(e.bucket, patchName), "text/plain", "gen-seed-"+id, seedV1)
	getSeed := e.parseJSON(t, e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(patchName), "Firebase "+e.alice, nil, nil), http.StatusOK)
	seedLink := e.checkDownloadToken(t, e.alias, patchName, fmt.Sprint(getSeed["downloadTokens"]), "text/plain", seedV1)

	patchV2 := []byte("patched-v2-" + id)
	upPatch := e.parseJSON(t, e.upload(e.alias, patchName, "Firebase "+e.alice, `{"contentType":"application/json"}`, "", patchV2), http.StatusOK)
	newPatchLink := e.checkDownloadToken(t, e.alias, patchName, fmt.Sprint(upPatch["downloadTokens"]), "application/json", patchV2)
	if newPatchLink == seedLink {
		t.Errorf("overwrite kept the same download link")
	}
	// Old link must stop working for visitor (GET, HEAD, Range).
	e.wantFirebaseError(t, e.do(http.MethodGet, seedLink, "", nil, nil), http.StatusForbidden)
	if r := e.do(http.MethodHead, seedLink, "", nil, nil); r.Code != http.StatusForbidden {
		t.Errorf("old link HEAD after overwrite = %d, want 403", r.Code)
	}
	e.wantFirebaseError(t, e.do(http.MethodGet, seedLink, "", nil, map[string]string{"Range": "bytes=0-2"}), http.StatusForbidden)

	// 3. Overwrite in open/ (including overwriting with the EXACT SAME bytes revokes old link!).
	openName := "open/file-" + id + ".txt"
	bodyA := []byte("version-A-" + id)
	bodyB := []byte("version-B-" + id)
	upA := e.parseJSON(t, e.upload(e.alias, openName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", bodyA), http.StatusOK)
	linkA := e.checkDownloadToken(t, e.alias, openName, fmt.Sprint(upA["downloadTokens"]), "text/plain", bodyA)

	upB := e.parseJSON(t, e.upload(e.alias, openName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", bodyB), http.StatusOK)
	linkB := e.checkDownloadToken(t, e.alias, openName, fmt.Sprint(upB["downloadTokens"]), "text/plain", bodyB)
	e.wantFirebaseError(t, e.do(http.MethodGet, linkA, "", nil, nil), http.StatusForbidden)

	// Re-upload the EXACT SAME bytes (bodyB): must create a new generation and revoke linkB.
	upB2 := e.parseJSON(t, e.upload(e.alias, openName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", bodyB), http.StatusOK)
	if upB2["generation"] == upB["generation"] {
		t.Errorf("same-bytes overwrite reused generation %v", upB["generation"])
	}
	linkB2 := e.checkDownloadToken(t, e.alias, openName, fmt.Sprint(upB2["downloadTokens"]), "text/plain", bodyB)
	e.wantFirebaseError(t, e.do(http.MethodGet, linkB, "", nil, nil), http.StatusForbidden)
	if r := e.do(http.MethodGet, linkB2, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), bodyB) {
		t.Errorf("new link after same-bytes overwrite got %d", r.Code)
	}

	// Replace a nonempty file with zero bytes: must return 200, empty MD5, zero-size event, revoke linkB2, and give a working new link.
	beforeEvents = e.js.len()
	upEmpty := e.parseJSON(t, e.upload(e.alias, openName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte{}), http.StatusOK)
	emptyMD5 := fbSDKUploadMD5([]byte{})
	if upEmpty["size"] != "0" || upEmpty["md5Hash"] != emptyMD5 || upEmpty["generation"] == upB2["generation"] {
		t.Errorf("empty overwrite metadata = %v, want size=0 md5=%q new generation", upEmpty, emptyMD5)
	}
	if req := e.authz.last(); req.Resource.Properties["size"] != int64(0) || req.Context["replaces"] != true {
		t.Errorf("empty overwrite rules request = %+v, want size=0 replaces=true", req)
	}
	if e.js.len() != beforeEvents+1 {
		t.Fatalf("empty overwrite published %d events, want 1", e.js.len()-beforeEvents)
	}
	e.checkFinalizedEvent(t, e.js.last(), e.bucket, openName, 0, "text/plain", emptyMD5, fmt.Sprint(upEmpty["generation"]), event.AuthUser, "alice")
	e.wantFirebaseError(t, e.do(http.MethodGet, linkB2, "", nil, nil), http.StatusForbidden)
	e.checkDownloadToken(t, e.alias, openName, fmt.Sprint(upEmpty["downloadTokens"]), "text/plain", []byte{})

	// 4. Native upload followed by SDK overwrite revokes the native file's link.
	natName := "open/from-native-" + id + ".txt"
	natBody := []byte("native-body-" + id)
	natRec := e.do(http.MethodPut, "/v1/buckets/"+e.bucket+"/objects/"+natName, "Bearer "+e.alice, bytes.NewReader(natBody), map[string]string{
		"Content-Type": "text/plain",
	})
	if natRec.Code != http.StatusCreated {
		t.Fatalf("native PUT got %d %q", natRec.Code, natRec.Body.String())
	}
	getNat := e.parseJSON(t, e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(natName), "Firebase "+e.alice, nil, nil), http.StatusOK)
	natLink := e.checkDownloadToken(t, e.alias, natName, fmt.Sprint(getNat["downloadTokens"]), "text/plain", natBody)

	sdkBody := []byte("sdk-replacement-" + id)
	upSDK := e.parseJSON(t, e.upload(e.alias, natName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", sdkBody), http.StatusOK)
	e.wantFirebaseError(t, e.do(http.MethodGet, natLink, "", nil, nil), http.StatusForbidden)
	e.checkDownloadToken(t, e.alias, natName, fmt.Sprint(upSDK["downloadTokens"]), "text/plain", sdkBody)

	// 5. Concurrent race: file appears between initial Head and Put(onlyNew).
	raceEv := "evidence/raced-" + id + ".txt"
	racedIn := []byte("winner-before-" + id)
	var racedOnce atomic.Bool
	e.store.mu.Lock()
	e.store.beforePut = func(ctx context.Context, k string) {
		if k == key(e.bucket, raceEv) && IsOnlyNew(ctx) && racedOnce.CompareAndSwap(false, true) {
			e.store.seed(k, "text/plain", "gen-winner-"+id, racedIn)
		}
	}
	e.store.mu.Unlock()
	beforeEvents = e.js.len()
	rec = e.upload(e.alias, raceEv, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", []byte("loser"))
	e.wantFirebaseError(t, rec, http.StatusForbidden)
	if stored, ok := e.store.get(key(e.bucket, raceEv)); !ok || !bytes.Equal(stored.data, racedIn) {
		t.Errorf("raced create-only overwrote winner: ok=%v data=%q", ok, stored.data)
	}
	if e.js.len() != beforeEvents {
		t.Errorf("raced refused upload emitted event")
	}

	// Same race on open/ (overwrite allowed): must re-authorize with replaces=true and succeed.
	raceOpen := "open/raced-" + id + ".txt"
	var racedOpenOnce atomic.Bool
	e.store.mu.Lock()
	e.store.beforePut = func(ctx context.Context, k string) {
		if k == key(e.bucket, raceOpen) && IsOnlyNew(ctx) && racedOpenOnce.CompareAndSwap(false, true) {
			e.store.seed(k, "text/plain", "gen-first-"+id, []byte("first"))
		}
	}
	e.store.mu.Unlock()
	wantOver := []byte("overwritten-after-race-" + id)
	upRace := e.parseJSON(t, e.upload(e.alias, raceOpen, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", wantOver), http.StatusOK)
	if stored, ok := e.store.get(key(e.bucket, raceOpen)); !ok || !bytes.Equal(stored.data, wantOver) {
		t.Errorf("raced allowed-overwrite failed to store new bytes")
	}
	e.checkDownloadToken(t, e.alias, raceOpen, fmt.Sprint(upRace["downloadTokens"]), "text/plain", wantOver)
	e.store.mu.Lock()
	e.store.beforePut = nil
	e.store.mu.Unlock()
}

func TestUploadFilesWithFirebaseSDKNameValidation(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// Matching name, empty name, omitted name, and URL-encoded special name all succeed.
	for _, tc := range []struct {
		name     string
		metaJSON string
	}{
		{"users/alice/n1-" + id + ".txt", `{}`},
		{"users/alice/n2-" + id + ".txt", `{"name":""}`},
		{"users/alice/n3-" + id + ".txt", `{"name":"users/alice/n3-` + id + `.txt"}`},
		{"users/alice/n4 " + id + "+#.txt", `{"name":"users/alice/n4 ` + id + `+#.txt"}`},
	} {
		rec := e.upload(e.alias, tc.name, "Firebase "+e.alice, tc.metaJSON, "text/plain", []byte("ok"))
		up := e.parseJSON(t, rec, http.StatusOK)
		if up["name"] != tc.name {
			t.Errorf("name = %#v, want %q", up["name"], tc.name)
		}
	}

	// Trailing space in query name must not be trimmed: song.txt and "song.txt " are distinct objects.
	songName := "users/alice/song-" + id + ".txt"
	songData := []byte("original song " + id)
	upSong := e.parseJSON(t, e.upload(e.alias, songName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", songData), http.StatusOK)
	songLink := e.checkDownloadToken(t, e.alias, songName, fmt.Sprint(upSong["downloadTokens"]), "text/plain", songData)

	trailName := songName + " "
	trailData := []byte("trailing space song " + id)
	beforeTrailEvents := e.js.len()
	upTrail := e.parseJSON(t, e.upload(e.alias, trailName, "Firebase "+e.alice, `{}`, "text/plain", trailData), http.StatusOK)
	if upTrail["name"] != trailName {
		t.Errorf("trailing-space upload name = %#v, want %q", upTrail["name"], trailName)
	}
	if origObj, ok := e.store.get(key(e.bucket, songName)); !ok || !bytes.Equal(origObj.data, songData) {
		t.Errorf("original %q was altered by trailing-space upload: ok=%v data=%q", songName, ok, origObj.data)
	}
	if trailObj, ok := e.store.get(key(e.bucket, trailName)); !ok || !bytes.Equal(trailObj.data, trailData) {
		t.Errorf("trailing-space %q not stored distinctly: ok=%v data=%q", trailName, ok, trailObj.data)
	}
	if r := e.do(http.MethodGet, songLink, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), songData) {
		t.Errorf("original link after trailing-space upload got %d %q, want 200 %q", r.Code, r.Body.String(), songData)
	}
	e.checkDownloadToken(t, e.alias, trailName, fmt.Sprint(upTrail["downloadTokens"]), "text/plain", trailData)
	if e.js.len() != beforeTrailEvents+1 {
		t.Fatalf("trailing-space upload published %d events, want 1", e.js.len()-beforeTrailEvents)
	}
	e.checkFinalizedEvent(t, e.js.last(), e.bucket, trailName, int64(len(trailData)), "text/plain", fbSDKUploadMD5(trailData), fmt.Sprint(upTrail["generation"]), event.AuthUser, "alice")

	// Mismatched metadata name -> 400, nothing stored under either name.
	beforeCount, beforeEvents := e.store.count(), e.js.len()
	for _, tc := range []struct {
		queryName string
		metaName  string
	}{
		{"users/alice/a-" + id + ".txt", "users/alice/other-" + id + ".txt"},
		{"users/alice/case-" + id + ".txt", "users/alice/CASE-" + id + ".txt"},
		{"users/alice/slash-" + id + ".txt", "/users/alice/slash-" + id + ".txt"},
		{"users/alice/space " + id + ".txt", "users%2Falice%2Fspace%20" + id + ".txt"},
		{"users/alice/trail-" + id + ".txt ", "users/alice/trail-" + id + ".txt"},
	} {
		metaJSON, _ := json.Marshal(map[string]string{"name": tc.metaName, "contentType": "text/plain"})
		rec := e.upload(e.alias, tc.queryName, "Firebase "+e.alice, string(metaJSON), "text/plain", []byte("no"))
		e.wantFirebaseError(t, rec, http.StatusBadRequest)
	}

	// Missing, empty, duplicate, or invalid query name -> 400, even when metadata names a file.
	boundary := "bnd-" + id
	validBody := func(meta string) []byte {
		return fbSDKUploadMultipartBody(boundary, "application/json", meta, "text/plain", []byte("no"))
	}
	headers := map[string]string{
		"X-Goog-Upload-Protocol": "multipart",
		"Content-Type":           "multipart/related; boundary=" + boundary,
	}
	badTargets := []string{
		"/v0/b/" + e.alias + "/o",
		"/v0/b/" + e.alias + "/o?name=",
		"/v0/b/" + e.alias + "/o?name=users/alice/a.txt&name=users/alice/b.txt",
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("../other/file.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users/../alice/file.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("/users/alice/file.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users/alice/"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users//alice/file.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users/alice/./file.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users/alice/bad\x00name.txt"),
		"/v0/b/" + e.alias + "/o?name=" + fbSDKUploadEscape("users/alice/"+strings.Repeat("a", 1025)),
		"/v0/b/" + e.alias + "/o?name=users%2Falice%2Fbad%ZZ.txt",
		// Name in path instead of query is not a valid upload target.
		"/v0/b/" + e.alias + "/o/" + fbSDKUploadEscape("users/alice/path-"+id+".txt"),
	}
	for _, target := range badTargets {
		meta := `{"name":"users/alice/from-meta-` + id + `.txt"}`
		if strings.Contains(target, "?") && !strings.HasSuffix(target, "name=") && !strings.Contains(target, "&name=") {
			meta = `{}`
		}
		rec := e.do(http.MethodPost, target, "Firebase "+e.alice, bytes.NewReader(validBody(meta)), headers)
		e.wantFirebaseError(t, rec, http.StatusBadRequest)
	}

	// Unknown bucket, internal bucket name, or wrong bucket case -> 404.
	wrongCase := strings.ToUpper(e.alias[:1]) + e.alias[1:]
	for _, badBucket := range []string{"unknown-" + id + ".appspot.com", e.bucket, wrongCase} {
		rec := e.upload(badBucket, "users/alice/x-"+id+".txt", "Firebase "+e.alice, `{}`, "text/plain", []byte("no"))
		e.wantFirebaseError(t, rec, http.StatusNotFound)
	}

	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("invalid name/bucket uploads changed store (%d->%d) or events (%d->%d)",
			beforeCount, e.store.count(), beforeEvents, e.js.len())
	}

	// Without -firebase-buckets, POST /v0/b/... returns 404.
	off := newFBSDKUploadEnv(t, 8<<20, false)
	rec := off.upload(off.alias, "users/alice/off.txt", "Firebase "+off.alice, `{}`, "text/plain", []byte("no"))
	if rec.Code != http.StatusNotFound {
		t.Errorf("without FirebaseBuckets: got %d %q, want 404", rec.Code, rec.Body.String())
	}
}

// fbSDKUploadStreamReader streams a multipart/related upload body of arbitrary size
// in constant memory while computing the file's MD5 and optionally sampling heap memory.
type fbSDKUploadStreamReader struct {
	prefix     []byte
	suffix     []byte
	fileSize   int64
	fileSent   int64
	totalRead  int64
	seed       uint64
	hasher     io.Writer
	md5Hash    interface{ Sum([]byte) []byte }
	phase      int // 0=prefix, 1=file, 2=suffix, 3=done
	pos        int
	sampleAt   int64
	sampled    bool
	onSampleAt func()
}

func newFBSDKUploadStreamReader(boundary, metaJSON, part2Type string, fileSize int64, seed uint64, sampleAt int64, onSample func()) *fbSDKUploadStreamReader {
	var pre bytes.Buffer
	fmt.Fprintf(&pre, "--%s\r\nContent-Type: application/json; charset=utf-8\r\n\r\n%s\r\n--%s\r\n", boundary, metaJSON, boundary)
	if part2Type != "" {
		fmt.Fprintf(&pre, "Content-Type: %s\r\n", part2Type)
	}
	pre.WriteString("\r\n")
	h := md5.New() //nolint:gosec // GCS md5Hash
	return &fbSDKUploadStreamReader{
		prefix:     pre.Bytes(),
		suffix:     []byte("\r\n--" + boundary + "--\r\n"),
		fileSize:   fileSize,
		seed:       seed,
		hasher:     h,
		md5Hash:    h,
		sampleAt:   sampleAt,
		onSampleAt: onSample,
	}
}

func (r *fbSDKUploadStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	switch r.phase {
	case 0:
		n := copy(p, r.prefix[r.pos:])
		r.pos += n
		r.totalRead += int64(n)
		if r.pos == len(r.prefix) {
			r.phase, r.pos = 1, 0
		}
		return n, nil
	case 1:
		rem := r.fileSize - r.fileSent
		if rem <= 0 {
			r.phase, r.pos = 2, 0
			return r.Read(p)
		}
		n := len(p)
		if int64(n) > rem {
			n = int(rem)
		}
		// Fast deterministic pseudo-random bytes avoiding CR/LF boundary accidents.
		s := r.seed
		for i := range n {
			s = s*6364136223846793005 + 1442695040888963407
			p[i] = byte(s >> 56)
		}
		r.seed = s
		_, _ = r.hasher.Write(p[:n])
		r.fileSent += int64(n)
		r.totalRead += int64(n)
		if r.sampleAt > 0 && !r.sampled && r.fileSent >= r.sampleAt {
			r.sampled = true
			if r.onSampleAt != nil {
				r.onSampleAt()
			}
		}
		return n, nil
	case 2:
		n := copy(p, r.suffix[r.pos:])
		r.pos += n
		r.totalRead += int64(n)
		if r.pos == len(r.suffix) {
			r.phase = 3
		}
		return n, nil
	default:
		return 0, io.EOF
	}
}

func fbSDKUploadLiveHeap() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func TestUploadFilesWithFirebaseSDKSizeLimitAndMemory(t *testing.T) {
	id := fbSDKUploadID()

	// 1. Exact -max-size boundary: file == maxSize succeeds even though multipart envelope > maxSize.
	const smallCap = 1024
	small := newFBSDKUploadEnv(t, smallCap, true)

	exactData := fbSDKUploadRandBytes(smallCap)
	exactName := "users/alice/exact-" + id + ".bin"
	up := small.parseJSON(t, small.upload(small.alias, exactName, "Firebase "+small.alice, `{"contentType":"application/octet-stream"}`, "", exactData), http.StatusOK)
	if up["size"] != strconv.Itoa(smallCap) || up["md5Hash"] != fbSDKUploadMD5(exactData) {
		t.Errorf("exact max-size upload mismatch: %v", up)
	}
	linkExact := small.checkDownloadToken(t, small.alias, exactName, fmt.Sprint(up["downloadTokens"]), "application/octet-stream", exactData)

	// maxSize + 1 -> 413, nothing stored, no event.
	beforeCount, beforeEvents := small.store.count(), small.js.len()
	rec := small.upload(small.alias, "users/alice/over-"+id+".bin", "Firebase "+small.alice, `{"contentType":"application/octet-stream"}`, "", fbSDKUploadRandBytes(smallCap+1))
	small.wantFirebaseError(t, rec, http.StatusRequestEntityTooLarge)
	if small.store.count() != beforeCount || small.js.len() != beforeEvents {
		t.Errorf("over-limit upload modified store or events")
	}

	// Overwriting an existing file with > maxSize -> 413, old file and link stay intact.
	rec = small.upload(small.alias, exactName, "Firebase "+small.alice, `{"contentType":"application/octet-stream"}`, "", fbSDKUploadRandBytes(smallCap+1))
	small.wantFirebaseError(t, rec, http.StatusRequestEntityTooLarge)
	if r := small.do(http.MethodGet, linkExact, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), exactData) {
		t.Errorf("413 overwrite damaged existing file or link: %d", r.Code)
	}

	// Streaming a 24 MiB body when maxSize is 64 KiB must return 413 without holding the body in memory or storing anything.
	capped := newFBSDKUploadEnv(t, 64<<10, true)
	capBoundary := "cap-" + id
	capBaseline := fbSDKUploadLiveHeap()
	var capPeakDelta uint64
	hugeStream := newFBSDKUploadStreamReader(capBoundary, `{"contentType":"application/octet-stream"}`, "", 24<<20, 42, 20<<20, func() {
		if live := fbSDKUploadLiveHeap(); live > capBaseline {
			capPeakDelta = live - capBaseline
		}
	})
	rec = capped.do(http.MethodPost, "/v0/b/"+capped.alias+"/o?name="+fbSDKUploadEscape("large/huge-"+id+".bin"),
		"Firebase "+capped.alice, hugeStream, map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + capBoundary,
		})
	capped.wantFirebaseError(t, rec, http.StatusRequestEntityTooLarge)
	if capPeakDelta > 8<<20 {
		t.Errorf("413 handler held too much memory (%d MiB) for oversized upload", capPeakDelta>>20)
	}
	if capped.store.count() != 0 || capped.js.len() != 0 {
		t.Errorf("413 stream stored object or published event")
	}

	// 2. Large file (48 MiB) must succeed without ever holding the whole file in memory.
	const fileSize = 48 << 20
	const maxLiveDelta = 16 << 20
	large := newFBSDKUploadEnv(t, 64<<20, true)
	large.store.discardData = true

	var seedBytes [8]byte
	_, _ = rand.Read(seedBytes[:])
	var seed uint64
	for _, b := range seedBytes {
		seed = (seed << 8) | uint64(b)
	}
	if seed == 0 {
		seed = 1
	}

	baseline := fbSDKUploadLiveHeap()
	var (
		mu             sync.Mutex
		peakDelta      uint64
		peakCheckpoint string
		checkpoints    int
	)
	recordHeap := func(where string) {
		live := fbSDKUploadLiveHeap()
		var delta uint64
		if live > baseline {
			delta = live - baseline
		}
		mu.Lock()
		defer mu.Unlock()
		checkpoints++
		if delta > peakDelta {
			peakDelta = delta
			peakCheckpoint = where
		}
	}

	large.authz.onEval = func(rules.Request) {
		recordHeap("Authorizer.Evaluate")
	}
	large.store.onPutStart = func(string, int64) {
		recordHeap("Blobs.PutGeneration")
	}

	bnd := "large-" + id
	stream := newFBSDKUploadStreamReader(bnd, `{"contentType":"application/octet-stream"}`, "", fileSize, seed, 40<<20, func() {
		recordHeap("request body read at 40 MiB")
	})
	largeName := "large/big-" + id + ".bin"
	largeReq := httptest.NewRequest(http.MethodPost, "http://files.example/v0/b/"+large.alias+"/o?name="+fbSDKUploadEscape(largeName), stream)
	largeReq.ContentLength = int64(len(stream.prefix)) + fileSize + int64(len(stream.suffix))
	largeReq.Header.Set("Authorization", "Firebase "+large.alice)
	largeReq.Header.Set("X-Goog-Upload-Protocol", "multipart")
	largeReq.Header.Set("Content-Type", "multipart/related; boundary="+bnd)
	rec = httptest.NewRecorder()
	large.handler.ServeHTTP(rec, largeReq)
	upLarge := large.parseJSON(t, rec, http.StatusOK)

	wantMD5 := base64.StdEncoding.EncodeToString(stream.md5Hash.Sum(nil))
	if upLarge["size"] != strconv.FormatInt(fileSize, 10) || upLarge["md5Hash"] != wantMD5 {
		t.Errorf("large upload metadata = %v, want size=%d md5=%q", upLarge, fileSize, wantMD5)
	}
	if large.authz.last().Resource.Properties["size"] != int64(fileSize) {
		t.Errorf("rules size = %#v, want %d", large.authz.last().Resource.Properties["size"], fileSize)
	}
	if large.js.len() != 1 || large.js.last().data.Size != fileSize || large.js.last().data.MD5Hash != wantMD5 {
		t.Errorf("large upload event mismatch: %+v", large.js.last().data)
	}
	if checkpoints < 3 {
		t.Errorf("expected all 3 memory checkpoints to run, got %d", checkpoints)
	}
	if peakDelta > maxLiveDelta {
		t.Errorf("service held too much memory during 48 MiB upload: live heap delta %d MiB at %s (limit %d MiB)",
			peakDelta>>20, peakCheckpoint, maxLiveDelta>>20)
	}
}

func TestUploadFilesWithFirebaseSDKMalformedRequests(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// Seed an existing file so we verify malformed overwrite attempts leave it untouched.
	existingName := "open/keep-" + id + ".txt"
	existingData := []byte("do not touch " + id)
	upKeep := e.parseJSON(t, e.upload(e.alias, existingName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", existingData), http.StatusOK)
	keepLink := e.checkDownloadToken(t, e.alias, existingName, fmt.Sprint(upKeep["downloadTokens"]), "text/plain", existingData)

	bnd := "mal-" + id
	goodBody := fbSDKUploadMultipartBody(bnd, "application/json", `{"contentType":"text/plain"}`, "text/plain", []byte("hello"))

	cases := []struct {
		label   string
		headers map[string]string
		body    []byte
	}{
		{
			label:   "missing X-Goog-Upload-Protocol",
			headers: map[string]string{"Content-Type": "multipart/related; boundary=" + bnd},
			body:    goodBody,
		},
		{
			label:   "resumable protocol not multipart",
			headers: map[string]string{"X-Goog-Upload-Protocol": "resumable", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    goodBody,
		},
		{
			label:   "raw protocol not multipart",
			headers: map[string]string{"X-Goog-Upload-Protocol": "raw", "Content-Type": "application/octet-stream"},
			body:    []byte("raw bytes"),
		},
		{
			label:   "non-multipart Content-Type",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "application/json"},
			body:    []byte(`{}`),
		},
		{
			label:   "multipart/form-data instead of multipart/related",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/form-data; boundary=" + bnd},
			body:    goodBody,
		},
		{
			label:   "multipart/mixed instead of multipart/related",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/mixed; boundary=" + bnd},
			body:    goodBody,
		},
		{
			label:   "multipart/alternative instead of multipart/related",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/alternative; boundary=" + bnd},
			body:    goodBody,
		},
		{
			label:   "missing boundary parameter",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related"},
			body:    goodBody,
		},
		{
			label:   "empty body",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    nil,
		},
		{
			label:   "zero parts",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "--\r\n"),
		},
		{
			label:   "only one part",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "--\r\n"),
		},
		{
			label:   "three parts",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body: []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n" +
				"--" + bnd + "\r\nContent-Type: text/plain\r\n\r\nhello\r\n" +
				"--" + bnd + "\r\nContent-Type: text/plain\r\n\r\nextra\r\n" +
				"--" + bnd + "--\r\n"),
		},
		{
			label:   "truncated inside part 1",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{\"contentType\":\"text/"),
		},
		{
			label:   "truncated after part 1 without part 2",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "\r\n"),
		},
		{
			label:   "truncated inside part 2 missing closing boundary",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "\r\nContent-Type: text/plain\r\n\r\npartial data"),
		},
		{
			label:   "truncated mid closing boundary",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "\r\nContent-Type: text/plain\r\n\r\ndata\r\n--" + bnd[:len(bnd)/2]),
		},
		{
			label:   "malformed third part after part 2",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "\r\nContent-Type: text/plain\r\n\r\ndata\r\n--" + bnd + "\r\nnot-a-header\r\n\r\n"),
		},
		{
			label:   "metadata not JSON",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `not valid json`, "text/plain", []byte("data")),
		},
		{
			label:   "metadata empty",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", ``, "text/plain", []byte("data")),
		},
		{
			label:   "metadata JSON array",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `[]`, "text/plain", []byte("data")),
		},
		{
			label:   "metadata JSON string",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `"hello"`, "text/plain", []byte("data")),
		},
		{
			label:   "metadata JSON null",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `null`, "text/plain", []byte("data")),
		},
		{
			label:   "metadata trailing garbage",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `{}{}`, "text/plain", []byte("data")),
		},
		{
			label:   "metadata wrong field type",
			headers: map[string]string{"X-Goog-Upload-Protocol": "multipart", "Content-Type": "multipart/related; boundary=" + bnd},
			body:    fbSDKUploadMultipartBody(bnd, "application/json", `{"contentType":123}`, "text/plain", []byte("data")),
		},
	}

	beforeCount, beforeEvents := e.store.count(), e.js.len()
	for i, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			// Test both a fresh name and attempting to overwrite existingName.
			for _, name := range []string{fmt.Sprintf("open/bad-%d-%s.txt", i, id), existingName} {
				target := "/v0/b/" + fbSDKUploadEscape(e.alias) + "/o?name=" + fbSDKUploadEscape(name)
				rec := e.do(http.MethodPost, target, "Firebase "+e.alice, bytes.NewReader(tc.body), tc.headers)
				e.wantFirebaseError(t, rec, http.StatusBadRequest)
			}
		})
	}
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("malformed uploads changed store (%d->%d) or events (%d->%d)",
			beforeCount, e.store.count(), beforeEvents, e.js.len())
	}
	if r := e.do(http.MethodGet, keepLink, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), existingData) {
		t.Errorf("malformed uploads damaged existing file/link: %d", r.Code)
	}
}

func TestUploadFilesWithFirebaseSDKBytesBoundariesAndEmpty(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// 1. Boundary lookalikes inside file content must arrive intact.
	bnd := "fbBound-" + id
	var lookalike bytes.Buffer
	lookalike.WriteString("--" + bnd + "suffix\r\n")
	lookalike.WriteString("middle\r\n--" + bnd + "extra\r\n")
	lookalike.WriteString("short\r\n--" + bnd[:len(bnd)-1] + "\r\n")
	lookalike.WriteString("one-dash\r\n-" + bnd + "\r\n")
	lookalike.WriteString("not-at-sol--" + bnd + "\r\n")
	lookalike.WriteString("wrong-case\r\n--" + strings.ToUpper(bnd) + "\r\n")
	lookalike.WriteString("single-dash-suffix\r\n--" + bnd + "-extra\r\n")
	lookalike.WriteString("close-prefix\r\n--" + bnd + "--extra\r\nafter-close-prefix-" + id + "\r\n")
	lookalike.WriteString("triple-dash\r\n--" + bnd + "---\r\nafter-triple-dash-" + id + "\r\n")
	lookalike.Write(fbSDKUploadRandBytes(97))
	lookalikeBytes := lookalike.Bytes()

	beforeLookEvents := e.js.len()
	body := fbSDKUploadMultipartBody(bnd, "application/json; charset=utf-8", `{"contentType":"application/octet-stream"}`, "application/octet-stream", lookalikeBytes)
	lookName := "users/alice/lookalike-" + id + ".bin"
	rec := e.do(http.MethodPost, "/v0/b/"+e.alias+"/o?name="+fbSDKUploadEscape(lookName), "Firebase "+e.alice, bytes.NewReader(body), map[string]string{
		"X-Goog-Upload-Protocol": "multipart",
		"Content-Type":           "multipart/related; boundary=" + bnd,
	})
	up := e.parseJSON(t, rec, http.StatusOK)
	wantLookMD5 := fbSDKUploadMD5(lookalikeBytes)
	if up["size"] != strconv.Itoa(len(lookalikeBytes)) || up["md5Hash"] != wantLookMD5 {
		t.Errorf("lookalike upload size/md5 mismatch: %v", up)
	}
	if e.js.len() != beforeLookEvents+1 || e.js.last().data.Size != int64(len(lookalikeBytes)) || e.js.last().data.MD5Hash != wantLookMD5 {
		t.Errorf("lookalike upload event mismatch: %+v", e.js.last().data)
	}
	e.checkDownloadToken(t, e.alias, lookName, fmt.Sprint(up["downloadTokens"]), "application/octet-stream", lookalikeBytes)
	if media := e.do(http.MethodGet, "/v0/b/"+e.alias+"/o/"+fbSDKUploadEscape(lookName)+"?alt=media", "Firebase "+e.alice, nil, nil); media.Code != http.StatusOK || !bytes.Equal(media.Body.Bytes(), lookalikeBytes) {
		t.Errorf("lookalike GET ?alt=media got %d (%d bytes), want 200 (%d bytes)", media.Code, media.Body.Len(), len(lookalikeBytes))
	}

	// 1b. Complete multipart body ending right at --boundary-- (no trailing CRLF) must succeed.
	for _, tc := range []struct {
		label string
		name  string
		ctype string
		data  []byte
	}{
		{"nonempty ending at closing dashes", "users/alice/eof-data-" + id + ".bin", "application/octet-stream", append([]byte("eof-"), fbSDKUploadRandBytes(131)...)},
		{"empty ending at closing dashes", "users/alice/eof-empty-" + id + ".txt", "text/plain", []byte{}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			beforeEvents := e.js.len()
			eofBnd := "eofBnd-" + fbSDKUploadID()
			eofBody := fbSDKUploadMultipartBodyTail(eofBnd, "application/json; charset=utf-8", fmt.Sprintf(`{"contentType":%q}`, tc.ctype), tc.ctype, tc.data, "")
			rec := e.do(http.MethodPost, "/v0/b/"+e.alias+"/o?name="+fbSDKUploadEscape(tc.name), "Firebase "+e.alice, bytes.NewReader(eofBody), map[string]string{
				"X-Goog-Upload-Protocol": "multipart",
				"Content-Type":           "multipart/related; boundary=" + eofBnd,
			})
			upEOF := e.parseJSON(t, rec, http.StatusOK)
			wantMD5 := fbSDKUploadMD5(tc.data)
			if upEOF["name"] != tc.name || upEOF["size"] != strconv.Itoa(len(tc.data)) || upEOF["md5Hash"] != wantMD5 || upEOF["contentType"] != tc.ctype {
				t.Errorf("EOF-closed upload metadata = %v, want size=%d md5=%q type=%q", upEOF, len(tc.data), wantMD5, tc.ctype)
			}
			if e.js.len() != beforeEvents+1 {
				t.Fatalf("EOF-closed upload published %d events, want 1", e.js.len()-beforeEvents)
			}
			e.checkFinalizedEvent(t, e.js.last(), e.bucket, tc.name, int64(len(tc.data)), tc.ctype, wantMD5, fmt.Sprint(upEOF["generation"]), event.AuthUser, "alice")
			e.checkDownloadToken(t, e.alias, tc.name, fmt.Sprint(upEOF["downloadTokens"]), tc.ctype, tc.data)
		})
	}

	// 2. All 256 byte values and edge line endings arrive byte-for-byte intact.
	all256 := make([]byte, 256)
	for i := range all256 {
		all256[i] = byte(i)
	}
	all256 = append(all256, fbSDKUploadRandBytes(129)...)

	byteCases := []struct {
		label string
		name  string
		data  []byte
		ctype string
	}{
		{"all 256 byte values", "users/alice/all256-" + id + ".bin", all256, "application/octet-stream"},
		{"starts and ends with CRLF", "users/alice/crlf-" + id + ".txt", []byte("\r\nhello\r\nworld\r\n"), "text/plain"},
		{"ends with LF", "users/alice/lf-" + id + ".txt", []byte("line1\nline2\n"), "text/plain"},
		{"only CRLF", "users/alice/only-crlf-" + id + ".bin", []byte("\r\n"), "application/octet-stream"},
		{"only NUL bytes", "users/alice/nuls-" + id + ".bin", []byte{0, 0, 0, 0, 0}, "application/octet-stream"},
		{"empty file explicit type", "users/alice/empty1-" + id + ".txt", []byte{}, "text/plain"},
		{"empty file default type", "users/alice/empty2-" + id + ".bin", []byte{}, "application/octet-stream"},
	}

	for _, tc := range byteCases {
		t.Run(tc.label, func(t *testing.T) {
			meta := `{}`
			if tc.label != "empty file default type" {
				meta = fmt.Sprintf(`{"contentType":%q}`, tc.ctype)
			}
			beforeEvents := e.js.len()
			rec := e.upload(e.alias, tc.name, "Firebase "+e.alice, meta, "", tc.data)
			up := e.parseJSON(t, rec, http.StatusOK)
			wantMD5 := fbSDKUploadMD5(tc.data)
			if up["size"] != strconv.Itoa(len(tc.data)) || up["md5Hash"] != wantMD5 || up["contentType"] != tc.ctype {
				t.Errorf("got %v, want size=%d md5=%q type=%q", up, len(tc.data), wantMD5, tc.ctype)
			}
			if e.authz.last().Resource.Properties["size"] != int64(len(tc.data)) {
				t.Errorf("rules saw size %#v, want %d", e.authz.last().Resource.Properties["size"], len(tc.data))
			}
			if e.js.len() != beforeEvents+1 || e.js.last().data.Size != int64(len(tc.data)) || e.js.last().data.MD5Hash != wantMD5 {
				t.Errorf("event mismatch for %s", tc.label)
			}
			e.checkDownloadToken(t, e.alias, tc.name, fmt.Sprint(up["downloadTokens"]), tc.ctype, tc.data)
		})
	}
}

func TestUploadFilesWithFirebaseSDKUnsupportedMetadata(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	id := fbSDKUploadID()

	// Empty values and null values for all five fields must be accepted, with or without metadata contentType.
	for i, tc := range []struct {
		metaJSON  string
		part2Type string
	}{
		{`{"contentType":"text/plain","metadata":{},"cacheControl":"","contentDisposition":"","contentEncoding":"","contentLanguage":""}`, ""},
		{`{"contentType":"text/plain","metadata":null,"cacheControl":null,"contentDisposition":null,"contentEncoding":null,"contentLanguage":null}`, ""},
		{`{"metadata":{},"cacheControl":"","contentDisposition":"","contentEncoding":"","contentLanguage":""}`, "text/plain"},
	} {
		name := fmt.Sprintf("open/empty-meta-%d-%s.txt", i, id)
		data := []byte("allowed-" + id)
		up := e.parseJSON(t, e.upload(e.alias, name, "Firebase "+e.alice, tc.metaJSON, tc.part2Type, data), http.StatusOK)
		e.checkDownloadToken(t, e.alias, name, fmt.Sprint(up["downloadTokens"]), "text/plain", data)
	}

	// Seed an existing file to confirm refused unsupported metadata does not overwrite it.
	keepName := "open/meta-keep-" + id + ".txt"
	keepData := []byte("original-" + id)
	upKeep := e.parseJSON(t, e.upload(e.alias, keepName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "", keepData), http.StatusOK)
	keepLink := e.checkDownloadToken(t, e.alias, keepName, fmt.Sprint(upKeep["downloadTokens"]), "text/plain", keepData)

	unsupported := []struct {
		label     string
		field     string
		metaJSON  string
		part2Type string
	}{
		{"metadata with contentType", "metadata", fmt.Sprintf(`{"contentType":"text/plain","metadata":{"author":"alice-%s"}}`, id), "text/plain"},
		{"metadata empty-value key with contentType", "metadata", `{"contentType":"text/plain","metadata":{"flag":""}}`, "text/plain"},
		{"cacheControl with contentType", "cacheControl", `{"contentType":"text/plain","cacheControl":"public, max-age=3600"}`, "text/plain"},
		{"contentDisposition with contentType", "contentDisposition", `{"contentType":"text/plain","contentDisposition":"attachment; filename=\"doc.txt\""}`, "text/plain"},
		{"contentEncoding with contentType", "contentEncoding", `{"contentType":"text/plain","contentEncoding":"gzip"}`, "text/plain"},
		{"contentLanguage with contentType", "contentLanguage", `{"contentType":"text/plain","contentLanguage":"en-US"}`, "text/plain"},
		{"metadata alone with part2 type", "metadata", fmt.Sprintf(`{"metadata":{"author":"alice-%s"}}`, id), "text/plain"},
		{"metadata empty-value key alone with part2 type", "metadata", `{"metadata":{"flag":""}}`, "text/plain"},
		{"cacheControl alone with part2 type", "cacheControl", `{"cacheControl":"public, max-age=3600"}`, "text/plain"},
		{"contentDisposition alone with part2 type", "contentDisposition", `{"contentDisposition":"attachment; filename=\"doc.txt\""}`, "text/plain"},
		{"contentEncoding alone with part2 type", "contentEncoding", `{"contentEncoding":"gzip"}`, "text/plain"},
		{"contentLanguage alone with part2 type", "contentLanguage", `{"contentLanguage":"en-US"}`, "text/plain"},
		{"cacheControl alone without part2 type", "cacheControl", `{"cacheControl":"no-cache"}`, ""},
	}

	beforeCount, beforeEvents := e.store.count(), e.js.len()
	for i, tc := range unsupported {
		t.Run(tc.label, func(t *testing.T) {
			for _, name := range []string{fmt.Sprintf("open/unsup-%d-%s.txt", i, id), keepName} {
				rec := e.upload(e.alias, name, "Firebase "+e.alice, tc.metaJSON, tc.part2Type, []byte("rejected"))
				msg := e.wantFirebaseError(t, rec, http.StatusBadRequest)
				if !strings.Contains(strings.ToLower(msg), strings.ToLower(tc.field)) {
					t.Errorf("400 error %q does not name unsupported field %q", msg, tc.field)
				}
			}
		})
	}
	if e.store.count() != beforeCount || e.js.len() != beforeEvents {
		t.Errorf("unsupported metadata uploads changed store (%d->%d) or events (%d->%d)",
			beforeCount, e.store.count(), beforeEvents, e.js.len())
	}
	if r := e.do(http.MethodGet, keepLink, "", nil, nil); r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), keepData) {
		t.Errorf("unsupported metadata upload damaged existing file: %d", r.Code)
	}
}

func TestUploadFilesWithFirebaseSDKNativeUnchanged(t *testing.T) {
	e := newFBSDKUploadEnv(t, 1024, true)
	id := fbSDKUploadID()
	name := "users/alice/native-" + id + ".txt"
	data := []byte("native upload " + id)

	// Native PUT returns 201, emits finalized event, does NOT include downloadTokens.
	beforeEvents := e.js.len()
	rec := e.do(http.MethodPut, "/v1/buckets/"+e.bucket+"/objects/"+name, "Bearer "+e.alice, bytes.NewReader(data), map[string]string{
		"Content-Type": "text/plain",
	})
	out := e.parseJSON(t, rec, http.StatusCreated)
	if _, hasTok := out["downloadTokens"]; hasTok {
		t.Errorf("native upload unexpectedly returned downloadTokens: %v", out)
	}
	if out["size"] != float64(len(data)) || out["contentType"] != "text/plain" || out["md5Hash"] != fbSDKUploadMD5(data) {
		t.Errorf("native upload body = %v", out)
	}
	if e.js.len() != beforeEvents+1 {
		t.Fatalf("native upload events = %d, want 1", e.js.len()-beforeEvents)
	}
	e.checkFinalizedEvent(t, e.js.last(), e.bucket, name, int64(len(data)), "text/plain", fbSDKUploadMD5(data), fmt.Sprint(out["generation"]), event.AuthUser, "alice")

	// Native If-None-Match: * returns 412 on existing file.
	rec = e.do(http.MethodPut, "/v1/buckets/"+e.bucket+"/objects/"+name, "Bearer "+e.alice, bytes.NewReader([]byte("dup")), map[string]string{
		"Content-Type":  "text/plain",
		"If-None-Match": "*",
	})
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("native If-None-Match: * got %d, want 412", rec.Code)
	}

	// Native GET returns 307 and ?alt=url returns 200.
	if r := e.do(http.MethodGet, "/v1/buckets/"+e.bucket+"/objects/"+name, "Bearer "+e.alice, nil, nil); r.Code != http.StatusTemporaryRedirect {
		t.Errorf("native GET got %d, want 307", r.Code)
	}
	if r := e.do(http.MethodGet, "/v1/buckets/"+e.bucket+"/objects/"+name+"?alt=url", "Bearer "+e.alice, nil, nil); r.Code != http.StatusOK {
		t.Errorf("native GET ?alt=url got %d, want 200", r.Code)
	}

	// Native DELETE returns 200 and revokes SDK download link.
	getMeta := e.parseJSON(t, e.do(http.MethodGet, "/v0/b/"+e.alias+"/o/"+fbSDKUploadEscape(name), "Firebase "+e.alice, nil, nil), http.StatusOK)
	link := e.checkDownloadToken(t, e.alias, name, fmt.Sprint(getMeta["downloadTokens"]), "text/plain", data)
	if r := e.do(http.MethodDelete, "/v1/buckets/"+e.bucket+"/objects/"+name, "Bearer "+e.alice, nil, nil); r.Code != http.StatusOK {
		t.Errorf("native DELETE got %d, want 200", r.Code)
	}
	e.wantFirebaseError(t, e.do(http.MethodGet, link, "", nil, nil), http.StatusForbidden)
}

func TestUploadFilesWithFirebaseSDKDemo(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	// Fixed friendly alias for deterministic demo output.
	e.api.FirebaseBuckets["shop.appspot.com"] = e.bucket
	e.handler = e.api.Handler()

	name := "flyers/jazz.txt"
	boundary := "demo-boundary"
	upload := func(text string) *httptest.ResponseRecorder {
		body := fbSDKUploadMultipartBody(boundary, "application/json; charset=utf-8", `{"contentType":"text/plain"}`, "text/plain", []byte(text))
		return e.do(http.MethodPost, "/v0/b/shop.appspot.com/o?name="+fbSDKUploadEscape(name), "Firebase "+e.alice, bytes.NewReader(body), map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + boundary,
		})
	}

	fmt.Println("> POST /v0/b/shop.appspot.com/o?name=flyers%2Fjazz.txt (X-Goog-Upload-Protocol: multipart)")
	r1 := upload("Jazz on Friday")
	var m1 map[string]any
	_ = json.Unmarshal(r1.Body.Bytes(), &m1)
	tok1, _ := m1["downloadTokens"].(string)
	first1, _, _ := strings.Cut(tok1, ",")
	if r1.Code == http.StatusOK {
		fmt.Printf("HTTP %d, %v (%v bytes, %v, downloadTokens=%v)\n", r1.Code, m1["name"], m1["size"], m1["contentType"], first1 != "")
	} else {
		fmt.Printf("HTTP %d (upload refused)\n", r1.Code)
	}
	if r1.Code != http.StatusOK || m1["name"] != name || m1["size"] != "14" || m1["contentType"] != "text/plain" || first1 == "" {
		t.Fatalf("first upload got %d %q", r1.Code, r1.Body.String())
	}

	link1 := "/v0/b/shop.appspot.com/o/" + fbSDKUploadEscape(name) + "?alt=media&token=" + fbSDKUploadEscape(first1)
	g1 := e.do(http.MethodGet, link1, "", nil, nil)
	fmt.Printf("> GET download link as visitor -> HTTP %d %q\n", g1.Code, g1.Body.String())
	if g1.Code != http.StatusOK || g1.Body.String() != "Jazz on Friday" {
		t.Fatalf("download via first link got %d %q", g1.Code, g1.Body.String())
	}

	fmt.Println("> POST /v0/b/shop.appspot.com/o?name=flyers%2Fjazz.txt (overwrite)")
	r2 := upload("Jazz on Sunday")
	var m2 map[string]any
	_ = json.Unmarshal(r2.Body.Bytes(), &m2)
	tok2, _ := m2["downloadTokens"].(string)
	first2, _, _ := strings.Cut(tok2, ",")
	link2 := "/v0/b/shop.appspot.com/o/" + fbSDKUploadEscape(name) + "?alt=media&token=" + fbSDKUploadEscape(first2)
	oldAfter := e.do(http.MethodGet, link1, "", nil, nil)
	newAfter := e.do(http.MethodGet, link2, "", nil, nil)
	fmt.Printf("HTTP %d; old link -> HTTP %d, new link -> HTTP %d %q\n", r2.Code, oldAfter.Code, newAfter.Code, newAfter.Body.String())
	if r2.Code != http.StatusOK || first2 == "" || first2 == first1 || oldAfter.Code != http.StatusForbidden || newAfter.Code != http.StatusOK || newAfter.Body.String() != "Jazz on Sunday" {
		t.Fatalf("overwrite failed: r2=%d old=%d new=%d %q", r2.Code, oldAfter.Code, newAfter.Code, newAfter.Body.String())
	}
}
