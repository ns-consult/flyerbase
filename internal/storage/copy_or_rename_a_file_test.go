package storage

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 ETag in the test store
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
)

type copyOrRenameAFileBlob struct{ body, typ, gen string }

func (b copyOrRenameAFileBlob) hash() string {
	sum := md5.Sum([]byte(b.body)) //nolint:gosec // single-part ETag
	return base64.StdEncoding.EncodeToString(sum[:])
}

// The endpoint models the S3 operations, not a particular Go interface. It never
// serves a download. The service must tell the store which key to copy.
type copyOrRenameAFileStore struct {
	cedar, guest, badToken                       bool
	mu                                           sync.Mutex
	src, dst, bucket, deny, fail, user, physical string
	chunked                                      bool
	old                                          copyOrRenameAFileBlob
	files                                        map[string]copyOrRenameAFileBlob
	seen                                         map[string]bool
	mutations                                    []string
	early, unexpected                            bool
	move                                         bool
}

func copyOrRenameAFileNew() *copyOrRenameAFileStore {
	id := strconv.FormatUint(rand.Uint64(), 16)
	b := copyOrRenameAFileBlob{strings.Repeat(id+"\x00", rand.IntN(51)+1), "image/webp", "previous-" + id}
	user := "u" + id
	s := &copyOrRenameAFileStore{user: user, physical: "objects-" + id, bucket: "photos-" + id, src: "users/" + user + "/old +%" + id + ".png", dst: "users/" + user + "/out/" + id + ".bin", old: b, seen: map[string]bool{}}
	s.files = map[string]copyOrRenameAFileBlob{s.key(s.src): b}
	return s
}

func (s *copyOrRenameAFileStore) key(name string) string {
	return "/" + s.physical + "/" + s.bucket + "/" + name
}

func (s *copyOrRenameAFileStore) Evaluate(_ context.Context, r rules.Request) (rules.Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := s.src
	if r.Action == "writeObject" {
		name = s.dst
	}
	p := r.Resource.Properties
	ok := r.Subject.ID == s.user && r.Resource.Type == "StorageObject" && r.Resource.ID == name && p["path"] == name
	if _, exists := s.files[s.key(s.src)]; exists {
		ok = ok && fmt.Sprint(p["size"]) == strconv.Itoa(len(s.old.body)) && p["contentType"] == s.old.typ
	}
	ok = ok && r.Subject.Type == "User" && p["owner"] == s.user
	folder := name[:strings.LastIndex(name, "/")]
	ok = ok && len(r.Resource.Parents) == 1 && r.Resource.Parents[0].Type == "Folder" && r.Resource.Parents[0].ID == folder
	for folder != "" {
		found := false
		for _, parent := range r.Entities {
			if parent.Type == "Folder" && parent.ID == folder {
				found = true
				break
			}
		}
		if !found {
			ok = false
			break
		}
		split := strings.LastIndex(folder, "/")
		if split < 0 {
			break
		}
		folder = folder[:split]
	}
	s.seen[r.Action] = ok
	return rules.Decision{Allow: ok && r.Action != s.deny, Revision: "rules-" + r.Action}, nil
}

func (s *copyOrRenameAFileStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := r.URL.Path
	b, ok := s.files[k]
	switch r.Method {
	case "HEAD":
		if s.fail == "stat" {
			w.WriteHeader(403)
			return
		}
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b.body)))
		w.Header().Set("Content-Type", b.typ)
		w.Header().Set("X-Amz-Meta-Fb-Generation", b.gen)
		w.Header().Set("ETag", fmt.Sprintf("\"%x\"", md5.Sum([]byte(b.body)))) //nolint:gosec // S3 ETag
	case "PUT":
		s.mutations = append(s.mutations, "copy "+k)
		if !s.seen["readObject"] || !s.seen["writeObject"] || s.move && !s.seen["deleteObject"] {
			s.early = true
		}
		from, err := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
		origin, found := s.files["/"+strings.TrimPrefix(from, "/")]
		if err != nil || !found || r.ContentLength > 0 || k != s.key(s.dst) {
			s.unexpected = true
			w.WriteHeader(400)
			return
		}
		if s.fail == "copy" {
			w.WriteHeader(403)
			return
		}
		if r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
			origin.typ = r.Header.Get("Content-Type")
			origin.gen = r.Header.Get("X-Amz-Meta-Fb-Generation")
		}
		s.files[k] = origin
		_, _ = fmt.Fprint(w, "<CopyObjectResult><ETag>\"ok\"</ETag></CopyObjectResult>")
	case "DELETE":
		s.mutations = append(s.mutations, "delete "+k)
		if !s.move || k != s.key(s.src) || s.files[s.key(s.dst)].body != s.old.body {
			s.unexpected = true
		}
		if s.fail == "delete" {
			w.WriteHeader(403)
			return
		}
		delete(s.files, k)
		w.WriteHeader(204)
	default:
		s.unexpected = true
		w.WriteHeader(405)
	}
}

