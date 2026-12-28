package storage_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
)

const (
	giveADownloadItsNameAccessKey = "test-access-key"
	giveADownloadItsNameSecretKey = "test-secret-key"
	giveADownloadItsNameRegion    = "us-east-1"
	giveADownloadItsNameBucket    = "fb-test-bucket"
)

type giveADownloadItsNameObject struct {
	body        []byte
	contentType string
}

// giveADownloadItsNameS3 is a loopback S3-compatible store that verifies AWS
// SigV4 presigned GET signatures (including response-content-disposition) and
// returns Content-Disposition on valid signed GETs.
type giveADownloadItsNameS3 struct {
	*httptest.Server
	mu         sync.Mutex
	objs       map[string]giveADownloadItsNameObject
	failHead   bool
	lastSigned string
}

func newGiveADownloadItsNameS3(t *testing.T) *giveADownloadItsNameS3 {
	t.Helper()
	s := &giveADownloadItsNameS3{objs: map[string]giveADownloadItsNameObject{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *giveADownloadItsNameS3) put(key, contentType string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key] = giveADownloadItsNameObject{body: bytes.Clone(body), contentType: contentType}
}

func (s *giveADownloadItsNameS3) setFailHead(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failHead = fail
}

func (s *giveADownloadItsNameS3) serve(w http.ResponseWriter, r *http.Request) {
	prefix := "/" + giveADownloadItsNameBucket + "/"
	key, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		http.Error(w, "no such bucket", http.StatusNotFound)
		return
	}
	s.mu.Lock()
	failHead := s.failHead
	obj, exists := s.objs[key]
	s.mu.Unlock()

	if r.Method == http.MethodHead {
		if failHead {
			http.Error(w, "store unavailable", http.StatusInternalServerError)
			return
		}
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", obj.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method == http.MethodGet {
		if !giveADownloadItsNameVerifySigV4(r, giveADownloadItsNameAccessKey, giveADownloadItsNameSecretKey, giveADownloadItsNameRegion) {
			http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
			return
		}
		if !exists {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		s.mu.Lock()
		s.lastSigned = r.URL.RequestURI()
		s.mu.Unlock()
		if disp := r.URL.Query().Get("response-content-disposition"); disp != "" {
			w.Header().Set("Content-Disposition", disp)
		}
		w.Header().Set("Content-Type", obj.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(obj.body)
		return
	}
	http.Error(w, "unsupported", http.StatusMethodNotAllowed)
}

func giveADownloadItsNameEncodeRFC3986(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func giveADownloadItsNameHMAC(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(msg)
	return m.Sum(nil)
}

func giveADownloadItsNameVerifySigV4(r *http.Request, accessKey, secretKey, region string) bool {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return false
	}
	sig := q.Get("X-Amz-Signature")
	amzDate := q.Get("X-Amz-Date")
	cred := q.Get("X-Amz-Credential")
	signedHdrs := q.Get("X-Amz-SignedHeaders")
	if sig == "" || len(amzDate) < 8 || cred == "" || signedHdrs == "" {
		return false
	}
	credParts := strings.Split(cred, "/")
	if len(credParts) != 5 || credParts[0] != accessKey || credParts[2] != region || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return false
	}
	scope := strings.Join(credParts[1:], "/")

	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		ek := giveADownloadItsNameEncodeRFC3986(k)
		for _, v := range vals {
			pairs = append(pairs, kv{ek, giveADownloadItsNameEncodeRFC3986(v)})
		}
	}
	slices.SortFunc(pairs, func(a, b kv) int {
		if a.k != b.k {
			return strings.Compare(a.k, b.k)
		}
		return strings.Compare(a.v, b.v)
	})
	var cq strings.Builder
	for i, p := range pairs {
		if i > 0 {
			cq.WriteByte('&')
		}
		cq.WriteString(p.k)
		cq.WriteByte('=')
		cq.WriteString(p.v)
	}

	var ch strings.Builder
	for name := range strings.SplitSeq(signedHdrs, ";") {
		var val string
		if name == "host" {
			val = r.Host
		} else {
			val = strings.Join(r.Header.Values(name), ",")
		}
		ch.WriteString(name)
		ch.WriteByte(':')
		ch.WriteString(strings.TrimSpace(val))
		ch.WriteByte('\n')
	}

	canon := strings.Join([]string{
		r.Method,
		r.URL.EscapedPath(),
		cq.String(),
		ch.String(),
		signedHdrs,
		"UNSIGNED-PAYLOAD",
	}, "\n")
	canonHash := sha256.Sum256([]byte(canon))
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(canonHash[:]),
	}, "\n")
	kDate := giveADownloadItsNameHMAC([]byte("AWS4"+secretKey), []byte(credParts[1]))
	kRegion := giveADownloadItsNameHMAC(kDate, []byte(region))
	kService := giveADownloadItsNameHMAC(kRegion, []byte("s3"))
	kSigning := giveADownloadItsNameHMAC(kService, []byte("aws4_request"))
	want := hex.EncodeToString(giveADownloadItsNameHMAC(kSigning, []byte(toSign)))
	return hmac.Equal([]byte(sig), []byte(want))
}

