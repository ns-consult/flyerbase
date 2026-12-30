package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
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
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The child uses the production flags and the same race instrumentation as the parent.
func TestReadFileWebProcess(_ *testing.T) {
	if os.Getenv("FB_TEST_READ_FILE_WEB") != "1" {
		return
	}
	args := flag.Args()
	flag.CommandLine = flag.NewFlagSet("flyerbase-storage", flag.ContinueOnError)
	os.Args = append([]string{"flyerbase-storage"}, args...)
	main()
}

type readFileWebObject struct {
	bucket, name, kind, gen string
	data                    []byte
	modified                time.Time
}
type readFileWebEnv struct {
	base, bucket, alias, physical, uid, valid, other, agent, origin string
	// A second bucket, with a file that everybody may read and the first doesn't have.
	bucket2, alias2 string
	objects         []readFileWebObject
}

func readFileWebID() string {
	var b [5]byte
	rand.Read(b[:])
	return fmt.Sprintf("%x", b)
}

func (e *readFileWebEnv) store(w http.ResponseWriter, r *http.Request) {
	for _, o := range e.objects {
		if r.URL.Path != "/"+e.physical+"/"+o.bucket+"/"+o.name {
			continue
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", o.kind)
		w.Header().Set("Etag", fmt.Sprintf("\"%x\"", md5.Sum(o.data)))
		w.Header().Set("X-Amz-Meta-Fb-Generation", o.gen)
		http.ServeContent(w, r, o.name, o.modified, bytes.NewReader(o.data))
		return
	}
	w.WriteHeader(404)
}

func (e *readFileWebEnv) decide(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Subject  struct{ Type, ID string }
		Resource struct {
			Type, ID   string
			Properties struct {
				Size        int
				ContentType string
			}
		}
		Action  struct{ Name string }
		Context struct {
			Listing bool
			Bucket  string
		}
	}
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		w.WriteHeader(400)
		return
	}
	name := q.Resource.ID
	allow := q.Resource.Type == "StorageObject" && q.Action.Name == "readObject" && !q.Context.Listing &&
		(q.Context.Bucket == "" || q.Context.Bucket == e.bucket || q.Context.Bucket == e.bucket2) &&
		((q.Subject.Type == "User" && q.Subject.ID == e.uid) || q.Subject.Type == "Agent" || strings.HasPrefix(name, "shared/")) && !strings.HasPrefix(name, "closed/")
	for _, o := range e.objects {
		if o.bucket == e.bucket && o.name == name && (q.Resource.Properties.Size != len(o.data) || q.Resource.Properties.ContentType != o.kind) {
			allow = false
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"decision": allow, "context": map[string]string{"rulesetRevision": "local"}})
}

func readFileWebStart(t *testing.T, e *readFileWebEnv, keys *auth.KeySet, enabled bool) string {
	t.Helper()
	store := httptest.NewServer(http.HandlerFunc(e.store))
	t.Cleanup(store.Close)
	policy := httptest.NewServer(http.HandlerFunc(e.decide))
	t.Cleanup(policy.Close)
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(keys.Public())
	}))
	t.Cleanup(issuer.Close)
	nc, _ := testenv.NATS(t)
	addr := testenv.FreeAddr(t)
	args := []string{"-test.run=^TestReadFileWebProcess$", "--", "-addr", addr, "-nats", nc.ConnectedUrl(), "-project", "demo", "-env", "dev", "-live-roles=false", "-rules", policy.URL, "-issuer", "https://issuer.invalid", "-jwks", issuer.URL, "-s3-endpoint", store.URL, "-s3-bucket", e.physical, "-cors-origins", e.origin}
	if enabled {
		args = append(args, "-firebase-buckets", e.alias+"="+e.bucket+","+e.alias2+"="+e.bucket2)
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "FB_TEST_READ_FILE_WEB=1", "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY=test")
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
	client := &http.Client{Timeout: time.Second}
	base := "http://" + addr
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(15 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("Storage exited before answering health checks: %s", logs.String())
		default:
		}
		res, err := client.Get(base + "/healthz")
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == 200 {
				return base
			}
		}
	}
	t.Fatal("Storage did not start")
	return ""
}

