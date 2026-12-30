package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The service runs as a program of its own, with its real flags.
func TestWebListDeleteProcess(_ *testing.T) {
	if os.Getenv("FB_TEST_WEB_LIST_DELETE") != "1" {
		return
	}
	args := flag.Args()
	flag.CommandLine = flag.NewFlagSet("flyerbase-storage", flag.ContinueOnError)
	os.Args = append([]string{"flyerbase-storage"}, args...)
	main()
}

type webLDFile struct {
	kind, gen string
	data      []byte
}

// webLDAsk is a question that the rules were asked.
type webLDAsk struct {
	who, action, name, bucket, kind string
	size                            int
	listing                         bool
}

type webLD struct {
	t                                 *testing.T
	id, base, physical, origin        string
	bucket, alias, bucket2, alias2    string
	member, other, agent, memberAgent string // tokens
	memberID, otherID                 string
	js                                jetstream.JetStream
	mu                                sync.Mutex
	files                             map[string]webLDFile // by {bucket}/{name}
	asked                             []webLDAsk
	broken                            bool // the rules engine
	slow                              time.Duration
}

func webLDID() string {
	var b [5]byte
	rand.Read(b[:])
	return fmt.Sprintf("%x", b)
}

// webLDAllows are the rules. Folders say who may do what in them:
//
//	open/      everybody may read
//	quiet/     everybody may open a file, but nobody finds it in a listing
//	keep/      members may read, nobody may delete
//	drop/      members may delete, nobody may read
//	closed/    nobody may do anything
//
// and members may do everything elsewhere. The same words count at any depth.
func (e *webLD) allows(q webLDAsk) bool {
	in := func(folder string) bool { return strings.Contains("/"+q.name, "/"+folder+"/") }
	member := q.who == "User:"+e.memberID || q.who == "Agent:"+e.memberID
	switch {
	case in("closed"):
		return false
	case in("quiet"):
		return q.action == "readObject" && !q.listing
	case in("open"):
		return q.action == "readObject" || member
	case in("keep"):
		return member && q.action == "readObject"
	case in("drop"):
		return member && q.action == "deleteObject"
	}
	return member
}

func (e *webLD) decide(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Subject struct {
			Type, ID   string
			Properties map[string]any
		}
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
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	who := q.Subject.Type + ":" + q.Subject.ID
	if q.Subject.Type == "Agent" {
		who = "Agent:" + e.memberID // this one works for the member
	}
	ask := webLDAsk{who: who, action: q.Action.Name, name: q.Resource.ID, bucket: q.Context.Bucket,
		kind: q.Resource.Properties.ContentType, size: q.Resource.Properties.Size, listing: q.Context.Listing}
	e.mu.Lock()
	e.asked = append(e.asked, ask)
	broken, slow := e.broken, e.slow
	e.mu.Unlock()
	time.Sleep(slow)
	if broken {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"decision": e.allows(ask), "context": map[string]string{"rulesetRevision": "local"}})
}

// store stands in for the S3 store.
func (e *webLD) store(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutPrefix(r.URL.Path, "/"+e.physical)
	key = strings.TrimPrefix(key, "/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if key == "" {
		q := r.URL.Query()
		if r.Method != http.MethodGet || !q.Has("list-type") {
			w.WriteHeader(http.StatusOK)
			return
		}
		type item struct{ Key string }
		out := struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool
			Contents    []item
		}{}
		most, err := strconv.Atoi(q.Get("max-keys"))
		if err != nil || most > 1000 {
			most = 1000
		}
		for _, k := range slices.Sorted(maps.Keys(e.files)) {
			if !strings.HasPrefix(k, q.Get("prefix")) || k <= q.Get("start-after") {
				continue
			}
			if len(out.Contents) == most {
				out.IsTruncated = true
				break
			}
			out.Contents = append(out.Contents, item{k})
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
		return
	}
	f, there := e.files[key]
	switch {
	case r.Method == http.MethodDelete:
		delete(e.files, key)
		w.WriteHeader(http.StatusNoContent)
	case !there:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		w.Header().Set("Content-Type", f.kind)
		w.Header().Set("Etag", fmt.Sprintf("\"%x\"", md5.Sum(f.data)))
		w.Header().Set("X-Amz-Meta-Fb-Generation", f.gen)
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), bytes.NewReader(f.data))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (e *webLD) put(bucket string, names ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, name := range names {
		data := make([]byte, 3+len(e.files)%40)
		rand.Read(data)
		e.files[bucket+"/"+name] = webLDFile{kind: []string{"image/png", "text/plain", "application/pdf"}[i%3], gen: "gen-" + webLDID(), data: data}
	}
}

func (e *webLD) stored() map[string]webLDFile {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.files)
}

// questions returns what the rules were asked since the last call.
func (e *webLD) questions() []webLDAsk {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.asked
	e.asked = nil
	return out
}