type giveADownloadItsNameTokens struct{}

func (giveADownloadItsNameTokens) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("invalid token")
	}
	return raw, nil
}

func giveADownloadItsNameToken(uid string) string {
	b, _ := json.Marshal(caller.Claims{Sub: uid})
	return base64.RawURLEncoding.EncodeToString(b)
}

type giveADownloadItsNameAllowAll struct{}

func (giveADownloadItsNameAllowAll) Evaluate(_ context.Context, _ rules.Request) (rules.Decision, error) {
	return rules.Decision{Allow: true}, nil
}

type giveADownloadItsNameEnv struct {
	s3     *giveADownloadItsNameS3
	srv    *httptest.Server
	client *http.Client
}

func newGiveADownloadItsNameEnv(t *testing.T, ttl time.Duration, publicEndpoint string) *giveADownloadItsNameEnv {
	t.Helper()
	s3srv := newGiveADownloadItsNameS3(t)
	blobs := storage.NewS3(storage.S3Config{
		Endpoint:       s3srv.URL,
		PublicEndpoint: publicEndpoint,
		Region:         giveADownloadItsNameRegion,
		Bucket:         giveADownloadItsNameBucket,
		AccessKey:      giveADownloadItsNameAccessKey,
		SecretKey:      giveADownloadItsNameSecretKey,
	})
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)

	api := &storage.API{
		Blobs:   blobs,
		Rules:   &rules.Client{BaseURL: rsrv.URL},
		Auth:    caller.Authenticator{Verifier: giveADownloadItsNameTokens{}},
		Project: "demo",
		Env:     "dev",
		Source:  "//flyerbase/test/storage",
		URLTTL:  ttl,
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	return &giveADownloadItsNameEnv{
		s3:  s3srv,
		srv: srv,
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (e *giveADownloadItsNameEnv) get(t *testing.T, tok, pathAndQuery string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+pathAndQuery, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func (e *giveADownloadItsNameEnv) fetchSigned(t *testing.T, signedURL string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, signedURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func giveADownloadItsNameWord() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return string(b)
}

func giveADownloadItsNameCheckDisposition(t *testing.T, disp, wantName string) {
	t.Helper()
	if disp == "" {
		t.Fatalf("missing Content-Disposition header, want attachment for %q", wantName)
	}
	for i := range len(disp) {
		if disp[i] < 0x20 || disp[i] > 0x7e {
			t.Errorf("Content-Disposition %q contains non-ASCII or control byte 0x%02x (browsers mis-decode raw UTF-8 headers)", disp, disp[i])
			break
		}
	}
	mt, params, err := mime.ParseMediaType(disp)
	if err != nil {
		t.Fatalf("Content-Disposition %q is not a valid RFC 6266 header: %v", disp, err)
	}
	if mt != "attachment" {
		t.Errorf("Content-Disposition %q has type %q, want %q", disp, mt, "attachment")
	}
	if params["filename"] != wantName {
		t.Errorf("Content-Disposition %q decodes to filename %q, want %q", disp, params["filename"], wantName)
	}
}

func giveADownloadItsNameURLFromJSON(t *testing.T, body []byte) (string, time.Time) {
	t.Helper()
	var out struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode url JSON %q: %v", body, err)
	}
	if out.URL == "" {
		t.Fatalf("empty url in %q", body)
	}
	return out.URL, out.ExpiresAt
}

// TestGiveADownloadItsNameDemo shows how a link saves a file under a chosen
// name, under its own name, and as JSON with alt=url.
func TestGiveADownloadItsNameDemo(t *testing.T) {
	env := newGiveADownloadItsNameEnv(t, 0, "")
	body := []byte("%PDF-1.4 invoice bytes")
	env.s3.put("uploads/users/alice/8f3a.pdf", "application/pdf", body)
	tok := giveADownloadItsNameToken("alice")

	show := func(label, q string) string {
		status, hdr, raw := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/8f3a.pdf"+q)
		loc := hdr.Get("Location")
		disp := ""
		if status == http.StatusTemporaryRedirect && loc != "" {
			if st, sh, _ := env.fetchSigned(t, loc); st == http.StatusOK {
				disp = sh.Get("Content-Disposition")
			}
		} else if status == http.StatusOK {
			var out struct{ URL string }
			if json.Unmarshal(raw, &out) == nil && out.URL != "" {
				if st, sh, _ := env.fetchSigned(t, out.URL); st == http.StatusOK {
					disp = sh.Get("Content-Disposition")
				}
			}
		}
		fmt.Printf("%s -> HTTP %d, Content-Disposition: %q\n", label, status, disp)
		return disp
	}

	plain := show("GET .../8f3a.pdf", "")
	named := show("GET .../8f3a.pdf?download=Invoice%20May.pdf", "?download=Invoice%20May.pdf")
	own := show("GET .../8f3a.pdf?download", "?download")
	asJSON := show("GET .../8f3a.pdf?alt=url&download=Invoice%20May.pdf", "?alt=url&download=Invoice%20May.pdf")

	if plain != "" {
		t.Errorf("without download: got Content-Disposition %q, want empty", plain)
	}
	giveADownloadItsNameCheckDisposition(t, named, "Invoice May.pdf")
	giveADownloadItsNameCheckDisposition(t, own, "8f3a.pdf")
	giveADownloadItsNameCheckDisposition(t, asJSON, "Invoice May.pdf")
}

// TestGiveADownloadItsNameRedirectAndJSON checks 307 redirect, alt=url JSON,
// ?download without a name, TTL, and PublicEndpoint.
func TestGiveADownloadItsNameRedirectAndJSON(t *testing.T) {
	const ttl = 7 * time.Minute
	env := newGiveADownloadItsNameEnv(t, ttl, "")
	tok := giveADownloadItsNameToken("alice")

	fileBody := []byte("pdf-" + giveADownloadItsNameWord())
	objName := "users/alice/docs/" + giveADownloadItsNameWord() + ".pdf"
	env.s3.put("uploads/"+objName, "application/pdf", fileBody)
	ownBase := objName[strings.LastIndex(objName, "/")+1:]
	chosen := "Invoice " + giveADownloadItsNameWord() + ".pdf"

	for _, tc := range []struct {
		label    string
		query    string
		wantName string
		jsonResp bool
	}{
		{"redirect named", "?download=" + url.QueryEscape(chosen), chosen, false},
		{"json named", "?alt=url&download=" + url.QueryEscape(chosen), chosen, true},
		{"redirect bare download", "?download", ownBase, false},
		{"redirect empty download", "?download=", ownBase, false},
		{"json bare download", "?alt=url&download", ownBase, true},
		{"json empty download", "?alt=url&download=", ownBase, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			before := time.Now()
			status, hdr, raw := env.get(t, tok, "/v1/buckets/uploads/objects/"+objName+tc.query)
			var signedURL string
			if tc.jsonResp {
				if status != http.StatusOK {
					t.Fatalf("status %d, want 200: %s", status, raw)
				}
				var exp time.Time
				signedURL, exp = giveADownloadItsNameURLFromJSON(t, raw)
				if d := exp.Sub(before); d < ttl-5*time.Second || d > ttl+5*time.Second {
					t.Errorf("expiresAt delta %v, want ~%v", d, ttl)
				}
			} else {
				if status != http.StatusTemporaryRedirect {
					t.Fatalf("status %d, want 307: %s", status, raw)
				}
				if cc := hdr.Get("Cache-Control"); cc != "private, no-store" {
					t.Errorf("Cache-Control %q, want %q", cc, "private, no-store")
				}
				signedURL = hdr.Get("Location")
			}
			u, err := url.Parse(signedURL)
			if err != nil {
				t.Fatalf("invalid signed URL %q: %v", signedURL, err)
			}
			if gotExp := u.Query().Get("X-Amz-Expires"); gotExp != strconv.Itoa(int(ttl/time.Second)) {
				t.Errorf("X-Amz-Expires %q, want %d", gotExp, int(ttl/time.Second))
			}
			st, sh, gotBody := env.fetchSigned(t, signedURL)
			if st != http.StatusOK {
				t.Fatalf("GET signed URL returned %d: %s", st, gotBody)
			}
			if !bytes.Equal(gotBody, fileBody) {
				t.Errorf("body mismatch: got %q, want %q", gotBody, fileBody)
			}
			if ct := sh.Get("Content-Type"); ct != "application/pdf" {
				t.Errorf("Content-Type %q, want application/pdf", ct)
			}
			giveADownloadItsNameCheckDisposition(t, sh.Get("Content-Disposition"), tc.wantName)
		})
	}

	// Top-level object name (no slash in path) with ?download.
	topBody := []byte("top-" + giveADownloadItsNameWord())
	topName := "report-" + giveADownloadItsNameWord() + ".txt"
	topS3 := newGiveADownloadItsNameS3(t)
	topS3.put("uploads/"+topName, "text/plain", topBody)
	topAPI := &storage.API{
		Blobs: storage.NewS3(storage.S3Config{
			Endpoint: topS3.URL, Region: giveADownloadItsNameRegion,
			Bucket: giveADownloadItsNameBucket, AccessKey: giveADownloadItsNameAccessKey, SecretKey: giveADownloadItsNameSecretKey,
		}),
		Rules:   giveADownloadItsNameAllowAll{},
		Auth:    caller.Authenticator{Verifier: giveADownloadItsNameTokens{}},
		Project: "demo", Env: "dev", Source: "//flyerbase/test/storage",
	}
	topSrv := httptest.NewServer(topAPI.Handler())
	defer topSrv.Close()
	topReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, topSrv.URL+"/v1/buckets/uploads/objects/"+topName+"?download", nil)
	if err != nil {
		t.Fatal(err)
	}
	topReq.Header.Set("Authorization", "Bearer "+tok)
	topResp, err := env.client.Do(topReq)
	if err != nil {
		t.Fatal(err)
	}
	topRaw, _ := io.ReadAll(topResp.Body)
	_ = topResp.Body.Close()
	if topResp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("top-level ?download: status %d: %s", topResp.StatusCode, topRaw)
	}
	st, sh, gotBody := env.fetchSigned(t, topResp.Header.Get("Location"))
	if st != http.StatusOK || !bytes.Equal(gotBody, topBody) {
		t.Fatalf("top-level signed GET: %d %q", st, gotBody)
	}
	giveADownloadItsNameCheckDisposition(t, sh.Get("Content-Disposition"), topName)

	// Bare download of an object whose own name has quotes, accents and
	// spaces: the own name goes through the same encoding as a chosen one.
	oddOwn := `Résumé "v2" ` + giveADownloadItsNameWord() + `.pdf`
	oddObj := "users/alice/" + oddOwn
	oddBody := []byte("odd-own-" + giveADownloadItsNameWord())
	env.s3.put("uploads/"+oddObj, "application/pdf", oddBody)
	oddPath := "/v1/buckets/uploads/objects/users/alice/" + url.PathEscape(oddOwn)
	for _, q := range []string{"?download", "?alt=url&download="} {
		status, hdr, raw := env.get(t, tok, oddPath+q)
		signedURL := hdr.Get("Location")
		if q != "?download" {
			if status != http.StatusOK {
				t.Fatalf("odd own name (%s): status %d: %s", q, status, raw)
			}
			signedURL, _ = giveADownloadItsNameURLFromJSON(t, raw)
		} else if status != http.StatusTemporaryRedirect {
			t.Fatalf("odd own name (%s): status %d: %s", q, status, raw)
		}
		st, sh, got := env.fetchSigned(t, signedURL)
		if st != http.StatusOK || !bytes.Equal(got, oddBody) {
			t.Fatalf("odd own name (%s) signed GET: %d %q", q, st, got)
		}
		giveADownloadItsNameCheckDisposition(t, sh.Get("Content-Disposition"), oddOwn)
	}

	// PublicEndpoint is preserved in the signed URL when download is set.
	pubEnv := newGiveADownloadItsNameEnv(t, 0, "https://public.example.test:9443")
	pubEnv.s3.put("uploads/users/alice/a.pdf", "application/pdf", fileBody)
	status, _, raw := pubEnv.get(t, tok, "/v1/buckets/uploads/objects/users/alice/a.pdf?alt=url&download=Bill.pdf")
	if status != http.StatusOK {
		t.Fatalf("public endpoint: status %d: %s", status, raw)
	}
	pubURL, _ := giveADownloadItsNameURLFromJSON(t, raw)
	if !strings.HasPrefix(pubURL, "https://public.example.test:9443/") {
		t.Errorf("signed URL %q does not use PublicEndpoint", pubURL)
	}
	pu, err := url.Parse(pubURL)
	if err != nil {
		t.Fatal(err)
	}
	giveADownloadItsNameCheckDisposition(t, pu.Query().Get("response-content-disposition"), "Bill.pdf")

	// Without download, everything stays as today (no response-content-disposition).
	junk := "x" + giveADownloadItsNameWord()[:4] + "=%ZZ"
	for _, q := range []string{"", "?alt=url", "?" + junk, "?alt=url&" + junk} {
		status, hdr, raw := env.get(t, tok, "/v1/buckets/uploads/objects/"+objName+q)
		var signedURL string
		if !strings.Contains(q, "alt=url") {
			if status != http.StatusTemporaryRedirect {
				t.Fatalf("plain redirect: status %d: %s", status, raw)
			}
			signedURL = hdr.Get("Location")
		} else {
			if status != http.StatusOK {
				t.Fatalf("plain alt=url: status %d: %s", status, raw)
			}
			signedURL, _ = giveADownloadItsNameURLFromJSON(t, raw)
		}
		u, err := url.Parse(signedURL)
		if err != nil {
			t.Fatal(err)
		}
		if u.Query().Has("response-content-disposition") {
			t.Errorf("query %q unexpectedly includes response-content-disposition: %q", q, signedURL)
		}
		st, sh, got := env.fetchSigned(t, signedURL)
		if st != http.StatusOK || !bytes.Equal(got, fileBody) {
			t.Fatalf("fetch signed (%q): %d %q", q, st, got)
		}
		if disp := sh.Get("Content-Disposition"); disp != "" {
			t.Errorf("fetch signed (%q): unexpected Content-Disposition %q", q, disp)
		}
	}
}

