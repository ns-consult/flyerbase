package storage_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
	storageapi "github.com/ns-consult/flyerbase/internal/storage"
)

func checkFileNameAndKindID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "k" + hex.EncodeToString(b[:])
}

type checkFileNameAndKindLog struct{ jetstream.JetStream }

func (checkFileNameAndKindLog) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return &jetstream.PubAck{Sequence: 1}, nil
}

type checkFileNameAndKindWire struct{ http.Handler }

func (w checkFileNameAndKindWire) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type checkFileNameAndKindSite struct {
	t       *testing.T
	handler http.Handler
	store   *storageapi.LocalStore
	report  *firestore.Report
	bucket  string
}

func checkFileNameAndKindImport(t *testing.T, body string) checkFileNameAndKindSite {
	t.Helper()
	return checkFileNameAndKindImportBucket(t, "bkt", body)
}

func checkFileNameAndKindImportBucket(t *testing.T, bucket, body string) checkFileNameAndKindSite {
	t.Helper()
	f, err := firestore.Parse("rules_version = '2';\nservice firebase.storage {\n" + body + "\n}")
	if err != nil {
		t.Fatalf("Parse failed: %v\n%s", err, body)
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	res, err := storagerules.TranslateFile(f, opts)
	if err != nil {
		t.Fatalf("TranslateFile failed: %v\n%s", err, body)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := storagerules.Load(dir)
	if err != nil {
		t.Fatalf("storage.Load failed: %v", err)
	}
	store, err := storageapi.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	engine := rules.New(rs)
	client := &rules.Client{
		BaseURL: "https://rules.invalid",
		HTTP:    &http.Client{Transport: checkFileNameAndKindWire{rules.Handler(engine)}},
	}
	api := &storageapi.API{
		Project:         "demo",
		Env:             "dev",
		Source:          "urn:test:files",
		Blobs:           store,
		JS:              checkFileNameAndKindLog{},
		Rules:           client,
		Firebase:        m,
		Auth:            caller.Authenticator{TrustPayloadHeader: true},
		FirebaseBuckets: map[string]string{"app.appspot.com": bucket},
	}
	return checkFileNameAndKindSite{
		t:       t,
		handler: api.Handler(),
		store:   store,
		report:  res.Report,
		bucket:  bucket,
	}
}

func (s checkFileNameAndKindSite) putBlob(name, body, ctype string) {
	s.t.Helper()
	if err := s.store.PutGeneration(s.t.Context(), s.bucket+"/"+name, strings.NewReader(body), int64(len(body)), ctype, checkFileNameAndKindID()); err != nil {
		s.t.Fatal(err)
	}
}

func (s checkFileNameAndKindSite) putUnregistered(name, body, ctype string) {
	s.t.Helper()
	if err := s.store.Put(s.t.Context(), s.bucket+"/"+name, strings.NewReader(body), int64(len(body)), ctype); err != nil {
		s.t.Fatal(err)
	}
}

func (s checkFileNameAndKindSite) objectURL(name string) string {
	return (&url.URL{Path: "/v1/buckets/" + s.bucket + "/objects/" + name}).EscapedPath()
}

func (s checkFileNameAndKindSite) do(who caller.Claims, method, rawURL, body, ctype string) *httptest.ResponseRecorder {
	s.t.Helper()
	r := httptest.NewRequest(method, rawURL, strings.NewReader(body))
	if who.Sub != "" {
		data, err := json.Marshal(who)
		if err != nil {
			s.t.Fatal(err)
		}
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(data))
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func (s checkFileNameAndKindSite) upload(who caller.Claims, name, body, ctype string) int {
	s.t.Helper()
	return s.do(who, http.MethodPut, s.objectURL(name), body, ctype).Code
}

func (s checkFileNameAndKindSite) get(who caller.Claims, name string) int {
	s.t.Helper()
	return s.do(who, http.MethodGet, s.objectURL(name), "", "").Code
}

func (s checkFileNameAndKindSite) del(who caller.Claims, name string) int {
	s.t.Helper()
	return s.do(who, http.MethodDelete, s.objectURL(name), "", "").Code
}

func (s checkFileNameAndKindSite) listed(who caller.Claims, name string) bool {
	s.t.Helper()
	folder := ""
	if i := strings.LastIndex(name, "/"); i >= 0 {
		folder = name[:i]
	}
	rec := s.do(who, http.MethodGet, "/v1/buckets/"+s.bucket+"/objects?folder="+url.QueryEscape(folder), "", "")
	var page storageapi.Listing
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
		s.t.Fatalf("list %s: got %d %s", folder, rec.Code, rec.Body.String())
	}
	return slices.ContainsFunc(page.Files, func(f storageapi.ListedFile) bool { return f.Name == name })
}

func (s checkFileNameAndKindSite) requireClean() {
	s.t.Helper()
	r := s.report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		s.t.Fatalf("expected clean translation (%d/%d), got %+v\n%s", r.Allows, r.Allows, r, r.Markdown())
	}
}

// TestCheckFileNameAndKindDemo shows uploads being allowed or refused by contentType and file name patterns.
func TestCheckFileNameAndKindDemo(t *testing.T) {
	s := checkFileNameAndKindImport(t, `match /b/{bucket}/o {
  match /media/{file} {
    allow create: if request.resource.contentType.matches('image/.*|video/mp4');
  }
  match /docs/{file} {
    allow create: if file.matches('[a-z0-9_-]+[.]pdf');
  }
}`)
	who := caller.Claims{Sub: "ann"}
	cases := []struct {
		name, ctype string
		want        int
	}{
		{"media/photo.png", "image/png", http.StatusCreated},
		{"media/clip.mp4", "video/mp4", http.StatusCreated},
		{"media/note.txt", "text/plain", http.StatusForbidden},
		{"docs/report-1.pdf", "application/pdf", http.StatusCreated},
		{"docs/report.pdfx", "application/pdf", http.StatusForbidden},
	}
	gotCodes := make([]int, len(cases))
	for i, tc := range cases {
		gotCodes[i] = s.upload(who, tc.name, "abc", tc.ctype)
		fmt.Printf("PUT %s (%s) -> %d\n", tc.name, tc.ctype, gotCodes[i])
	}
	for i, tc := range cases {
		if gotCodes[i] != tc.want {
			t.Errorf("PUT %s (%s): got %d, want %d", tc.name, tc.ctype, gotCodes[i], tc.want)
		}
	}
	s.requireClean()
}

// TestCheckFileNameAndKindMatches verifies matches() whole-string semantics, case sensitivity,
// raw contentType preservation, RE2 features (including \Q...\E and \Q without \E), all text
// sources, functions/let, negation, and Storage operations.
func TestCheckFileNameAndKindMatches(t *testing.T) {
	bkt := "b" + checkFileNameAndKindID()
	pfx := checkFileNameAndKindID()
	ext := checkFileNameAndKindID()
	uid := "uid-" + checkFileNameAndKindID()
	dom := checkFileNameAndKindID() + ".example"
	qlit := "q" + checkFileNameAndKindID() + ".x"

	s := checkFileNameAndKindImportBucket(t, bkt, fmt.Sprintf(`
  function fitsType(f) {
    let ct = f.contentType;
    return ct.matches('image/.*|video/mp4');
  }
  function fitsName(n) {
    return n.matches('[a-z0-9_-]+[.]pdf');
  }
  function fitsBoth(dir, file) {
    let d = dir.lower();
    let f = file.upper();
    return d.matches('%s-[a-z]+') && f.matches('[A-Z]+[.][A-Z0-9]+');
  }
  match /b/{bucket}/o {
    match /open/{file} { allow get; }
    match /same/{file} { allow get: if file.matches('%s-g'); allow create: if file.matches('%s-c'); }
    match /timed/{file} { allow create: if file.matches('%s-[a-z]+') && request.time < timestamp.date(2099, 1, 1); }
    match /deep/{a}/{b}/{c}/{file} {
      allow create: if fitsBoth(b, file) && a.matches('[a-z]+') && c.matches('[0-9]+');
    }
    match /media/{file} {
      allow create: if fitsType(request.resource);
      allow get: if resource.contentType.matches('image/.*|video/mp4');
      allow delete: if resource.contentType.matches('image/png|video/mp4');
    }
    match /strict/{file} {
      allow create: if request.resource.contentType.matches('image');
    }
    match /plain/{file} {
      allow create: if request.resource.contentType.matches('text/plain');
      allow get: if resource.contentType.matches('text/plain;.*');
    }
    match /bin/{file} {
      allow create: if request.resource.contentType.matches('application/octet-stream');
      allow get: if resource.contentType.matches('image/.*');
    }
    match /pdf/{file} {
      allow create: if fitsName(file);
      allow get: if !file.matches('[a-z0-9_-]+[.]pdf');
    }
    match /both/{file} {
      allow create: if fitsType(request.resource) && fitsName(file);
    }
    match /ci/{file} {
      allow create: if request.resource.contentType.matches('(?i)image/(png|jpe?g)');
    }
    match /alt/{file} {
      allow create: if request.resource.contentType.matches('image|image/png');
      allow get: if file.matches('%s|%s-full');
      allow delete: if file.matches('(%s|%s-x)[.]pdf');
    }
    match /uclass/{file} {
      allow create: if file.matches('\\p{L}+[.]txt');
      allow get: if file.matches('\\p{L}+[-]%s[.]txt');
      allow delete: if file.matches('\\p{Nd}+[.]log');
    }
    match /overwrite/{file} {
      allow create: if resource != null
                    && resource.contentType.matches('text/plain')
                    && request.resource.contentType.matches('image|image/png');
    }
    match /quote/{file} {
      allow create: if file.matches('\\Q%s');
      allow get: if file.matches('\\Q%s\\E[.]txt');
    }
    match /re2/{file} {
      allow create: if file.matches('^%s_\\d{2,4}[.]%s$');
    }
    match /sources/{dir}/{file} {
      allow create: if bucket.matches('^%s$')
                    && dir.matches('%s-[a-z]+')
                    && file.matches('[a-z]+[.]%s')
                    && request.resource.name.matches('sources/%s-[a-z]+/[a-z]+[.]%s')
                    && request.auth.uid.matches('^%s$')
                    && request.auth.token.email.matches('[^@ ]+@%s')
                    && request.auth.token.org.slug.matches('[a-z]{2,4}-[0-9]{2}');
      allow get: if resource.name.matches('sources/%s-[a-z]+/[a-z]+[.]%s')
                 && resource.contentType.matches('image/png|text/plain');
      allow list: if dir.matches('%s-[a-z]+');
    }
    match /neg/{file} {
      allow create: if !request.resource.contentType.matches('image/svg\\+xml');
    }
    match /claims/{file} {
      allow get: if request.auth.token.note.matches('(?m)abc')
                 && request.auth.token.single.matches('abc')
                 && request.auth.token.empty.matches('')
                 && request.auth.token.dot.matches('a.b')
                 && request.auth.token.sdot.matches('(?s)a.b');
    }
    match /cpfrom/{file} {
      allow get, delete: if resource.contentType.matches('text/plain; charset=utf-8');
    }
    match /cpto/{file} {
      allow create: if resource == null
                    && request.resource.contentType.matches('text/plain; charset=utf-8')
                    && request.resource.name.matches('cpto/%s-[0-9]+[.]txt');
    }
  }`, pfx, pfx, pfx, pfx, pfx, pfx, pfx, pfx, pfx, qlit, qlit, pfx, ext, bkt, pfx, ext, pfx, ext, uid, strings.ReplaceAll(dom, ".", "[.]"), pfx, ext, pfx, pfx))
	s.requireClean()

	who := caller.Claims{
		Sub:         "local-sub",
		FirebaseUID: uid,
		Token: map[string]any{
			"email": "ada@" + dom,
			"org":   map[string]any{"slug": "ab-42"},
		},
	}

	// Whole-text matching and alternation grouping.
	for _, tc := range []struct {
		name, ctype string
		want        int
	}{
		{"media/a", "image/png", 201},
		{"media/a", "image/", 201},
		{"media/a", "video/mp4", 201},
		{"media/a", "video/mp4x", 403},
		{"media/a", "ximage/png", 403},
		{"media/a", "xvideo/mp4", 403},
		{"media/a", "IMAGE/PNG", 403},
		{"media/a", "VIDEO/MP4", 403},
		{"strict/a", "image", 201},
		{"strict/a", "image/png", 403},
		{"strict/a", "ximage", 403},
		{"plain/a", "text/plain", 201},
		{"plain/a", "text/plain; charset=utf-8", 403},
		{"plain/a", "Text/Plain", 403},
		{"bin/photo.png", "", 201}, // missing header -> application/octet-stream
		{"bin/photo.png", "image/png", 403},
		{"pdf/a.pdf", "application/pdf", 201},
		{"pdf/my_file-1.pdf", "application/pdf", 201},
		{"pdf/a.pdfx", "application/pdf", 403},
		{"pdf/xa.pdfx", "application/pdf", 403},
		{"pdf/!a.pdf", "application/pdf", 403},
		{"pdf/aXpdf", "application/pdf", 403},
		{"pdf/A.pdf", "application/pdf", 403},
		{"both/a.pdf", "image/png", 201},
		{"both/a.pdf", "text/plain", 403},
		{"both/a.txt", "image/png", 403},
		{"ci/a", "IMAGE/PNG", 201},
		{"ci/a", "Image/Jpeg", 201},
		{"ci/a", "Image/JPG", 201},
		{"ci/a", "image/gif", 403},
		{"ci/a", "image/pngx", 403},
		{"alt/a", "image/png", 201},
		{"alt/a", "image", 201},
		{"alt/a", "image/pngx", 403},
		{"alt/a", "ximage/png", 403},
		{"uclass/雪.txt", "text/plain", 201},
		{"uclass/café.txt", "text/plain", 201},
		{"uclass/привет.txt", "text/plain", 201},
		{"uclass/1.txt", "text/plain", 403},
		{"uclass/雪1.txt", "text/plain", 403},
		{"uclass/雪.txtx", "text/plain", 403},
		{"quote/" + qlit, "text/plain", 201},
		{"quote/" + qlit + ")$", "text/plain", 403},
		{"quote/" + qlit + "z", "text/plain", 403},
		{"quote/" + strings.Replace(qlit, ".x", "Yx", 1), "text/plain", 403},
		{"re2/" + pfx + "_12." + ext, "text/plain", 201},
		{"re2/" + pfx + "_1234." + ext, "text/plain", 201},
		{"re2/" + pfx + "_1." + ext, "text/plain", 403},
		{"re2/" + pfx + "_12345." + ext, "text/plain", 403},
		{"re2/" + pfx + "_12X" + ext, "text/plain", 403},
		{"neg/a", "image/png", 201},
		{"neg/a", "image/svg+xml", 403},
	} {
		if got := s.upload(who, tc.name, "abc", tc.ctype); got != tc.want {
			t.Errorf("PUT %s (%q): got %d, want %d", tc.name, tc.ctype, got, tc.want)
		}
	}

	// Stored resource.contentType on delete checks exact alternation anchoring (image/png|video/mp4).
	for _, tc := range []struct {
		ctype string
		want  int
	}{
		{"image/png", 200},
		{"video/mp4", 200},
		{"image/pngx", 403},
		{"xvideo/mp4", 403},
		{"IMAGE/PNG", 403},
	} {
		s.putBlob("media/del", "abc", tc.ctype)
		if got := s.del(who, "media/del"); got != tc.want {
			t.Errorf("DELETE media/del (%q): got %d, want %d", tc.ctype, got, tc.want)
		}
	}

	// Prefix-overlapping alternations (earlier branch matches only a prefix of a later full match).
	for _, tc := range []struct {
		name string
		want int
	}{
		{"alt/" + pfx + "-full", 307},
		{"alt/" + pfx, 307},
		{"alt/" + pfx + "-fullx", 403},
	} {
		s.putBlob(tc.name, "abc", "text/plain")
		if got := s.get(who, tc.name); got != tc.want {
			t.Errorf("GET %s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		want int
	}{
		{"alt/" + pfx + "-x.pdf", 200},
		{"alt/" + pfx + ".pdf", 200},
		{"alt/" + pfx + "-x.pdfz", 403},
	} {
		s.putBlob(tc.name, "abc", "application/pdf")
		if got := s.del(who, tc.name); got != tc.want {
			t.Errorf("DELETE %s: got %d, want %d", tc.name, got, tc.want)
		}
	}

	// Unicode property classes (\p{L}, \p{Nd}) on GET and DELETE.
	for _, tc := range []struct {
		name string
		want int
	}{
		{"uclass/雪-" + pfx + ".txt", 307},
		{"uclass/Ж-" + pfx + ".txt", 307},
		{"uclass/1-" + pfx + ".txt", 403},
	} {
		s.putBlob(tc.name, "abc", "text/plain")
		if got := s.get(who, tc.name); got != tc.want {
			t.Errorf("GET %s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		want int
	}{
		{"uclass/42.log", 200},
		{"uclass/ab.log", 403},
	} {
		s.putBlob(tc.name, "abc", "text/plain")
		if got := s.del(who, tc.name); got != tc.want {
			t.Errorf("DELETE %s: got %d, want %d", tc.name, got, tc.want)
		}
	}

	// Overwrite checks both stored resource and incoming request.resource with matches().
	s.putBlob("overwrite/a", "old", "text/plain")
	if got := s.upload(who, "overwrite/a", "new", "image/png"); got != 201 {
		t.Errorf("overwrite text/plain with image/png: got %d, want 201", got)
	}
	// Now stored resource is image/png, so overwriting again must fail resource.contentType.matches('text/plain').
	if got := s.upload(who, "overwrite/a", "new2", "image/png"); got != 403 {
		t.Errorf("overwrite image/png when rule requires stored text/plain: got %d, want 403", got)
	}

	// Stored resource.contentType preserves parameters and raw case on GET and Firebase SDK route.
	s.putBlob("plain/p", "abc", "text/plain; charset=utf-8")
	if got := s.get(who, "plain/p"); got != 307 {
		t.Errorf("GET plain/p with charset: got %d, want 307", got)
	}
	if got := s.do(who, http.MethodGet, "/v0/b/app.appspot.com/o/plain%2Fp", "", "").Code; got != 200 {
		t.Errorf("Firebase SDK GET plain/p: got %d, want 200", got)
	}
	s.putBlob("plain/p", "abc", "text/plain")
	if got := s.get(who, "plain/p"); got != 403 {
		t.Errorf("GET plain/p without charset: got %d, want 403", got)
	}
	s.putBlob("bin/photo.png", "abc", "")
	if got := s.get(who, "bin/photo.png"); got != 403 {
		t.Errorf("GET untyped bin/photo.png as image/.*: got %d, want 403", got)
	}

	// Negated matches() on valid non-matching text allows GET, rejects matching text.
	s.putBlob("pdf/ok.txt", "abc", "text/plain")
	if got := s.get(who, "pdf/ok.txt"); got != 307 {
		t.Errorf("GET pdf/ok.txt under !matches: got %d, want 307", got)
	}
	s.putBlob("pdf/a.pdf", "abc", "application/pdf")
	if got := s.get(who, "pdf/a.pdf"); got != 403 {
		t.Errorf("GET pdf/a.pdf under !matches: got %d, want 403", got)
	}

	// \Q...\E followed by regex suffix.
	s.putBlob("quote/"+qlit+".txt", "abc", "text/plain")
	if got := s.get(who, "quote/"+qlit+".txt"); got != 307 {
		t.Errorf("GET quote/%s.txt: got %d, want 307", qlit, got)
	}
	s.putBlob("quote/"+qlit+"Xtxt", "abc", "text/plain")
	if got := s.get(who, "quote/"+qlit+"Xtxt"); got != 403 {
		t.Errorf("GET quote/%sXtxt: got %d, want 403", qlit, got)
	}

	// All text sources together: bucket, dir, file, request.resource.name, resource.name,
	// resource.contentType, request.auth.uid (FirebaseUID), top-level & nested claims, plus list on dir.
	goodPath := fmt.Sprintf("sources/%s-ok/doc.%s", pfx, ext)
	if got := s.upload(who, goodPath, "abc", "image/png"); got != 201 {
		t.Errorf("PUT %s with valid sources: got %d, want 201", goodPath, got)
	}
	if got := s.get(who, goodPath); got != 307 {
		t.Errorf("GET %s with valid resource.name/contentType: got %d, want 307", goodPath, got)
	}
	if !s.listed(who, goodPath) {
		t.Errorf("LIST %s: expected file to be listed when dir matches", goodPath)
	}
	badDirPath := fmt.Sprintf("sources/%s-123/doc.%s", pfx, ext)
	s.putBlob(badDirPath, "abc", "image/png")
	if s.listed(who, badDirPath) {
		t.Errorf("LIST %s: expected file not to be listed when dir fails matches", badDirPath)
	}
	badUID := who
	badUID.FirebaseUID = uid + "x"
	if got := s.upload(badUID, goodPath, "abc", "image/png"); got != 403 {
		t.Errorf("PUT %s with wrong uid: got %d, want 403", goodPath, got)
	}
	badEmail := who
	badEmail.Token = map[string]any{"email": "ada@other.example", "org": map[string]any{"slug": "ab-42"}}
	if got := s.upload(badEmail, goodPath, "abc", "image/png"); got != 403 {
		t.Errorf("PUT %s with wrong email claim: got %d, want 403", goodPath, got)
	}
	badSlug := who
	badSlug.Token = map[string]any{"email": "ada@" + dom, "org": map[string]any{"slug": "ab-420"}}
	if got := s.upload(badSlug, goodPath, "abc", "image/png"); got != 403 {
		t.Errorf("PUT %s with wrong nested claim: got %d, want 403", goodPath, got)
	}

	// Multiline flag (?m), dot-newline semantics, and trailing newlines must still require whole-string match.
	s.putBlob("claims/f", "abc", "text/plain")
	for _, tc := range []struct {
		label, note, single, empty, dot, sdot string
		want                                  int
	}{
		{"exact", "abc", "abc", "", "aXb", "a\nb", 307},
		{"multiline_suffix", "abc\ndef", "abc", "", "aXb", "a\nb", 403},
		{"multiline_prefix", "def\nabc", "abc", "", "aXb", "a\nb", 403},
		{"trailing_newline", "abc", "abc\n", "", "aXb", "a\nb", 403},
		{"non_empty_for_empty_pat", "abc", "abc", "x", "aXb", "a\nb", 403},
		{"dot_does_not_match_newline", "abc", "abc", "", "a\nb", "a\nb", 403},
		{"sdot_trailing_char", "abc", "abc", "", "aXb", "a\nbc", 403},
	} {
		c := caller.Claims{Sub: "ann", Custom: map[string]any{
			"note": tc.note, "single": tc.single, "empty": tc.empty, "dot": tc.dot, "sdot": tc.sdot,
		}}
		if got := s.get(c, "claims/f"); got != tc.want {
			t.Errorf("claims/%s: got %d, want %d", tc.label, got, tc.want)
		}
	}

	// Copy, move, and register honor matches() on both stored and proposed files.
	s.putBlob("cpfrom/a", "abc", "text/plain; charset=utf-8")
	if got := s.do(who, http.MethodPost, s.objectURL("cpto/"+pfx+"-12.txt")+"?copyFrom=cpfrom/a", "", "").Code; got != 201 {
		t.Errorf("copy matching rules: got %d, want 201", got)
	}
	if got := s.do(who, http.MethodPost, s.objectURL("cpto/"+pfx+"-bad.txt")+"?copyFrom=cpfrom/a", "", "").Code; got != 403 {
		t.Errorf("copy to non-matching target name: got %d, want 403", got)
	}
	if got := s.do(who, http.MethodPost, s.objectURL("cpto/"+pfx+"-34.txt")+"?copyFrom=cpfrom/a&move=true", "", "").Code; got != 201 {
		t.Errorf("move matching rules: got %d, want 201", got)
	}
	s.putUnregistered("cpto/"+pfx+"-56.txt", "abc", "text/plain; charset=utf-8")
	if got := s.do(who, http.MethodPost, s.objectURL("cpto/"+pfx+"-56.txt"), "", "").Code; got != 201 {
		t.Errorf("register matching rules: got %d, want 201", got)
	}
	s.putUnregistered("cpto/"+pfx+"-78.txt", "abc", "text/plain")
	if got := s.do(who, http.MethodPost, s.objectURL("cpto/"+pfx+"-78.txt"), "", "").Code; got != 403 {
		t.Errorf("register non-matching contentType: got %d, want 403", got)
	}

	// Unconditional allow, same-line allows, timestamp.date, and deep multi-arg/multi-let functions coexist cleanly.
	s.putBlob("open/any", "abc", "text/plain")
	if got := s.get(who, "open/any"); got != 307 {
		t.Errorf("unconditional GET open/any: got %d, want 307", got)
	}
	if got := s.upload(who, "same/"+pfx+"-c", "abc", "text/plain"); got != 201 {
		t.Errorf("same-line PUT same/%s-c: got %d, want 201", pfx, got)
	}
	s.putBlob("same/"+pfx+"-g", "abc", "text/plain")
	if got := s.get(who, "same/"+pfx+"-g"); got != 307 {
		t.Errorf("same-line GET same/%s-g: got %d, want 307", pfx, got)
	}
	if got := s.upload(who, "timed/"+pfx+"-ok", "abc", "text/plain"); got != 201 {
		t.Errorf("timed PUT timed/%s-ok: got %d, want 201", pfx, got)
	}
	if got := s.upload(who, "deep/aa/"+strings.ToUpper(pfx)+"-ok/42/doc."+ext, "abc", "text/plain"); got != 201 {
		t.Errorf("deep multi-arg/let PUT: got %d, want 201", got)
	}
	if got := s.upload(who, "deep/aa/"+strings.ToUpper(pfx)+"-ok/notnum/doc."+ext, "abc", "text/plain"); got != 403 {
		t.Errorf("deep multi-arg/let PUT bad segment: got %d, want 403", got)
	}
}

// TestCheckFileNameAndKindSplit verifies split() with an index across regex separators,
// all text sources, chaining, functions/let, out-of-bounds indices (including under ! and ||),
// and negative indices.
func TestCheckFileNameAndKindSplit(t *testing.T) {
	bkt := "b-" + checkFileNameAndKindID()
	bktRight := strings.Split(bkt, "-")[1]
	tok := checkFileNameAndKindID()
	ext := checkFileNameAndKindID()
	uid := "usr:" + checkFileNameAndKindID()
	uidPart := strings.Split(uid, ":")[1]

	s := checkFileNameAndKindImportBucket(t, bkt, fmt.Sprintf(`
  function extOf(f) {
    let e = f.split('[.]')[1];
    return e;
  }
  match /b/{bucket}/o {
    match /pdf/{file} {
      allow create: if file.split('[.]')[1] == 'pdf';
      allow get: if file.split('[.]')[1] != 'pdf';
      allow delete: if !(file.split('[.]')[1] == 'pdf');
    }
    match /or/{file} {
      allow create: if file.split('[.]')[1] == 'pdf' || file == 'README';
      allow get: if file == 'README' || file.split('[.]')[1] == 'pdf';
      allow delete: if !(false && file.split('[.]')[1] == 'pdf');
    }
    match /regex/{file} {
      allow create: if file.split('[-_]')[1] == '%s' && file.split('[-_]')[2] == 'v2.%s';
      allow get: if file.split('\\.')[1] == '%s';
    }
    match /zero/{file} {
      allow create: if file.split('[.]')[0] == '%s';
    }
    match /fn/{file} {
      allow create: if extOf(file).lower() == '%s' && file.split('[.]')[0].size() >= 3;
    }
    match /sources/{dir}/{file} {
      allow create: if bucket.split('-')[1] == '%s'
                    && dir.split('-')[1] == '%s'
                    && request.resource.contentType.split('/')[0] == 'image'
                    && request.resource.contentType.split('/')[1] == 'png'
                    && request.resource.name.split('/')[2] == file
                    && request.auth.uid.split(':')[1] == '%s'
                    && request.auth.token.path.split('/+')[1] == '%s';
      allow get: if resource.contentType.split('/')[0] == 'text'
                 && resource.name.split('/')[1].split('-')[1] == '%s';
      allow list: if dir.split('-')[1] == '%s';
    }
    match /oob/{file} {
      allow create: if file.split('[.]')[2] == null;
      allow get: if !(file.split('[.]')[2] == 'x');
      allow delete: if !(file.split('[.]')[1] == 'pdf' && true);
    }
    match /four/{file} {
      allow create: if file.split('[.]')[3] == '%s';
      allow get: if !(file.split('[.]')[4] == 'z');
    }
    match /six/{file} {
      allow create: if file.split('[.]')[5] == 'pdf';
      allow get: if file.split('[.]')[4] == '%s';
      allow delete: if !(file.split('[.]')[6] == 'z');
    }
    match /eight/{file} {
      allow create: if file.split('[.]')[7] == '%s';
    }
    match /empty/{file} {
      allow create: if file.split('[.]')[1] == '' && file.split('[.]')[2] == 'pdf';
      allow get: if !(file.split('[.]')[1] == 'x');
      allow delete: if file.split('[.]')[1] == '' && file.split('[.]')[1].size() == 0;
    }
    match /edge/{file} {
      allow create: if file.split('[.]')[0] == '' && file.split('[.]')[1] == '%s';
      allow get: if file.split('[.]')[1] == '';
    }
    match /chain/{file} {
      allow create: if file.lower().split('[.]')[1].matches('pdf|%s') && file.split('[.]')[1].upper() == '%s';
      allow get: if !(file.split('[.]')[1].matches('z'));
      allow delete: if !(file.split('[.]')[1].size() == 99) && file.split('[.]')[1].lower() != 'z';
    }
  }`, tok, ext, ext, tok, ext, bktRight, tok, uidPart, tok, tok, tok, ext, tok, ext, ext, ext, strings.ToUpper(ext)))
	s.requireClean()

	who := caller.Claims{
		Sub: uid,
		Custom: map[string]any{
			"path": "root///" + tok + "/tail",
		},
	}

	// Basic split('[.]')[1] == 'pdf' plus out-of-bounds under ==, !=, and !
	if got := s.upload(who, "pdf/doc.pdf", "abc", "application/pdf"); got != 201 {
		t.Errorf("PUT pdf/doc.pdf: got %d, want 201", got)
	}
	if got := s.upload(who, "pdf/doc.txt", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT pdf/doc.txt: got %d, want 403", got)
	}
	if got := s.upload(who, "pdf/nodot", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT pdf/nodot (missing index 1): got %d, want 403", got)
	}
	s.putBlob("pdf/doc.txt", "abc", "text/plain")
	if got := s.get(who, "pdf/doc.txt"); got != 307 {
		t.Errorf("GET pdf/doc.txt (!= 'pdf'): got %d, want 307", got)
	}
	if got := s.del(who, "pdf/doc.txt"); got != 200 {
		t.Errorf("DELETE pdf/doc.txt (!(== 'pdf')): got %d, want 200", got)
	}
	// Missing index 1 must say NO even under != and !
	s.putBlob("pdf/nodot", "abc", "text/plain")
	if got := s.get(who, "pdf/nodot"); got != 403 {
		t.Errorf("GET pdf/nodot with missing index under !=: got %d, want 403", got)
	}
	if got := s.del(who, "pdf/nodot"); got != 403 {
		t.Errorf("DELETE pdf/nodot with missing index under !: got %d, want 403", got)
	}
	// Missing index 2 must say NO even for == null and !(== 'x'), and err && true must stay an error under !.
	if got := s.upload(who, "oob/a.b", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT oob/a.b with missing index == null: got %d, want 403", got)
	}
	s.putBlob("oob/a.b", "abc", "text/plain")
	if got := s.get(who, "oob/a.b"); got != 403 {
		t.Errorf("GET oob/a.b with missing index under !: got %d, want 403", got)
	}
	s.putBlob("oob/nodot", "abc", "text/plain")
	if got := s.del(who, "oob/nodot"); got != 403 {
		t.Errorf("DELETE oob/nodot with !(oob && true): got %d, want 403", got)
	}

	// Higher index [3] succeeds on 4-part names, while [4] is out of bounds even under !.
	if got := s.upload(who, "four/a.b.c."+ext, "abc", "text/plain"); got != 201 {
		t.Errorf("PUT four/a.b.c.%s: got %d, want 201", ext, got)
	}
	if got := s.upload(who, "four/a.b.c", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT four/a.b.c (missing index 3): got %d, want 403", got)
	}
	if got := s.get(who, "four/a.b.c."+ext); got != 403 {
		t.Errorf("GET four/a.b.c.%s (missing index 4 under !): got %d, want 403", ext, got)
	}

	// Indices beyond 4 (5, 6, 7) must not be truncated by a fixed split limit.
	if got := s.upload(who, "six/a.b.c.d.e.pdf", "abc", "application/pdf"); got != 201 {
		t.Errorf("PUT six/a.b.c.d.e.pdf (index 5): got %d, want 201", got)
	}
	if got := s.upload(who, "six/a.b.c.d.e.pdf.more", "abc", "application/pdf"); got != 201 {
		t.Errorf("PUT six/a.b.c.d.e.pdf.more (index 5 with trailing part): got %d, want 201", got)
	}
	if got := s.upload(who, "six/a.b.c.d.e.txt", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT six/a.b.c.d.e.txt (index 5 wrong value): got %d, want 403", got)
	}
	if got := s.upload(who, "six/a.b.c.d.e", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT six/a.b.c.d.e (missing index 5): got %d, want 403", got)
	}
	s.putBlob("six/a.b.c.d."+tok+".more", "abc", "text/plain")
	if got := s.get(who, "six/a.b.c.d."+tok+".more"); got != 307 {
		t.Errorf("GET six/a.b.c.d.%s.more (index 4 must not include .more): got %d, want 307", tok, got)
	}
	s.putBlob("six/a.b.c.d.other.more", "abc", "text/plain")
	if got := s.get(who, "six/a.b.c.d.other.more"); got != 403 {
		t.Errorf("GET six/a.b.c.d.other.more (wrong index 4): got %d, want 403", got)
	}
	if got := s.del(who, "six/a.b.c.d.e.pdf"); got != 403 {
		t.Errorf("DELETE six/a.b.c.d.e.pdf (missing index 6 under !): got %d, want 403", got)
	}
	if got := s.del(who, "six/a.b.c.d.e.pdf.more"); got != 200 {
		t.Errorf("DELETE six/a.b.c.d.e.pdf.more (index 6 present != z): got %d, want 200", got)
	}
	if got := s.upload(who, "eight/a.b.c.d.e.f.g."+ext, "abc", "text/plain"); got != 201 {
		t.Errorf("PUT eight/a.b.c.d.e.f.g.%s (index 7): got %d, want 201", ext, got)
	}
	if got := s.upload(who, "eight/a.b.c.d.e.f.g."+ext+".tail", "abc", "text/plain"); got != 201 {
		t.Errorf("PUT eight/a.b.c.d.e.f.g.%s.tail (index 7 with tail): got %d, want 201", ext, got)
	}
	if got := s.upload(who, "eight/a.b.c.d.e.f.g", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT eight/a.b.c.d.e.f.g (missing index 7): got %d, want 403", got)
	}

	// Empty interior, leading, and trailing split parts are empty strings "", distinct from missing parts.
	if got := s.upload(who, "empty/a..pdf", "abc", "application/pdf"); got != 201 {
		t.Errorf("PUT empty/a..pdf (empty interior part 1, pdf at 2): got %d, want 201", got)
	}
	if got := s.upload(who, "empty/a.x.pdf", "abc", "application/pdf"); got != 403 {
		t.Errorf("PUT empty/a.x.pdf (non-empty part 1): got %d, want 403", got)
	}
	if got := s.upload(who, "empty/a.pdf", "abc", "application/pdf"); got != 403 {
		t.Errorf("PUT empty/a.pdf (missing part 2): got %d, want 403", got)
	}
	if got := s.upload(who, "empty/a", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT empty/a (missing part 1): got %d, want 403", got)
	}
	if got := s.get(who, "empty/a..pdf"); got != 307 {
		t.Errorf("GET empty/a..pdf (empty part 1 under !(== x)): got %d, want 307", got)
	}
	s.putBlob("empty/a", "abc", "text/plain")
	if got := s.get(who, "empty/a"); got != 403 {
		t.Errorf("GET empty/a (missing part 1 under !(== x)): got %d, want 403", got)
	}
	if got := s.del(who, "empty/a..pdf"); got != 200 {
		t.Errorf("DELETE empty/a..pdf (empty part 1 has size 0): got %d, want 200", got)
	}
	if got := s.del(who, "empty/a"); got != 403 {
		t.Errorf("DELETE empty/a (missing part 1): got %d, want 403", got)
	}
	if got := s.upload(who, "edge/."+ext, "abc", "text/plain"); got != 201 {
		t.Errorf("PUT edge/.%s (leading empty part 0): got %d, want 201", ext, got)
	}
	if got := s.upload(who, "edge/x."+ext, "abc", "text/plain"); got != 403 {
		t.Errorf("PUT edge/x.%s (non-empty part 0): got %d, want 403", ext, got)
	}
	s.putBlob("edge/a.", "abc", "text/plain")
	if got := s.get(who, "edge/a."); got != 403 {
		t.Errorf("GET edge/a. (an empty part at the end is none): got %d, want 403", got)
	}
	s.putBlob("edge/a", "abc", "text/plain")
	if got := s.get(who, "edge/a"); got != 403 {
		t.Errorf("GET edge/a (missing part 1 must not equal empty string): got %d, want 403", got)
	}

	// Chaining lower(), matches(), upper(), size() with split()[i], including OOB under !.
	if got := s.upload(who, "chain/DOC."+strings.ToUpper(ext), "abc", "text/plain"); got != 201 {
		t.Errorf("PUT chain/DOC.%s: got %d, want 201", strings.ToUpper(ext), got)
	}
	s.putBlob("chain/doc.txt", "abc", "text/plain")
	if got := s.get(who, "chain/doc.txt"); got != 307 {
		t.Errorf("GET chain/doc.txt (!split.matches): got %d, want 307", got)
	}
	if got := s.del(who, "chain/doc.txt"); got != 200 {
		t.Errorf("DELETE chain/doc.txt (!split.size && split.lower !=): got %d, want 200", got)
	}
	s.putBlob("chain/nodot", "abc", "text/plain")
	if got := s.get(who, "chain/nodot"); got != 403 {
		t.Errorf("GET chain/nodot (OOB split under !matches): got %d, want 403", got)
	}
	if got := s.del(who, "chain/nodot"); got != 403 {
		t.Errorf("DELETE chain/nodot (OOB split under !size): got %d, want 403", got)
	}

	// Missing index makes THAT part of the rule a no, so || with a true branch still allows.
	if got := s.upload(who, "or/README", "abc", "text/plain"); got != 201 {
		t.Errorf("PUT or/README (oob || true): got %d, want 201", got)
	}
	if got := s.upload(who, "or/other", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT or/other (oob || false): got %d, want 403", got)
	}
	if got := s.upload(who, "or/a.pdf", "abc", "application/pdf"); got != 201 {
		t.Errorf("PUT or/a.pdf (true || false): got %d, want 201", got)
	}
	s.putBlob("or/README", "abc", "text/plain")
	if got := s.get(who, "or/README"); got != 307 {
		t.Errorf("GET or/README (true || oob): got %d, want 307", got)
	}
	if got := s.del(who, "or/README"); got != 200 {
		t.Errorf("DELETE or/README (!(false && oob)): got %d, want 200", got)
	}

	// Multi-char regex separators [-_] and \\.
	if got := s.upload(who, "regex/img-"+tok+"_v2."+ext, "abc", "image/png"); got != 201 {
		t.Errorf("PUT regex [-_] separator: got %d, want 201", got)
	}
	if got := s.upload(who, "regex/img_"+tok+"-v2."+ext, "abc", "image/png"); got != 201 {
		t.Errorf("PUT regex [-_] swapped separator: got %d, want 201", got)
	}
	if got := s.upload(who, "regex/img-"+tok+"Xv2."+ext, "abc", "image/png"); got != 403 {
		t.Errorf("PUT regex [-_] non-matching: got %d, want 403", got)
	}
	s.putBlob("regex/doc."+ext, "abc", "text/plain")
	if got := s.get(who, "regex/doc."+ext); got != 307 {
		t.Errorf("GET regex \\\\. separator: got %d, want 307", got)
	}
	s.putBlob("regex/docX"+ext, "abc", "text/plain")
	if got := s.get(who, "regex/docX"+ext); got != 403 {
		t.Errorf("GET regex \\\\. must not split on X: got %d, want 403", got)
	}

	// Index 0 when separator doesn't appear.
	if got := s.upload(who, "zero/"+tok, "abc", "text/plain"); got != 201 {
		t.Errorf("PUT zero/%s: got %d, want 201", tok, got)
	}

	// Function + let + chaining on split()[i].
	if got := s.upload(who, "fn/abc."+strings.ToUpper(ext), "abc", "text/plain"); got != 201 {
		t.Errorf("PUT fn/abc.%s: got %d, want 201", strings.ToUpper(ext), got)
	}
	if got := s.upload(who, "fn/ab."+ext, "abc", "text/plain"); got != 403 {
		t.Errorf("PUT fn/ab.%s (prefix too short): got %d, want 403", ext, got)
	}

	// All text sources + listing on dir.
	srcPath := "sources/p-" + tok + "/a.png"
	if got := s.upload(who, srcPath, "abc", "image/png"); got != 201 {
		t.Errorf("PUT %s: got %d, want 201", srcPath, got)
	}
	if got := s.upload(who, srcPath, "abc", "image/jpeg"); got != 403 {
		t.Errorf("PUT %s with wrong subtype: got %d, want 403", srcPath, got)
	}
	s.putBlob(srcPath, "abc", "text/plain")
	if got := s.get(who, srcPath); got != 307 {
		t.Errorf("GET %s: got %d, want 307", srcPath, got)
	}
	if !s.listed(who, srcPath) {
		t.Errorf("LIST %s: want listed", srcPath)
	}

	// Negative and non-integer indices must never wrap around or succeed (either runtime error or untranslated -> always deny).
	neg := checkFileNameAndKindImport(t, `match /b/{bucket}/o {
  match /neg/{file} {
    allow create: if file.split('[.]')[-1] == 'pdf';
    allow get: if !(file.split('[.]')[-1] == 'pdf');
    allow delete: if file.split('[.]')[-1] != 'x';
  }
  match /badidx/{file} {
    allow create: if file.split('[.]')[1.5] != 'x';
    allow get: if !(file.split('[.]')['1'] == 'x');
    allow delete: if !(file.split('[.]')[null] == 'x');
  }
}`)
	if got := neg.upload(who, "neg/a.pdf", "abc", "application/pdf"); got != 403 {
		t.Errorf("PUT neg/a.pdf with index -1: got %d, want 403", got)
	}
	neg.putBlob("neg/a.pdf", "abc", "application/pdf")
	if got := neg.get(who, "neg/a.pdf"); got != 403 {
		t.Errorf("GET neg/a.pdf with index -1 under !: got %d, want 403", got)
	}
	if got := neg.del(who, "neg/a.pdf"); got != 403 {
		t.Errorf("DELETE neg/a.pdf with index -1 under !=: got %d, want 403", got)
	}
	if got := neg.upload(who, "badidx/a.pdf", "abc", "application/pdf"); got != 403 {
		t.Errorf("PUT badidx/a.pdf with float index: got %d, want 403", got)
	}
	neg.putBlob("badidx/a.pdf", "abc", "application/pdf")
	if got := neg.get(who, "badidx/a.pdf"); got != 403 {
		t.Errorf("GET badidx/a.pdf with string index under !: got %d, want 403", got)
	}
	if got := neg.del(who, "badidx/a.pdf"); got != 403 {
		t.Errorf("DELETE badidx/a.pdf with null index under !: got %d, want 403", got)
	}
}

// TestCheckFileNameAndKindSizeCase verifies UTF-16 size() counting (ASCII, BMP multi-byte,
// supplementary emoji = 2), lower(), upper(), and their composition across all text sources.
func TestCheckFileNameAndKindSizeCase(t *testing.T) {
	bkt := "b" + checkFileNameAndKindID()
	word := checkFileNameAndKindID() // 9 ASCII chars
	mixed := strings.ToUpper(word[:3]) + strings.ToLower(word[3:])
	uid := "User_" + checkFileNameAndKindID()

	s := checkFileNameAndKindImportBucket(t, bkt, fmt.Sprintf(`
  function norm(s) {
    let size = 9;
    let lower = 'x';
    let low = s.lower();
    return low;
  }
  match /b/{bucket}/o {
    match /sz/{file} {
      allow create: if file.size() == 6 && file.size() == 6.0 && request.resource.size == 2;
      allow get: if resource.name.size() == 9 && file.size() in [5, 6];
    }
    match /bmp/{file} {
      allow create: if file.size() == 5;
      allow get: if file.size() == 4;
    }
    match /multi/{file} {
      allow create: if file.size() == 7 && request.auth.token.tag.size() == 4 && request.auth.token.empty.size() == 0;
    }
    match /case/{dir}/{file} {
      allow create: if bucket.upper() == '%s'
                    && bucket.size() == %d
                    && dir.lower() == '%s'
                    && file.upper() == '%s.PDF'
                    && request.resource.contentType.lower().matches('image/.*')
                    && request.resource.contentType.size() == 9
                    && request.resource.name.lower() == 'case/%s/%s.pdf'
                    && request.auth.uid.lower() == '%s'
                    && request.auth.uid.size() == %d
                    && norm(request.auth.token.role) == 'editor'
                    && request.auth.token.org.code.upper() == 'üBER'
                    && request.auth.token.empty.lower() == ''
                    && request.auth.token.empty.upper() == '';
      allow get: if resource.contentType.upper() == 'IMAGE/PNG'
                 && resource.contentType.size() == 9
                 && resource.name.upper() == 'CASE/%s/%s.PDF';
      allow list: if dir.upper() == '%s' && dir.size() == %d;
    }
    match /unicode/{file} {
      allow create: if file.lower() == 'café.txt' && file.upper() == 'CAFé.TXT';
    }
    match /cyrillic/{file} {
      allow create: if file.lower() == 'Привет.txt';
      allow get: if file.upper() == 'привет.TXT';
      allow delete: if file.lower() == 'ПриВет-%s.txt' && file.upper() == 'ПриВет-%s.TXT';
    }
    match /greek/{file} {
      allow create: if request.auth.token.greek.lower() == 'ΑβΓδ'
                    && request.auth.token.greek.upper() == 'ΑβΓδ'
                    && file.lower() == '雪_ПРИВЕТ.txt'
                    && file.upper() == '雪_ПРИВЕТ.TXT';
    }
    match /zwj/{file} {
      allow create: if file.size() == 9;
      allow get: if file.size() == 8;
      allow delete: if resource.name.size() == 13 && request.auth.token.zwj.size() == 8;
    }
  }`, strings.ToUpper(bkt), len(bkt), strings.ToLower(word), strings.ToUpper(word),
		strings.ToLower(word), strings.ToLower(word), strings.ToLower(uid), len(uid),
		strings.ToUpper(word), strings.ToUpper(word), strings.ToUpper(word), len(word),
		strings.ToLower(word), strings.ToUpper(word)))
	s.requireClean()

	who := caller.Claims{
		Sub: uid,
		Custom: map[string]any{
			"tag":   "🔥ok", // emoji (2) + "ok" (2) = 4 UTF-16 units (6 UTF-8 bytes, 3 runes)
			"empty": "",
			"role":  "EdItOr",
			"org":   map[string]any{"code": "über"},
			"greek": "ΑβΓδ",
			"zwj":   "👨\u200d👩\u200d👧", // 2 + 1 + 2 + 1 + 2 = 8 UTF-16 units (5 runes, 6 without ZWJs)
		},
	}

	// Emoji is 2 UTF-16 code units: "😀.png" has 2 + 4 = 6 UTF-16 units (5 runes, 8 UTF-8 bytes).
	// Also verifies request.resource.size (2 bytes body) still coexists with file.size() (6 UTF-16 units).
	if got := s.upload(who, "sz/😀.png", "hi", "image/png"); got != 201 {
		t.Errorf("PUT sz/😀.png (6 UTF-16 units, 2-byte body): got %d, want 201", got)
	}
	if got := s.upload(who, "sz/😀.png", "big", "image/png"); got != 403 {
		t.Errorf("PUT sz/😀.png (3-byte body): got %d, want 403", got)
	}
	if got := s.upload(who, "sz/😀a.png", "hi", "image/png"); got != 403 {
		t.Errorf("PUT sz/😀a.png (7 UTF-16 units, 6 runes): got %d, want 403", got)
	}
	if got := s.upload(who, "sz/ab.png", "hi", "image/png"); got != 201 {
		t.Errorf("PUT sz/ab.png (6 ASCII chars): got %d, want 201", got)
	}
	// resource.name "sz/😀.png" is 3 + 6 = 9 UTF-16 units.
	if got := s.get(who, "sz/😀.png"); got != 307 {
		t.Errorf("GET sz/😀.png (resource.name 9 UTF-16 units): got %d, want 307", got)
	}

	// BMP multi-byte UTF-8: '雪' (3 UTF-8 bytes) = 1 UTF-16 unit, 'é' (2 UTF-8 bytes) = 1 UTF-16 unit.
	if got := s.upload(who, "bmp/雪.png", "hi", "image/png"); got != 201 {
		t.Errorf("PUT bmp/雪.png (5 UTF-16 units, 7 UTF-8 bytes): got %d, want 201", got)
	}
	if got := s.upload(who, "bmp/😀.pn", "hi", "image/png"); got != 201 {
		t.Errorf("PUT bmp/😀.pn (5 UTF-16 units): got %d, want 201", got)
	}
	if got := s.upload(who, "bmp/a.png", "hi", "image/png"); got != 201 {
		t.Errorf("PUT bmp/a.png (5 ASCII): got %d, want 201", got)
	}
	s.putBlob("bmp/café", "hi", "text/plain")
	if got := s.get(who, "bmp/café"); got != 307 {
		t.Errorf("GET bmp/café (4 UTF-16 units, 5 UTF-8 bytes): got %d, want 307", got)
	}

	// Multiple emojis + claim UTF-16 size + empty string size 0.
	// "a🚀b😀c" = 3 ASCII + 2*2 emoji = 7 UTF-16 units (5 runes, 11 UTF-8 bytes).
	if got := s.upload(who, "multi/a🚀b😀c", "hi", "text/plain"); got != 201 {
		t.Errorf("PUT multi/a🚀b😀c (7 UTF-16 units): got %d, want 201", got)
	}
	if got := s.upload(who, "multi/a🚀b😀cd", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT multi/a🚀b😀cd (8 UTF-16 units): got %d, want 403", got)
	}
	badTag := who
	badTag.Custom = map[string]any{"tag": "🔥ok!", "empty": ""}
	if got := s.upload(badTag, "multi/a🚀b😀c", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT multi with 5-unit tag: got %d, want 403", got)
	}

	// lower() and upper() across all text sources, including IMAGE/PNG -> lower().matches('image/.*')
	casePath := "case/" + mixed + "/" + mixed + ".Pdf"
	if got := s.upload(who, casePath, "hi", "IMAGE/PNG"); got != 201 {
		t.Errorf("PUT %s (IMAGE/PNG): got %d, want 201", casePath, got)
	}
	if got := s.upload(who, casePath, "hi", "TEXT/PLAIN"); got != 403 {
		t.Errorf("PUT %s (TEXT/PLAIN): got %d, want 403", casePath, got)
	}
	if got := s.get(who, casePath); got != 307 {
		t.Errorf("GET %s (resource IMAGE/PNG): got %d, want 307", casePath, got)
	}
	if !s.listed(who, casePath) {
		t.Errorf("LIST %s: want listed when dir.upper() and dir.size() hold", casePath)
	}

	// lower() and upper() change A to Z alone, as Google's rules runtime does: no Latin-1, Cyrillic or Greek letter.
	if got := s.upload(who, "unicode/Café.TXT", "hi", "text/plain"); got != 201 {
		t.Errorf("PUT unicode/Café.TXT: got %d, want 201", got)
	}
	if got := s.upload(who, "unicode/cafe.txt", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT unicode/cafe.txt: got %d, want 403", got)
	}
	if got := s.upload(who, "cyrillic/ПРИВЕТ.txt", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT cyrillic/ПРИВЕТ.txt (lower keeps Cyrillic): got %d, want 403", got)
	}
	if got := s.upload(who, "cyrillic/Привет.TXT", "hi", "text/plain"); got != 201 {
		t.Errorf("PUT cyrillic/Привет.TXT (lower): got %d, want 201", got)
	}
	if got := s.upload(who, "cyrillic/пока.txt", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT cyrillic/пока.txt (lower mismatch): got %d, want 403", got)
	}
	s.putBlob("cyrillic/привет.txt", "hi", "text/plain")
	if got := s.get(who, "cyrillic/привет.txt"); got != 307 {
		t.Errorf("GET cyrillic/привет.txt (upper): got %d, want 307", got)
	}
	s.putBlob("cyrillic/Привет.txt", "hi", "text/plain")
	if got := s.get(who, "cyrillic/Привет.txt"); got != 403 {
		t.Errorf("GET cyrillic/Привет.txt (upper keeps Cyrillic): got %d, want 403", got)
	}
	s.putBlob("cyrillic/пока.txt", "hi", "text/plain")
	if got := s.get(who, "cyrillic/пока.txt"); got != 403 {
		t.Errorf("GET cyrillic/пока.txt (upper mismatch): got %d, want 403", got)
	}
	s.putBlob("cyrillic/ПриВет-"+mixed+".TxT", "hi", "text/plain")
	if got := s.del(who, "cyrillic/ПриВет-"+mixed+".TxT"); got != 200 {
		t.Errorf("DELETE cyrillic/ПриВет-%s.TxT (both lower & upper): got %d, want 200", mixed, got)
	}
	s.putBlob("cyrillic/пока-"+mixed+".txt", "hi", "text/plain")
	if got := s.del(who, "cyrillic/пока-"+mixed+".txt"); got != 403 {
		t.Errorf("DELETE cyrillic/пока-%s.txt: got %d, want 403", mixed, got)
	}
	if got := s.upload(who, "greek/雪_ПРИВЕТ.txt", "hi", "text/plain"); got != 201 {
		t.Errorf("PUT greek/雪_ПРИВЕТ.txt (Greek claim + Cyrillic/CJK): got %d, want 201", got)
	}
	badGreek := who
	badGreek.Custom = map[string]any{"greek": "αβγε"}
	if got := s.upload(badGreek, "greek/雪_ПРИВЕТ.txt", "hi", "text/plain"); got != 403 {
		t.Errorf("PUT greek/雪_ПРИВЕТ.txt with wrong Greek claim: got %d, want 403", got)
	}

	// Zero-width joiner emoji must keep U+200D in UTF-16 code-unit counts:
	// "👩‍💻.png" = 👩 (2) + U+200D (1) + 💻 (2) + ".png" (4) = 9 UTF-16 units (NOT 8).
	zwjFile := "👩\u200d💻.png"
	noZWJFile := "👩💻.png"
	if got := s.upload(who, "zwj/"+zwjFile, "hi", "image/png"); got != 201 {
		t.Errorf("PUT zwj/👩‍💻.png (9 UTF-16 units including ZWJ): got %d, want 201", got)
	}
	if got := s.upload(who, "zwj/"+noZWJFile, "hi", "image/png"); got != 403 {
		t.Errorf("PUT zwj/👩💻.png (8 UTF-16 units, rule wants 9): got %d, want 403", got)
	}
	if got := s.get(who, "zwj/"+zwjFile); got != 403 {
		t.Errorf("GET zwj/👩‍💻.png (9 UTF-16 units, rule wants 8): got %d, want 403", got)
	}
	s.putBlob("zwj/"+noZWJFile, "hi", "image/png")
	if got := s.get(who, "zwj/"+noZWJFile); got != 307 {
		t.Errorf("GET zwj/👩💻.png (8 UTF-16 units, rule wants 8): got %d, want 307", got)
	}
	if got := s.del(who, "zwj/"+zwjFile); got != 200 {
		t.Errorf("DELETE zwj/👩‍💻.png (resource.name 13 units, zwj claim 8 units): got %d, want 200", got)
	}
	s.putBlob("zwj/"+zwjFile, "hi", "image/png")
	badZWJ := who
	badZWJ.Custom = map[string]any{"zwj": "👨\u200d👩"}
	if got := s.del(badZWJ, "zwj/"+zwjFile); got != 403 {
		t.Errorf("DELETE zwj/👩‍💻.png with 5-unit zwj claim: got %d, want 403", got)
	}
}

// TestCheckFileNameAndKindNonTextAndMissing verifies that calling matches(), split()[i],
// size(), lower(), or upper() on {rest=**}, missing claims, guest auth, non-text values,
// null resource/request.resource, or the leaf name during list always says no, also under !.
func TestCheckFileNameAndKindNonTextAndMissing(t *testing.T) {
	s := checkFileNameAndKindImport(t, `
  function callMatches(x) { return x.matches('a/.*'); }
  function callNotMatches(x) { return !x.matches('z'); }
  function callLower(x) { return x.lower() != 'z'; }
  match /b/{bucket}/o {
    match /rest1/{rest=**} {
      allow create: if rest.matches('a/.*');
      allow get: if !rest.matches('z');
      allow delete: if callMatches(rest) || callNotMatches(rest);
    }
    match /rest2/{rest=**} {
      allow create: if rest.split('/')[0] == 'a';
      allow get: if !(rest.split('/')[0] == 'z');
      allow delete: if rest.size() >= 0;
    }
    match /rest3/{rest=**} {
      allow create: if !(rest.size() == 99);
      allow get: if rest.lower() != 'z';
      allow delete: if !(rest.upper() == 'Z');
    }
    match /restfn/{rest=**} {
      allow get: if callLower(rest);
    }
    match /claim/{file} {
      allow create: if request.auth.token.v.matches('.*');
      allow get: if !request.auth.token.v.matches('z');
      allow delete: if request.auth.token.v.lower() != 'z';
    }
    match /claim2/{file} {
      allow create: if !(request.auth.token.v.upper() == 'Z');
      allow get: if request.auth.token.v.split('-')[0] != 'z';
      allow delete: if !(request.auth.token.v.split('-')[0] == 'z');
    }
    match /claimsz/{file} {
      allow create: if request.auth.token.v.size() >= 0;
      allow get: if !(request.auth.token.v.size() == 99);
    }
    match /guest/{file} {
      allow create: if !request.auth.uid.matches('z');
      allow get: if !(request.auth.uid.lower() == 'z');
      allow delete: if !(request.auth.token.email.size() == 99);
    }
    match /nullres/{file} {
      allow create: if !resource.contentType.matches('z');
      allow get: if !request.resource.contentType.matches('z');
      allow delete: if !(request.resource.name.lower() == 'z');
    }
    match /nullguardres/{file} {
      allow create: if resource == null || resource.contentType.matches('image/.*');
    }
    match /nullguardreq/{file} {
      allow write: if request.resource == null || request.resource.contentType.matches('image/.*');
    }
    match /numfield/{file} {
      allow create: if !request.resource.size.matches('z');
      allow get: if !(resource.size.size() == 99);
      allow delete: if resource.size.lower() != 'z';
    }
    match /listleaf/{dir}/{file} {
      allow read: if file.matches('.*');
    }
    match /listleafnot/{dir}/{file} {
      allow read: if !file.matches('z');
    }
    match /listleafsz/{dir}/{file} {
      allow read: if file.size() >= 0;
    }
    match /listleaflw/{dir}/{file} {
      allow read: if file.lower() != 'z';
    }
    match /listleafsp/{dir}/{file} {
      allow read: if file.split('[.]')[0] != 'z';
    }
    match /listres/{dir}/{file} {
      allow list: if !resource.contentType.matches('z');
    }
    match /orclaim/{file} {
      allow get: if request.auth.token.nope.matches('.*') || file == 'open';
      allow delete: if !(request.auth.token.nope.matches('.*') && true);
    }
    match /wholefile/{file} {
      allow create: if !request.resource.matches('z');
      allow get: if !resource.matches('z');
      allow delete: if resource.lower() != 'z';
    }
  }`)

	who := caller.Claims{Sub: "ann"}

	// {rest=**} with single part and multiple parts is never text.
	for _, p := range []string{"a", "a/b"} {
		for _, prefix := range []string{"rest1/", "rest2/", "rest3/"} {
			name := prefix + p
			if got := s.upload(who, name, "abc", "text/plain"); got != 403 {
				t.Errorf("PUT %s: got %d, want 403 ({rest=**} is no text)", name, got)
			}
			s.putBlob(name, "abc", "text/plain")
			if got := s.get(who, name); got != 403 {
				t.Errorf("GET %s: got %d, want 403 ({rest=**} is no text)", name, got)
			}
			if got := s.del(who, name); got != 403 {
				t.Errorf("DELETE %s: got %d, want 403 ({rest=**} is no text)", name, got)
			}
		}
		s.putBlob("restfn/"+p, "abc", "text/plain")
		if got := s.get(who, "restfn/"+p); got != 403 {
			t.Errorf("GET restfn/%s: got %d, want 403", p, got)
		}
	}

	// Missing and non-text claims must refuse across all operations, including under !.
	s.putBlob("claim/f", "abc", "text/plain")
	s.putBlob("claim2/f", "abc", "text/plain")
	s.putBlob("claimsz/f", "abc", "text/plain")
	nonTextClaims := []struct {
		label   string
		custom  map[string]any
		nonSize bool // true for int/float/bool/null/missing (no size() on Firebase either)
	}{
		{"missing", map[string]any{}, true},
		{"null", map[string]any{"v": nil}, true},
		{"int", map[string]any{"v": 42}, true},
		{"double", map[string]any{"v": 3.5}, true},
		{"bool", map[string]any{"v": true}, true},
		{"list", map[string]any{"v": []any{"a"}}, false},
		{"map", map[string]any{"v": map[string]any{"a": "b"}}, false},
	}
	for _, tc := range nonTextClaims {
		c := caller.Claims{Sub: "ann", Custom: tc.custom}
		for _, path := range []string{"claim/f", "claim2/f"} {
			if got := s.upload(c, path, "abc", "text/plain"); got != 403 {
				t.Errorf("PUT %s with %s claim: got %d, want 403", path, tc.label, got)
			}
			if got := s.get(c, path); got != 403 {
				t.Errorf("GET %s with %s claim: got %d, want 403", path, tc.label, got)
			}
			if got := s.del(c, path); got != 403 {
				t.Errorf("DELETE %s with %s claim: got %d, want 403", path, tc.label, got)
			}
		}
		if tc.nonSize {
			if got := s.upload(c, "claimsz/f", "abc", "text/plain"); got != 403 {
				t.Errorf("PUT claimsz/f with %s claim: got %d, want 403", tc.label, got)
			}
			if got := s.get(c, "claimsz/f"); got != 403 {
				t.Errorf("GET claimsz/f with %s claim: got %d, want 403", tc.label, got)
			}
		}
	}

	// Guest caller (request.auth == null) must refuse under !.
	guest := caller.Claims{}
	s.putBlob("guest/f", "abc", "text/plain")
	if got := s.upload(guest, "guest/f", "abc", "text/plain"); got != 403 {
		t.Errorf("guest PUT: got %d, want 403", got)
	}
	if got := s.get(guest, "guest/f"); got != 403 {
		t.Errorf("guest GET: got %d, want 403", got)
	}
	if got := s.del(guest, "guest/f"); got != 403 {
		t.Errorf("guest DELETE: got %d, want 403", got)
	}

	// Null resource / request.resource refuses even under !, while guarded || allows.
	if got := s.upload(who, "nullres/fresh", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT nullres/fresh with resource==null under !: got %d, want 403", got)
	}
	s.putBlob("nullres/existing", "abc", "text/plain")
	if got := s.get(who, "nullres/existing"); got != 403 {
		t.Errorf("GET nullres/existing with request.resource==null under !: got %d, want 403", got)
	}
	if got := s.del(who, "nullres/existing"); got != 403 {
		t.Errorf("DELETE nullres/existing with request.resource==null under !: got %d, want 403", got)
	}
	if got := s.upload(who, "nullguardres/a", "abc", "text/plain"); got != 201 {
		t.Errorf("PUT nullguardres/a (resource == null): got %d, want 201", got)
	}
	if got := s.upload(who, "nullguardres/a", "abc", "image/png"); got != 403 {
		t.Errorf("PUT nullguardres/a (overwrite text/plain): got %d, want 403", got)
	}
	s.putBlob("nullguardres/b", "abc", "image/png")
	if got := s.upload(who, "nullguardres/b", "abc", "text/plain"); got != 201 {
		t.Errorf("PUT nullguardres/b (overwrite image/png): got %d, want 201", got)
	}
	if got := s.upload(who, "nullguardreq/a", "abc", "image/png"); got != 201 {
		t.Errorf("PUT nullguardreq/a (incoming image): got %d, want 201", got)
	}
	if got := s.upload(who, "nullguardreq/a", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT nullguardreq/a (incoming text): got %d, want 403", got)
	}
	if got := s.del(who, "nullguardreq/a"); got != 200 {
		t.Errorf("DELETE nullguardreq/a (request.resource == null): got %d, want 200", got)
	}

	// Number field (resource.size / request.resource.size) is not text.
	s.putBlob("numfield/f", "abc", "text/plain")
	if got := s.upload(who, "numfield/f", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT numfield/f: got %d, want 403", got)
	}
	if got := s.get(who, "numfield/f"); got != 403 {
		t.Errorf("GET numfield/f: got %d, want 403", got)
	}
	if got := s.del(who, "numfield/f"); got != 403 {
		t.Errorf("DELETE numfield/f: got %d, want 403", got)
	}

	// Leaf wildcard {file} is absent during list, so list denies while get allows.
	for _, pref := range []string{"listleaf", "listleafnot", "listleafsz", "listleaflw", "listleafsp"} {
		name := pref + "/d/a.pdf"
		s.putBlob(name, "abc", "application/pdf")
		if got := s.get(who, name); got != 307 {
			t.Errorf("GET %s: got %d, want 307", name, got)
		}
		if s.listed(who, name) {
			t.Errorf("LIST %s: must not list when rule uses leaf {file}", name)
		}
	}
	s.putBlob("listres/d/a.pdf", "abc", "application/pdf")
	if s.listed(who, "listres/d/a.pdf") {
		t.Errorf("LIST listres/d/a.pdf: must not list when rule uses resource.contentType under !")
	}

	// Missing claim error short-circuits under ||, and err && true stays an error under !.
	s.putBlob("orclaim/open", "abc", "text/plain")
	if got := s.get(who, "orclaim/open"); got != 307 {
		t.Errorf("GET orclaim/open (missing-claim || true): got %d, want 307", got)
	}
	if got := s.del(who, "orclaim/open"); got != 403 {
		t.Errorf("DELETE orclaim/open (!(missing-claim && true)): got %d, want 403", got)
	}
	s.putBlob("orclaim/closed", "abc", "text/plain")
	if got := s.get(who, "orclaim/closed"); got != 403 {
		t.Errorf("GET orclaim/closed (missing-claim || false): got %d, want 403", got)
	}

	// Calling text methods directly on the whole file (resource / request.resource) must refuse even under !.
	if got := s.upload(who, "wholefile/a", "abc", "text/plain"); got != 403 {
		t.Errorf("PUT wholefile/a (!request.resource.matches): got %d, want 403", got)
	}
	s.putBlob("wholefile/a", "abc", "text/plain")
	if got := s.get(who, "wholefile/a"); got != 403 {
		t.Errorf("GET wholefile/a (!resource.matches): got %d, want 403", got)
	}
	if got := s.del(who, "wholefile/a"); got != 403 {
		t.Errorf("DELETE wholefile/a (resource.lower !=): got %d, want 403", got)
	}

	// Dynamic pattern and untranslated file fields (including through helper functions) are never wider than Firebase.
	wide := checkFileNameAndKindImport(t, `
function badMeta(f) { return f.metadata.owner.matches('.*'); }
match /b/{bucket}/o {
  match /dyn/{file} {
    allow create: if file.matches(request.auth.token.pat);
    allow get: if !file.matches(request.auth.token.pat);
  }
  match /dynsplit/{file} {
    allow create: if file.split(request.auth.token.pat)[0] == 'a';
    allow get: if !(file.split(request.auth.token.pat)[0] == 'z');
  }
  match /meta/{file} {
    allow create: if resource.metadata.owner.matches('.*');
    allow get: if !resource.metadata.owner.matches('z');
    allow delete: if request.resource.md5Hash.matches('.*');
  }
  match /metafn/{file} {
    allow create: if !badMeta(request.resource);
    allow get: if !badMeta(resource);
  }
}`)
	badPat := caller.Claims{Sub: "ann", Custom: map[string]any{"pat": "[a-z"}}
	wide.putBlob("dyn/a", "abc", "text/plain")
	if got := wide.upload(badPat, "dyn/a", "abc", "text/plain"); got != 403 {
		t.Errorf("dynamic invalid pattern PUT: got %d, want 403", got)
	}
	if got := wide.get(badPat, "dyn/a"); got != 403 {
		t.Errorf("dynamic invalid pattern negated GET: got %d, want 403", got)
	}
	wide.putBlob("dynsplit/a", "abc", "text/plain")
	if got := wide.upload(badPat, "dynsplit/a", "abc", "text/plain"); got != 403 {
		t.Errorf("dynamic invalid split separator PUT: got %d, want 403", got)
	}
	if got := wide.get(badPat, "dynsplit/a"); got != 403 {
		t.Errorf("dynamic invalid split separator negated GET: got %d, want 403", got)
	}
	wide.putBlob("meta/a", "abc", "text/plain")
	if got := wide.upload(who, "meta/a", "abc", "text/plain"); got != 403 {
		t.Errorf("metadata.owner.matches PUT: got %d, want 403", got)
	}
	if got := wide.get(who, "meta/a"); got != 403 {
		t.Errorf("!metadata.owner.matches GET: got %d, want 403", got)
	}
	if got := wide.del(who, "meta/a"); got != 403 {
		t.Errorf("md5Hash.matches DELETE: got %d, want 403", got)
	}
	wide.putBlob("metafn/a", "abc", "text/plain")
	if got := wide.upload(who, "metafn/a", "abc", "text/plain"); got != 403 {
		t.Errorf("!badMeta(request.resource) PUT: got %d, want 403", got)
	}
	if got := wide.get(who, "metafn/a"); got != 403 {
		t.Errorf("!badMeta(resource) GET: got %d, want 403", got)
	}
}

// TestCheckFileNameAndKindBadPatternsAndFirestore verifies that unreadable regex patterns
// (in matches() and split(), including unbalanced parens and PCRE-only syntax) make the whole
// condition false, report their line, never widen the rule, and leave valid Storage and
// Firestore rules working as before.
func TestCheckFileNameAndKindBadPatternsAndFirestore(t *testing.T) {
	pad := mathrand.IntN(4) + 1
	pfx := checkFileNameAndKindID()

	badConds := []string{
		"file.matches('[a-z')",
		"file.matches('(abc')",
		"file.matches('a)|(b')",
		"file.matches('a)(b')",
		"file.matches('a{4,2}')",
		"file.matches('*abc')",
		"file.matches('(?z)abc')",
		"file.matches('(?=a)a')",
		"file.matches('(?<=a)b')",
		"file.matches('(a)\\\\1')",
		"file.matches('\\\\p{NoSuchProp}')",
		"!file.matches('[a-z')",
		"!file.matches('a)|(b')",
		"request.auth != null && file.matches('[a-z')",
		"true || file.matches('[a-z')",
		"file.matches('[a-z') || true",
		"request.resource.contentType.matches('[a-z')",
		"file.split('[a-z')[0] == 'a'",
		"file.split('(abc')[0] == 'a'",
		"file.split('a)|(b')[0] == 'a'",
		"file.split('(a)\\\\1')[0] == 'a'",
		"file.split('a{4,2}')[0] == 'a'",
		"file.split('(?=a)')[0] == 'a'",
		"request.auth != null && file.split('[a-z')[0] == 'a'",
		"!(file.split('[a-z')[0] == 'a')",
		"badFn(file)",
		"!badFn(file)",
		"file.matches()",
		"file.matches('a', 'b')",
		"file.matches(123)",
		"file.matches(file.replace('a', 'b'))",
		"file.split()[0] == 'a'",
		"file.split(',', 2)[0] == 'a'",
		"file.split(123)[0] == 'a'",
		"file.split(file.replace('a', 'b'))[0] == 'a'",
		"file.split('[.]')[file.replace('a', 'b')] == 'a'",
		"file.foo(',')[0] == 'a'",
		"foo(',')[0] == 'a'",
		"file.size(1) == 1",
		"file.lower('x') == 'x'",
		"file.upper('x') == 'x'",
		"file.replace('a', 'b') == 'b'",
		"math.abs(1) == 1",
		"string.matches('a')",
		"timestamp.date(2030, 1) == request.time",
		"file.date(2030, 1, 1) == request.time",
		"timestamp.value(2030, 1, 1) == request.time",
		"selfRec(file)",
	}

	var b strings.Builder
	// Header added by checkFileNameAndKindImport is 2 lines:
	// line 1: rules_version = '2';
	// line 2: service firebase.storage {
	line := 2
	for range pad {
		b.WriteString("// pad\n")
		line++
	}
	b.WriteString("function badFn(s) { return s.matches('[a-z'); }\n")
	line++
	badFnLine := line
	b.WriteString("function selfRec(s) { return s.matches('a') || selfRec(s); }\n")
	line++
	selfRecLine := line

	b.WriteString("match /b/{bucket}/o {\n")
	line++

	badLines := make([]int, len(badConds))
	for i, cond := range badConds {
		line++
		badLines[i] = line
		fmt.Fprintf(&b, "  match /bad%d/{file} { allow read, write: if %s; }\n", i, cond)
	}
	line++
	goodLine := line
	fmt.Fprintf(&b, "  match /good/{file} { allow create: if file.matches('%s-[a-z]+[.]pdf'); }\n", pfx)
	line++
	sharedBadLine := line
	b.WriteString("  match /shared/{file} { allow create: if file.matches('[a-z'); }\n")
	line++
	sharedGoodLine := line
	fmt.Fprintf(&b, "  match /shared/{file} { allow create: if file.matches('%s[.]txt'); }\n", pfx)
	b.WriteString("}")

	s := checkFileNameAndKindImport(t, b.String())
	r := s.report
	wantGood := 2
	wantBad := len(badConds) + 1
	if r.Allows != wantGood+wantBad || r.Translated != wantGood || r.Dropped != wantBad {
		t.Fatalf("report counts: got allows=%d translated=%d partial=%d dropped=%d, want %d/%d/0/%d\n%s",
			r.Allows, r.Translated, r.Partial, r.Dropped, wantGood+wantBad, wantGood, wantBad, r.Markdown())
	}

	reported := map[int]bool{}
	for _, is := range r.Issues {
		if strings.TrimSpace(is.Msg) != "" {
			reported[is.Line] = true
		}
	}
	for i, cond := range badConds {
		l := badLines[i]
		fnOK := strings.Contains(cond, "badFn(") && reported[badFnLine] ||
			strings.Contains(cond, "selfRec(") && reported[selfRecLine]
		if !reported[l] && !fnOK {
			t.Errorf("bad condition %q on line %d not reported:\n%s", cond, l, r.Markdown())
		}
	}
	if !reported[sharedBadLine] {
		t.Errorf("shared bad rule on line %d not reported:\n%s", sharedBadLine, r.Markdown())
	}
	if reported[goodLine] || reported[sharedGoodLine] {
		t.Errorf("valid rule line reported as issue: %+v", r.Issues)
	}

	who := caller.Claims{Sub: "ann"}
	for i, cond := range badConds {
		for _, sample := range []string{"a", "ab", "a extra", "extra b", "other"} {
			name := fmt.Sprintf("bad%d/%s", i, sample)
			if got := s.upload(who, name, "abc", "text/plain"); got != 403 {
				t.Errorf("bad condition %q allowed PUT %s: got %d, want 403", cond, name, got)
			}
			s.putBlob(name, "abc", "text/plain")
			if got := s.get(who, name); got != 403 {
				t.Errorf("bad condition %q allowed GET %s: got %d, want 403", cond, name, got)
			}
		}
	}
	// Valid rules in the same file (including alongside a dropped rule on /shared) still work.
	if got := s.upload(who, "good/"+pfx+"-ok.pdf", "abc", "application/pdf"); got != 201 {
		t.Errorf("valid rule PUT good/%s-ok.pdf: got %d, want 201", pfx, got)
	}
	if got := s.upload(who, "good/"+pfx+"-ok.pdfx", "abc", "application/pdf"); got != 403 {
		t.Errorf("valid rule PUT good/%s-ok.pdfx: got %d, want 403", pfx, got)
	}
	if got := s.upload(who, "shared/"+pfx+".txt", "abc", "text/plain"); got != 201 {
		t.Errorf("shared valid rule PUT shared/%s.txt: got %d, want 201", pfx, got)
	}
	if got := s.upload(who, "shared/other.txt", "abc", "text/plain"); got != 403 {
		t.Errorf("shared bad+valid rule PUT shared/other.txt: got %d, want 403", got)
	}

	// Firestore rules continue to be routed and imported as before.
	fsSrc := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /items/{id} {
      allow create: if request.resource.data.email.matches('.*@%s[.]example') && request.resource.data.tag.size() <= 4;
      allow get: if resource.data.name.lower() == 'x';
      allow delete: if resource.data.code.matches('[a-z');
    }
  }
}
service firebase.storage {
  match /b/{bucket}/o {
    match /a/{file} { allow read: if file.matches('[a-z]+'); }
  }
}`, pfx)
	parsed, err := firestore.Parse(fsSrc)
	if err != nil {
		t.Fatalf("Parse dual-service rules: %v", err)
	}
	if storagerules.IsFor(parsed) {
		t.Fatal("IsFor returned true for a file with both cloud.firestore and firebase.storage")
	}
	fsRes, err := firestore.TranslateFile(parsed, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("TranslateFile Firestore: %v", err)
	}
	if fsRes.Report.Allows != 3 || fsRes.Report.Translated != 1 || fsRes.Report.Dropped != 2 {
		t.Fatalf("Firestore report changed: %+v\n%s", fsRes.Report, fsRes.Report.Markdown())
	}
	fsDir := t.TempDir()
	if err := fsRes.WriteDir(fsDir); err != nil {
		t.Fatal(err)
	}
	fsRS, err := rules.LoadDir(fsDir)
	if err != nil {
		t.Fatalf("Firestore LoadDir failed: %v", err)
	}
	fsManifest, err := firestore.LoadManifest(fsDir)
	if err != nil {
		t.Fatal(err)
	}
	fsEng := rules.New(fsRS)
	ref, rctx, err := fsManifest.Request(firestore.Op{
		Path: "items/1",
		Next: map[string]any{"email": "a@" + pfx + ".example", "tag": "ok"},
		UID:  "ann",
	})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := fsEng.Evaluate(t.Context(), rules.Request{
		Subject:  rules.Ref{Type: "User", ID: "ann", Properties: map[string]any{"uid": "ann", "token": map[string]any{}}},
		Action:   "create",
		Resource: ref,
		Context:  rctx,
	})
	if err != nil || !dec.Allow {
		t.Fatalf("Firestore create rule stopped allowing valid document: allow=%v err=%v", dec.Allow, err)
	}
}