func webLDNew(t *testing.T, enabled bool, more ...string) *webLD {
	t.Helper()
	id := webLDID()
	e := &webLD{t: t, id: id, physical: "phys-" + id, bucket: "files-" + id, alias: "shop-" + id + ".appspot.com", bucket2: "more-" + id, alias2: "depot-" + id + ".firebasestorage.app",
		origin: "https://app-" + id + ".example", memberID: "member-" + id, otherID: "other-" + id, files: map[string]webLDFile{}}
	keys, err := auth.EphemeralKeys(id)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(uid string, more map[string]any) string {
		claims := map[string]any{"iss": "https://issuer.invalid", "aud": "fb-demo-dev", "kind": "user", "sub": uid, "exp": time.Now().Add(time.Hour).Unix()}
		maps.Copy(claims, more)
		tok, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	e.member, e.other = sign(e.memberID, nil), sign(e.otherID, nil)
	for obo, tok := range map[string]*string{e.otherID: &e.agent, e.memberID: &e.memberAgent} {
		*tok = sign("helper-"+id, map[string]any{"kind": "agent", "obo": obo, "agent_revision": "1", "scope": "storage:read storage:write", "hops": 1})
	}

	serve := func(h http.HandlerFunc) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s.URL
	}
	store, policy := serve(e.store), serve(e.decide)
	issuer := serve(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(keys.Public())
	})
	nc, js := testenv.NATS(t)
	e.js = js
	addr := testenv.FreeAddr(t)
	args := []string{"-test.run=^TestWebListDeleteProcess$", "--", "-addr", addr, "-nats", nc.ConnectedUrl(), "-project", "demo", "-env", "dev", "-live-roles=false",
		"-rules", policy, "-issuer", "https://issuer.invalid", "-jwks", issuer, "-s3-endpoint", store, "-s3-bucket", e.physical, "-cors-origins", e.origin}
	if enabled {
		args = append(args, "-firebase-buckets", e.alias+"="+e.bucket+","+e.alias2+"="+e.bucket2)
	}
	cmd := exec.Command(os.Args[0], append(args, more...)...)
	cmd.Env = append(os.Environ(), "FB_TEST_WEB_LIST_DELETE=1", "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY=test", "GORACE=atexit_sleep_ms=0")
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
	e.base = "http://" + addr
	client := &http.Client{Timeout: time.Second}
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(15 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("flyerbase-storage ended before it answered: %s", logs.String())
		default:
		}
		if res, err := client.Get(e.base + "/healthz"); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return e
			}
		}
	}
	t.Fatal("flyerbase-storage did not start")
	return nil
}

type webLDReply struct {
	code int
	h    http.Header
	body []byte
}

func (e *webLD) do(method, path, authz string, headers ...string) webLDReply {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	r := webLDReply{res.StatusCode, res.Header, body}
	if strings.HasPrefix(path, "/v0/") {
		// No answer to the SDK says where the files really are.
		if all := fmt.Sprintf("%s %v", body, res.Header); strings.Contains(all, e.bucket) || strings.Contains(all, e.bucket2) || strings.Contains(all, e.physical) {
			e.t.Errorf("%s %s: the answer names the bucket behind the address: %s", method, path, all)
		}
	}
	return r
}

// refused checks for an error as Firebase writes it.
func (e *webLD) refused(what string, r webLDReply, code int) {
	e.t.Helper()
	var out struct {
		Error struct {
			Code    any
			Message string
		}
	}
	if r.code != code || !strings.HasPrefix(r.h.Get("Content-Type"), "application/json") || json.Unmarshal(r.body, &out) != nil || out.Error.Code != float64(code) || strings.TrimSpace(out.Error.Message) == "" {
		e.t.Errorf("%s: got %d %q, want Firebase's error with code %d and a message", what, r.code, r.body, code)
	}
}

func webLDFilePath(alias, name string) string { return "/v0/b/" + alias + "/o/" + url.PathEscape(name) }

func webLDListPath(alias, prefix string, more ...string) string {
	q := url.Values{"prefix": {prefix}, "delimiter": {"/"}}
	for i := 0; i < len(more); i += 2 {
		q.Set(more[i], more[i+1])
	}
	return "/v0/b/" + alias + "/o?" + q.Encode()
}

type webLDPage struct {
	prefixes, items []string
	next            string
}

func (p webLDPage) len() int { return len(p.prefixes) + len(p.items) }

// page reads one page of a listing.
func (e *webLD) page(alias, prefix, authz string, more ...string) webLDPage {
	e.t.Helper()
	path := webLDListPath(alias, prefix, more...)
	r := e.do("GET", path, authz)
	var raw map[string]json.RawMessage
	var out struct {
		Prefixes      []string
		Items         []map[string]any
		NextPageToken string
	}
	if r.code != http.StatusOK || !strings.HasPrefix(r.h.Get("Content-Type"), "application/json") || json.Unmarshal(r.body, &raw) != nil || json.Unmarshal(r.body, &out) != nil {
		e.t.Fatalf("GET %s: got %d %q", path, r.code, r.body)
	}
	for _, k := range []string{"prefixes", "items"} {
		if !bytes.HasPrefix(raw[k], []byte("[")) {
			e.t.Errorf("GET %s: %s is %q, want a list, also if it is empty", path, k, raw[k])
		}
	}
	if _, has := raw["nextPageToken"]; has != (out.NextPageToken != "") {
		e.t.Errorf("GET %s: nextPageToken is there and empty: %s", path, r.body)
	}
	p := webLDPage{prefixes: out.Prefixes, next: out.NextPageToken}
	for _, it := range out.Items {
		name, _ := it["name"].(string)
		if it["bucket"] != alias {
			e.t.Errorf("GET %s: %q is in bucket %v, want %q", path, name, it["bucket"], alias)
		}
		p.items = append(p.items, name)
	}
	return p
}