// TestGiveADownloadItsNameSigned checks that the download name is part of the
// signed URL so tampering with or removing it invalidates the signature.
func TestGiveADownloadItsNameSigned(t *testing.T) {
	env := newGiveADownloadItsNameEnv(t, 0, "")
	tok := giveADownloadItsNameToken("alice")
	body := []byte("signed-" + giveADownloadItsNameWord())
	env.s3.put("uploads/users/alice/doc.pdf", "application/pdf", body)

	nameA := "First " + giveADownloadItsNameWord() + ".pdf"
	nameB := "Second " + giveADownloadItsNameWord() + ".pdf"

	status, _, rawA := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/doc.pdf?alt=url&download="+url.QueryEscape(nameA))
	if status != http.StatusOK {
		t.Fatalf("nameA: %d %s", status, rawA)
	}
	urlA, _ := giveADownloadItsNameURLFromJSON(t, rawA)

	status, _, rawB := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/doc.pdf?alt=url&download="+url.QueryEscape(nameB))
	if status != http.StatusOK {
		t.Fatalf("nameB: %d %s", status, rawB)
	}
	urlB, _ := giveADownloadItsNameURLFromJSON(t, rawB)

	uA, err := url.Parse(urlA)
	if err != nil {
		t.Fatal(err)
	}
	uB, err := url.Parse(urlB)
	if err != nil {
		t.Fatal(err)
	}
	if uA.Query().Get("X-Amz-Signature") == uB.Query().Get("X-Amz-Signature") {
		t.Errorf("different download names produced the same signature")
	}

	// Untampered URL succeeds.
	st, sh, got := env.fetchSigned(t, urlA)
	if st != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("untampered signed URL failed: %d %s", st, got)
	}
	giveADownloadItsNameCheckDisposition(t, sh.Get("Content-Disposition"), nameA)

	// Changing response-content-disposition in the signed URL must fail verification.
	tampered := *uA
	tq := tampered.Query()
	tq.Set("response-content-disposition", `attachment; filename="evil.exe"`)
	tampered.RawQuery = tq.Encode()
	if st, _, _ := env.fetchSigned(t, tampered.String()); st != http.StatusForbidden {
		t.Errorf("tampered response-content-disposition got status %d, want 403", st)
	}

	// Removing response-content-disposition from the signed URL must fail verification.
	stripped := *uA
	sq := stripped.Query()
	sq.Del("response-content-disposition")
	stripped.RawQuery = sq.Encode()
	if st, _, _ := env.fetchSigned(t, stripped.String()); st != http.StatusForbidden {
		t.Errorf("stripped response-content-disposition got status %d, want 403", st)
	}
}

