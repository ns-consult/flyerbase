package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5" //nolint:gosec // test S3 ETag and GCS md5Hash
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
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const fbSDKUploadCmdEnv = "FLYERBASE_TEST_UPLOAD_FIREBASE_SDK_MAIN"

func init() {
	if os.Getenv(fbSDKUploadCmdEnv) != "" {
		main()
		os.Exit(0)
	}
}

func fbSDKUploadCmdID() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func fbSDKUploadCmdEscape(s string) string {
	s = strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	return strings.NewReplacer("%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(s)
}

type fbSDKUploadCmdObj struct {
	data  []byte
	ctype string
	meta  map[string]string
	mod   time.Time
}

func (o fbSDKUploadCmdObj) etag() string {
	return fmt.Sprintf(`"%x"`, md5.Sum(o.data)) //nolint:gosec // S3 ETag
}

type fbSDKUploadCmdStore struct {
	mu   sync.Mutex
	objs map[string]fbSDKUploadCmdObj
	url  string
}

func newFBSDKUploadCmdStore(t *testing.T) *fbSDKUploadCmdStore {
	t.Helper()
	s := &fbSDKUploadCmdStore{objs: map[string]fbSDKUploadCmdObj{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *fbSDKUploadCmdStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	at := r.URL.Path
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, exists := s.objs[at]
	if r.Header.Get("If-None-Match") == "*" && exists {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !exists {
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
		now := fbSDKUploadCmdObj{
			data:  body,
			ctype: r.Header.Get("Content-Type"),
			meta:  map[string]string{},
			mod:   time.Now().UTC(),
		}
		for k := range r.Header {
			if strings.HasPrefix(k, "X-Amz-Meta-") {
				now.meta[k] = r.Header.Get(k)
			}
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

func (s *fbSDKUploadCmdStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objs)
}

type fbSDKUploadCmdEnvWorld struct {
	base     string
	store    *fbSDKUploadCmdStore
	js       jetstream.JetStream
	physical string
	bucket   string
	alias    string
	origin   string
	ann      string // raw JWT
}

func fbSDKUploadCmdStart(t *testing.T, maxSize int64, enableFirebase bool) *fbSDKUploadCmdEnvWorld {
	t.Helper()
	id := fbSDKUploadCmdID()
	w := &fbSDKUploadCmdEnvWorld{
		store:    newFBSDKUploadCmdStore(t),
		physical: "phys-" + id,
		bucket:   "files-" + id,
		alias:    "shop-" + id + ".appspot.com",
		origin:   "https://app-" + id + ".example",
	}
	policy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var q struct {
			Subject struct{ Type, ID string }
			Action  struct{ Name string }
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		allow := q.Subject.Type == "User" && q.Subject.ID == "ann"
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"decision": allow,
			"context":  map[string]string{"rulesetRevision": "local"},
		})
	}))
	t.Cleanup(policy.Close)

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk := jose.JSONWebKey{Key: priv, KeyID: "cmd-" + id, Algorithm: string(jose.ES256), Use: "sig"}
	jwksDoc := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk.Public()}}
	jwks := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(jwksDoc)
	}))
	t.Cleanup(jwks.Close)

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jwk},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(signer).Claims(map[string]any{
		"iss":  "https://issuer.invalid",
		"aud":  "fb-demo-dev",
		"kind": "user",
		"sub":  "ann",
		"exp":  time.Now().Add(time.Hour).Unix(),
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	w.ann = tok

	nc, js := testenv.NATS(t)
	w.js = js
	addr := testenv.FreeAddr(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{
		"-addr", addr,
		"-nats", nc.ConnectedUrl(),
		"-project", "demo",
		"-env", "dev",
		"-live-roles=false",
		"-rules", policy.URL,
		"-issuer", "https://issuer.invalid",
		"-jwks", jwks.URL,
		"-s3-endpoint", w.store.url,
		"-s3-bucket", w.physical,
		"-max-size", strconv.FormatInt(maxSize, 10),
		"-cors-origins", w.origin,
	}
	if enableFirebase {
		args = append(args, "-firebase-buckets", w.alias+"="+w.bucket)
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(),
		fbSDKUploadCmdEnv+"=1",
		"GORACE=atexit_sleep_ms=0",
		"S3_ACCESS_KEY_ID=test",
		"S3_SECRET_ACCESS_KEY=secret-"+id,
	)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	w.base = "http://" + addr
	client := &http.Client{Timeout: time.Second}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(15 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("flyerbase-storage exited before healthz: %s", logs.String())
		default:
		}
		res, err := client.Get(w.base + "/healthz")
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return w
			}
		}
	}
	t.Fatal("flyerbase-storage did not start")
	return nil
}