// all goes through all pages of a listing.
func (e *webLD) all(alias, prefix, authz, most string) webLDPage {
	e.t.Helper()
	var all webLDPage
	token := ""
	for n := 0; ; n++ {
		if n > 3000 {
			e.t.Fatalf("listing %q goes on for ever", prefix)
		}
		var more []string
		if most != "" {
			more = append(more, "maxResults", most)
		}
		if token != "" {
			more = append(more, "pageToken", token)
		}
		p := e.page(alias, prefix, authz, more...)
		if limit, err := strconv.Atoi(most); err == nil && p.len() > limit {
			e.t.Errorf("a page of %q with maxResults %s has %d prefixes and %d items", prefix, most, len(p.prefixes), len(p.items))
		}
		if !slices.IsSorted(p.prefixes) || !slices.IsSorted(p.items) {
			e.t.Errorf("a page of %q isn't in the order of the names: %q, %q", prefix, p.prefixes, p.items)
		}
		all.prefixes, all.items = append(all.prefixes, p.prefixes...), append(all.items, p.items...)
		if p.next == "" {
			return all
		}
		token = p.next
	}
}

func (e *webLD) same(what string, got webLDPage, prefixes, items []string) {
	e.t.Helper()
	sorted := func(l []string) []string { l = slices.Clone(l); slices.Sort(l); return l }
	if !slices.Equal(sorted(got.prefixes), sorted(prefixes)) {
		e.t.Errorf("%s: prefixes %q, want %q", what, got.prefixes, prefixes)
	}
	if !slices.Equal(sorted(got.items), sorted(items)) {
		e.t.Errorf("%s: items %q, want %q", what, got.items, items)
	}
}

func TestWebListFolders(t *testing.T) {
	e := webLDNew(t, true)
	a, b := "a"+e.id, "b"+webLDID()
	odd := "über & #1 +?%2F=" + e.id
	e.put(e.bucket, "top-"+e.id, "z.txt", a+"/one", a+"/two.png", a+"/"+b+"/deep", a+"/"+b+"/c/deeper", a+"-not/x", a+"0/x", odd+"/"+odd, odd+"/in/x", "open/"+a)
	e.put(e.bucket2, "second-"+e.id, a+"/elsewhere")
	for _, scheme := range []string{"Firebase ", "Bearer "} {
		who := scheme + e.member
		e.same("the bucket", e.page(e.alias, "", who), []string{a + "/", a + "-not/", a + "0/", odd + "/", "open/"}, []string{"top-" + e.id, "z.txt"})
		e.same("a folder", e.page(e.alias, a+"/", who), []string{a + "/" + b + "/"}, []string{a + "/one", a + "/two.png"})
		e.same("a folder in it", e.page(e.alias, a+"/"+b+"/", who), []string{a + "/" + b + "/c/"}, []string{a + "/" + b + "/deep"})
		e.same("the last folder", e.page(e.alias, a+"/"+b+"/c/", who), nil, []string{a + "/" + b + "/c/deeper"})
		e.same("odd names", e.page(e.alias, odd+"/", who), []string{odd + "/in/"}, []string{odd + "/" + odd})
		e.same("no such folder", e.page(e.alias, "none-"+e.id+"/", who), nil, nil)
		e.same("a file's name with a slash", e.page(e.alias, "z.txt/", who), nil, nil)
		e.same("the second bucket", e.page(e.alias2, "", who), []string{a + "/"}, []string{"second-" + e.id})
		e.same("a folder of the second bucket", e.page(e.alias2, a+"/", who), nil, []string{a + "/elsewhere"})
	}
	// The bucket itself needs no prefix.
	r := e.do("GET", "/v0/b/"+e.alias2+"/o?delimiter=%2F", "Firebase "+e.member)
	if r.code != http.StatusOK || !strings.Contains(string(r.body), "second-"+e.id) {
		t.Errorf("a listing without a prefix: %d %s", r.code, r.body)
	}
	if c := r.h.Get("Cache-Control"); !strings.Contains(c, "no-store") {
		t.Errorf("a listing is sent with Cache-Control %q, want no-store as for the other listing", c)
	}
}

func TestWebListPages(t *testing.T) {
	e := webLDNew(t, true)
	who := "Firebase " + e.member
	var prefixes, items []string
	for i := range 9 {
		n := fmt.Sprintf("f/%c%d-%s", 'a'+i*2, i, webLDID())
		if i%3 == 1 {
			e.put(e.bucket, n+"/x", n+"/y/z")
			prefixes = append(prefixes, n+"/")
		} else {
			e.put(e.bucket, n)
			items = append(items, n)
		}
	}
	// What the caller may not see, before, between and after the others.
	e.put(e.bucket, "f/a/closed/x", "f/c-closed/closed/y", "f/zz/closed/z", "other/a", "other/b", "other/c")
	for _, most := range []string{"1", "2", "4", "8", "9", "10", "1000", ""} {
		e.same("all pages with maxResults "+most, e.all(e.alias, "f/", who, most), prefixes, items)
	}
	// Exactly as many as there are is one page, and one less is two.
	if p := e.page(e.alias, "f/", who, "maxResults", "9"); p.next != "" {
		t.Error("the page that has everything has a nextPageToken")
	}
	p := e.page(e.alias, "f/", who, "maxResults", "8")
	if p.next == "" || p.len() != 8 {
		t.Errorf("a page of 8 has %d entries and token %q, though there are 9", p.len(), p.next)
	}
	// The size can change from page to page.
	rest := e.page(e.alias, "f/", who, "maxResults", "1000", "pageToken", p.next)
	if rest.len() != 1 || rest.next != "" {
		t.Errorf("after 8 of 9 come %d, token %q", rest.len(), rest.next)
	}
	// A token is for its own folder and bucket.
	e.put(e.bucket2, "f/a", "f/b", "f/c")
	for _, c := range []struct{ alias, prefix, token string }{
		{e.alias, "other/", p.next}, {e.alias, "", p.next}, {e.alias2, "f/", p.next}, {e.alias, "f/", "x" + p.next}, {e.alias, "f/", "nonsense"},
	} {
		e.refused(fmt.Sprintf("token %q for %q", c.token, c.prefix), e.do("GET", webLDListPath(c.alias, c.prefix, "pageToken", c.token), who), http.StatusBadRequest)
	}
	// Without maxResults a page has up to 1000, as on Firebase.
	var many []string
	for i := range 1003 {
		many = append(many, fmt.Sprintf("open/%04d", i))
	}
	e.put(e.bucket, many...)
	first := e.page(e.alias, "open/", who)
	if first.len() != 1000 || first.next == "" {
		t.Errorf("a page without maxResults has %d of 1003 files, token %q", first.len(), first.next)
	}
	if last := e.page(e.alias, "open/", who, "pageToken", first.next); last.len() != 3 || last.next != "" {
		t.Errorf("the page after it has %d files, token %q", last.len(), last.next)
	}
	// Any number up to 1000 is as good.
	for _, most := range []int{1000, 999, 501, 101} {
		if p := e.page(e.alias, "open/", who, "maxResults", strconv.Itoa(most)); p.len() != most || p.next == "" {
			t.Errorf("a page with maxResults %d has %d of 1003 files, token %q", most, p.len(), p.next)
		}
	}
	e.same("all pages of 1000", e.all(e.alias, "open/", who, "1000"), nil, many)
}