// TestGiveADownloadItsNameOddCharacters checks spaces, quotes, punctuation,
// accents, other scripts, emoji, dot names, and the exact 255-byte limit.
func TestGiveADownloadItsNameOddCharacters(t *testing.T) {
	env := newGiveADownloadItsNameEnv(t, 0, "")
	tok := giveADownloadItsNameToken("alice")
	body := []byte("odd-" + giveADownloadItsNameWord())
	env.s3.put("uploads/users/alice/item.bin", "application/octet-stream", body)

	sfx := giveADownloadItsNameWord()
	names := []string{
		"Invoice May " + sfx + ".pdf",
		`say "hi" ` + sfx + `.pdf`,
		"O'Brien " + sfx + ".pdf",
		"a;b=c " + sfx + ".pdf",
		"100% done " + sfx + ".pdf",
		"a+b&c=" + sfx + ".pdf",
		"Rechnung März " + sfx + ".pdf",
		`café "1" ` + sfx + `.pdf`,
		"請求書-" + sfx + ".pdf",
		"счёт-" + sfx + ".pdf",
		"فاتورة-" + sfx + ".pdf",
		"📄-" + sfx + ".pdf",
		".hidden-" + sfx,
		"...",
		"a..b.pdf",
		" Report " + sfx + ".pdf ",
		"  " + sfx + ".pdf",
		sfx + ".pdf   ",
		strings.Repeat("a", 255),
		strings.Repeat("é", 127) + "a", // 255 UTF-8 bytes
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			status, _, raw := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/item.bin?alt=url&download="+url.QueryEscape(name))
			if status != http.StatusOK {
				t.Fatalf("download=%q (%d bytes): status %d: %s", name, len(name), status, raw)
			}
			signedURL, _ := giveADownloadItsNameURLFromJSON(t, raw)
			st, sh, got := env.fetchSigned(t, signedURL)
			if st != http.StatusOK || !bytes.Equal(got, body) {
				t.Fatalf("fetch signed for %q: %d %q", name, st, got)
			}
			giveADownloadItsNameCheckDisposition(t, sh.Get("Content-Disposition"), name)
		})
	}
}