func readFileWebNew(t *testing.T, enabled bool) *readFileWebEnv {
	t.Helper()
	id := readFileWebID()
	e := &readFileWebEnv{uid: "member-" + id, physical: "p-" + id, bucket: "files-" + id, alias: "shop-" + id + ".appspot.com", origin: "https://app-" + id + ".example",
		bucket2: "more-" + id, alias2: "depot-" + id + ".firebasestorage.app"}
	data := make([]byte, 257+int(id[0]))
	rand.Read(data)
	for i, o := range []readFileWebObject{
		{name: "folder/" + id + "/hello + #?%2F 雪.html", kind: "text/html", data: append([]byte("<b>example</b>"), data...)},
		{name: "plain-" + id, kind: "application/octet-stream", data: data},
		{name: "shared/info.txt", kind: "text/plain", data: []byte("hello")},
		{name: "closed/" + id, kind: "image/png", data: data},
		{name: "empty/" + id, kind: "application/octet-stream", data: []byte{}},
		{bucket: e.bucket2, name: "shared/second-" + id, kind: "text/plain", data: []byte("second")},
	} {
		if o.bucket == "" {
			o.bucket = e.bucket
		}
		o.gen = "gen-" + readFileWebID()
		o.modified = time.Unix(1700000000+int64(i)*1234+int64(id[i]), 0).UTC()
		e.objects = append(e.objects, o)
	}
	keys, err := auth.EphemeralKeys(id)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(uid string, more ...any) string {
		claims := map[string]any{"iss": "https://issuer.invalid", "aud": "fb-demo-dev", "kind": "user", "sub": uid, "exp": time.Now().Add(time.Hour).Unix()}
		for i := 0; i < len(more); i += 2 {
			claims[more[i].(string)] = more[i+1]
		}
		tok, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	e.valid, e.other = sign(e.uid), sign("other-"+id)
	// An agent may read more than the person that it works for here.
	e.agent = sign("reader-"+id, "kind", "agent", "obo", "other-"+id, "agent_revision", "1", "scope", "storage:read", "hops", 1)
	e.base = readFileWebStart(t, e, keys, enabled)
	return e
}

func (e *readFileWebEnv) path(name string) string {
	return "/v0/b/" + e.alias + "/o/" + url.PathEscape(name)
}

type readFileWebReply struct {
	code int
	h    http.Header
	data []byte
}

func (e *readFileWebEnv) do(t *testing.T, method, path, token string, headers map[string]string) readFileWebReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	var body io.Reader
	if method == "PATCH" {
		body = strings.NewReader(`{"contentType":"text/plain"}`)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	if method == "PATCH" {
		req.Header.Set("Content-Type", "application/json")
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
	return readFileWebReply{resp.StatusCode, resp.Header, data}
}

func (r readFileWebReply) wantError(t *testing.T, code int) string {
	t.Helper()
	var result struct {
		Error struct {
			Code    int
			Message string
		}
	}
	if r.code != code || !strings.HasPrefix(r.h.Get("Content-Type"), "application/json") || json.Unmarshal(r.data, &result) != nil || result.Error.Code != code || strings.TrimSpace(result.Error.Message) == "" {
		t.Fatalf("wanted Firebase error %d, got %d %q", code, r.code, r.data)
	}
	return strings.ToLower(result.Error.Message)
}

func TestReadFileWebMetadata(t *testing.T) {
	e := readFileWebNew(t, true)
	for _, i := range []int{0, 1, 2, 4} {
		o := e.objects[i]
		var first, firstMeta string
		for _, scheme := range []string{"Firebase ", "Bearer "} {
			r := e.do(t, "GET", e.path(o.name), scheme+e.valid, nil)
			var m map[string]any
			if r.code != 200 || !strings.HasPrefix(r.h.Get("Content-Type"), "application/json") || json.Unmarshal(r.data, &m) != nil {
				t.Fatalf("metadata for %q: %d %q", o.name, r.code, r.data)
			}
			digest := md5.Sum(o.data)
			for k, want := range map[string]string{"name": o.name, "bucket": e.alias, "contentType": o.kind, "size": strconv.Itoa(len(o.data)), "md5Hash": base64.StdEncoding.EncodeToString(digest[:])} {
				if m[k] != want {
					t.Errorf("%s of %q got %#v, want %q", k, o.name, m[k], want)
				}
			}
			for _, k := range []string{"timeCreated", "updated"} {
				stamp, _ := m[k].(string)
				when, err := time.Parse(time.RFC3339Nano, stamp)
				if err != nil || when.IsZero() || !when.Equal(o.modified) {
					t.Errorf("%s of %q got %q, stored %v", k, o.name, stamp, o.modified)
				}
			}
			for _, k := range []string{"generation", "metageneration"} {
				value, ok := m[k].(string)
				if !ok || strings.TrimSpace(value) == "" {
					t.Errorf("%s of %q got %#v", k, o.name, m[k])
				}
			}
			gen, _ := m["generation"].(string)
			if first != "" && first != gen {
				t.Error("generation changed on reread")
			}
			meta, _ := m["metageneration"].(string)
			if firstMeta != "" && firstMeta != meta {
				t.Error("metageneration changed on reread, though nothing changed the file")
			}
			first, firstMeta = gen, meta
		}
	}
}

func TestReadFileWebMedia(t *testing.T) {
	e := readFileWebNew(t, true)
	for _, i := range []int{0, 1, 2, 4} {
		o := e.objects[i]
		n := len(o.data)
		type interval struct {
			header     string
			start, end int
		}
		all := []interval{{"", 0, n}}
		if n > 0 {
			start := int(o.data[n-1]) % (n - 2)
			all = append(all, interval{"bytes=0-0", 0, 1}, interval{"bytes=2-", 2, n}, interval{"bytes=-3", n - 3, n}, interval{fmt.Sprintf("bytes=%d-%d", start, start+1), start, start + 2}, interval{fmt.Sprintf("bytes=1-%d", n+500), 1, n})
		}
		for j, c := range all {
			headers := map[string]string{}
			want := 200
			if c.header != "" {
				headers["Range"] = c.header
				want = 206
			}
			r := e.do(t, "GET", e.path(o.name)+"?alt=media", []string{"Firebase ", "Bearer "}[j%2]+e.valid, headers)
			if r.code != want || !bytes.Equal(r.data, o.data[c.start:c.end]) {
				t.Fatalf("file %q range %q: got %d with %d bytes, want %d and bytes [%d,%d)", o.name, c.header, r.code, len(r.data), want, c.start, c.end)
			}
			if want == 206 && r.h.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", c.start, c.end-1, n) {
				t.Errorf("range %q gave %q", c.header, r.h.Get("Content-Range"))
			}
			if strings.Split(r.h.Get("Content-Type"), ";")[0] != o.kind || !strings.EqualFold(r.h.Get("X-Content-Type-Options"), "nosniff") || !readFileWebSandbox(r.h.Get("Content-Security-Policy")) {
				t.Errorf("file response %q with range %q has headers %v", o.name, c.header, r.h)
			}
		}
	}
}
func readFileWebSandbox(policy string) bool {
	for d := range strings.SplitSeq(policy, ";") {
		if strings.EqualFold(strings.TrimSpace(d), "sandbox") {
			return true
		}
	}
	return false
}

func TestReadFileWebRules(t *testing.T) {
	e := readFileWebNew(t, true)
	for _, c := range []struct {
		i     int
		token string
		code  int
	}{
		{1, e.valid, 200}, {1, e.other, 403}, {1, "", 403}, {3, e.valid, 403}, {2, "", 200}, {2, e.other, 200}, {1, "invalid", 401}, {1, e.agent, 403}, {2, e.agent, 200},
	} {
		name := e.objects[c.i].name
		authz := ""
		if c.token != "" {
			authz = "Bearer " + c.token
		}
		native := e.do(t, "GET", "/v1/buckets/"+e.bucket+"/objects/"+name, authz, nil)
		want := c.code
		if want == 200 {
			want = 307
		}
		if native.code != want {
			t.Fatalf("native read %q: %d, want %d", name, native.code, want)
		}
		for _, scheme := range []string{"Bearer ", "Firebase "} {
			if c.token != "" {
				authz = scheme + c.token
			}
			for _, q := range []string{"", "?alt=media"} {
				r := e.do(t, "GET", e.path(name)+q, authz, nil)
				if c.code != 200 {
					r.wantError(t, c.code)
					if q != "" {
						e.do(t, "GET", e.path(name)+q, authz, map[string]string{"Range": "bytes=0-1"}).wantError(t, c.code)
					}
				} else if r.code != 200 {
					t.Errorf("allowed %s read %q: got %d", scheme, name+q, r.code)
				}
				// Whoever asks for the headers alone learns no more, and gets no less.
				head := e.do(t, "HEAD", e.path(name)+q, authz, nil)
				if head.code != c.code || len(head.data) != 0 {
					t.Errorf("HEAD of %q answers %d with %d bytes, want %d", name+q, head.code, len(head.data), c.code)
				}
				if o := e.objects[c.i]; c.code != 200 {
					if n := head.h.Get("Content-Length"); n != "" && n == strconv.Itoa(len(o.data)) || strings.HasPrefix(head.h.Get("Content-Type"), o.kind) {
						t.Errorf("a refused HEAD of %q tells about the file: %v", name+q, head.h)
					}
				} else if q != "" && (!strings.HasPrefix(head.h.Get("Content-Type"), o.kind) || !strings.EqualFold(head.h.Get("X-Content-Type-Options"), "nosniff") || !readFileWebSandbox(head.h.Get("Content-Security-Policy"))) {
					t.Errorf("HEAD of %q has headers %v", name+q, head.h)
				}
			}
		}
	}
}

func TestReadFileWebRoutes(t *testing.T) {
	e := readFileWebNew(t, true)
	name := e.objects[2].name
	token := "Firebase " + e.valid
	for _, q := range []string{"", "?alt=media"} {
		for _, bucket := range []string{e.bucket, "missing-" + readFileWebID() + ".appspot.com"} {
			e.do(t, "GET", "/v0/b/"+bucket+"/o/"+url.PathEscape(name)+q, token, nil).wantError(t, 404)
		}
		e.do(t, "GET", e.path("missing/"+readFileWebID())+q, token, nil).wantError(t, 404)
		r := e.do(t, "GET", "/v0/b/"+e.alias+"/o/"+name+q, token, nil)
		if r.code != 404 && r.code != 400 {
			t.Errorf("unescaped slash: %d", r.code)
		}
	}
	e.do(t, "GET", e.path("closed/missing-"+readFileWebID()), token, nil).wantError(t, 403)
	// Each address of a bucket has its own files, and its letter case counts.
	second := "/v0/b/" + e.alias2 + "/o/"
	if r := e.do(t, "GET", second+url.PathEscape(e.objects[5].name)+"?alt=media", token, nil); r.code != 200 || string(r.data) != "second" {
		t.Errorf("a file of the second bucket: %d %q", r.code, r.data)
	}
	for _, q := range []string{"", "?alt=media"} {
		e.do(t, "GET", e.path(e.objects[5].name)+q, token, nil).wantError(t, 404)
		e.do(t, "GET", "/v0/b/"+strings.ToUpper(e.alias[:1])+e.alias[1:]+"/o/"+url.PathEscape(name)+q, token, nil).wantError(t, 404)
		// A name that would lead out of its folder is none.
		for _, bad := range []string{"../" + e.bucket2 + "/" + e.objects[5].name, "shared/../" + name, "shared/./info.txt"} {
			for _, p := range []string{url.PathEscape(bad), strings.ReplaceAll(url.PathEscape(bad), ".", "%2E")} {
				e.do(t, "GET", "/v0/b/"+e.alias+"/o/"+p+q, token, nil).wantError(t, 400)
			}
		}
	}
	// Nor does a refusal say where the files really are.
	for _, r := range []readFileWebReply{
		e.do(t, "GET", e.path("missing/"+readFileWebID()), token, nil),
		e.do(t, "GET", e.path("missing/"+readFileWebID())+"?alt=media", token, nil),
		e.do(t, "GET", e.path(e.objects[3].name), token, nil),
		e.do(t, "GET", e.path("shared/../x"), token, nil),
		e.do(t, "GET", "/v0/b/unknown.appspot.com/o/x", token, nil),
		e.do(t, "PATCH", e.path(name), token, nil),
	} {
		if all := fmt.Sprintf("%s %v", r.data, r.h); strings.Contains(all, e.bucket) || strings.Contains(all, e.bucket2) || strings.Contains(all, e.physical) {
			t.Errorf("an answer %d names the bucket behind the address: %s", r.code, all)
		}
	}
	msg := e.do(t, "PATCH", e.path(name), token, nil).wantError(t, 400)
	explained := (strings.Contains(msg, "support") || strings.Contains(msg, "yet") || strings.Contains(msg, "cannot") || strings.Contains(msg, "unavailable") || strings.Contains(msg, "not possible") || strings.Contains(msg, "disabled") || strings.Contains(msg, "not implemented"))
	if !explained {
		t.Errorf("PATCH should explain why changes are unavailable, got %q", msg)
	}
	off := readFileWebNew(t, false)
	for _, q := range []string{"", "?alt=media"} {
		if r := off.do(t, "GET", off.path(off.objects[2].name)+q, "Bearer "+off.valid, nil); r.code != 404 {
			t.Errorf("without mappings: got %d", r.code)
		}
	}
	if r := off.do(t, "GET", "/v1/buckets/"+off.bucket+"/objects/shared/info.txt", "", nil); r.code != 307 {
		t.Errorf("native read without mappings: %d", r.code)
	}
}

func TestReadFileWebCORS(t *testing.T) {
	e := readFileWebNew(t, true)
	fields := []string{"authorization", "x-firebase-storage-version", "x-firebase-gmpid", "x-firebase-appcheck", "range"}
	p := e.path(e.objects[0].name) + "?alt=media"
	headers := map[string]string{"Origin": e.origin, "Access-Control-Request-Method": "GET", "Access-Control-Request-Headers": strings.Join(fields, ", ")}
	r := e.do(t, "OPTIONS", p, "", headers)
	if r.code/100 != 2 || r.h.Get("Access-Control-Allow-Origin") != e.origin {
		t.Fatalf("preflight %d %v", r.code, r.h)
	}
	contains := func(k, v string) bool {
		for item := range strings.SplitSeq(strings.Join(r.h.Values(k), ","), ",") {
			if strings.EqualFold(strings.TrimSpace(item), v) {
				return true
			}
		}
		return false
	}
	for _, field := range fields {
		if !contains("Access-Control-Allow-Headers", field) {
			t.Errorf("preflight omits %s", field)
		}
	}
	if !contains("Access-Control-Allow-Methods", "GET") {
		t.Error("GET absent from preflight")
	}
	headers["Origin"] = "https://unlisted.example"
	if denied := e.do(t, "OPTIONS", p, "", headers); denied.h.Get("Access-Control-Allow-Origin") != "" {
		t.Error("preflight allows an unlisted page")
	}
	for _, q := range []string{"", "?alt=media"} {
		get := e.do(t, "GET", e.path(e.objects[0].name)+q, "Firebase "+e.valid, map[string]string{"Origin": e.origin, "X-Firebase-Storage-Version": "webjs/1.0", "X-Firebase-GMPID": "demo"})
		if get.code != 200 || get.h.Get("Access-Control-Allow-Origin") != e.origin {
			t.Errorf("web read %s: %d %v", q, get.code, get.h)
		}
		for _, page := range []string{"https://unlisted.example", e.origin + ".evil.example", "null"} {
			get := e.do(t, "GET", e.path(e.objects[2].name)+q, "", map[string]string{"Origin": page})
			if get.h.Get("Access-Control-Allow-Origin") != "" || get.h.Get("Access-Control-Allow-Credentials") != "" {
				t.Errorf("a page at %s may read %s: %v", page, q, get.h)
			}
		}
	}
}

func TestReadFileWebGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	guide := string(raw)
	for _, term := range []string{"-firebase-buckets", "getMetadata", "getBytes"} {
		if !strings.Contains(guide, term) {
			t.Errorf("storage guide missing %s", term)
		}
	}
	if !regexp.MustCompile(`-firebase-buckets[ =]\S+=\S+`).MatchString(guide) {
		t.Error("show how -firebase-buckets names a bucket")
	}
	if !strings.Contains(guide, "connectStorageEmulator") && !strings.Contains(guide, ".host") && !strings.Contains(guide, "storageHost") {
		t.Error("show SDK host setup")
	}
}

func TestReadFileWebDemo(t *testing.T) {
	fmt.Println("GET /v0/b/{bucket}/o/shared%2Finfo.txt?alt=media with Range bytes=1-3")
	e := readFileWebNew(t, true)
	r := e.do(t, "GET", e.path("shared/info.txt")+"?alt=media", "Firebase "+e.valid, map[string]string{"Range": "bytes=1-3"})
	fmt.Printf("HTTP %d, %s, %q\n", r.code, r.h.Get("Content-Range"), r.data)
	if r.code != 206 || string(r.data) != "ell" || r.h.Get("Content-Range") != "bytes 1-3/5" {
		t.Error("wanted the three requested bytes of hello")
	}
}