// webLDNames are names that are easily lost: hidden ones, ones that differ in little, and
// a file beside a folder of the same name.
func webLDNames(id string) (folders, files []string) {
	files = []string{"both", "Both", ".config", "..x", "case", "Case", "CASE", "a.b", "a..b", "a b", " lead", "trail ", "a+b", "a%20b", "a%2Fb", "%", "~tmp", "tmp~", "_", "__x__", "#1#",
		"caf\u00e9", "cafe\u0301", "\u65e5\u672c", "\U0001f3b7", "index.html", "Thumbs.db", ".DS_Store", "null", "0", "00", "a&b=c", "a\\b", "a\"b", "<b>", "a:b", "a*b", "a,b", "desktop.ini", strings.Repeat("long", 60)}
	for i := range files {
		if i%2 == 1 {
			files[i] += id
		}
	}
	folders = []string{"both", ".git", "case", "Case", "a b", "..y", "%2F", "null", "\u00e9" + id, "e\u0301" + id, ".keep" + id}
	return folders, files
}

func webLDSlash(folders []string) []string {
	var out []string
	for _, f := range folders {
		out = append(out, f+"/")
	}
	return out
}

func TestWebListNames(t *testing.T) {
	e := webLDNew(t, true)
	who := "Firebase " + e.member
	folders, files := webLDNames(e.id)
	for _, prefix := range []string{"", "deep/er/"} {
		var prefixes, items []string
		for _, f := range folders {
			e.put(e.bucket, prefix+f+"/child", prefix+f+"/.x/y")
			prefixes = append(prefixes, prefix+f+"/")
		}
		for _, f := range files {
			e.put(e.bucket, prefix+f)
			items = append(items, prefix+f)
		}
		if prefix != "" {
			e.same("the folder in the bucket", e.page(e.alias, "", who), append(webLDSlash(folders), "deep/"), files)
		}
		for _, most := range []string{"", "1", "7", "1000"} {
			e.same(fmt.Sprintf("%q with maxResults %q", prefix, most), e.all(e.alias, prefix, who, most), prefixes, items)
		}
		for _, f := range folders {
			e.same("the folder "+f, e.page(e.alias, prefix+f+"/", who), []string{prefix + f + "/.x/"}, []string{prefix + f + "/child"})
		}
	}
	// The top of the bucket has pages too, whether the prefix is empty or left out.
	var names []string
	for next, n := "", 0; n < 200; n++ {
		r := e.do("GET", "/v0/b/"+e.alias+"/o?delimiter=%2F&maxResults=3&pageToken="+url.QueryEscape(next), who)
		var out struct {
			Prefixes      []string
			Items         []struct{ Name string }
			NextPageToken string
		}
		if r.code != http.StatusOK || json.Unmarshal(r.body, &out) != nil {
			t.Fatalf("a page without a prefix: %d %s", r.code, r.body)
		}
		names = append(names, out.Prefixes...)
		for _, it := range out.Items {
			names = append(names, it.Name)
		}
		if next = out.NextPageToken; next == "" {
			break
		}
	}
	e.same("all pages without a prefix", webLDPage{items: names}, nil, append(append(webLDSlash(folders), "deep/"), files...))
}

// A page ends early when looking for files that the caller may read takes too long.
func TestWebListSlow(t *testing.T) {
	e := webLDNew(t, true, "-list-time", "1ms")
	e.mu.Lock()
	e.slow = 3 * time.Millisecond
	e.mu.Unlock()
	for i := range 90 {
		e.put(e.bucket, fmt.Sprintf("m/secret-%03d", i))
		if i%30 != 7 {
			e.put(e.bucket, fmt.Sprintf("m/secret-%03d/closed/x", i))
		}
	}
	first := e.page(e.alias, "m/", "Firebase "+e.other)
	if first.len() != 0 || first.next == "" {
		t.Errorf("a page that ends early: %d entries, token %q", first.len(), first.next)
	}
	// Its token doesn't tell which files there are.
	for skip := range 4 {
		cut := strings.TrimRight(first.next, "=")
		cut = cut[min(skip, len(cut)):]
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			plain, _ := enc.DecodeString(cut) // as far as it goes
			if all := first.next + string(plain); strings.Contains(all, "secret-") {
				t.Fatalf("the token %q of a page without files names one: %q", first.next, plain)
			}
		}
	}
	var names []string
	for i := range 90 {
		names = append(names, fmt.Sprintf("m/secret-%03d", i))
	}
	e.same("all short pages", e.all(e.alias, "m/", "Firebase "+e.member, ""), nil, names)
}