// TestGiveADownloadItsNameRefusesBadNames checks that slashes, backslashes,
// control characters, . and .., names over 255 bytes, and invalid UTF-8 are
// refused with 400.
func TestGiveADownloadItsNameRefusesBadNames(t *testing.T) {
	env := newGiveADownloadItsNameEnv(t, 0, "")
	tok := giveADownloadItsNameToken("alice")
	env.s3.put("uploads/users/alice/doc.pdf", "application/pdf", []byte("data"))

	badNames := []struct {
		label string
		name  string
	}{
		{"slash", "dir/file.pdf"},
		{"leading slash", "/file.pdf"},
		{"trailing slash", "file.pdf/"},
		{"backslash", `dir\file.pdf`},
		{"leading backslash", `\file.pdf`},
		{"nul", "a\x00b.pdf"},
		{"newline", "a\nb.pdf"},
		{"cr", "a\rb.pdf"},
		{"crlf injection", "a.pdf\r\nX-Evil: 1"},
		{"tab", "a\tb.pdf"},
		{"ctrl 0x01", "a\x01b.pdf"},
		{"ctrl 0x1f", "a\x1fb.pdf"},
		{"del 0x7f", "a\x7fb.pdf"},
		{"dot", "."},
		{"dotdot", ".."},
		{"256 ascii bytes", strings.Repeat("a", 256)},
		{"256 utf8 bytes (128 runes)", strings.Repeat("é", 128)},
		{"invalid utf8", "bad-\xff\xfe.pdf"},
	}

	for _, tc := range badNames {
		for _, alt := range []string{"", "alt=url&"} {
			q := "?" + alt + "download=" + url.QueryEscape(tc.name)
			status, _, raw := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/doc.pdf"+q)
			if status != http.StatusBadRequest {
				t.Errorf("%s (%s): status %d, want 400: %s", tc.label, alt, status, raw)
				continue
			}
			var errBody struct{ Error string }
			if err := json.Unmarshal(raw, &errBody); err != nil || errBody.Error == "" {
				t.Errorf("%s (%s): expected JSON error body, got %q", tc.label, alt, raw)
			}
		}
	}

	// Malformed percent-encoding in query string must also be 400, not silently ignored,
	// also when it is in another parameter beside a good download name.
	other := "x" + giveADownloadItsNameWord()[:4]
	for _, q := range []string{
		"?download=%ZZ",
		"?download=Good.pdf&" + other + "=%ZZ",
		"?alt=url&download=Good.pdf&" + other + "=%G1",
		"?" + other + "=%ZZ&download",
	} {
		status, _, raw := env.get(t, tok, "/v1/buckets/uploads/objects/users/alice/doc.pdf"+q)
		if status != http.StatusBadRequest {
			t.Errorf("malformed query escape (%s): status %d, want 400: %s", q, status, raw)
		}
	}
}