type fbSDKUploadCmdReply struct {
	code int
	h    http.Header
	data []byte
}

func (w *fbSDKUploadCmdEnvWorld) do(t *testing.T, method, path, authz string, body []byte, headers map[string]string) fbSDKUploadCmdReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.base+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return fbSDKUploadCmdReply{resp.StatusCode, resp.Header, data}
}

func fbSDKUploadCmdMultipart(boundary, metaJSON, part2Type string, fileBytes []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "--%s\r\nContent-Type: application/json; charset=utf-8\r\n\r\n%s\r\n--%s\r\n", boundary, metaJSON, boundary)
	if part2Type != "" {
		fmt.Fprintf(&b, "Content-Type: %s\r\n", part2Type)
	}
	b.WriteString("\r\n")
	b.Write(fileBytes)
	fmt.Fprintf(&b, "\r\n--%s--\r\n", boundary)
	return b.Bytes()
}

func TestUploadFilesWithFirebaseSDKCORS(t *testing.T) {
	w := fbSDKUploadCmdStart(t, 4<<20, true)
	id := fbSDKUploadCmdID()
	target := "/v0/b/" + fbSDKUploadCmdEscape(w.alias) + "/o?name=" + fbSDKUploadCmdEscape("users/ann/pic-"+id+".png")
	wantHeaders := []string{
		"authorization",
		"content-type",
		"x-goog-upload-protocol",
		"x-firebase-storage-version",
		"x-firebase-gmpid",
		"x-firebase-appcheck",
	}

	pre := w.do(t, http.MethodOptions, target, "", nil, map[string]string{
		"Origin":                         w.origin,
		"Access-Control-Request-Method":  http.MethodPost,
		"Access-Control-Request-Headers": strings.Join(wantHeaders, ", "),
	})
	if pre.code/100 != 2 || pre.h.Get("Access-Control-Allow-Origin") != w.origin {
		t.Fatalf("upload CORS preflight got %d %v", pre.code, pre.h)
	}
	contains := func(h http.Header, key, want string) bool {
		for item := range strings.SplitSeq(strings.Join(h.Values(key), ","), ",") {
			if strings.EqualFold(strings.TrimSpace(item), want) {
				return true
			}
		}
		return false
	}
	if !contains(pre.h, "Access-Control-Allow-Methods", http.MethodPost) {
		t.Errorf("preflight omits POST: %v", pre.h)
	}
	for _, hdr := range wantHeaders {
		if !contains(pre.h, "Access-Control-Allow-Headers", hdr) {
			t.Errorf("preflight omits %s: %v", hdr, pre.h)
		}
	}

	// Unlisted origin must not be allowed in preflight.
	denied := w.do(t, http.MethodOptions, target, "", nil, map[string]string{
		"Origin":                         "https://unlisted.example",
		"Access-Control-Request-Method":  http.MethodPost,
		"Access-Control-Request-Headers": "x-goog-upload-protocol",
	})
	if denied.h.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight allowed unlisted origin: %v", denied.h)
	}

	// Actual POST upload from listed origin returns 200 with CORS header.
	bnd := "cors-" + id
	body := fbSDKUploadCmdMultipart(bnd, `{"contentType":"image/png"}`, "image/png", []byte("png-data-"+id))
	post := w.do(t, http.MethodPost, target, "Firebase "+w.ann, body, map[string]string{
		"Origin":                     w.origin,
		"X-Goog-Upload-Protocol":     "multipart",
		"Content-Type":               "multipart/related; boundary=" + bnd,
		"X-Firebase-Storage-Version": "webjs/10.0.0",
		"X-Firebase-GMPID":           "1:demo:web:1",
	})
	if post.code != http.StatusOK || post.h.Get("Access-Control-Allow-Origin") != w.origin {
		t.Errorf("CORS upload got %d %q headers %v", post.code, post.data, post.h)
	}

	// Actual POST from unlisted origin omits CORS headers.
	postBad := w.do(t, http.MethodPost, target, "Firebase "+w.ann, body, map[string]string{
		"Origin":                 "https://unlisted.example",
		"X-Goog-Upload-Protocol": "multipart",
		"Content-Type":           "multipart/related; boundary=" + bnd,
	})
	if postBad.h.Get("Access-Control-Allow-Origin") != "" || postBad.h.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("unlisted origin received CORS headers: %v", postBad.h)
	}
}