func (s *copyOrRenameAFileStore) post(t *testing.T, f fixture, query, body string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(s)
	defer srv.Close()
	api := *f.api
	api.Blobs = NewS3(S3Config{Endpoint: srv.URL, Bucket: s.physical, AccessKey: "test", SecretKey: "test"})
	if !s.cedar {
		api.Rules = s
	}
	req := httptest.NewRequest("POST", "/v1/buckets/"+s.bucket+"/objects/"+s.dst+query, strings.NewReader(body))
	if s.chunked {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	if s.badToken {
		api.Auth = caller.Authenticator{Verifier: copyOrRenameAFileReject{}}
		req.Header.Set("Authorization", "Bearer invalid")
	} else if !s.guest {
		req.Header.Set(caller.PayloadHeader, claims(s.user))
	}
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func copyOrRenameAFileEvents(t *testing.T, f fixture, n int) []event.Event {
	t.Helper()
	stream, err := f.api.JS.Stream(t.Context(), "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(t.Context())
	if err != nil || int(info.State.Msgs) != n {
		t.Fatalf("want %d events, stream=%v err=%v", n, info, err)
	}
	out := make([]event.Event, n)
	for i := range out {
		raw, err := stream.GetMsg(t.Context(), uint64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(raw.Data, &out[i]); err != nil {
			t.Fatal(err)
		}
		var data event.ObjectData
		if err := json.Unmarshal(out[i].Data, &data); err != nil {
			t.Fatal(err)
		}
		want, err := subject.Object(f.api.Project, f.api.Env, data.Bucket, data.Name)
		if err != nil || raw.Subject != want {
			t.Fatalf("event %d routed to %q, want %q (%v)", i, raw.Subject, want, err)
		}

	}
	return out
}

func TestCopyOrRenameAFileSuccess(t *testing.T) {
	for i, mode := range []string{"", "&move=false", "&move=true", "&move=true"} {
		f := setup(t)
		s := copyOrRenameAFileNew()
		s.move = mode == "&move=true"
		if !s.move {
			s.deny = "deleteObject"
		}
		s.chunked = i == 3
		if i == 1 || i == 2 {
			s.files[s.key(s.dst)] = copyOrRenameAFileBlob{"stale", "text/plain", "prior"}
		}
		source := url.QueryEscape(s.src)
		if mode == "&move=false" {
			delete(s.files, s.key(s.src))
			s.src = "users/" + s.user + "/plain/" + s.old.gen + ".txt"
			s.old.typ = "text/csv"
			s.old.body = ""
			s.files[s.key(s.src)] = s.old
			source = s.src
		}
		code, body := s.post(t, f, "?copyFrom="+source+mode, "")
		if mode == "" {
			fmt.Printf("Copy picture to a new name: HTTP %d, files in bucket: %d\n", code, len(s.files))
		}
		var obj Object
		if code != 201 || json.Unmarshal([]byte(body), &obj) != nil {
			t.Fatalf("%q: %d %s", mode, code, body)
		}
		dest := s.files[s.key(s.dst)]
		old, present := s.files[s.key(s.src)]
		if present == s.move || present && old != s.old || dest.body != s.old.body || dest.typ != s.old.typ || dest.gen == "" || dest.gen == s.old.gen || dest.gen == "prior" || s.unexpected || s.early || s.seen["deleteObject"] != s.move {
			t.Fatalf("incorrect storage or rule order for %q: %v, %v", mode, s.mutations, s.seen)
		}
		if obj.Name != s.dst || obj.Bucket != s.bucket || obj.ContentType != dest.typ || obj.Size != int64(len(dest.body)) || obj.MD5Hash != dest.hash() || obj.Generation != dest.gen || obj.EventID != dest.gen || obj.Sequence != 1 || obj.Revision != "rules-writeObject" {
			t.Fatalf("upload response: %+v", obj)
		}
		n := 1
		if s.move {
			n++
		}
		for i, e := range copyOrRenameAFileEvents(t, f, n) {
			name, typ, gen, rev := s.dst, event.ObjectFinalized, dest.gen, obj.Revision
			if i == 1 {
				name, typ, gen, rev = s.src, event.ObjectDeleted, s.old.gen, "rules-deleteObject"
			} else if e.ID != obj.EventID {
				t.Fatal("response does not identify finalized event")
			}
			var d event.ObjectData
			if json.Unmarshal(e.Data, &d) != nil || e.Type != typ || e.Subject != "buckets/"+s.bucket+"/objects/"+name || e.AuthID != s.user || e.AuthType != event.AuthUser || e.RulesetRevision != rev || d.Generation != gen || d.Name != name || d.Bucket != s.bucket || d.Size != obj.Size || d.ContentType != dest.typ || d.MD5Hash != dest.hash() {
				t.Fatalf("event %d: %+v data %+v", i, e, d)
			}
		}
	}
}

func TestCopyOrRenameAFileDenied(t *testing.T) {
	f := setup(t)
	for _, deny := range []string{"readObject", "writeObject", "deleteObject"} {
		for _, move := range []bool{false, true} {
			if !move && deny == "deleteObject" {
				continue
			}
			s := copyOrRenameAFileNew()
			s.deny, s.move = deny, move
			code, body := s.post(t, f, "?copyFrom="+url.QueryEscape(s.src)+"&move="+strconv.FormatBool(move), "")
			if code != 403 || !s.seen[deny] || len(s.mutations) != 0 || s.unexpected {
				t.Errorf("deny %s, move=%v: %d %s checks=%v mutations=%v", deny, move, code, body, s.seen, s.mutations)
			}
		}
	}
	copyOrRenameAFileEvents(t, f, 0)
}

func TestCopyOrRenameAFileInput(t *testing.T) {
	f := setup(t)
	for _, bad := range []string{"same", "missing", "empty", "bad-source", "bad-destination", "duplicate-source", "duplicate-move", "malformed", "leading", "trailing", "dot", "empty-part", "control", "body", "chunked-body", "1", "TRUE", "yes", ""} {
		s := copyOrRenameAFileNew()
		query := "?copyFrom=" + url.QueryEscape(s.src)
		body := ""
		want := 400
		switch bad {
		case "same":
			query = "?copyFrom=" + url.QueryEscape(s.dst)
		case "missing":
			delete(s.files, s.key(s.src))
			want = 404
		case "empty":
			query = "?copyFrom="
		case "duplicate-source":
			query += "&copyFrom=users/extra/other.png"
		case "duplicate-move":
			query += "&move=true&move=false"
		case "malformed":
			query += "&move=%zz"
		case "leading":
			query = "?copyFrom=/folder/a"
		case "trailing":
			query = "?copyFrom=folder/a/"
		case "dot":
			query = "?copyFrom=folder/./a"
		case "empty-part":
			query = "?copyFrom=folder//a"
		case "control":
			query = "?copyFrom=folder/a%09b"
		case "bad-source":
			query = "?copyFrom=a/../b"
		case "bad-destination":
			s.dst += "%0A"
		case "chunked-body":
			s.chunked = true
			body = "x"
		case "body":
			body = "{}"
		default:
			query += "&move=" + bad
		}
		s.files[s.key(s.dst)] = s.old
		code, got := s.post(t, f, query, body)
		if code != want || len(s.mutations) > 0 || s.unexpected {
			t.Errorf("%q: want %d, got %d %s, mutations %v", bad, want, code, got, s.mutations)
		}
	}
	copyOrRenameAFileEvents(t, f, 0)
	s := copyOrRenameAFileNew()
	s.files[s.key(s.dst)] = copyOrRenameAFileBlob{body: s.old.body, typ: s.old.typ}
	code, got := s.post(t, f, "", "{}")
	var obj Object
	if code != 201 || json.Unmarshal([]byte(got), &obj) != nil || !obj.Registered || obj.Generation == "" || s.files[s.key(s.dst)].gen != obj.Generation {
		t.Fatalf("plain registration: %d %s", code, got)
	}
	copyOrRenameAFileEvents(t, f, 1)
}

func TestCopyOrRenameAFileFailures(t *testing.T) {
	for _, stage := range []string{"stat", "copy", "delete"} {
		f := setup(t)
		s := copyOrRenameAFileNew()
		s.fail, s.move = stage, true
		code, body := s.post(t, f, "?copyFrom="+url.QueryEscape(s.src)+"&move=true", "")
		if code < 500 || s.unexpected || s.early || s.files[s.key(s.src)] != s.old || (stage != "stat" && len(s.mutations) == 0) {
			t.Fatalf("%s failure: %d %s, %v", stage, code, body, s.mutations)
		}
		dst, exists := s.files[s.key(s.dst)]
		if stage == "stat" {
			if exists || len(s.mutations) > 0 {
				t.Fatalf("failed stat changed files: %v", s.mutations)
			}
			copyOrRenameAFileEvents(t, f, 0)
			continue
		}
		if stage == "copy" {
			if exists || len(s.mutations) != 1 {
				t.Fatalf("failed copy changed files: %v", s.mutations)
			}
			copyOrRenameAFileEvents(t, f, 0)
			continue
		}
		ev := copyOrRenameAFileEvents(t, f, 1)[0]
		if ev.Type != event.ObjectFinalized || ev.Subject != "buckets/"+s.bucket+"/objects/"+s.dst || ev.ID != dst.gen {
			t.Fatalf("want just the new file finalized: %+v", ev)
		}
		var msg struct{ Error string }
		if json.Unmarshal([]byte(body), &msg) != nil || !strings.Contains(strings.ToLower(msg.Error), "both") || dst.body != s.old.body || dst.typ != s.old.typ || len(s.mutations) < 2 || !strings.HasPrefix(s.mutations[len(s.mutations)-1], "delete ") {
			t.Fatalf("failed delete should report both files: %d %s, %v", code, body, s.mutations)
		}
	}
}

type copyOrRenameAFileReject struct{}

func (copyOrRenameAFileReject) Verify(context.Context, string) (json.RawMessage, error) {
	return nil, caller.ErrUnauthenticated
}

// Exercise the same local Cedar policy and caller processing as ordinary uploads.
func TestCopyOrRenameAFilePolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"owner", 201}, {"guest", 403}, {"invalid", 401}, {"another-folder", 403}, {"missing-private", 403}, {"not-image", 403},
	} {
		f := setup(t)
		s := copyOrRenameAFileNew()
		s.cedar = true
		s.move = true
		switch tc.name {
		case "guest":
			s.guest = true
		case "invalid":
			s.badToken = true
		case "another-folder":
			s.dst = "users/another/out/image.png"
		case "missing-private":
			s.src = "users/another/missing.png"
		case "not-image":
			s.old.typ = "text/plain"
			s.files[s.key(s.src)] = s.old
		}
		code, body := s.post(t, f, "?copyFrom="+url.QueryEscape(s.src)+"&move=true", "")
		if code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, code, body, tc.want)
		}
		if tc.want != 201 {
			if len(s.mutations) != 0 {
				t.Errorf("%s changed files: %v", tc.name, s.mutations)
			}
			copyOrRenameAFileEvents(t, f, 0)
		} else if code == 201 {
			copyOrRenameAFileEvents(t, f, 2)
		}
	}
}