func TestWebListRules(t *testing.T) {
	e := webLDNew(t, true)
	e.put(e.bucket, "f/a", "f/open/b", "f/quiet/c", "f/keep/d", "f/drop/e", "f/closed/g", "f/deep/closed/h", "f/deeper/x/open/i",
		"open/1", "open/2", "open/quiet/3", "quiet/4", "keep/5", "keep/closed/6", "drop/7", "open/closed/8")
	stored := e.stored()
	for who, token := range map[string]string{"a member": e.member, "somebody else": e.other, "a visitor": "", "an agent for somebody else": e.agent} {
		for _, folder := range []string{"", "f/", "open/", "quiet/", "keep/", "drop/", "closed/"} {
			for _, scheme := range []string{"Firebase ", "Bearer "} {
				authz, native := "", ""
				if token != "" {
					authz, native = scheme+token, "Bearer "+token
				}
				// The API's own listing is the measure.
				var want struct {
					Files   []struct{ Name string }
					Folders []string
				}
				r := e.do("GET", "/v1/buckets/"+e.bucket+"/objects?folder="+url.QueryEscape(folder), native)
				if r.code != http.StatusOK || json.Unmarshal(r.body, &want) != nil {
					t.Fatalf("the API's listing of %q for %s: %d %s", folder, who, r.code, r.body)
				}
				var prefixes, items []string
				for _, f := range want.Folders {
					prefixes = append(prefixes, f+"/")
				}
				for _, f := range want.Files {
					items = append(items, f.Name)
				}
				e.questions()
				e.same(fmt.Sprintf("%q for %s", folder, who), e.page(e.alias, folder, authz), prefixes, items)
				for _, q := range e.questions() {
					f := stored[e.bucket+"/"+q.name]
					if q.action != "readObject" || !q.listing || q.bucket != e.bucket || q.kind != f.kind || q.size != len(f.data) {
						t.Errorf("listing %q asked the rules %+v, of a file of %d bytes and type %q", folder, q, len(f.data), f.kind)
					}
				}
			}
		}
	}
	e.same("what a member sees", e.page(e.alias, "f/", "Firebase "+e.member), []string{"f/open/", "f/keep/", "f/deeper/"}, []string{"f/a"})
	e.same("what a visitor sees", e.page(e.alias, "f/", ""), []string{"f/open/", "f/deeper/"}, nil)
	for _, authz := range []string{"Firebase nonsense", "Bearer nonsense", "Firebase " + e.member + "x"} {
		e.refused("a listing with "+authz[:12], e.do("GET", webLDListPath(e.alias, "open/"), authz), http.StatusUnauthorized)
	}
	// Rules that give no answer aren't an empty folder.
	e.mu.Lock()
	e.broken = true
	e.mu.Unlock()
	if r := e.do("GET", webLDListPath(e.alias, "open/"), "Firebase "+e.member); r.code < 500 {
		t.Errorf("a listing while the rules can't answer: %d %s", r.code, r.body)
	} else {
		e.refused("a listing while the rules can't answer", r, r.code)
	}
}

func TestWebListRefused(t *testing.T) {
	e := webLDNew(t, true)
	who := "Firebase " + e.member
	e.put(e.bucket, "f/a", "f/b/c", "g")
	e.same("a good call", e.page(e.alias, "f/", who), []string{"f/b/"}, []string{"f/a"})
	at := "/v0/b/" + e.alias + "/o?"
	for _, q := range []string{
		"prefix=f&delimiter=%2F", "prefix=f%2Fb&delimiter=%2F", "prefix=g&delimiter=%2F", "prefix=%2F&delimiter=%2F", "prefix=%2Ff%2F&delimiter=%2F",
		"prefix=f%2F..%2F&delimiter=%2F", "prefix=..%2F" + e.bucket2 + "%2F&delimiter=%2F", "prefix=f%2F.%2F&delimiter=%2F",
		"prefix=f%2F&delimiter=%2F&maxResults=0", "prefix=f%2F&delimiter=%2F&maxResults=-1", "prefix=f%2F&delimiter=%2F&maxResults=1001",
		"prefix=f%2F&delimiter=%2F&maxResults=two", "prefix=f%2F&delimiter=%2F&maxResults=1.5",
		"prefix=f%2F", "", "prefix=f%2F&delimiter=", "prefix=f%2F&delimiter=-",
		"prefix=f%zz%2F&delimiter=%2F",
	} {
		e.refused("GET o?"+q, e.do("GET", at+q, who), http.StatusBadRequest)
	}
	for _, alias := range []string{e.bucket, "none-" + e.id + ".appspot.com", strings.ToUpper(e.alias)} {
		if r := e.do("GET", "/v0/b/"+alias+"/o?prefix=f%2F&delimiter=%2F", who); alias == e.bucket {
			if r.code != http.StatusNotFound {
				t.Errorf("the bucket behind the address answers to its own name: %d", r.code)
			}
		} else {
			e.refused("a listing of "+alias, r, http.StatusNotFound)
		}
	}
	for _, p := range []string{"/x?", "/O?", "/o/f/a?", "?"} {
		if r := e.do("GET", "/v0/b/"+e.alias+p+"prefix=f%2F&delimiter=%2F", who); r.code != http.StatusNotFound {
			t.Errorf("GET /v0/b/{bucket}%s: %d, want 404", p, r.code)
		}
	}
	// What isn't there yet says so, and does nothing.
	before := e.stored()
	e.refused("an upload", e.do("POST", "/v0/b/"+e.alias+"/o?name=f%2Fnew", who, "Content-Type", "text/plain"), http.StatusBadRequest)
	e.refused("a change of a file's metadata", e.do("PATCH", webLDFilePath(e.alias, "f/a"), who, "Content-Type", "application/json"), http.StatusBadRequest)
	if !reflect.DeepEqual(before, e.stored()) {
		t.Error("a refused call changed the files")
	}
}