// TestGiveADownloadItsNameRulesAndErrors checks authorization rules, 404 on
// missing objects, and 500 when the object store fails.
func TestGiveADownloadItsNameRulesAndErrors(t *testing.T) {
	env := newGiveADownloadItsNameEnv(t, 0, "")
	alice := giveADownloadItsNameToken("alice")
	bob := giveADownloadItsNameToken("bob")
	env.s3.put("uploads/users/alice/secret.pdf", "application/pdf", []byte("secret"))

	// Authorized owner gets a signed download link with the requested name.
	if st, _, raw := env.get(t, alice, "/v1/buckets/uploads/objects/users/alice/secret.pdf?alt=url&download=Report.pdf"); st != http.StatusOK {
		t.Fatalf("alice authorized download: status %d, want 200: %s", st, raw)
	} else {
		u, _ := giveADownloadItsNameURLFromJSON(t, raw)
		fst, fhdr, _ := env.fetchSigned(t, u)
		if fst != http.StatusOK {
			t.Fatalf("alice signed GET: status %d", fst)
		}
		giveADownloadItsNameCheckDisposition(t, fhdr.Get("Content-Disposition"), "Report.pdf")
	}

	// Unauthorized user gets 403 for both existing and missing objects.
	for _, path := range []string{
		"/v1/buckets/uploads/objects/users/alice/secret.pdf?download=Report.pdf",
		"/v1/buckets/uploads/objects/users/alice/secret.pdf?download",
		"/v1/buckets/uploads/objects/users/alice/secret.pdf?alt=url&download=Report.pdf",
		"/v1/buckets/uploads/objects/users/alice/missing.pdf?download=Report.pdf",
	} {
		if st, _, raw := env.get(t, bob, path); st != http.StatusForbidden {
			t.Errorf("bob GET %s: status %d, want 403: %s", path, st, raw)
		}
		if st, _, raw := env.get(t, "", path); st != http.StatusForbidden {
			t.Errorf("unauth GET %s: status %d, want 403: %s", path, st, raw)
		}
	}

	// Invalid token gets 401, also with a download name that would be refused.
	for _, q := range []string{"?download=Report.pdf", "?download=" + url.QueryEscape("a/b.pdf"), "?alt=url&download=..", "?download=" + url.QueryEscape(strings.Repeat("z", 256))} {
		if st, _, raw := env.get(t, "!!!not-base64!!!", "/v1/buckets/uploads/objects/users/alice/secret.pdf"+q); st != http.StatusUnauthorized {
			t.Errorf("bad token (%s): status %d, want 401: %s", q, st, raw)
		}
	}

	// Authorized user gets 404 for missing object.
	for _, q := range []string{"?download=Report.pdf", "?download", "?alt=url&download=Report.pdf"} {
		if st, _, raw := env.get(t, alice, "/v1/buckets/uploads/objects/users/alice/nope.pdf"+q); st != http.StatusNotFound {
			t.Errorf("missing object (%s): status %d, want 404: %s", q, st, raw)
		}
	}

	// Store failure must be 500, never turned into 200 or 404.
	env.s3.setFailHead(true)
	defer env.s3.setFailHead(false)
	for _, q := range []string{"?download=Report.pdf", "?alt=url&download=Report.pdf"} {
		if st, _, raw := env.get(t, alice, "/v1/buckets/uploads/objects/users/alice/secret.pdf"+q); st != http.StatusInternalServerError {
			t.Errorf("store error (%s): status %d, want 500: %s", q, st, raw)
		}
	}
}
