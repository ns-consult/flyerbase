package main

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // what the service gives as md5Hash
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

const filesSchema = `entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Agent = { roles: Set<String> };
entity Workload = { roles: Set<String> };
entity Folder in [Folder];
entity StorageObject in [Folder] = { path: String, owner?: User, size: Long, contentType: String };
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

// filesRules: a server may do anything, a user has the folder users/{uid} for small images, one of which can't be
// deleted, and everybody reads what is in public.
const filesRules = `permit (principal is Workload, action, resource is StorageObject);
permit (principal is User, action == Action::"readObject", resource)
when { resource has owner && resource.owner == principal };
permit (principal is User, action == Action::"writeObject", resource)
when { resource has owner && resource.owner == principal && resource.size <= 1000 && resource.contentType like "image/*" };
permit (principal is User, action == Action::"deleteObject", resource)
when { resource has owner && resource.owner == principal && resource.contentType != "image/keep" };
permit (principal, action == Action::"readObject", resource is StorageObject in Folder::"public");
`

func filesRuleset(t *testing.T, schema, policy string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"schema.cedarschema": schema, "files.cedar": policy} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// startFiles starts an emulator with the rules above.
func startFiles(t *testing.T, flags ...string) *tqEmulator {
	t.Helper()
	return startTQEmulator(t, "", append([]string{"-rules", filesRuleset(t, filesSchema, filesRules)}, flags...)...)
}

// kill ends it as a power cut would.
func (e *tqEmulator) kill() {
	_ = e.cmd.Process.Kill()
	<-e.ended
}

func filesWord(begin string) string {
	b := []byte(begin)
	for range 6 + rand.IntN(5) {
		b = append(b, "abcdefghijkmnopqrstuvwxyz"[rand.IntN(25)])
	}
	return string(b)
}

func filesUser(t *testing.T, uid string) string { return tqToken(t, map[string]any{"sub": uid}) }

func filesServer(t *testing.T) string {
	return tqToken(t, map[string]any{"sub": "backend", "kind": "workload"})
}

// filesClient doesn't follow redirects.
var filesClient = &http.Client{
	Timeout:       60 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type filesAnswer struct {
	status int
	header http.Header
	raw    []byte
	body   map[string]any
}

// filesDo sends one request. Each pair of more is a header.
func filesDo(t *testing.T, method, addr, token string, body []byte, more ...string) filesAnswer {
	t.Helper()
	a, err := filesTry(t.Context(), method, addr, token, body, more...)
	if err != nil {
		t.Fatalf("%s %s: %v", method, addr, err)
	}
	return a
}

func filesTry(ctx context.Context, method, addr, token string, body []byte, more ...string) (a filesAnswer, err error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	return filesSend(ctx, method, addr, token, r, int64(len(body)), more...)
}

func filesSend(ctx context.Context, method, addr, token string, body io.Reader, size int64, more ...string) (a filesAnswer, err error) {
	req, err := http.NewRequestWithContext(ctx, method, addr, body)
	if err != nil {
		return a, err
	}
	req.ContentLength = size
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(more); i += 2 {
		req.Header.Set(more[i], more[i+1])
	}
	resp, err := filesClient.Do(req)
	if err != nil {
		return a, err
	}
	defer func() { _ = resp.Body.Close() }()
	if a.raw, err = io.ReadAll(resp.Body); err != nil {
		return a, err
	}
	a.status, a.header = resp.StatusCode, resp.Header
	_ = json.Unmarshal(a.raw, &a.body)
	return a, nil
}

// filesAt is the address of a file.
func filesAt(base, bucket, name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = strings.ReplaceAll(url.PathEscape(s), ".", "%2E")
	}
	return base + "/v1/buckets/" + bucket + "/objects/" + strings.Join(segs, "/")
}

func filesPut(t *testing.T, base, token, bucket, name, typ string, data []byte) map[string]any {
	t.Helper()
	a := filesDo(t, http.MethodPut, filesAt(base, bucket, name), token, data, "Content-Type", typ)
	if a.status != http.StatusCreated {
		t.Fatalf("upload of %.80q: %d %s", name, a.status, a.raw)
	}
	return a.body
}

// filesSigned asks for the signed address of a file.
func filesSigned(t *testing.T, base, token, bucket, name, more string) (addr string, until time.Time) {
	t.Helper()
	a := filesDo(t, http.MethodGet, filesAt(base, bucket, name)+"?alt=url"+more, token, nil)
	addr, _ = a.body["url"].(string)
	at, _ := a.body["expiresAt"].(string)
	until, err := time.Parse(time.RFC3339, at)
	if a.status != http.StatusOK || err != nil {
		t.Fatalf("the signed address of %.80q: %d %s", name, a.status, a.raw)
	}
	if !strings.HasPrefix(addr, base+"/") {
		t.Fatalf("the signed address is %s, want one of the emulator, %s", addr, base)
	}
	return addr, until
}

// filesRead downloads a file through its signed address.
func filesRead(t *testing.T, base, token, bucket, name string) (typ string, data []byte) {
	t.Helper()
	addr, _ := filesSigned(t, base, token, bucket, name, "")
	a := filesDo(t, http.MethodGet, addr, "", nil)
	if a.status != http.StatusOK {
		t.Fatalf("download of %.80q: %d %s", name, a.status, a.raw)
	}
	return a.header.Get("Content-Type"), a.raw
}

func filesMD5(data []byte) string {
	sum := md5.Sum(data) //nolint:gosec // see import
	return base64.StdEncoding.EncodeToString(sum[:])
}

// filesStore is as much of an S3 store as the storage service needs, in memory. The service itself runs on it, to say
// what the emulator has to answer.
type filesStore struct {
	mu   sync.Mutex
	objs map[string]filesStored
}

type filesStored struct {
	data []byte
	typ  string
	meta http.Header
}

func (s *filesStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/store/")
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	o, there := s.objs[key]
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		type entry struct{ Key string }
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []entry
		}
		for _, k := range slices.Sorted(maps.Keys(s.objs)) {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) && k > r.URL.Query().Get("start-after") {
				out.Contents = append(out.Contents, entry{k})
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut:
		if there && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
			return
		}
		meta := http.Header{}
		for k, v := range r.Header {
			if strings.HasPrefix(k, "X-Amz-Meta-") {
				meta[k] = v
			}
		}
		from := r.Header.Get("X-Amz-Copy-Source")
		if from != "" {
			from, _ = url.PathUnescape(strings.TrimPrefix(from, "/"))
			body = s.objs[strings.TrimPrefix(from, "store/")].data
		}
		s.objs[key] = filesStored{body, r.Header.Get("Content-Type"), meta}
		w.Header().Set("ETag", filesETag(body))
		if from != "" {
			_, _ = fmt.Fprintf(w, "<CopyObjectResult><ETag>%s</ETag></CopyObjectResult>", filesETag(body))
		}
	case r.Method == http.MethodDelete:
		delete(s.objs, key)
		w.WriteHeader(http.StatusNoContent)
	case !there:
		w.WriteHeader(http.StatusNotFound)
	default:
		maps.Copy(w.Header(), o.meta)
		w.Header().Set("Content-Type", o.typ)
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.Header().Set("ETag", filesETag(o.data))
		_, _ = w.Write(o.data)
	}
}

func filesETag(data []byte) string {
	sum := md5.Sum(data) //nolint:gosec // see import
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// startFilesService is the storage service, with the same rules and the names of the emulator's project.
func startFilesService(t *testing.T, project, env string) (string, jetstream.JetStream) {
	t.Helper()
	store := httptest.NewServer(&filesStore{objs: map[string]filesStored{}})
	t.Cleanup(store.Close)
	rs, err := rules.LoadDir(filesRuleset(t, filesSchema, filesRules))
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	api := &storage.API{
		Blobs: storage.NewS3(storage.S3Config{Endpoint: store.URL, Bucket: "store", AccessKey: "a", SecretKey: "b"}),
		Rules: rules.New(rs), Auth: caller.Authenticator{Verifier: unsignedTokens{}}, JS: js, Project: project, Env: env,
		Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/storage", project, env),
	}
	if err := api.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv.URL, js
}

// filesEvents are the events of a stream, without what is new each time.
func filesEvents(t *testing.T, js jetstream.JetStream, project, env string) (out []string) {
	t.Helper()
	s, err := js.Stream(t.Context(), strings.ToUpper("FB_"+project+"_"+env+"_STORAGE"))
	if err != nil {
		t.Fatalf("the stream of the events of files: %v", err)
	}
	info, err := s.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{} // which generation it is, of those that there were
	for n := info.State.FirstSeq; n <= info.State.LastSeq; n++ {
		m, err := s.GetMsg(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		var e map[string]any
		if err := json.Unmarshal(m.Data, &e); err != nil {
			t.Fatal(err)
		}
		data, _ := e["data"].(map[string]any)
		gen, _ := data["generation"].(string)
		if _, ok := seen[gen]; !ok {
			seen[gen] = len(seen) + 1
		}
		if e["type"] == event.ObjectFinalized && gen != e["id"] {
			t.Errorf("the event %v has the generation %q, want its id", e["id"], gen)
		}
		data["generation"] = seen[gen]
		for _, k := range []string{"id", "time", "traceparent", "correlationid"} {
			delete(e, k)
		}
		b, _ := json.Marshal(e)
		out = append(out, m.Subject+" "+string(b))
	}
	return out
}

// TestEmulatorFilesDemo puts a file into the emulator, lists it and opens it.
func TestEmulatorFilesDemo(t *testing.T) {
	e := startFiles(t)
	ada := filesUser(t, "ada")
	at := e.apiURL + "/v1/buckets/uploads/objects"
	put := filesDo(t, http.MethodPut, at+"/users/ada/cat.png", ada, []byte("a cat"), "Content-Type", "image/png")
	fmt.Printf("PUT users/ada/cat.png as ada      -> %d, %v bytes of %v\n", put.status, put.body["size"], put.body["contentType"])
	list := filesDo(t, http.MethodGet, at+"?folder=users/ada", ada, nil)
	fmt.Printf("list of users/ada                 -> %d, %v\n", list.status, list.body["files"])
	link := filesDo(t, http.MethodGet, at+"/users/ada/cat.png?alt=url", ada, nil)
	addr, _ := link.body["url"].(string)
	var open filesAnswer
	if strings.HasPrefix(addr, e.apiURL+"/") {
		open = filesDo(t, http.MethodGet, addr, "", nil)
	}
	fmt.Printf("its signed address without a token -> %d, %s\n", open.status, open.raw)
	bob := filesDo(t, http.MethodGet, at+"/users/ada/cat.png?alt=url", filesUser(t, "bob"), nil)
	fmt.Printf("its signed address for bob        -> %d\n", bob.status)
	if put.status != http.StatusCreated || list.status != http.StatusOK || open.status != http.StatusOK || string(open.raw) != "a cat" || bob.status != http.StatusForbidden {
		t.Errorf("%d %d %d %q %d, want 201, 200, 200 with the file, and 403", put.status, list.status, open.status, open.raw, bob.status)
	}
}

// TestEmulatorFilesAnswers sends the same requests to the emulator and to the storage service, which answer the same
// and tell the log the same.
func TestEmulatorFilesAnswers(t *testing.T) {
	t.Parallel()
	project, env := filesWord("p"), filesWord("e")
	e := startFiles(t, "-project", project, "-env", env)
	service, js := startFilesService(t, project, env)
	uid, other := filesWord("ada"), filesWord("bob")
	user, server := filesUser(t, uid), filesServer(t)
	word := filesWord("w")
	image := []byte(strings.Repeat(word, 20))
	bucket := filesWord("b")
	own := "/v1/buckets/" + bucket + "/objects/users/" + uid + "/"
	all := "/v1/buckets/" + bucket + "/objects"
	size := func(n int) []byte { return bytes.Repeat([]byte(word), n/len(word)+1)[:n] }
	png := []string{"Content-Type", "image/png"}
	for _, c := range []struct {
		method, path, token string
		body                []byte
		header              []string
	}{
		{"PUT", own + "a.png", user, image, png},
		{"PUT", own + "a.png", user, []byte(word), []string{"Content-Type", "image/jpeg"}}, // another one in its place
		{"PUT", own + "none", user, image, nil},                                            // no type
		{"PUT", all + "/none", server, image, nil},
		{"PUT", all + "/empty", server, []byte{}, []string{"Content-Type", "text/plain; charset=utf-8"}},
		{"PUT", own + "a.txt", user, image, []string{"Content-Type", "text/plain"}},
		{"PUT", own + "large.png", user, size(1001), png},
		{"PUT", own + "just.png", user, size(1000), png},
		{"PUT", own + "keep.png", user, image, []string{"Content-Type", "image/keep"}},
		{"PUT", all + "/users/" + other + "/a.png", user, image, png},
		{"PUT", own + "b.png", "", image, png},
		{"PUT", own + "b.png", "no token!", image, png},
		{"PUT", all + "/users/" + uid, server, image, png}, // a file with the name of a folder
		{"PUT", all + "/public/%C3%A9%20%22x%22.png", server, image, png},
		{"PUT", all + "/a%2F..%2F..%2Fb", server, image, png},
		{"PUT", all + "/%2E%2E/b", server, image, png},
		{"PUT", all + "/a%2F%2Fb", server, image, png},
		{"PUT", all + "/a%0Ab", server, image, png},
		{"PUT", all + "/" + strings.Repeat("n", 1025), server, image, png},
		{"PUT", "/v1/buckets/No%20Bucket/objects/a", server, image, png},
		{"GET", own + "a.png", user, nil, nil},
		{"GET", own + "a.png", filesUser(t, other), nil, nil},
		{"GET", own + "a.png?alt=url", "", nil, nil},
		{"GET", own + "nothing.png?alt=url", user, nil, nil},
		{"GET", all + "/users/" + other + "/nothing.png", user, nil, nil},
		{"GET", all + "/public/nothing.png", "", nil, nil},
		{"GET", own + "a.png?alt=url&download=a%2Fb", user, nil, nil},
		{"GET", own + "a.png?alt=url&download=%zz", user, nil, nil},
		{"GET", all, user, nil, nil},
		{"GET", all, "", nil, nil},
		{"GET", all + "?folder=users/" + uid + "/&pageSize=2", user, nil, nil},
		{"GET", all + "?folder=users&pageSize=1", server, nil, nil},
		{"GET", all + "?folder=nowhere", server, nil, nil},
		{"GET", all + "?folder=..", server, nil, nil},
		{"GET", all + "?pageSize=1001", server, nil, nil},
		{"GET", all + "?pageToken=x", server, nil, nil},
		{"POST", own + "copy.png?copyFrom=users/" + uid + "/a.png", user, nil, nil},
		{"POST", own + "moved.png?move=true&copyFrom=users/" + uid + "/copy.png", user, nil, nil},
		{"POST", own + "gone.png?move=true&copyFrom=users/" + uid + "/keep.png", user, nil, nil},
		{"POST", own + "just.png?copyFrom=users/" + uid + "/a.png", user, nil, nil}, // in place of another
		{"POST", own + "x.png?copyFrom=users/" + uid + "/nothing.png", user, nil, nil},
		{"POST", own + "a.png?copyFrom=users/" + uid + "/a.png", user, nil, nil},
		{"POST", all + "/public/a.png?copyFrom=users/" + uid + "/a.png", user, nil, nil},
		{"POST", own + "x.png?copyFrom=users/" + uid + "/a.png&move=maybe", user, nil, nil},
		{"POST", own + "a.png", user, nil, nil}, // known already
		{"POST", own + "nothing.png", user, nil, nil},
		{"PUT", own + "a.png", user, image, []string{"Content-Type", "image/png", "If-None-Match", "*"}},
		{"PUT", own + "new.png", user, image, []string{"Content-Type", "image/png", "If-None-Match", "*"}},
		{"PUT", own + "newer.png", user, image, []string{"Content-Type", "image/png", "If-None-Match", `"x"`}},
		{"PUT", all + "/users/" + other + "/a.png", user, image, []string{"Content-Type", "image/png", "If-None-Match", "*"}},
		{"POST", own + "new.png?copyFrom=users/" + uid + "/a.png", user, nil, []string{"If-None-Match", "*"}},
		{"POST", own + "newest.png?move=true&copyFrom=users/" + uid + "/new.png", user, nil, []string{"If-None-Match", "*"}},
		{"DELETE", own + "keep.png", user, nil, nil},
		{"DELETE", own + "nothing.png", user, nil, nil},
		{"DELETE", all + "/users/" + other + "/a.png", user, nil, nil},
		{"DELETE", own + "moved.png", user, nil, nil},
		{"DELETE", own + "moved.png", user, nil, nil}, // gone
		{"DELETE", all + "/users/" + uid, server, nil, nil},
		{"GET", all + "?folder=users/" + uid, user, nil, nil},
		{"PATCH", own + "a.png", user, nil, nil},
		{"PUT", all + "/most", server, size(32 << 20), png},
		{"PUT", all + "/more", server, size(32<<20 + 1), png},
		{"GET", all, server, nil, nil},
	} {
		what := fmt.Sprintf("%s %.120s with %d bytes, %q", c.method, c.path, len(c.body), c.header)
		got := filesDo(t, c.method, e.apiURL+c.path, c.token, c.body, c.header...)
		want := filesDo(t, c.method, service+c.path, c.token, c.body, c.header...)
		if got.status != want.status {
			t.Errorf("%s: %d %.200s, want %d %.200s as the service", what, got.status, got.raw, want.status, want.raw)
			continue
		}
		for _, h := range []string{"Content-Type", "Cache-Control", "Www-Authenticate"} {
			if got.header.Get(h) != want.header.Get(h) {
				t.Errorf("%s: %s is %q, want %q", what, h, got.header.Get(h), want.header.Get(h))
			}
		}
		if want.status == http.StatusTemporaryRedirect {
			if to := got.header.Get("Location"); !strings.HasPrefix(to, e.apiURL+"/") {
				t.Errorf("%s: leads to %q, want the emulator", what, to)
			}
			continue
		}
		for _, k := range []string{"eventId", "generation", "url", "expiresAt", "nextPageToken"} {
			if (got.body[k] == nil) != (want.body[k] == nil) {
				t.Errorf("%s: %s is %v, and %v in the service's answer", what, k, got.body[k], want.body[k])
			}
			delete(got.body, k)
			delete(want.body, k)
		}
		g, _ := json.Marshal(got.body)
		if w, _ := json.Marshal(want.body); !bytes.Equal(g, w) {
			t.Errorf("%s:\n got %.400s\nwant %.400s", what, g, w)
		}
	}
	// Ask each server for its own continuation. Compare the entries, never
	// the opaque tokens, and bound the walk even if a token repeats.
	for _, sub := range []string{"alpha", "bravo/item", "charlie", "delta", "echo/item", "foxtrot"} {
		for _, base := range []string{e.apiURL, service} {
			filesPut(t, base, server, bucket, "pages/"+sub, "image/png", image)
		}
	}
	filesComparePages(t, e.apiURL+all, service+all, server)
	_, ejs, _ := e.connectTasks(t)
	got, want := filesEvents(t, ejs, project, env), filesEvents(t, js, project, env)
	if !slices.Equal(got, want) {
		t.Errorf("the emulator's events are\n%s\nwant those of the service:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func filesComparePages(t *testing.T, emulator, service, token string) {
	t.Helper()
	page := func(base, next string) storage.Listing {
		t.Helper()
		addr := base + "?folder=pages&pageSize=2"
		if next != "" {
			addr += "&pageToken=" + url.QueryEscape(next)
		}
		a := filesDo(t, http.MethodGet, addr, token, nil)
		var l storage.Listing
		if err := json.Unmarshal(a.raw, &l); err != nil || a.status != http.StatusOK {
			t.Fatalf("listing %s: %d %.200s, %v", base, a.status, a.raw, err)
		}
		return l
	}
	var got, want storage.Listing
	for i := 1; i <= 3; i++ {
		got, want = page(emulator, got.NextPageToken), page(service, want.NextPageToken)
		if !slices.Equal(got.Files, want.Files) || !slices.Equal(got.Folders, want.Folders) ||
			(got.NextPageToken != "") != (i < 3) || (want.NextPageToken != "") != (i < 3) {
			t.Fatalf("page %d: got %+v, want %+v", i, got, want)
		}
	}
}

// TestEmulatorFilesDownload opens files at their signed addresses: whole, in part and under a name.
func TestEmulatorFilesDownload(t *testing.T) {
	t.Parallel()
	e := startFiles(t)
	tok := filesServer(t)
	data := make([]byte, 5000+rand.IntN(5000))
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	name := "public/" + filesWord("f") + ".bin"
	put := filesPut(t, e.apiURL, tok, "b", name, "application/x-"+filesWord("t")+`; v="1"`, data)
	if put["md5Hash"] != filesMD5(data) {
		t.Errorf("md5Hash is %v, want %s", put["md5Hash"], filesMD5(data))
	}
	addr, until := filesSigned(t, e.apiURL, "", "b", name, "")
	if d := time.Until(until); d < 14*time.Minute || d > 16*time.Minute {
		t.Errorf("the address is good for %s, want 15 minutes", d)
	}
	a := filesDo(t, http.MethodGet, addr, "", nil)
	if a.status != http.StatusOK || !bytes.Equal(a.raw, data) || a.header.Get("Content-Type") != put["contentType"] || a.header.Get("Content-Length") != strconv.Itoa(len(data)) {
		t.Errorf("the whole file: %d, %d bytes, %v", a.status, len(a.raw), a.header)
	}
	if d := a.header.Get("Content-Disposition"); d != "" {
		t.Errorf("without a name for the download, Content-Disposition is %q", d)
	}
	from, to := 1+rand.IntN(1000), 2000+rand.IntN(1000)
	n := len(data)
	for _, c := range []struct {
		ask, say string
		want     []byte
	}{
		{fmt.Sprintf("bytes=%d-%d", from, to), fmt.Sprintf("bytes %d-%d/%d", from, to, n), data[from : to+1]},
		{fmt.Sprintf("bytes=%d-", to), fmt.Sprintf("bytes %d-%d/%d", to, n-1, n), data[to:]},
		{fmt.Sprintf("bytes=-%d", from), fmt.Sprintf("bytes %d-%d/%d", n-from, n-1, n), data[n-from:]},
		{fmt.Sprintf("bytes=%d-%d", to, n+100), fmt.Sprintf("bytes %d-%d/%d", to, n-1, n), data[to:]},
	} {
		a := filesDo(t, http.MethodGet, addr, "", nil, "Range", c.ask)
		if a.status != http.StatusPartialContent || !bytes.Equal(a.raw, c.want) || a.header.Get("Content-Range") != c.say || a.header.Get("Content-Type") != put["contentType"] {
			t.Errorf("Range: %s: %d with %d bytes, %q, want 206 with %d bytes, %q", c.ask, a.status, len(a.raw), a.header.Get("Content-Range"), len(c.want), c.say)
		}
	}
	if a := filesDo(t, http.MethodGet, addr, "", nil, "Range", fmt.Sprintf("bytes=%d-", n)); a.status != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("a part past the end: %d, want 416", a.status)
	}
	for ask, want := range map[string]string{
		"":                      `attachment; filename="` + strings.TrimPrefix(name, "public/") + `"`,
		"my \"cat\" & dog;.png": `attachment; filename="my \"cat\" & dog;.png"`,
		"Größe 1+1.png":         `attachment; filename*=UTF-8''Gr%C3%B6%C3%9Fe%201+1.png`,
	} {
		named, _ := filesSigned(t, e.apiURL, "", "b", name, "&download="+url.QueryEscape(ask))
		if a := filesDo(t, http.MethodGet, named, "", nil); a.status != http.StatusOK || a.header.Get("Content-Disposition") != want || !bytes.Equal(a.raw, data) {
			t.Errorf("a download as %q: %d with Content-Disposition %q, want %q", ask, a.status, a.header.Get("Content-Disposition"), want)
		}
		part := filesDo(t, http.MethodGet, named, "", nil, "Range", fmt.Sprintf("bytes=%d-%d", from, to))
		if part.status != http.StatusPartialContent || part.header.Get("Content-Disposition") != want ||
			part.header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", from, to, n) || !bytes.Equal(part.raw, data[from:to+1]) {
			t.Errorf("partial download as %q: %d with %v, want 206 with disposition %q and bytes %d-%d", ask, part.status, part.header, want, from, to)
		}
	}
	// Use the same name in two buckets and keep all the original URL's
	// credentials when switching buckets. A store may use opaque paths.
	left, right := filesWord("left"), filesWord("right")
	for _, bucket := range []string{left, right} {
		filesPut(t, e.apiURL, tok, bucket, name, "text/plain", []byte(bucket))
	}
	original, _ := filesSigned(t, e.apiURL, tok, left, name, "")
	if a := filesDo(t, http.MethodGet, original, "", nil); a.status != http.StatusOK || string(a.raw) != left {
		t.Fatalf("original bucket: %d %.100s", a.status, a.raw)
	}
	if strings.Contains(original, left) {
		swapped := strings.Replace(original, left, right, 1)
		if a := filesDo(t, http.MethodGet, swapped, "", nil); a.status != http.StatusForbidden {
			t.Errorf("with the bucket changed: %d %.100s, want 403", a.status, a.raw)
		}
	}
	// The address is one of the file and not of its bytes.
	filesPut(t, e.apiURL, tok, "b", name, "text/x-new", []byte("new"))
	if a := filesDo(t, http.MethodGet, addr, "", nil); a.status != http.StatusOK || string(a.raw) != "new" || a.header.Get("Content-Type") != "text/x-new" {
		t.Errorf("after another upload the address gives %d %.40q, want the new file", a.status, a.raw)
	}
	filesDo(t, http.MethodDelete, filesAt(e.apiURL, "b", name), tok, nil)
	if a := filesDo(t, http.MethodGet, addr, "", nil); a.status != http.StatusNotFound {
		t.Errorf("after the file was deleted the address gives %d, want 404", a.status)
	}
}

// filesOther changes a character in the middle of s to one that isn't the same in another case either.
func filesOther(s string) string {
	b := []byte(s)
	for i := len(b) / 2; i < len(b); i++ {
		switch c := b[i]; {
		case c >= '0' && c < '9', c >= 'a' && c < 'f', c >= 'A' && c < 'F':
			b[i]++
			return string(b)
		case c == '9', c == 'f', c == 'F', c >= 'g' && c <= 'z', c >= 'G' && c <= 'Z':
			b[i] = '1'
			return string(b)
		}
	}
	return s + "1"
}

// TestEmulatorFilesSignedAddress: it opens one file, until its time is over, and nothing else.
func TestEmulatorFilesSignedAddress(t *testing.T) {
	t.Parallel()
	e := startFiles(t, "-url-ttl", "3s")
	tok := filesServer(t)
	one, two := filesWord("one-"), filesWord("two-")
	filesPut(t, e.apiURL, tok, "b", one, "text/plain", []byte(one))
	filesPut(t, e.apiURL, tok, "b", two, "text/plain", []byte(two))
	began := time.Now()
	first, until := filesSigned(t, e.apiURL, tok, "b", one, "&download=x.txt")
	second, _ := filesSigned(t, e.apiURL, tok, "b", two, "&download=y.txt")
	if d := until.Sub(began); d < time.Second || d > 5*time.Second {
		t.Errorf("with -url-ttl 3s the address is good for %s", d)
	}
	if a := filesDo(t, http.MethodGet, first, "", nil); a.status != http.StatusOK || string(a.raw) != one {
		t.Fatalf("the address gives %d %s", a.status, a.raw)
	}
	u1, err1 := url.Parse(first)
	u2, err2 := url.Parse(second)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	changed := map[string]string{}
	if u1.RawQuery != "" && u1.Path != u2.Path {
		u := *u1
		u.RawQuery = u2.RawQuery
		changed["with what belongs to another file"] = u.String()
	}
	if u1.RawQuery != "" {
		u := *u1
		u.RawQuery = ""
		changed["without its query"] = u.String()
	}
	for k, v := range u1.Query() {
		u, q := *u1, u1.Query()
		q.Set(k, filesOther(v[0]))
		u.RawQuery = q.Encode()
		changed["with another "+k] = u.String()
		q.Del(k)
		u.RawQuery = q.Encode()
		changed["without "+k] = u.String()
	}
	dir, last := u1.Path[:strings.LastIndex(u1.Path, "/")+1], u1.Path[strings.LastIndex(u1.Path, "/")+1:]
	u := *u1
	u.Path, u.RawPath = dir+filesOther(last), ""
	changed["with another path"] = u.String()
	for what, addr := range changed {
		if a := filesDo(t, http.MethodGet, addr, "", nil); a.status != http.StatusForbidden || bytes.Contains(a.raw, []byte(one)) || bytes.Contains(a.raw, []byte(two)) {
			t.Errorf("the address %s, %s: %d %.200s, want 403", what, addr, a.status, a.raw)
		}
	}
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch} {
		if a := filesDo(t, method, first, "", []byte("mine")); a.status < 400 {
			t.Errorf("%s at the address: %d, want an error", method, a.status)
		}
	}
	if typ, data := filesRead(t, e.apiURL, tok, "b", one); string(data) != one || typ != "text/plain" {
		t.Errorf("after that the file is %q of type %s", data, typ)
	}
	for a := filesDo(t, http.MethodGet, first, "", nil); a.status != http.StatusForbidden; a = filesDo(t, http.MethodGet, first, "", nil) {
		if a.status != http.StatusOK || time.Since(began) > 8*time.Second {
			t.Fatalf("%s after it was made the address gives %d %.200s, want 403", time.Since(began), a.status, a.raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d := time.Since(began); d < 1900*time.Millisecond {
		t.Errorf("the address was good for only %s", d)
	}
}

// TestEmulatorFilesRules: the ruleset of the emulator decides, and one without the actions for files allows nothing.
func TestEmulatorFilesRules(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	ada, server := filesUser(t, "ada"), filesServer(t)
	e := startFiles(t, "-data", data)
	filesPut(t, e.apiURL, ada, "b", "users/ada/a.png", "image/png", []byte("a"))
	filesPut(t, e.apiURL, server, "b", "public/p.png", "image/png", []byte("p"))
	if _, got := filesRead(t, e.apiURL, "", "b", "public/p.png"); string(got) != "p" {
		t.Errorf("a guest reads %q of a public file", got)
	}
	e.stop()

	bare := filesRuleset(t, `entity User = { roles: Set<String>, emailVerified: Bool };