// events returns the events of the service, without what is new in each.
func (e *webLD) events() []map[string]any {
	e.t.Helper()
	var out []map[string]any
	names := e.js.StreamNames(e.t.Context())
	for name := range names.Name() {
		if !strings.Contains(name, "STORAGE") {
			continue
		}
		s, err := e.js.Stream(e.t.Context(), name)
		if err != nil {
			e.t.Fatal(err)
		}
		for seq := s.CachedInfo().State.FirstSeq; seq != 0 && seq <= s.CachedInfo().State.LastSeq; seq++ {
			m, err := s.GetMsg(e.t.Context(), seq)
			if err != nil {
				e.t.Fatal(err)
			}
			ev := map[string]any{}
			if err := json.Unmarshal(m.Data, &ev); err != nil {
				e.t.Fatalf("event %s: %v", m.Data, err)
			}
			for _, k := range []string{"id", "time", "correlationid", "traceparent", "tracestate"} {
				delete(ev, k)
			}
			ev["on subject"] = m.Subject
			out = append(out, ev)
		}
	}
	if err := names.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func TestWebDelete(t *testing.T) {
	e := webLDNew(t, true)
	odd := "f/ü & #1 +?%2F " + e.id + ".png"
	names := []string{"top-" + e.id, "f/" + e.id + "/x.txt", odd, "drop/" + e.id}
	e.put(e.bucket, append(names, "f/stays", "f/"+e.id+"/x.txt.old")...)
	e.put(e.bucket2, names...)
	seeded := e.stored()
	events := 0
	for i, name := range names {
		for _, scheme := range []string{"Firebase ", "Bearer "} {
			// First with the API's own call, then the same file with the SDK's.
			if r := e.do("DELETE", (&url.URL{Path: "/v1/buckets/" + e.bucket + "/objects/" + name}).EscapedPath(), "Bearer "+e.member); r.code != http.StatusOK {
				t.Fatalf("the API's delete of %q: %d %s", name, r.code, r.body)
			}
			e.mu.Lock()
			e.files[e.bucket+"/"+name] = seeded[e.bucket+"/"+name]
			e.asked = nil
			e.mu.Unlock()
			r := e.do("DELETE", webLDFilePath(e.alias, name), scheme+e.member)
			if r.code != http.StatusNoContent || len(r.body) != 0 {
				t.Fatalf("DELETE of %q: %d %q, want 204 and nothing", name, r.code, r.body)
			}
			f := seeded[e.bucket+"/"+name]
			for _, q := range e.questions() {
				if q.action != "deleteObject" || q.name != name || q.bucket != e.bucket || q.kind != f.kind || q.size != len(f.data) || q.listing {
					t.Errorf("deleting %q asked the rules %+v", name, q)
				}
			}
			got := e.events()
			if len(got) != events+2 {
				t.Fatalf("two deletes made %d events", len(got)-events)
			}
			if !reflect.DeepEqual(got[events], got[events+1]) {
				t.Errorf("the SDK's delete of %q is the event\n%v\nand the API's\n%v", name, got[events+1], got[events])
			}
			events += 2
			left := e.stored()
			if _, there := left[e.bucket+"/"+name]; there || len(left) != len(seeded)-i-1 {
				t.Fatalf("after the delete of %q these are left: %v", name, slices.Sorted(maps.Keys(left)))
			}
			e.refused("deleting it again", e.do("DELETE", webLDFilePath(e.alias, name), scheme+e.member), http.StatusNotFound)
			if scheme == "Firebase " {
				e.mu.Lock()
				e.files[e.bucket+"/"+name] = f
				e.mu.Unlock()
			}
		}
	}
	// An agent deletes for the member, and the event says for whom.
	for _, path := range []string{(&url.URL{Path: "/v1/buckets/" + e.bucket + "/objects/" + names[0]}).EscapedPath(), webLDFilePath(e.alias, names[0])} {
		e.mu.Lock()
		e.files[e.bucket+"/"+names[0]] = seeded[e.bucket+"/"+names[0]]
		e.mu.Unlock()
		if r := e.do("DELETE", path, "Bearer "+e.memberAgent); r.code/100 != 2 {
			t.Fatalf("an agent's DELETE %s: %d %s", path, r.code, r.body)
		}
	}
	if got := e.events(); len(got) != events+2 || !reflect.DeepEqual(got[events], got[events+1]) {
		t.Errorf("an agent's two deletes made these events: %v", got[events:])
	}
	events += 2
	// Each address has its own files.
	if r := e.do("DELETE", webLDFilePath(e.alias2, names[0]), "Firebase "+e.member); r.code != http.StatusNoContent {
		t.Errorf("a delete in the second bucket: %d %s", r.code, r.body)
	}
	if left := e.stored(); len(left) != 2+len(names)-1 {
		t.Errorf("left at the end: %v", slices.Sorted(maps.Keys(left)))
	}
	if got := e.events(); len(got) != events+1 {
		t.Errorf("refused deletes made events: %d, want %d", len(got), events+1)
	}
}

// Whatever a file is called, its delete removes it alone, and the event has its name.
func TestWebDeleteNames(t *testing.T) {
	e := webLDNew(t, true)
	folders, names := webLDNames(e.id)
	for _, f := range folders {
		names = append(names, f+"/child")
	}
	long := strings.Repeat("folder/", 40)
	names = append(names, long+"305-"+strings.Repeat("x", 21), strings.Repeat("y", 255), strings.Repeat("y", 256), long+strings.Repeat("z", 1024-len(long)))
	e.put(e.bucket, names...)
	seeded := e.stored()
	for i, name := range names {
		if r := e.do("DELETE", webLDFilePath(e.alias, name), "Firebase "+e.member); r.code != http.StatusNoContent {
			t.Fatalf("DELETE of %.60q, %d bytes: %d %s", name, len(name), r.code, r.body)
		}
		left := e.stored()
		if _, there := left[e.bucket+"/"+name]; there || len(left) != len(seeded)-1 {
			t.Fatalf("the delete of %.60q left %d of %d files", name, len(left), len(seeded))
		}
		e.mu.Lock()
		e.files = maps.Clone(seeded)
		e.mu.Unlock()
		if i%4 == 0 || len(name) > 200 {
			if r := e.do("DELETE", (&url.URL{Path: "/v1/buckets/" + e.bucket + "/objects/" + name}).EscapedPath(), "Bearer "+e.member); r.code != http.StatusOK {
				t.Fatalf("the API's delete of %.60q: %d %s", name, r.code, r.body)
			}
			e.mu.Lock()
			e.files = maps.Clone(seeded)
			e.mu.Unlock()
		}
	}
	got := e.events()
	for _, name := range names {
		var of []map[string]any
		for _, ev := range got {
			if data, _ := ev["data"].(map[string]any); data["name"] == name {
				of = append(of, ev)
			}
		}
		if len(of) == 0 || len(of) > 2 || len(of) == 2 && !reflect.DeepEqual(of[0], of[1]) {
			t.Errorf("the deletes of %.60q made these events: %v", name, of)
		}
	}
}

func TestWebDeleteRefused(t *testing.T) {
	e := webLDNew(t, true)
	e.put(e.bucket, "f/a", "f/b", "open/a", "keep/a", "closed/a", "x", "quiet/a", "f", "o")
	e.put(e.bucket2, "f/a", "only-here")
	before := e.stored()
	member := "Firebase " + e.member
	for _, c := range []struct {
		name, authz string
		code        int
	}{
		{"f/a", "Firebase " + e.other, 403}, {"f/a", "", 403}, {"f/a", "Firebase " + e.agent, 403}, {"f/a", "Bearer " + e.agent, 403},
		{"open/a", "Firebase " + e.other, 403}, {"open/a", "", 403}, {"keep/a", member, 403}, {"closed/a", member, 403}, {"quiet/a", member, 403},
		{"f/none", member, 404}, {"only-here", member, 404},
		// Whoever may not delete a file doesn't hear that there is none.
		{"f/none", "Firebase " + e.other, 403}, {"closed/none", member, 403},
		{"f/a", "Firebase nonsense", 401}, {"f/a", "Bearer nonsense", 401}, {"f/none", "Firebase nonsense", 401},
		{"f/../x", member, 400}, {"../" + e.bucket2 + "/only-here", member, 400}, {"f/./a", member, 400}, {"f/", member, 400}, {"/f/a", member, 400}, {"", member, 400},
	} {
		// The API's own call says the same.
		if c.code == 403 || c.code == 404 {
			if r := e.do("DELETE", "/v1/buckets/"+e.bucket+"/objects/"+c.name, strings.Replace(c.authz, "Firebase ", "Bearer ", 1)); r.code != c.code {
				t.Fatalf("the API's delete of %q: %d, want %d", c.name, r.code, c.code)
			}
		}
		p := webLDFilePath(e.alias, c.name)
		e.refused(fmt.Sprintf("DELETE of %q with %.12q", c.name, c.authz), e.do("DELETE", p, c.authz), c.code)
		if strings.Contains(c.name, ".") {
			e.refused("the same with %2E", e.do("DELETE", strings.ReplaceAll(p, "/.", "/%2E"), c.authz), c.code)
		}
	}
	for _, p := range []string{
		"/v0/b/" + e.bucket + "/o/f%2Fa", "/v0/b/none-" + e.id + ".appspot.com/o/f%2Fa", "/v0/b/" + strings.ToUpper(e.alias[:1]) + e.alias[1:] + "/o/f%2Fa",
	} {
		if r := e.do("DELETE", p, member); r.code != http.StatusNotFound {
			t.Errorf("DELETE %s: %d, want 404", p, r.code)
		}
	}
	for _, p := range []string{"/v0/b/" + e.alias + "/o/f/a", "/v0/b/" + e.alias + "/o", "/v0/b/" + e.alias + "/o?prefix=f%2F&delimiter=%2F", "/v0/b/" + e.alias, "/v0/b/" + e.alias + "/f%2Fa", "/v0/b/" + e.alias + "/x/f%2Fa", "/v0/b/" + e.alias + "/O/f%2Fa", "/v0/b/" + e.alias + "/o/f%2Fa/", "/v0/b/" + e.alias + "/o/f%2Fa/x"} {
		if r := e.do("DELETE", p, member); r.code != http.StatusNotFound && r.code != http.StatusBadRequest {
			t.Errorf("DELETE %s: %d %s", p, r.code, r.body)
		}
	}
	if left := e.stored(); !reflect.DeepEqual(before, left) {
		t.Errorf("refused deletes left %v", slices.Sorted(maps.Keys(left)))
	}
	if got := e.events(); len(got) != 0 {
		t.Errorf("refused deletes made events: %v", got)
	}
	// One that is allowed works all the same.
	if r := e.do("DELETE", webLDFilePath(e.alias, "f/a"), member); r.code != http.StatusNoContent {
		t.Errorf("an allowed delete: %d %s", r.code, r.body)
	}
	// Rules that give no answer allow nothing.
	e.mu.Lock()
	e.broken = true
	e.mu.Unlock()
	if r := e.do("DELETE", webLDFilePath(e.alias, "f/b"), member); r.code < 500 {
		t.Errorf("a delete while the rules can't answer: %d %s", r.code, r.body)
	} else {
		e.refused("a delete while the rules can't answer", r, r.code)
	}
	if _, there := e.stored()[e.bucket+"/f/b"]; !there {
		t.Error("a delete while the rules can't answer removed the file")
	}
}

// A page in the browser sends the SDK's headers, and asks first whether it may.
func TestWebListDeletePages(t *testing.T) {
	e := webLDNew(t, true)
	e.put(e.bucket, "f/a", "f/b")
	fields := []string{"authorization", "x-firebase-storage-version", "x-firebase-gmpid", "x-firebase-appcheck"}
	sdk := []string{"X-Firebase-Storage-Version", "webjs/12.0.0", "X-Firebase-GMPID", "1:" + e.id}
	for _, c := range []struct {
		method, path string
		code         int
	}{{"GET", webLDListPath(e.alias, "f/"), 200}, {"DELETE", webLDFilePath(e.alias, "f/a"), 204}, {"DELETE", webLDFilePath(e.alias, "f/none"), 404}} {
		ask := []string{"Access-Control-Request-Method", c.method, "Access-Control-Request-Headers", strings.Join(fields, ",")}
		r := e.do("OPTIONS", c.path, "", append(ask, "Origin", e.origin)...)
		allows := func(k, v string) bool {
			return slices.ContainsFunc(strings.Split(strings.Join(r.h.Values(k), ","), ","), func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), v) })
		}
		if r.code/100 != 2 || r.h.Get("Access-Control-Allow-Origin") != e.origin || !allows("Access-Control-Allow-Methods", c.method) {
			t.Errorf("a page asks for %s: %d %v", c.method, r.code, r.h)
		}
		for _, f := range fields {
			if !allows("Access-Control-Allow-Headers", f) {
				t.Errorf("a page may not send %s with %s", f, c.method)
			}
		}
		if r := e.do("OPTIONS", c.path, "", append(ask, "Origin", "https://else.example")...); r.h.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("a page at another address may ask for %s", c.method)
		}
		r = e.do(c.method, c.path, "Firebase "+e.member, append(sdk, "Origin", e.origin)...)
		if r.code != c.code || r.h.Get("Access-Control-Allow-Origin") != e.origin {
			t.Errorf("%s from a page: %d %v, want %d and the page's address", c.method, r.code, r.h, c.code)
		}
	}
}