func TestUploadFilesWithFirebaseSDKEndToEnd(t *testing.T) {
	const maxCap = 2048
	w := fbSDKUploadCmdStart(t, maxCap, true)
	id := fbSDKUploadCmdID()
	name := "users/ann/doc-" + id + ".txt"
	data1 := []byte("hello firebase sdk " + id)
	bnd := "e2e-" + id

	// 1. Multipart upload via real S3 client + real NATS JetStream.
	target := "/v0/b/" + fbSDKUploadCmdEscape(w.alias) + "/o?name=" + fbSDKUploadCmdEscape(name)
	r := w.do(t, http.MethodPost, target, "Firebase "+w.ann,
		fbSDKUploadCmdMultipart(bnd, `{"contentType":"text/plain"}`, "text/plain", data1),
		map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + bnd,
		})
	var up map[string]any
	if r.code != http.StatusOK || json.Unmarshal(r.data, &up) != nil {
		t.Fatalf("SDK upload got %d %q", r.code, r.data)
	}

	// Metadata matches GET /v0/b/{alias}/o/{escaped}.
	getMeta := w.do(t, http.MethodGet, "/v0/b/"+fbSDKUploadCmdEscape(w.alias)+"/o/"+fbSDKUploadCmdEscape(name), "Firebase "+w.ann, nil, nil)
	var got map[string]any
	if getMeta.code != http.StatusOK || json.Unmarshal(getMeta.data, &got) != nil {
		t.Fatalf("GET metadata got %d %q", getMeta.code, getMeta.data)
	}
	sum1 := md5.Sum(data1) //nolint:gosec // GCS md5Hash
	wantMD5 := base64.StdEncoding.EncodeToString(sum1[:])
	for _, k := range []string{"name", "bucket", "size", "contentType", "md5Hash", "generation", "metageneration", "downloadTokens"} {
		if up[k] != got[k] {
			t.Errorf("field %s mismatch: upload=%#v GET=%#v", k, up[k], got[k])
		}
	}
	if up["name"] != name || up["bucket"] != w.alias || up["size"] != strconv.Itoa(len(data1)) || up["md5Hash"] != wantMD5 {
		t.Errorf("unexpected upload metadata: %v", up)
	}

	// Download token opens file for a visitor without auth.
	tok1Str, _ := up["downloadTokens"].(string)
	tok1, _, _ := strings.Cut(tok1Str, ",")
	if tok1 == "" {
		t.Fatalf("upload metadata missing downloadTokens: %v", up)
	}
	link1 := "/v0/b/" + fbSDKUploadCmdEscape(w.alias) + "/o/" + fbSDKUploadCmdEscape(name) + "?alt=media&token=" + fbSDKUploadCmdEscape(tok1)
	if dl := w.do(t, http.MethodGet, link1, "", nil, nil); dl.code != http.StatusOK || !bytes.Equal(dl.data, data1) {
		t.Fatalf("visitor download got %d %q, want 200 %q", dl.code, dl.data, data1)
	}

	// Verify real NATS finalized event on internal bucket subject.
	stream, err := w.js.Stream(t.Context(), subject.EnvStream("demo", "dev", "STORAGE"))
	if err != nil {
		t.Fatalf("nats stream: %v", err)
	}
	wantSubj, err := subject.Object("demo", "dev", w.bucket, name)
	if err != nil {
		t.Fatalf("subject.Object: %v", err)
	}
	rawMsg, err := stream.GetLastMsgForSubject(t.Context(), wantSubj)
	if err != nil {
		t.Fatalf("nats get event on %s: %v", wantSubj, err)
	}
	eventtest.CheckRaw(t, rawMsg.Data)
	var ev event.Event
	if err := json.Unmarshal(rawMsg.Data, &ev); err != nil {
		t.Fatalf("unmarshal event: %v", err)
	}
	var evData event.ObjectData
	if err := json.Unmarshal(ev.Data, &evData); err != nil {
		t.Fatalf("unmarshal event data: %v", err)
	}
	if ev.Type != event.ObjectFinalized || ev.ID != fmt.Sprint(up["generation"]) ||
		evData.Bucket != w.bucket || evData.Name != name || evData.Size != int64(len(data1)) || evData.MD5Hash != wantMD5 {
		t.Errorf("unexpected NATS event: ev=%+v data=%+v", ev, evData)
	}

	// 2. Overwriting via SDK upload revokes old link and returns new working link.
	data2 := []byte("replaced via sdk " + id)
	r2 := w.do(t, http.MethodPost, target, "Firebase "+w.ann,
		fbSDKUploadCmdMultipart(bnd, `{"contentType":"text/plain"}`, "text/plain", data2),
		map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + bnd,
		})
	var up2 map[string]any
	if r2.code != http.StatusOK || json.Unmarshal(r2.data, &up2) != nil {
		t.Fatalf("overwrite upload got %d %q", r2.code, r2.data)
	}
	if old := w.do(t, http.MethodGet, link1, "", nil, nil); old.code != http.StatusForbidden {
		t.Errorf("old link after overwrite got %d, want 403", old.code)
	}
	tok2Str, _ := up2["downloadTokens"].(string)
	tok2, _, _ := strings.Cut(tok2Str, ",")
	if tok2 == "" {
		t.Fatalf("overwrite metadata missing downloadTokens: %v", up2)
	}
	link2 := "/v0/b/" + fbSDKUploadCmdEscape(w.alias) + "/o/" + fbSDKUploadCmdEscape(name) + "?alt=media&token=" + fbSDKUploadCmdEscape(tok2)
	if dl2 := w.do(t, http.MethodGet, link2, "", nil, nil); dl2.code != http.StatusOK || !bytes.Equal(dl2.data, data2) {
		t.Errorf("new link after overwrite got %d %q, want 200 %q", dl2.code, dl2.data, data2)
	}

	// 3. Exceeding -max-size returns 413 and stores nothing.
	beforeCount := w.store.count()
	overTarget := "/v0/b/" + fbSDKUploadCmdEscape(w.alias) + "/o?name=" + fbSDKUploadCmdEscape("users/ann/too-big-"+id+".bin")
	over := w.do(t, http.MethodPost, overTarget, "Firebase "+w.ann,
		fbSDKUploadCmdMultipart(bnd, `{"contentType":"application/octet-stream"}`, "", bytes.Repeat([]byte("x"), maxCap+1)),
		map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + bnd,
		})
	var errResp struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if over.code != http.StatusRequestEntityTooLarge || json.Unmarshal(over.data, &errResp) != nil || errResp.Error.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over -max-size got %d %q, want Firebase error 413", over.code, over.data)
	}
	if w.store.count() != beforeCount {
		t.Errorf("413 upload stored object")
	}

	// 4. Without -firebase-buckets, SDK upload is 404 while native PUT still works.
	off := fbSDKUploadCmdStart(t, maxCap, false)
	offRes := off.do(t, http.MethodPost, "/v0/b/"+fbSDKUploadCmdEscape(off.alias)+"/o?name="+fbSDKUploadCmdEscape("users/ann/x.txt"),
		"Firebase "+off.ann, fbSDKUploadCmdMultipart(bnd, `{}`, "text/plain", []byte("no")),
		map[string]string{
			"X-Goog-Upload-Protocol": "multipart",
			"Content-Type":           "multipart/related; boundary=" + bnd,
		})
	if offRes.code != http.StatusNotFound {
		t.Errorf("without -firebase-buckets got %d %q, want 404", offRes.code, offRes.data)
	}
	nat := off.do(t, http.MethodPut, "/v1/buckets/"+off.bucket+"/objects/users/ann/native-"+id+".txt",
		"Bearer "+off.ann, []byte("native ok"), map[string]string{"Content-Type": "text/plain"})
	if nat.code != http.StatusCreated {
		t.Errorf("native PUT without -firebase-buckets got %d %q, want 201", nat.code, nat.data)
	}
}

func TestUploadFilesWithFirebaseSDKGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	guide := string(raw)
	workRe := regexp.MustCompile(`(?i)\bworks?\b`)
	notYetRe := regexp.MustCompile(`(?i)\bnot yet\b`)

	type tableRow struct {
		raw   string
		calls string
		here  string
	}
	var tables [][]tableRow
	var current []tableRow
	for line := range strings.SplitSeq(guide, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") {
			if len(current) > 0 {
				tables = append(tables, current)
				current = nil
			}
			continue
		}
		calls, rest, ok := strings.Cut(strings.TrimPrefix(trimmed, "|"), "|")
		if !ok {
			continue
		}
		here, _, _ := strings.Cut(rest, "|")
		current = append(current, tableRow{raw: trimmed, calls: calls, here: here})
	}
	if len(current) > 0 {
		tables = append(tables, current)
	}

	sdkCalls := []string{"getMetadata", "getDownloadURL", "list", "listAll", "deleteObject", "uploadBytes", "uploadString", "uploadBytesResumable"}
	var sdkTables [][]tableRow
	for _, tbl := range tables {
		matched := false
		for _, row := range tbl {
			for _, call := range sdkCalls {
				if strings.Contains(row.calls, "`"+call+"`") {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if matched {
			sdkTables = append(sdkTables, tbl)
		}
	}
	if len(sdkTables) != 1 {
		t.Fatalf("docs/storage.md has %d Firebase SDK call tables, want exactly 1", len(sdkTables))
	}

	counts := map[string]int{}
	status := map[string]string{}
	for _, row := range sdkTables[0] {
		for _, call := range sdkCalls {
			if strings.Contains(row.calls, "`"+call+"`") {
				counts[call]++
				status[call] = row.here
			}
		}
	}
	for _, call := range []string{"uploadBytes", "uploadString"} {
		if counts[call] != 1 {
			t.Errorf("docs/storage.md SDK table lists `%s` %d times, want 1", call, counts[call])
			continue
		}
		here := status[call]
		if notYetRe.MatchString(here) || !workRe.MatchString(here) {
			t.Errorf("docs/storage.md SDK table must list `%s` as working, got %q", call, strings.TrimSpace(here))
		}
	}
	if counts["uploadBytesResumable"] != 1 {
		t.Errorf("docs/storage.md SDK table lists `uploadBytesResumable` %d times, want 1", counts["uploadBytesResumable"])
	} else {
		here := status["uploadBytesResumable"]
		if !notYetRe.MatchString(here) {
			t.Errorf("docs/storage.md SDK table must list `uploadBytesResumable` explicitly as not yet, got %q", strings.TrimSpace(here))
		}
	}
	for _, call := range []string{"getMetadata", "getDownloadURL", "list", "listAll", "deleteObject"} {
		if counts[call] != 1 {
			t.Errorf("docs/storage.md SDK table lists `%s` %d times, want 1", call, counts[call])
			continue
		}
		if notYetRe.MatchString(status[call]) || !workRe.MatchString(status[call]) {
			t.Errorf("docs/storage.md SDK table must still list `%s` as working, got %q", call, strings.TrimSpace(status[call]))
		}
	}
}