entity Guest;
entity Agent = { roles: Set<String> };
entity Workload = { roles: Set<String> };
entity Note;
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action get, list, create, update, delete appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [Note],
  context: RequestContext,
};
`, `permit (principal, action, resource);
`)
	e = startTQEmulator(t, "", "-rules", bare, "-data", data)
	for _, tok := range []string{"", ada, server} {
		for _, c := range [][2]string{
			{"PUT", "/users/ada/a.png"}, {"PUT", "/new.png"}, {"GET", "/users/ada/a.png"}, {"GET", "/public/p.png"}, {"GET", "/nothing.png"},
			{"POST", "/b.png?copyFrom=public/p.png"}, {"POST", "/public/p.png"}, {"DELETE", "/public/p.png"}, {"DELETE", "/nothing.png"},
		} {
			var body []byte
			if c[0] == "PUT" {
				body = []byte("x")
			}
			if a := filesDo(t, c[0], e.apiURL+"/v1/buckets/b/objects"+c[1], tok, body, "Content-Type", "image/png"); a.status != http.StatusForbidden {
				t.Errorf("%s %s under rules without files: %d %s, want 403", c[0], c[1], a.status, a.raw)
			}
		}
		a := filesDo(t, http.MethodGet, e.apiURL+"/v1/buckets/b/objects", tok, nil)
		if string(bytes.TrimSpace(a.raw)) != `{"files":[],"folders":[]}` {
			t.Errorf("a list under rules without files: %d %s, want nothing in it", a.status, a.raw)
		}
	}
}

// TestEmulatorFilesFunction: a dispatcher beside the emulator hands uploads and deletes to a function.
func TestEmulatorFilesFunction(t *testing.T) {
	t.Parallel()
	e := startFiles(t)
	nc, js, env := e.connectTasks(t)
	type call struct {
		header http.Header
		data   event.ObjectData
	}
	calls := make(chan call, 10)
	fn := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var c call
		c.header = r.Header
		_ = json.NewDecoder(r.Body).Decode(&c.data)
		calls <- c
	}))
	defer fn.Close()
	// It is there before the first file.
	startTQDispatcher(t, nc, js, env, []dispatch.Trigger{{
		Name: "fn-thumbs", Stream: "FB_DEMO_EMULATOR_STORAGE", Filter: "fb.demo.emulator.bucket.uploads.obj.users.>", URL: fn.URL,
	}})
	uid := filesWord("ada")
	tok, name := filesUser(t, uid), "users/"+uid+"/"+filesWord("a")+".png"
	filesPut(t, e.apiURL, filesServer(t), "uploads", "elsewhere/a.png", "image/png", []byte("not for the function"))
	put := filesPut(t, e.apiURL, tok, "uploads", name, "image/png", []byte("cat"))
	filesDo(t, http.MethodDelete, filesAt(e.apiURL, "uploads", name), tok, nil)
	types := []string{event.ObjectFinalized, event.ObjectDeleted}
	for range 2 { // in any order
		select {
		case c := <-calls:
			typ := c.header.Get("ce-type")
			i := slices.Index(types, typ)
			if i < 0 {
				t.Fatalf("the function gets %q, and waits for %q", typ, types)
			}
			types = slices.Delete(types, i, i+1)
			want := event.ObjectData{Bucket: "uploads", Name: name, Size: 3, ContentType: "image/png", MD5Hash: filesMD5([]byte("cat")), Generation: fmt.Sprint(put["generation"])}
			if c.data != want {
				t.Errorf("%s: the function gets %+v, want %+v", typ, c.data, want)
			}
			for h, v := range map[string]string{
				"ce-source": "//flyerbase/projects/demo/envs/emulator/storage", "ce-subject": "buckets/uploads/objects/" + name, "ce-authtype": "user", "ce-authid": uid,
			} {
				if c.header.Get(h) != v {
					t.Errorf("%s: the function gets %s: %q, want %q", typ, h, c.header.Get(h), v)
				}
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("the function gets no %s", types)
		}
	}
}

// filesNames are names that a careless store loses, mixes up or takes for a place on the disk.
func filesNames() []string {
	w := filesWord("n")
	return []string{
		w, w + "/x", w + "/x/y", w + "/X", strings.ToUpper(w), w + ".", w + " ", " " + w, w + ".json", w + ".tmp", w + "%2Fx", w + "%", w + "\\x", `..\` + w, "..." + w, "...",
		".hidden", w + ":x", w + "*?<>|\"'", "é" + w, "e\u0301" + w, w + "#a?b=c&d+e", "CON", "nul.txt", "-rf", "~", "$HOME/" + w, "jetstream/" + w, "files", "tmp/" + w,
		strings.Repeat("s", 300), strings.Repeat("s", 299) + "t", strings.Repeat("deep/", 200) + "x", strings.Repeat("é", 512),
	}
}

// filesTree is every path below a directory, but for what is in those to leave out.
func filesTree(t *testing.T, root string, without ...string) (out []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err == nil && slices.Contains(without, p) {
			return filepath.SkipDir
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		out = append(out, p)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestEmulatorFilesNames: each name is a file of its own, also after a restart, and none leads out of the directory.
func TestEmulatorFilesNames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	data := filepath.Join(root, "a", "b", "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	guard := filepath.Join(root, "a", "guard.txt")
	if err := os.WriteFile(guard, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := filesTree(t, root, data)
	tok := filesServer(t)
	e := startFiles(t, "-data", data)
	type file struct {
		text, typ string
		gen       any
	}
	want := map[[2]string]file{}
	for _, bucket := range []string{"uploads", "jetstream", "postgres"} {
		names := filesNames()
		if bucket != "uploads" {
			names = names[:3]
		}
		for _, name := range names {
			f := file{text: filesWord("text "), typ: "text/x-" + filesWord("")}
			f.gen = filesPut(t, e.apiURL, tok, bucket, name, f.typ, []byte(f.text))["generation"]
			want[[2]string{bucket, name}] = f
		}
	}
	// What would lead out.
	for _, p := range []string{"..%2F..%2Fguard.txt", "%2E%2E/%2E%2E/guard.txt", "x/%2E%2E/%2E%2E/%2E%2E/guard.txt", "%2Fetc%2F" + filesWord("x"), "." + "%2Fx", "x%00y"} {
		for _, method := range []string{http.MethodPut, http.MethodGet, http.MethodDelete} {
			var body []byte
			if method == http.MethodPut {
				body = []byte("out")
			}
			if a := filesDo(t, method, e.apiURL+"/v1/buckets/uploads/objects/"+p, tok, body); a.status < 400 {
				t.Errorf("%s %s: %d %s, want an error", method, p, a.status, a.raw)
			}
		}
		if a := filesDo(t, http.MethodPost, e.apiURL+"/v1/buckets/uploads/objects/out?copyFrom="+p, tok, nil); a.status < 400 {
			t.Errorf("a copy of %s: %d %s, want an error", p, a.status, a.raw)
		}
	}
	check := func(when string) {
		t.Helper()
		for k, f := range want {
			typ, got := filesRead(t, e.apiURL, tok, k[0], k[1])
			if string(got) != f.text || typ != f.typ {
				t.Errorf("%s, %.60q in %s is %q of type %s, want %q of type %s", when, k[1], k[0], got, typ, f.text, f.typ)
			}
			known := filesDo(t, http.MethodPost, filesAt(e.apiURL, k[0], k[1]), tok, nil) // says what the store knows
			if known.status != http.StatusOK || known.body["generation"] != f.gen || known.body["md5Hash"] != filesMD5([]byte(f.text)) {
				t.Errorf("%s, %.60q in %s: %d %s, want 200, the generation %v and the MD5 %s", when, k[1], k[0], known.status, known.raw, f.gen, filesMD5([]byte(f.text)))
			}
		}
		// Every folder of the bucket, all the way down.
		var names []string
		db := flyerbase.New(e.apiURL, func(context.Context) (string, error) { return tok, nil })
		for folders := []string{""}; len(folders) > 0; folders = folders[1:] {
			l, err := db.Bucket("uploads").ListAll(t.Context(), folders[0])
			if err != nil {
				t.Fatalf("%s, the list of %.60q: %v", when, folders[0], err)
			}
			folders = append(folders, l.Folders...)
			for _, f := range l.Files {
				names = append(names, f.Name)
			}
		}
		slices.Sort(names)
		var all []string
		for k := range want {
			if k[0] == "uploads" {
				all = append(all, k[1])
			}
		}
		slices.Sort(all)
		if !slices.Equal(names, all) {
			t.Errorf("%s the bucket has %.900q, want %.900q", when, names, all)
		}
	}
	// Copy the file, then move its original. The two destinations must
	// survive independently, with their own generations.
	source := filesWord("source")
	original := file{text: filesWord("bytes"), typ: "text/x-" + filesWord("type")}
	filesPut(t, e.apiURL, tok, "uploads", source, original.typ, []byte(original.text))
	for _, move := range []bool{false, true} {
		dst := filesWord("dest") + "/copy"
		addr := filesAt(e.apiURL, "uploads", dst) + "?copyFrom=" + source + "&move=" + strconv.FormatBool(move)
		a := filesDo(t, http.MethodPost, addr, tok, nil)
		gen, _ := a.body["generation"].(string)
		if a.status != http.StatusCreated || gen == "" {
			t.Fatalf("move=%t: %d %s", move, a.status, a.raw)
		}
		want[[2]string{"uploads", dst}] = file{original.text, original.typ, gen}
	}
	check("after the uploads")
	e.stop()
	e = startFiles(t, "-data", data)
	check("after a restart")
	for k := range want {
		if strings.HasSuffix(k[1], "/x") || k[1] == ".hidden" {
			if a := filesDo(t, http.MethodDelete, filesAt(e.apiURL, k[0], k[1]), tok, nil); a.status != http.StatusOK {
				t.Fatalf("delete %q: %d %s", k, a.status, a.raw)
			}
			delete(want, k)
		}
	}
	e.kill()
	e = startFiles(t, "-data", data)
	check("after a kill following acknowledged deletes")
	e.stop()
	if after := filesTree(t, root, data); !slices.Equal(after, before) {
		t.Errorf("outside of -data there is now %q, want %q", after, before)
	}
	if b, err := os.ReadFile(guard); err != nil || string(b) != "untouched" {
		t.Errorf("a file outside of -data is now %q, %v", b, err)
	}
}

// filesHalf begins an upload and sends only a part of it.
func filesHalf(t *testing.T, base, token, path string, size, sent int) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := fmt.Fprintf(c, "PUT %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: image/new\r\nContent-Length: %d\r\n\r\n%s", path, token, size, strings.Repeat("n", sent)); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestEmulatorFilesBrokenUpload: an upload that breaks off, also with the emulator itself, changes nothing.
func TestEmulatorFilesBrokenUpload(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	tok := filesServer(t)
	e := startFiles(t, "-data", data)
	old := bytes.Repeat([]byte("old "), 50_000)
	put := filesPut(t, e.apiURL, tok, "b", "there", "image/old", old)
	check := func(when string) {
		t.Helper()
		if typ, got := filesRead(t, e.apiURL, tok, "b", "there"); typ != "image/old" || !bytes.Equal(got, old) {
			t.Errorf("%s the file is %d bytes of type %s, %.20q, want the old one", when, len(got), typ, got)
		}
		if a := filesDo(t, http.MethodPost, filesAt(e.apiURL, "b", "there"), tok, nil); a.status != http.StatusOK || a.body["generation"] != put["generation"] {
			t.Errorf("%s the file has the generation %v, want %v", when, a.body["generation"], put["generation"])
		}
		if a := filesDo(t, http.MethodGet, e.apiURL+"/v1/buckets/b/objects", tok, nil); strings.Contains(string(a.raw), "new") {
			t.Errorf("%s the list is %s, want only the old file", when, a.raw)
		}
		if a := filesDo(t, http.MethodGet, filesAt(e.apiURL, "b", "new"), tok, nil); a.status != http.StatusNotFound {
			t.Errorf("%s the new name gives %d, want 404", when, a.status)
		}
	}
	var open []net.Conn
	for _, name := range []string{"there", "new"} {
		for _, sent := range []int{0, 1, 150_000} {
			open = append(open, filesHalf(t, e.apiURL, tok, "/v1/buckets/b/objects/"+name, 20<<20, 300_000+sent), filesHalf(t, e.apiURL, tok, "/v1/buckets/b/objects/"+name, 200_000, sent))
		}
	}
	time.Sleep(300 * time.Millisecond) // it has what was sent
	check("during the uploads")
	for _, c := range open {
		_ = c.Close()
	}
	time.Sleep(300 * time.Millisecond)
	check("after the uploads broke off")
	for _, name := range []string{"there", "new"} {
		filesHalf(t, e.apiURL, tok, "/v1/buckets/b/objects/"+name, 20<<20, 3<<20)
	}
	time.Sleep(300 * time.Millisecond)
	e.kill()
	e = startFiles(t, "-data", data)
	check("after the emulator was killed during uploads")
	_, js, env := e.connectTasks(t)
	if got := filesEvents(t, js, env.Project, env.Env); len(got) != 1 {
		t.Errorf("there are %d events, want the one of the old file: %.900q", len(got), got)
	}
}

// TestEmulatorFilesReplaced: whoever downloads while others upload gets one of the files, with its type and MD5.
func TestEmulatorFilesReplaced(t *testing.T) {
	t.Parallel()
	e := startFiles(t)
	tok := filesServer(t)
	at := filesAt(e.apiURL, "b", "public/f")
	letters := "abcd"
	files := map[string][]byte{}
	for i := range letters {
		files["image/"+letters[i:i+1]] = bytes.Repeat([]byte(letters[i:i+1]), 100_000*(i+1)+rand.IntN(1000))
	}
	filesPut(t, e.apiURL, tok, "b", "public/f", "image/a", files["image/a"])
	addr, _ := filesSigned(t, e.apiURL, tok, "b", "public/f", "")
	var wg sync.WaitGroup
	for typ, data := range files {
		wg.Go(func() {
			for range 15 {
				a, err := filesTry(t.Context(), http.MethodPut, at, tok, data, "Content-Type", typ)
				if err != nil || a.status != http.StatusCreated {
					t.Errorf("an upload: %d %s %v", a.status, a.raw, err)
					return
				}
			}
		})
		wg.Go(func() {
			for range 40 {
				a, err := filesTry(t.Context(), http.MethodGet, addr, "", nil)
				if err != nil || a.status != http.StatusOK || !bytes.Equal(a.raw, files[a.header.Get("Content-Type")]) {
					t.Errorf("a download: %d, %d bytes of type %s, %v", a.status, len(a.raw), a.header.Get("Content-Type"), err)
					return
				}
			}
		})
	}
	wg.Wait()
	known := filesDo(t, http.MethodPost, at, tok, nil)
	typ, data := filesRead(t, e.apiURL, tok, "b", "public/f")
	if known.body["contentType"] != typ || known.body["md5Hash"] != filesMD5(data) || !bytes.Equal(data, files[typ]) {
		t.Errorf("in the end it is %s, and the download has %d bytes of type %s", known.raw, len(data), typ)
	}
}

// filesHeld gives its second half only once it may.
type filesHeld struct {
	first, rest io.Reader
	may         <-chan struct{}
}

func (h *filesHeld) Read(p []byte) (int, error) {
	if n, err := h.first.Read(p); err != io.EOF {
		return n, err
	}
	<-h.may
	return h.rest.Read(p)
}

// TestEmulatorFilesNewName: with If-None-Match: * nobody takes a name that is taken, as in the storage service.
func TestEmulatorFilesNewName(t *testing.T) {
	t.Parallel()
	e := startFiles(t)
	tok := filesServer(t)
	filesPut(t, e.apiURL, tok, "b", "taken", "image/old", []byte("old"))
	half := bytes.Repeat([]byte("x"), 100_000)
	for _, from := range []string{"x", "y"} {
		filesPut(t, e.apiURL, tok, "b", from, "image/"+from, bytes.Repeat([]byte(from), 8<<20))
	}
	one := func(what, name string, ask func(i int, may <-chan struct{}) (method, query string, body io.Reader, size int)) {
		t.Helper()
		var mu sync.Mutex
		var wg sync.WaitGroup
		status := map[int]int{}
		var won any
		may := make(chan struct{})
		for i := range 12 {
			wg.Go(func() {
				method, query, body, size := ask(i, may)
				a, err := filesSend(t.Context(), method, filesAt(e.apiURL, "b", name)+query, tok, body, int64(size), "Content-Type", "image/"+strconv.Itoa(i), "If-None-Match", "*")
				if err != nil {
					t.Errorf("%s: %v", what, err)
				}
				mu.Lock()
				defer mu.Unlock()
				status[a.status]++
				if a.status == http.StatusCreated {
					won = a.body["generation"]
				}
			})
		}
		time.Sleep(500 * time.Millisecond) // the uploads have all begun, and the name is free
		close(may)
		wg.Wait()
		if want := map[int]int{http.StatusCreated: 1, http.StatusPreconditionFailed: 11}; !maps.Equal(status, want) {
			t.Errorf("12 times at once, %s: %v, want %v", what, status, want)
		}
		if a := filesDo(t, http.MethodPost, filesAt(e.apiURL, "b", name), tok, nil); a.body["generation"] != won {
			t.Errorf("%s: the file has the generation %v, want that of the one who got the name, %v", what, a.body["generation"], won)
		}
	}
	one("an upload", "up", func(i int, may <-chan struct{}) (string, string, io.Reader, int) {
		return http.MethodPut, "", &filesHeld{bytes.NewReader(half), bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 1000)), may}, len(half) + 1000
	})
	one("the same upload", "same", func(_ int, may <-chan struct{}) (string, string, io.Reader, int) {
		return http.MethodPut, "", &filesHeld{bytes.NewReader(half), bytes.NewReader(half), may}, 2 * len(half)
	})
	one("a copy", "copy", func(i int, _ <-chan struct{}) (string, string, io.Reader, int) {
		return http.MethodPost, "?copyFrom=" + []string{"x", "y"}[i%2], nil, 0
	})
	for _, c := range [][2]string{{http.MethodPut, ""}, {http.MethodPost, "?copyFrom=x"}, {http.MethodPost, "?copyFrom=x&move=true"}} {
		var body []byte
		if c[0] == http.MethodPut {
			body = []byte("new")
		}
		if a := filesDo(t, c[0], filesAt(e.apiURL, "b", "taken")+c[1], tok, body, "If-None-Match", "*"); a.status != http.StatusPreconditionFailed {
			t.Errorf("%s%s at a name that is taken: %d %s, want 412", c[0], c[1], a.status, a.raw)
		}
	}
	if typ, data := filesRead(t, e.apiURL, tok, "b", "taken"); typ != "image/old" || string(data) != "old" {
		t.Errorf("the file that was there is now %q of type %s", data, typ)
	}
	if _, data := filesRead(t, e.apiURL, tok, "b", "x"); len(data) != 8<<20 {
		t.Errorf("the file that wasn't renamed has now %d bytes", len(data))
	}
}

// TestEmulatorFilesGone: without -data nothing is left on the disk.
func TestEmulatorFilesGone(t *testing.T) {
	temp, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	rulesDir := filesRuleset(t, filesSchema, filesRules)
	t.Setenv("TMPDIR", temp)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	args := os.Args[0]
	os.Args[0] = self
	t.Chdir(work)
	defer func() { os.Args[0] = args }()
	e := startTQEmulator(t, "", "-rules", rulesDir)
	tok := filesServer(t)
	filesPut(t, e.apiURL, tok, "b", "large", "image/png", make([]byte, 3<<20))
	if _, data := filesRead(t, e.apiURL, tok, "b", "large"); len(data) != 3<<20 {
		t.Errorf("the file has %d bytes", len(data))
	}
	e.stop()
	for _, dir := range []string{temp, home, work} {
		if left := filesTree(t, dir); len(left) != 1 {
			t.Errorf("after the emulator has stopped there is still %q", left)
		}
	}
}

// TestEmulatorFilesPages: a page in the browser may do what the web SDK does, at any address.
func TestEmulatorFilesPages(t *testing.T) {
	t.Parallel()
	e := startFiles(t)
	tok := filesServer(t)
	page := "http://localhost:" + strconv.Itoa(3000+rand.IntN(5000))
	filesPut(t, e.apiURL, tok, "b", "f", "image/png", []byte("cat"))
	addr, _ := filesSigned(t, e.apiURL, tok, "b", "f", "&download=cat.png")
	for _, method := range []string{"GET", "PUT", "POST", "DELETE"} {
		a := filesDo(t, http.MethodOptions, filesAt(e.apiURL, "b", "f"), "", nil, "Origin", page,
			"Access-Control-Request-Method", method, "Access-Control-Request-Headers", "authorization,content-type,if-none-match")
		allowed := strings.ToLower(a.header.Get("Access-Control-Allow-Headers"))
		if a.status/100 != 2 || a.header.Get("Access-Control-Allow-Origin") != page || !strings.Contains(a.header.Get("Access-Control-Allow-Methods"), method) {
			t.Errorf("a page asks for %s: %d %v", method, a.status, a.header)
		}
		for _, h := range []string{"authorization", "content-type", "if-none-match"} {
			if !regexp.MustCompile(`(^|,)\s*` + h + `\s*(,|$)`).MatchString(allowed) {
				t.Errorf("a page asks for %s with the header %s, and it may send only %s", method, h, allowed)
			}
		}
	}
	for what, a := range map[string]filesAnswer{
		"a list":             filesDo(t, http.MethodGet, e.apiURL+"/v1/buckets/b/objects", tok, nil, "Origin", page),
		"a refusal":          filesDo(t, http.MethodGet, filesAt(e.apiURL, "b", "f"), "", nil, "Origin", page),
		"a download":         filesDo(t, http.MethodGet, addr, "", nil, "Origin", page),
		"an address no more": filesDo(t, http.MethodGet, addr[:len(addr)-3], "", nil, "Origin", page),
	} {
		if got := a.header.Values("Access-Control-Allow-Origin"); !slices.Equal(got, []string{page}) {
			t.Errorf("%s of a page at %s: Access-Control-Allow-Origin is %q", what, page, got)
		}
	}
}

// TestEmulatorFilesClients: the Go SDK and flyerbase storage work with it as they are.
func TestEmulatorFilesClients(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "flyerbase")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", bin, "../flyerbase").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	e := startFiles(t)
	uid := filesWord("ada")
	tok := filesUser(t, uid)
	cat, name := filesWord("a cat "), "users/"+uid+"/pics/"+filesWord("c")+" 1%.png"
	obj := flyerbase.New(e.apiURL, func(context.Context) (string, error) { return tok, nil }).Bucket("uploads").Object(name)
	if info, err := obj.Upload(t.Context(), strings.NewReader(cat), int64(len(cat)), "image/png"); err != nil || info.Name != name || info.Size != int64(len(cat)) || info.Sequence == 0 {
		t.Fatalf("the Go SDK uploads: %+v, %v", info, err)
	}
	r, err := obj.Download(t.Context())
	if err != nil {
		t.Fatalf("the Go SDK downloads: %v", err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != cat {
		t.Errorf("the Go SDK downloads %q, %v, want %q", b, err, cat)
	}
	_ = r.Close()

	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"storage"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "FLYERBASE_STORAGE_URL="+e.apiURL, "FLYERBASE_TOKEN="+tok)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("flyerbase storage %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	dog := filesWord("a dog ")
	if err := os.WriteFile(filepath.Join(dir, "dog.png"), []byte(dog), 0o600); err != nil {
		t.Fatal(err)
	}
	run("put", "uploads", "users/"+uid+"/dog.png", "dog.png")
	list := run("list", "uploads", "users/"+uid)
	if !strings.Contains(list, "users/"+uid+"/dog.png\t"+strconv.Itoa(len(dog))+"\timage/png") || !strings.Contains(list, "users/"+uid+"/pics/") {
		t.Errorf("flyerbase storage list prints %q", list)
	}
	run("get", "uploads", "users/"+uid+"/dog.png", "again.png")
	if b, err := os.ReadFile(filepath.Join(dir, "again.png")); err != nil || string(b) != dog {
		t.Errorf("flyerbase storage get saves %q, %v, want %q", b, err, dog)
	}
	run("get", "uploads", "users/"+uid, "all", "-recursive")
	if b, err := os.ReadFile(filepath.Join(dir, "all", "pics", filepath.Base(name))); err != nil || string(b) != cat {
		t.Errorf("flyerbase storage get -recursive saves %q, %v, want %q", b, err, cat)
	}
	run("delete", "uploads", "users/"+uid+"/dog.png")
	if _, err := obj.Delete(t.Context()); err != nil {
		t.Errorf("the Go SDK deletes: %v", err)
	}
	if list := run("list", "uploads"); strings.Contains(list, "users") {
		t.Errorf("after both files were deleted there is still %q", list)
	}
}

// TestEmulatorFilesDocs: one section has the whole way as commands that fit together.
func TestEmulatorFilesDocs(t *testing.T) {
	var why []string
	for _, name := range []string{"storage.md", "quickstart.md", "functions.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
		if err != nil {
			t.Fatal(err)
		}
		if name == "storage.md" && !strings.Contains(string(raw), "-url-ttl") {
			t.Error("docs/storage.md doesn't name -url-ttl")
		}
		for _, section := range regexp.MustCompile(`(?m)^#{2,3} `).Split(string(raw), -1) {
			title, _, _ := strings.Cut(section, "\n")
			var code []string
			for i, part := range strings.Split(section, "```") {
				if i%2 == 1 {
					code = append(code, strings.Split(strings.ReplaceAll(part, "\\\n", " "), "\n")...)
				}
			}
			find := func(re string) string {
				for _, line := range code {
					if m := regexp.MustCompile(re).FindStringSubmatch(line); m != nil {
						return m[len(m)-1]
					}
				}
				return ""
			}
			if find(`flyerbase-emulator\s`) == "" {
				continue
			}
			var lack []string
			for _, verb := range []string{"put", "list", "get"} {
				if find(`flyerbase storage `+verb+`\s`) == "" {
					lack = append(lack, "flyerbase storage "+verb)
				}
			}
			addr := find(`flyerbase-emulator\s.*-addr[ =](\S+)`)
			if addr == "" {
				addr = "127.0.0.1:8090"
			}
			to := find(`(?:FLYERBASE_STORAGE_URL=|\s-url[ =])"?(http[^\s"]+)`)
			if strings.ReplaceAll(strings.TrimSuffix(to, "/"), "localhost", "127.0.0.1") != "http://"+strings.ReplaceAll(addr, "localhost", "127.0.0.1") {
				lack = append(lack, fmt.Sprintf("the emulator's address for flyerbase storage (it has %q)", to))
			}
			if find(`FLYERBASE_TOKEN=|-token-file`) == "" {
				lack = append(lack, "a token")
			}
			if len(lack) == 0 {
				return
			}
			why = append(why, fmt.Sprintf("%s, %q has no %s", name, title, strings.Join(lack, ", ")))
		}
	}
	t.Errorf("no section has the way from flyerbase-emulator to an open file as commands: %q", why)
}