func TestWebListDeleteOff(t *testing.T) {
	e := webLDNew(t, false)
	e.put(e.bucket, "f/a")
	for _, alias := range []string{e.alias, e.bucket} {
		if r := e.do("GET", webLDListPath(alias, "f/"), "Firebase "+e.member); r.code != http.StatusNotFound {
			t.Errorf("a listing without the flag: %d", r.code)
		}
		if r := e.do("DELETE", webLDFilePath(alias, "f/a"), "Bearer "+e.member); r.code != http.StatusNotFound {
			t.Errorf("a delete without the flag: %d", r.code)
		}
	}
	if len(e.stored()) != 1 {
		t.Error("without the flag the file is gone")
	}
	on := webLDNew(t, true)
	on.put(on.bucket, "f/a")
	on.same("with the flag", on.page(on.alias, "f/", "Firebase "+on.member), nil, []string{"f/a"})
}

func TestWebListDeleteGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	works := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			continue
		}
		for _, call := range []string{"getMetadata", "list", "listAll", "deleteObject", "uploadBytes"} {
			if strings.Contains(cells[1], "`"+call+"`") {
				works[call] = !strings.Contains(strings.ToLower(cells[2]), "not yet")
			}
		}
	}
	if want := map[string]bool{"getMetadata": true, "list": true, "listAll": true, "deleteObject": true, "uploadBytes": false}; !maps.Equal(works, want) {
		t.Errorf("the storage guide's table of the SDK's calls says what works: %v, want %v", works, want)
	}
}

func TestWebListDeleteDemo(t *testing.T) {
	e := webLDNew(t, true)
	e.put(e.bucket, "flyers/jazz.png", "flyers/rock.png", "flyers/2027/blues.png")
	show := func(call string, r webLDReply) {
		// The address is made up anew each time, so it isn't shown.
		fmt.Printf("%s: %d %s\n", call, r.code, strings.TrimSpace(strings.ReplaceAll(string(r.body), e.alias, "shop.appspot.com")))
	}
	list := webLDListPath(e.alias, "flyers/")
	show("list(flyers)", e.do("GET", list, "Firebase "+e.member))
	r := e.do("DELETE", webLDFilePath(e.alias, "flyers/rock.png"), "Firebase "+e.member)
	show("deleteObject(flyers/rock.png)", r)
	show("list(flyers)", e.do("GET", list, "Firebase "+e.member))
	if r.code != http.StatusNoContent {
		t.Errorf("deleteObject: %d", r.code)
	}
	e.same("after the delete", e.page(e.alias, "flyers/", "Firebase "+e.member), []string{"flyers/2027/"}, []string{"flyers/jazz.png"})
}
