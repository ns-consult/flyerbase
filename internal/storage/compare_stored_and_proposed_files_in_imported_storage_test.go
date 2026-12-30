package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// compareSite is a Storage API with imported rules, whose files the tests see.
type compareSite struct{ checkCallersSite }

func compareImport(t *testing.T, body string) compareSite {
	t.Helper()
	return compareSite{checkCallersImport(t, body)}
}

// put stores a file past the rules.
func (s compareSite) put(name, text, ctype string) {
	s.t.Helper()
	if err := s.store.PutGeneration(s.t.Context(), "bkt/"+name, strings.NewReader(text), int64(len(text)), ctype, checkCallersID()); err != nil {
		s.t.Fatal(err)
	}
}

func (s compareSite) remove(name string) {
	s.t.Helper()
	if err := s.store.Delete(s.t.Context(), "bkt/"+name); err != nil {
		s.t.Fatal(err)
	}
}

func (s compareSite) text(name string) string {
	s.t.Helper()
	info, err := s.store.Stat(s.t.Context(), "bkt/"+name)
	if err != nil {
		return "none"
	}
	r, err := s.store.Open(s.t.Context(), "bkt/"+name, info, 0, info.Size)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	if err != nil {
		s.t.Fatal(err)
	}
	return string(b)
}

var compareAnn = caller.Claims{Sub: "ann", Custom: map[string]any{"five": 5}}

// request asks as Ann. Headers are pairs; a Content-Type of "" sends none.
func (s compareSite) request(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	s.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	data, err := json.Marshal(compareAnn)
	if err != nil {
		s.t.Fatal(err)
	}
	r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(data))
	for i := 0; i < len(headers); i += 2 {
		if headers[i+1] != "" {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func compareAt(name string) string {
	return (&url.URL{Path: "/v1/buckets/bkt/objects/" + name}).EscapedPath()
}

func (s compareSite) wantCode(about, method, name, query, body string, want int, headers ...string) {
	s.t.Helper()
	if got := s.request(method, compareAt(name)+query, body, headers...); got.Code != want {
		s.t.Errorf("%s: %s %s%s got %d %s, want %d", about, method, name, query, got.Code, strings.TrimSpace(got.Body.String()), want)
	}
}

func (s compareSite) upload(about, name, body, ctype string, want int) {
	s.t.Helper()
	s.wantCode(about, http.MethodPut, name, "", body, want, "Content-Type", ctype)
}

func (s compareSite) listed(name string) bool {
	s.t.Helper()
	got := s.request(http.MethodGet, "/v1/buckets/bkt/objects?folder="+url.QueryEscape(name[:strings.LastIndex(name, "/")]), "")
	var page Listing
	if got.Code != http.StatusOK || json.Unmarshal(got.Body.Bytes(), &page) != nil {
		s.t.Fatalf("list the folder of %s: %d %s", name, got.Code, got.Body.String())
	}
	return slices.ContainsFunc(page.Files, func(f ListedFile) bool { return f.Name == name })
}

// yes tries everything with the file and says what goes through. The stored file is 3 bytes of
// text/plain, a new one 5 of image/png. "none" is a read of a file that isn't there, "again"
// an upload of 3 bytes of text/plain over the stored one.
func (s compareSite) yes(name string) []string {
	s.t.Helper()
	var out []string
	for _, c := range []struct {
		what, method, body, ctype string
		there                     bool
		yes                       int
	}{
		{"none", http.MethodGet, "", "", false, http.StatusNotFound},
		{"gone", http.MethodDelete, "", "", false, http.StatusNotFound},
		{"again", http.MethodPut, "two", "text/plain", true, http.StatusCreated},
		{"get", http.MethodGet, "", "", true, http.StatusTemporaryRedirect},
		{"new", http.MethodPut, "newer", "image/png", false, http.StatusCreated},
		{"over", http.MethodPut, "newer", "image/png", true, http.StatusCreated},
		{"del", http.MethodDelete, "", "", true, http.StatusOK},
	} {
		s.remove(name)
		if c.there {
			s.put(name, "old", "text/plain")
		}
		got := s.request(c.method, compareAt(name), c.body, "Content-Type", c.ctype)
		if got.Code == c.yes {
			out = append(out, c.what)
		} else if got.Code != http.StatusForbidden {
			s.t.Errorf("%s of %s got %d %s, want %d or 403", c.what, name, got.Code, got.Body.String(), c.yes)
		}
	}
	s.remove(name)
	s.put(name, "old", "text/plain")
	if s.listed(name) {
		out = append(out, "list")
	}
	return out
}

func compareSame(got []string, want string) bool {
	w := strings.Fields(want)
	if slices.Contains(w, "none") {
		w = append(w, "gone") // for the rules a delete of no file is as a read of none
	}
	got = slices.Clone(got)
	slices.Sort(got)
	slices.Sort(w)
	return slices.Equal(got, w)
}

// The answers of Google's own rules runtime, with R for request.resource and S for resource.
const compareAnswers = `
R == null => none get del list
R != null => again new over
S == null => none new list
S != null => again get over del
!(R == null) => again new over
null == S => none new list
R.size < 5 => again
R.size <= 5 => again new over
R.size == 5 => new over
R.size == 5.0 => new over
R.size != 5 => again
R.size > 4.5 => new over
R.size >= 6 =>
!(R.size >= 6) => again new over
R.size == '5' =>
R.size != '5' => again new over
R.size > '4' =>
R.size in [4, 5] => new over
!(R.size in [3, 4]) => new over
S.size < 3 =>
S.size <= 3 => again get over del
S.size == 3 => again get over del
S.size != 4 => again get over del
!(S.size > 3) => again get over del
S.size in [3] => again get over del
R == null || R.size < 10 => none again get new over del list
R.size < 10 || R == null => none again get new over del list
R == null || R.size < 5 => none again get del list
R != null && R.size < 10 => again new over
!(R != null) || R.size < 5 => none again get del list
S == null || S.size < 3 => none new list
S == null || S.size == 3 => none again get new over del list
S == null && R.size == 5 => new
S != null && R.size > S.size => over
R.size > S.size => over
R.size >= S.size => again over
R.size < S.size =>
R.size != S.size => over
!(R.size == S.size) => over
S.size < R.size && R.size < 10 => over
R.size == request.auth.token.five => new over
S.size == request.auth.token.five =>
S.size != request.auth.token.five => again get over del
R.contentType == 'image/png' => new over
R.contentType == 'IMAGE/png' =>
R.contentType == 'image/*' =>
R.contentType != 'image/png' => again
!(R.contentType == 'image/png') => again
R.contentType in ['image/png', 'image/jpeg'] => new over
!(R.contentType in ['text/plain']) => new over
R.contentType != S.contentType => over
R.contentType == S.contentType => again
S.contentType == 'text/plain' => again get over del
S.contentType != 'text/plain' =>
S.contentType >= 'text/' && S.contentType < 'text0' => again get over del
R.contentType >= 'image/' && R.contentType < 'image0' => new over
R.name == 'd/f' => again new over
R.name == 'f' =>
R.name == file =>
R.name != file => again new over
R.name in ['d/f'] => again new over
S.name == 'd/f' => again get over del
S.name != 'd/f' =>
S.name == R.name => again over
S.name != R.name =>
S.name == null =>
S.contentType != null => again get over del
R.size != null => again new over
R == null && S == null => none list
R == null && S != null => get del
R != null && S == null => new
R != null && S != null => again over
R == null == true => none get del list
R || true => none again get new over del list
true || R.size => none again get new over del list
S && false =>
!(S && false) => none again get new over del list
R.size < 10 && request.auth.uid == 'ann' => again new over
R.size < 10 || request.auth.uid == 'ann' => none again get new over del list
dir == 'd' && S.size < 10 => again get over del
file == 'f' && S.size < 10 => again get over del
S.size < 10 || file == 'f' => none again get new over del
S =>
!S =>
`

// What Google's runtime says where the file as a whole is a value among others. The import
// may refuse any of these, but it may not let in more.
const compareAtMost = `
R == S => none list
R != S => again get new over del
!(R == S) => again get new over del
S == S => none again get new over del list
!(S == S) =>
S != 'x' => none again get new over del list
!(S == 'x') => none again get new over del list
S == false =>
R == '' =>
S == 3 =>
!(S == 3) => none again get new over del list
[R] == [null] => none get del list
[S] == [S] => none again get new over del list
[S] != [R] => again get new over del
null in [S] => none new list
R in [null] => none get del list
S in [R] => none list
!(S in [S]) =>
'size' in S => again get over del
!('size' in S) =>
'nope' in S =>
!('nope' in S) => again get over del
'metadata' in S => again get over del
!('metadata' in S) =>
!('generation' in S) =>
!('contentType' in R) =>
'name' in R && 'size' in R => again new over
S < R =>
!(S < R) =>
`

type compareRow struct{ cond, yes string }

func compareRows(t *testing.T, table string) []compareRow {
	t.Helper()
	var out []compareRow
	for line := range strings.Lines(strings.TrimSpace(table)) {
		cond, yes, ok := strings.Cut(strings.TrimSpace(line), "=>")
		if !ok {
			t.Fatal(line)
		}
		cond = regexp.MustCompile(`\bR\b`).ReplaceAllString(strings.TrimSpace(cond), "request.resource")
		cond = regexp.MustCompile(`\bS\b`).ReplaceAllString(cond, "resource")
		out = append(out, compareRow{cond, strings.TrimSpace(yes)})
	}
	return out
}

func TestCompareFilesAsFirebase(t *testing.T) {
	rows := compareRows(t, compareAnswers)
	var all strings.Builder
	for i, r := range rows {
		s := compareImport(t, "match /b/{bucket}/o {\n match /{dir}/{file} { allow read, write: if "+r.cond+"; }\n}")
		if got := s.yes("d/f"); !compareSame(got, r.yes) {
			t.Errorf("%s: yes for %v, want %s", r.cond, got, r.yes)
		}
		if s.report.Translated != 1 || len(s.report.Issues) != 0 {
			t.Errorf("%s: %s", r.cond, s.report.Markdown())
		}
		fmt.Fprintf(&all, " match /c%d/{dir}/{file} { allow read, write: if %s; }\n", i, strings.ReplaceAll(r.cond, "'d/f'", fmt.Sprintf("'c%d/d/f'", i)))
	}
	// Each keeps its answers beside the others.
	s := compareImport(t, "match /b/{bucket}/o {\n"+all.String()+"}")
	for i, r := range rows {
		if got := s.yes(fmt.Sprintf("c%d/d/f", i)); !compareSame(got, r.yes) {
			t.Errorf("%s, beside the others: yes for %v, want %s", r.cond, got, r.yes)
		}
	}
}

func TestCompareFilesNeverWider(t *testing.T) {
	if s := compareImport(t, "match /b/{bucket}/o {\n match /{dir}/{file} { allow read, write: if resource == null; }\n}"); !compareSame(s.yes("d/f"), "none new list") {
		t.Error("resource == null isn't a yes exactly where no file is there")
	}
	for _, r := range compareRows(t, compareAtMost) {
		s := compareImport(t, "match /b/{bucket}/o {\n match /{dir}/{file} { allow read, write: if "+r.cond+"; }\n}")
		may := strings.Fields(r.yes)
		for _, what := range s.yes("d/f") {
			if what == "gone" {
				what = "none"
			}
			if !slices.Contains(may, what) {
				t.Errorf("%s: a yes for %q, but on Firebase only for %v", r.cond, what, may)
			}
		}
	}
	// A part that no file has is an error, also of a file that a function was given or bound to a let.
	argBad := []string{
		"f.nope == null", "f.nope != 'x'", "!(f.nope == 'x')", "f.nope == f.nope",
		"f.size.nope == null", "f.md5Hash == null", "f.Size != 'x'",
		"f.metadata.owner == null", "f.metadata.owner != 'x'", "!(f.metadata.owner == 'x')",
		"f.metadata != null", "f.timeCreated == null",
	}
	letBad := []string{"f.nope == null", "f.md5Hash == null", "f.metadata.owner != 'x'", "!(f.metadata.owner == 'x')"}
	var allBad strings.Builder
	for i, cond := range argBad {
		fmt.Fprintf(&allBad, "function has%d(f) { return %s; }\n", i, cond)
	}
	for i, cond := range letBad {
		fmt.Fprintf(&allBad, "function letS%d() { let f = resource; return %s; }\n", i, cond)
		fmt.Fprintf(&allBad, "function letR%d() { let f = request.resource; return %s; }\n", i, cond)
	}
	allBad.WriteString("match /b/{bucket}/o {\n")
	for i := range argBad {
		fmt.Fprintf(&allBad, " match /as%d/{dir}/{file} { allow read, write: if has%d(resource); }\n", i, i)
		fmt.Fprintf(&allBad, " match /ar%d/{dir}/{file} { allow read, write: if has%d(request.resource); }\n", i, i)
	}
	for i := range letBad {
		fmt.Fprintf(&allBad, " match /ls%d/{dir}/{file} { allow read, write: if letS%d(); }\n", i, i)
		fmt.Fprintf(&allBad, " match /lr%d/{dir}/{file} { allow read, write: if letR%d(); }\n", i, i)
	}
	sBad := compareImport(t, allBad.String()+"}")
	for i, cond := range argBad {
		for _, p := range []struct{ pref, label string }{
			{fmt.Sprintf("as%d/d/f", i), "resource"},
			{fmt.Sprintf("ar%d/d/f", i), "request.resource"},
		} {
			if got := sBad.yes(p.pref); len(got) != 0 {
				t.Errorf("%s of %s: yes for %v, want none", cond, p.label, got)
			}
		}
	}
	for i, cond := range letBad {
		for _, p := range []struct{ pref, label string }{
			{fmt.Sprintf("ls%d/d/f", i), "let resource"},
			{fmt.Sprintf("lr%d/d/f", i), "let request.resource"},
		} {
			if got := sBad.yes(p.pref); len(got) != 0 {
				t.Errorf("%s of %s: yes for %v, want none", cond, p.label, got)
			}
		}
	}
}

func TestCompareFilesFunctions(t *testing.T) {
	id := checkCallersID()
	dir, other := "d"+id, "e"+id
	wantName := dir + "/f"
	otherName := other + "/f"
	for _, c := range []struct{ funcs, match, cond, yes, otherYes string }{
		{`function small(f){return f.size<5;}`, `{dir}/{file}`, `small(resource)`, `again get over del`, `again get over del`},
		{`function small(f){return f.size<5;}`, `{dir}/{file}`, `small(request.resource)`, `again`, `again`},
		{`function small(f,n){return f.size<n;}`, `{dir}/{file}`, `small(request.resource,6)`, `again new over`, `again new over`},
		{`function named(f){return f.name=='` + wantName + `';}`, `{dir}/{file}`, `named(request.resource)`, `again new over`, ``},
		{`function named(f){return f.name=='` + wantName + `';}`, `{dir}/{file}`, `named(resource)`, `again get over del`, ``},
		{`function typed(f,c){return f.contentType==c;}`, `{dir}/{file}`, `typed(request.resource,'image/png')`, `new over`, `new over`},
		{`function typed(f,c){return f.contentType==c;}`, `{dir}/{file}`, `typed(resource,'text/plain')`, `again get over del`, `again get over del`},
		{`function absent(f){return f==null;}`, `{dir}/{file}`, `absent(resource)`, `none new list`, `none new list`},
		{`function absent(f){return f==null;}`, `{dir}/{file}`, `absent(request.resource)`, `none get del list`, `none get del list`},
		{`function k(){let r=request.resource; let n=r.size; return r==null || n<6;}`, `{dir}/{file}`, `k()`, `none again get new over del list`, `none again get new over del list`},
		{`function k(){let r=request.resource; let n=r.size; return !(n>=6);}`, `{dir}/{file}`, `k()`, `again new over`, `again new over`},
		{`function k(){let r=request.resource; return r.name=='` + wantName + `' && r.contentType=='image/png';}`, `{dir}/{file}`, `k()`, `new over`, ``},
		{`function k(){let r=resource; return r.name=='` + wantName + `' && r.contentType=='text/plain';}`, `{dir}/{file}`, `k()`, `again get over del`, ``},
		{`function k(resource){return resource.size<4;}`, `{dir}/{file}`, `k(request.resource)`, `again`, `again`},
		{`function k(resource){return resource.size<4;}`, `{dir}/{file}`, `k(resource)`, `again get over del`, `again get over del`},
		{`function k(resource){return resource.name=='` + wantName + `' && resource.contentType=='image/png';}`, `{dir}/{file}`, `k(request.resource)`, `new over`, ``},
		{`function k(request){return request.size==5 && request.name=='` + wantName + `';}`, `{dir}/{file}`, `k(request.resource)`, `new over`, ``},
		{`function k(){let resource=request.resource; return resource.size==5 && resource.name=='` + wantName + `';}`, `{dir}/{file}`, `k()`, `new over`, ``},
		{``, `{resource}/{file}`, `resource=='` + dir + `'`, `none again get new over del list`, ``},
		{``, `{resource}/{file}`, `resource.size==3`, ``, ``},
		{``, `{resource}/{file}`, `request.resource.size==5`, `new over`, `new over`},
		{``, `{request}/{file}`, `request=='` + dir + `'`, `none again get new over del list`, ``},
		{``, `{size}/{file}`, `resource.size==3`, `again get over del`, `again get over del`},
		{`function k(){let size=9; let name='x'; let contentType='x'; return resource.size==3 && resource.name=='` + wantName + `' && resource.contentType=='text/plain';}`, `{dir}/{file}`, `k()`, `again get over del`, ``},
		{`function a(f){return f.size;} function b(f){return a(f)==5;}`, `{dir}/{file}`, `b(request.resource)`, `new over`, `new over`},
		{`function a(f){return f.name;} function b(f){return a(f)=='` + wantName + `';}`, `{dir}/{file}`, `b(request.resource)`, `again new over`, ``},
		{`function a(f){return f.name;} function b(f){return a(f)=='` + wantName + `';}`, `{dir}/{file}`, `b(resource)`, `again get over del`, ``},
		{`function a(){return resource;}`, `{dir}/{file}`, `a().size==3 && a().name=='` + wantName + `'`, `again get over del`, ``},
		{`function a(){return request.resource;}`, `{dir}/{file}`, `a().name=='` + wantName + `' && a().contentType=='image/png'`, `new over`, ``},
	} {
		for _, inside := range []bool{false, true} {
			body := fmt.Sprintf("%s\nmatch /b/{bucket}/o {\n match /%s { allow read, write: if %s; }\n}", c.funcs, c.match, c.cond)
			if inside {
				body = fmt.Sprintf("match /b/{bucket}/o {\n match /%s { %s\n allow read, write: if %s; }\n}", c.match, c.funcs, c.cond)
			}
			s := compareImport(t, body)
			if got := s.yes(wantName); !compareSame(got, c.yes) {
				t.Errorf("%s (%s): yes for %v, want %s", body, wantName, got, c.yes)
			}
			if c.otherYes != c.yes {
				if got := s.yes(otherName); !compareSame(got, c.otherYes) {
					t.Errorf("%s (%s): yes for %v, want %s", body, otherName, got, c.otherYes)
				}
			}
			if s.report.Translated != 1 || len(s.report.Issues) != 0 {
				t.Errorf("%s: %s", body, s.report.Markdown())
			}
		}
	}
}

func TestCompareFilesDemo(t *testing.T) {
	s := compareImport(t, `match /b/{bucket}/o {
  match /strict/{f} { allow write: if request.resource.size < 10; }
  match /notes/{f} { allow write: if request.resource == null || request.resource.size < 10; }
 }`)
	for _, c := range []struct {
		method, name, body string
		want               int
	}{
		{http.MethodPut, "strict/a", "9 letters", 201}, {http.MethodPut, "strict/a", "10 letters", 403}, {http.MethodDelete, "strict/a", "", 403},
		{http.MethodPut, "notes/a", "9 letters", 201}, {http.MethodPut, "notes/a", "10 letters", 403}, {http.MethodDelete, "notes/a", "", 200},
	} {
		got := s.request(c.method, compareAt(c.name), c.body, "Content-Type", "text/plain").Code
		fmt.Printf("%-6s %-8s %2d bytes -> %d\n", c.method, c.name, len(c.body), got)
		if got != c.want {
			t.Errorf("%s %s with %d bytes: got %d, want %d", c.method, c.name, len(c.body), got, c.want)
		}
	}
}

// An upload is described as it was sent, and a stored file as it was uploaded.
func TestCompareFilesDetails(t *testing.T) {
	id := checkCallersID()
	for _, c := range []struct {
		name, body, ctype, seen string
	}{
		{"d/plain.txt", "abc", "text/plain", "text/plain"},
		{"d/charset", "abc", "text/plain; charset=utf-8", "text/plain; charset=utf-8"},
		{"d/case", "abc", "Image/PNG", "Image/PNG"},
		{"d/odd", "abc", id + "/x", id + "/x"},
		{"d/none", "abc", "", "application/octet-stream"},
		{"d/none.png", "abc", "", "application/octet-stream"},
		{"d/empty", "", "text/plain", "text/plain"},
		{"d/large", strings.Repeat("x", 70001), "video/mp4", "video/mp4"},
		{"top", "abcd", "text/plain", "text/plain"},
		{"a/b/c/" + id, "ab", "text/plain", "text/plain"},
		{"d/ä b+雪 (1)%2F&.txt", "ab", "text/plain", "text/plain"},
		{"b/bkt/o/x", "ab", "text/plain", "text/plain"},
	} {
		is := func(r string, size int, name, ctype string) string {
			return fmt.Sprintf("%s.size == %d && %s.name == '%s' && %s.contentType == '%s'", r, size, r, name, r, ctype)
		}
		right := func(r string) string { return is(r, len(c.body), c.name, c.seen) }
		s := compareImport(t, fmt.Sprintf(`match /b/{bucket}/o { match /{all=**} {
  allow create: if (resource == null || %s) && %s;
  allow get, delete: if request.resource == null && %s;
 } }`, right("resource"), right("request.resource"), right("resource")))
		s.upload("a new file", c.name, c.body, c.ctype, 201)
		s.upload("over it", c.name, c.body, c.ctype, 201)
		s.wantCode("the stored file", http.MethodGet, c.name, "", "", 307)
		if c.name == "d/case" || c.name == "d/charset" {
			s.wantCode("signed url json", http.MethodGet, c.name, "?alt=url", "", 200)
			s.wantCode("signed download", http.MethodGet, c.name, "?download=out.txt", "", 307)
		}
		s.upload("one byte more", c.name, c.body+"x", c.ctype, 403)
		s.upload("another type", c.name, c.body, "x/y", 403)
		s.upload("another name", c.name+"x", c.body, c.ctype, 403)
		if got := s.text(c.name); got != c.body {
			t.Errorf("%s: a refused upload changed the file to %.20q", c.name, got)
		}
		s.wantCode("the stored file", http.MethodDelete, c.name, "", "", 200)
	}
	// A file that was copied into the store may have no type at all, even with a known extension.
	s := compareImport(t, `match /b/{bucket}/o {
  match /bin/{f} { allow get, create, delete: if resource.contentType == 'application/octet-stream'; }
  match /img/{f} { allow get, create, delete: if resource.contentType == 'image/png'; }
 }`)
	for _, name := range []string{"bin/x", "bin/photo.png"} {
		for _, c := range []struct {
			method string
			want   int
		}{{http.MethodGet, 307}, {http.MethodPut, 201}, {http.MethodDelete, 200}} {
			s.put(name, "abc", "")
			s.wantCode("a file without a type", c.method, name, "", "", c.want, "Content-Type", "text/plain")
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		s.put("img/photo.png", "abc", "")
		s.wantCode("an untyped .png is not image/png", method, "img/photo.png", "", "", 403, "Content-Type", "text/plain")
	}
}

// Uploads are create, over a file too, and never update.
func TestCompareFilesMethods(t *testing.T) {
	s := compareImport(t, `match /b/{bucket}/o {
  match /update/{f} { allow update: if request.resource.size < 10; }
  match /once/{f} { allow create: if resource == null; allow update: if true; }
  match /grow/{f} { allow create: if request.resource.size > resource.size; }
  match /two/{f} { allow create: if resource == null; allow delete: if resource.size > 3; }
  match /all/{f} { allow read, write: if request.resource.size < 10; allow get: if resource.contentType == 'text/plain'; }
 }`)
	if s.report.Allows != 8 || s.report.Translated != 8 || len(s.report.Issues) != 0 {
		t.Error(s.report.Markdown())
	}
	s.upload("only updates are allowed", "update/a", "abc", "text/plain", 403)
	s.put("update/a", "abc", "text/plain")
	s.upload("only updates are allowed", "update/a", "abc", "text/plain", 403)
	s.upload("a free name", "once/a", "abc", "text/plain", 201)
	s.upload("a taken name", "once/a", "abc", "text/plain", 403)
	s.upload("a free name has no size", "grow/a", "abc", "text/plain", 403)
	s.put("grow/a", "abc", "text/plain")
	s.upload("as long", "grow/a", "abc", "text/plain", 403)
	s.upload("longer", "grow/a", "abcd", "text/plain", 201)
	s.upload("as long as the last", "grow/a", "abcd", "text/plain", 403)
	s.upload("a free name", "two/a", "abc", "text/plain", 201)
	s.wantCode("a short one", http.MethodDelete, "two/a", "", "", 403)
	s.put("two/a", "abcd", "text/plain")
	s.wantCode("a longer one", http.MethodDelete, "two/a", "", "", 200)
	s.upload("a free name again", "two/a", "abc", "text/plain", 201)
	s.upload("", "all/a", "abc", "text/plain", 201)
	s.wantCode("another statement", http.MethodGet, "all/a", "", "", 307)
	s.wantCode("nothing comes in", http.MethodDelete, "all/a", "", "", 403)
	if s.listed("all/a") {
		t.Error("a listing has no request.resource, but shows a file by its size")
	}

	// Hand-written Cedar rulesets (without Firebase) decide as before.
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	handAPI := &API{
		Project: "demo", Env: "dev", Source: "urn:test:files", Blobs: store, JS: checkCallersLog{},
		Rules: &rules.Client{BaseURL: "https://rules.invalid", HTTP: &http.Client{Transport: checkCallersWire{rules.Handler(rules.New(rs))}}},
		Auth:  caller.Authenticator{TrustPayloadHeader: true},
	}
	hand := compareSite{checkCallersSite{t: t, handler: handAPI.Handler(), store: store, api: handAPI}}
	hand.upload("hand-written upload image", "users/ann/a.gif", "GIF89a", "image/gif", 201)
	hand.upload("hand-written overwrite image", "users/ann/a.gif", "GIF89a!", "image/gif", 201)
	hand.upload("hand-written non-image denied", "users/ann/a.pdf", "pdf", "application/pdf", 403)
	hand.upload("hand-written other user denied", "users/bob/a.gif", "GIF89a", "image/gif", 403)
	hand.wantCode("hand-written get", http.MethodGet, "users/ann/a.gif", "", "", 307)
	hand.wantCode("hand-written delete", http.MethodDelete, "users/ann/a.gif", "", "", 200)
	hand.wantCode("hand-written delete missing", http.MethodDelete, "users/ann/a.gif", "", "", 404)
	hand.wantCode("hand-written delete other user missing", http.MethodDelete, "users/bob/a.gif", "", "", 403)
}

// A copy reads its source and creates its target, a move deletes the source too, and
// registering a file that was copied into the store creates it.
func TestCompareFilesCopies(t *testing.T) {
	s := compareImport(t, `match /b/{bucket}/o {
  match /from/{f} {
   allow get: if resource.size == 3 && resource.contentType == 'text/plain' && resource.name == 'from/x' && request.resource == null;
   allow delete: if resource.size == 3 && resource.contentType == 'text/plain' && resource.name == 'from/x' && request.resource == null;
  }
  match /keep/{f} { allow get: if resource.size == 3; allow delete: if request.resource.size == 3; }
  match /mv/{f} { allow get: if true; allow delete: if resource.contentType == 'Video/MP4' && request.resource == null; }
  match /cpfrom/{f} { allow get, delete: if resource.contentType == 'text/plain; charset=utf-8' || resource.contentType == 'text/plain'; }
  match /cpdst/{f} { allow create: if resource == null && request.resource.contentType == 'text/plain; charset=utf-8' && request.resource.name == 'cpdst/x'; }
  match /cpover/{f} { allow create: if resource.contentType == 'Image/PNG' && request.resource.contentType == 'text/plain; charset=utf-8'; }
  match /untyped/{f} { allow get: if resource.contentType == 'application/octet-stream'; }
  match /new/{f} { allow create: if resource == null && request.resource.size == 3 && request.resource.contentType == 'text/plain' && request.resource.name == 'new/x'; }
  match /over/{f} { allow create: if resource.size == 5 && resource.contentType == 'image/png' && resource.name == 'over/x' && request.resource.size < resource.size && request.resource.name == 'over/x'; }
  match /reg/{f} { allow create: if resource == null && request.resource.size == 3 && request.resource.contentType == 'text/plain' && request.resource.name == 'reg/x'; }
  match /regbin/{f} { allow create: if resource == null && request.resource.size == 3 && request.resource.contentType == 'application/octet-stream' && request.resource.name == 'regbin/photo.png'; }
  match /regimg/{f} { allow create: if request.resource.contentType == 'image/png'; }
  match /regparam/{f} { allow create: if resource == null && request.resource.contentType == 'Text/Plain; charset=utf-8'; }
  match /known/{f} { allow create: if resource.size == 3 && request.resource.size == 3; }
  match /knownbin/{f} { allow create: if resource.contentType == 'application/octet-stream' && request.resource.contentType == 'application/octet-stream'; }
  match /none/{f} { allow get, delete: if resource == null; }
  match /size/{f} { allow get, delete: if resource.size == 0; }
  match /gone/{f} { allow get: if resource == null; allow delete: if resource.size == 0; }
  match /free/{f} { allow create: if true; }
 }`)
	if s.report.Translated != s.report.Allows || len(s.report.Issues) != 0 {
		t.Error(s.report.Markdown())
	}
	copyTo := func(about, from, to, move string, want int) {
		t.Helper()
		s.wantCode(about+" from "+from, http.MethodPost, to, "?copyFrom="+url.QueryEscape(from)+move, "", want)
	}
	for _, move := range []string{"", "&move=true"} {
		s.put("from/x", "old", "text/plain")
		s.remove("new/x")
		copyTo("to a free name", "from/x", "new/x", move, 201)
		s.put("from/x", "old", "text/plain")
		copyTo("to a taken name", "from/x", "new/x", move, 403)
		copyTo("to another free name", "from/x", "new/y", move, 403)
		copyTo("over none", "from/x", "over/x", move, 403)
		s.put("over/x", "newer", "image/png")
		copyTo("over a longer file", "from/x", "over/x", move, 201)
		s.put("from/x", "old", "text/plain")
		copyTo("over one as long", "from/x", "over/x", move, 403)
		s.put("from/x", "longer", "text/plain")
		s.remove("new/x")
		copyTo("of a longer file", "from/x", "new/x", move, 403)
		s.put("from/x", "old", "image/png")
		copyTo("of another type", "from/x", "new/x", move, 403)
		s.put("from/y", "old", "text/plain")
		copyTo("of another name", "from/y", "new/x", move, 403)
		if got := s.text("new/x"); got != "none" {
			t.Errorf("a refused copy made a file, %q", got)
		}

		// Copy and move keep content-type parameters on the proposed file and exact case on the overwritten target.
		s.put("cpfrom/x", "old", "text/plain; charset=utf-8")
		s.remove("cpdst/x")
		copyTo("with charset parameter", "cpfrom/x", "cpdst/x", move, 201)
		s.put("cpfrom/x", "old", "text/plain")
		s.remove("cpdst/x")
		copyTo("without charset parameter", "cpfrom/x", "cpdst/x", move, 403)
		if got := s.text("cpdst/x"); got != "none" {
			t.Errorf("a refused parameterized copy made a file, %q", got)
		}
		s.put("cpfrom/x", "old", "text/plain; charset=utf-8")
		s.put("cpover/x", "old", "Image/PNG")
		copyTo("over exact-case target", "cpfrom/x", "cpover/x", move, 201)
		s.put("cpfrom/x", "old", "text/plain; charset=utf-8")
		s.put("cpover/x", "old", "image/png")
		copyTo("over wrong-case target", "cpfrom/x", "cpover/x", move, 403)
	}
	s.put("keep/x", "old", "text/plain")
	copyTo("a move whose source may not be deleted", "keep/x", "new/x", "&move=true", 403)
	copyTo("a copy of it", "keep/x", "new/x", "", 201)

	// Move preserves exact letter case on the source delete check.
	s.put("mv/a", "old", "Video/MP4")
	s.remove("free/a")
	copyTo("move matching exact-case delete rule", "mv/a", "free/a", "&move=true", 201)
	if got := s.text("mv/a"); got != "none" {
		t.Errorf("moved source mv/a still present: %q", got)
	}
	s.put("mv/b", "old", "video/mp4")
	s.remove("free/b")
	copyTo("move with wrong-case source type", "mv/b", "free/b", "&move=true", 403)
	if got := s.text("free/b"); got != "none" {
		t.Errorf("refused move created target free/b: %q", got)
	}
	copyTo("copy ignores delete rule", "mv/b", "free/b", "", 201)

	for name, ctype := range map[string]string{
		"reg/x":            "text/plain",
		"reg/y":            "text/plain",
		"known/x":          "text/plain",
		"regbin/photo.png": "",
		"regimg/photo.png": "",
		"regparam/a.txt":   "Text/Plain; charset=utf-8",
		"regparam/b.txt":   "text/plain; charset=utf-8",
		"regparam/c.txt":   "Text/Plain",
	} {
		if err := s.store.Put(t.Context(), "bkt/"+name, strings.NewReader("old"), 3, ctype); err != nil {
			t.Fatal(err)
		}
	}
	s.wantCode("register a file", http.MethodPost, "reg/x", "", "", 201)
	s.wantCode("register it again", http.MethodPost, "reg/x", "", "", 403)
	s.wantCode("register one of another name", http.MethodPost, "reg/y", "", "", 403)
	s.wantCode("register untyped .png as octet-stream", http.MethodPost, "regbin/photo.png", "", "", 201)
	s.wantCode("register untyped .png is not image/png", http.MethodPost, "regimg/photo.png", "", "", 403)
	s.wantCode("register exact case and params", http.MethodPost, "regparam/a.txt", "", "", 201)
	s.wantCode("register wrong case", http.MethodPost, "regparam/b.txt", "", "", 403)
	s.wantCode("register missing params", http.MethodPost, "regparam/c.txt", "", "", 403)
	s.wantCode("one that isn't registered yet", http.MethodPost, "known/x", "", "", 403)
	s.put("known/x", "old", "text/plain")
	s.wantCode("one that is registered", http.MethodPost, "known/x", "", "", 200)
	s.put("knownbin/photo.png", "old", "")
	s.wantCode("registered untyped .png", http.MethodPost, "knownbin/photo.png", "", "", 200)

	// Copying an untyped .png file keeps application/octet-stream rather than guessing image/png.
	s.put("untyped/photo.png", "old", "")
	s.remove("regbin/photo.png")
	copyTo("copy untyped .png as octet-stream", "untyped/photo.png", "regbin/photo.png", "", 201)
	s.remove("regimg/photo.png")
	copyTo("copy untyped .png is not image/png", "untyped/photo.png", "regimg/photo.png", "", 403)

	// A file that isn't there is null, and not an empty one.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		s.wantCode("no file", method, "none/x", "", "", 404)
		s.wantCode("no file has a size", method, "size/x", "", "", 403)
	}
	copyTo("no source has a size", "size/x", "free/x", "", 403)
	copyTo("no source has a size", "size/x", "free/x", "&move=true", 403)
	copyTo("no source", "none/x", "free/x", "", 404)
	copyTo("no source", "none/x", "free/x", "&move=true", 404)
	copyTo("no source to delete has a size", "gone/x", "free/x", "&move=true", 403)
}

// compareRace lets somebody else be quicker, right before the store does something.
type compareRace struct {
	*LocalStore
	before func()
}

func (r *compareRace) now() {
	if f := r.before; f != nil {
		r.before = nil
		f()
	}
}

func (r *compareRace) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, ctype, generation string) error {
	r.now()
	return r.LocalStore.PutGeneration(ctx, key, body, size, ctype, generation)
}

func (r *compareRace) Copy(ctx context.Context, src, dst, ctype, generation string) error {
	r.now()
	return r.LocalStore.Copy(ctx, src, dst, ctype, generation)
}

func (r *compareRace) Open(ctx context.Context, key string, info Info, start, length int64) (io.ReadCloser, error) {
	r.now()
	return r.LocalStore.Open(ctx, key, info, start, length)
}

// If the name is taken after the rules were asked, they are asked again, with the file that
// took it. If a file is replaced while Firebase's SDK reads it, they see the one that is sent.
func TestCompareFilesMeanwhile(t *testing.T) {
	s := compareImport(t, `match /b/{bucket}/o {
  match /d/{f} { allow create: if (resource == null || resource.size < 4 && resource.contentType == 'Image/PNG' && resource.name == 'd/x') && request.resource.contentType == 'Text/Plain; charset=utf-8' && request.resource.name == 'd/x'; allow get: if resource.size < 4; }
  match /src/{f} { allow get: if true; }
  match /exact/{f} { allow get: if resource.size == 3 && resource.contentType == 'Image/PNG' && resource.name == 'exact/x' && request.resource == null; }
  match /param/{f} { allow get: if resource.contentType == 'text/plain; charset=utf-8'; }
  match /raw/{f} { allow get: if resource.contentType == 'application/octet-stream'; }
  match /absent/{f} { allow get: if resource == null; }
 }`)
	race := &compareRace{LocalStore: s.store}
	s.api.Blobs = race
	s.api.FirebaseBuckets = map[string]string{"shop.appspot.com": "bkt"}
	s.handler = s.api.Handler()
	for _, c := range []struct {
		text, ctype string
		may         bool
	}{{"abc", "Image/PNG", true}, {"abcd", "Image/PNG", false}, {"abc", "image/png", false}} {
		about := fmt.Sprintf("%q of %s came first", c.text, c.ctype)
		want, left := 403, c.text
		if c.may {
			want, left = 201, "mine"
		}
		s.remove("d/x")
		race.before = func() { s.put("d/x", c.text, c.ctype) }
		s.upload(about, "d/x", "mine", "Text/Plain; charset=utf-8", want)
		if got := s.text("d/x"); got != left {
			t.Errorf("%s, then an upload: the file is %q, want %q", about, got, left)
		}
		s.remove("d/x")
		s.put("src/y", "abc", "Text/Plain; charset=utf-8")
		race.before = func() { s.put("d/x", c.text, c.ctype) }
		s.wantCode(about, http.MethodPost, "d/x", "?copyFrom=src/y", "", want)
	}
	const at = "/v0/b/shop.appspot.com/o/d%2Fx"
	for text, code := range map[string]int{"abc": 200, "abcd": 403} {
		s.put("d/x", text, "text/plain")
		for _, query := range []string{"", "?alt=media"} {
			if got := s.request(http.MethodGet, at+query, ""); got.Code != code {
				t.Errorf("Firebase's SDK reads %q%s: got %d %s, want %d", text, query, got.Code, got.Body.String(), code)
			}
		}
		s.put("d/x", "old", "text/plain")
		race.before = func() { s.put("d/x", text, "text/plain") }
		if got := s.request(http.MethodGet, at+"?alt=media", ""); got.Code != code || code == 200 && got.Body.String() != text {
			t.Errorf("replaced by %q while Firebase's SDK reads it: got %d %s, want %d", text, got.Code, got.Body.String(), code)
		}
	}
	// Firebase's SDK preserves exact letter case, parameters, full name and missing type.
	for _, c := range []struct {
		name, ctype string
		want        int
	}{
		{"exact/x", "Image/PNG", 200},
		{"exact/x", "image/png", 403},
		{"exact/y", "Image/PNG", 403},
		{"param/x", "text/plain; charset=utf-8", 200},
		{"param/x", "text/plain", 403},
		{"raw/photo.png", "", 200},
	} {
		s.put(c.name, "abc", c.ctype)
		sdkAt := "/v0/b/shop.appspot.com/o/" + url.PathEscape(c.name)
		for _, query := range []string{"", "?alt=media"} {
			if got := s.request(http.MethodGet, sdkAt+query, ""); got.Code != c.want {
				t.Errorf("Firebase's SDK reads %s (%q)%s: got %d %s, want %d", c.name, c.ctype, query, got.Code, got.Body.String(), c.want)
			}
		}
	}
	s.put("exact/x", "abc", "Image/PNG")
	race.before = func() { s.put("exact/x", "abc", "image/png") }
	if got := s.request(http.MethodGet, "/v0/b/shop.appspot.com/o/exact%2Fx?alt=media", ""); got.Code != 403 {
		t.Errorf("replaced with wrong-case type while Firebase's SDK reads it: got %d %s, want 403", got.Code, got.Body.String())
	}
	if got := s.request(http.MethodGet, "/v0/b/shop.appspot.com/o/d%2Fnone", ""); got.Code != 403 {
		t.Errorf("Firebase's SDK asks for no file: got %d, want 403, since it has no size", got.Code)
	}
	if got := s.request(http.MethodGet, "/v0/b/shop.appspot.com/o/absent%2Fnone", ""); got.Code != 404 {
		t.Errorf("Firebase's SDK asks for absent file allowed when resource == null: got %d, want 404", got.Code)
	}
}

// compareSick is a store that fails from one of the looks at a file on.
type compareSick struct {
	*LocalStore
	well int
}

func (s *compareSick) look() error {
	s.well--
	if s.well < 0 {
		return fmt.Errorf("the store is down")
	}
	return nil
}

func (s *compareSick) Head(ctx context.Context, key string) (int64, string, error) {
	if err := s.look(); err != nil {
		return 0, "", err
	}
	return s.LocalStore.Head(ctx, key)
}

func (s *compareSick) Stat(ctx context.Context, key string) (Info, error) {
	if err := s.look(); err != nil {
		return Info{}, err
	}
	return s.LocalStore.Stat(ctx, key)
}

// A store that can't say whether a file is there hasn't said that there is none.
func TestCompareFilesStoreFails(t *testing.T) {
	s := compareImport(t, `match /b/{bucket}/o {
  match /d/{f} { allow create, delete: if resource == null; }
  match /from/{f} { allow get: if true; }
 }`)
	s.upload("a free name", "d/x", "old", "text/plain", 201)
	s.upload("a taken name", "d/x", "newer", "text/plain", 403)
	sick := &compareSick{LocalStore: s.store}
	s.api.Blobs = sick
	s.handler = s.api.Handler()
	for well := range 6 {
		s.put("d/x", "old", "text/plain")
		s.put("from/x", "newer", "text/plain")
		sick.well = well
		put := s.request(http.MethodPut, compareAt("d/x"), "newer", "Content-Type", "text/plain")
		sick.well = well
		cp := s.request(http.MethodPost, compareAt("d/x")+"?copyFrom=from/x", "")
		sick.well = well
		del := s.request(http.MethodDelete, compareAt("d/x"), "")
		sick.well = well
		reg := s.request(http.MethodPost, compareAt("d/x"), "")
		if got := s.text("d/x"); got != "old" || put.Code < 400 || cp.Code < 400 || del.Code < 400 || reg.Code < 400 {
			t.Errorf("the store fails after %d looks: upload %d, copy %d, delete %d, register %d, and the file is %q", well, put.Code, cp.Code, del.Code, reg.Code, got)
		}
	}
}

func TestCompareFilesReport(t *testing.T) {
	good := []string{
		"request.resource.size < 5 * 1", // counted below as bad: there is no arithmetic yet
		"request.resource.size < 10", "resource.contentType == 'text/plain'", "resource.name != request.resource.name || resource == null", "fits(request.resource)",
	}
	bad := []string{
		"resource.md5Hash == 'x'", "resource.md5Hash != 'x'", "request.resource.md5Hash == 'x'",
		"resource.metadata.owner == 'x'", "!(resource.metadata.owner == 'x')", "resource.metadata != null",
		"!(request.resource.metadata.owner == 'x')", "request.resource.metadata != null",
		"resource.timeCreated != null", "request.resource.timeCreated != null",
		"true || resource.generation == 1", "request.resource.generation == 1",
		"resource.bucket != 'x'", "request.resource.bucket != 'x'",
		"resource.updated < request.time", "request.resource.updated < request.time",
		"request.resource.contentEncoding != 'gzip'", "resource.contentEncoding != 'gzip'",
		"request.method != 'x'",
		"resource == null || strange(resource)", "resource == null || badMeta()",
		"request.resource.data.size != 3", "resource.data.size != 3",
	}
	good, bad = good[1:], append(bad, good[0])
	header := "function fits(f) { return f == null || f.size < 10; }\n" +
		"function strange(f) { return math.abs(1.5) != f.size; }\n" +
		"function badMeta() { return resource.metadata.owner == 'x'; }\n" +
		"match /b/{bucket}/o {\n"
	const (
		strangeLine = 4 // after the 2 lines checkCallersTry prepends + fits
		badMetaLine = 5
	)
	firstMatch := 2 + strings.Count(header, "\n") + 1
	var body strings.Builder
	body.WriteString(header)
	line := firstMatch - 1
	var lines []int
	for i, c := range slices.Concat(good, bad) {
		line++
		fmt.Fprintf(&body, "match /r%d/{f} { allow read, write: if %s; }\n", i, c)
		if i >= len(good) {
			lines = append(lines, line)
		}
	}
	s := compareImport(t, body.String()+"}")
	r := s.report
	if r.Allows != len(good)+len(bad) || r.Translated != len(good) || r.Dropped+r.Partial != len(bad) {
		t.Error(r.Markdown())
	}
	named := map[int]bool{}
	for _, i := range r.Issues {
		named[i.Line] = i.Msg != ""
	}
	for i, l := range lines {
		// Of a function that has the part, its own line will do.
		funcOK := strings.Contains(bad[i], "strange(") && named[strangeLine] ||
			strings.Contains(bad[i], "badMeta(") && named[badMetaLine]
		if !named[l] && !funcOK {
			t.Errorf("the report has no word on line %d, %s: %s", l, bad[i], r.Markdown())
		}
	}
	for l := firstMatch; l < firstMatch+len(good); l++ {
		if named[l] {
			t.Errorf("line %d is translated: %s", l, r.Markdown())
		}
	}
	for i, c := range bad {
		if got := s.yes(fmt.Sprintf("r%d/f", len(good)+i)); len(got) != 0 {
			t.Errorf("%s isn't translated, but lets through %v", c, got)
		}
	}
}

func TestCompareFilesGuide(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../../docs/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(b)), " ")
	}
	guide := read("rules-storage.md")
	raw, err := os.ReadFile("../../docs/rules-storage.md")
	if err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, block := range regexp.MustCompile("(?s)```[a-z]*\n(.*?)```").FindAllStringSubmatch(string(raw), -1) {
		_, body, ok := strings.Cut(block[1], "service firebase.storage {")
		if end := strings.LastIndex(body, "}"); ok && end >= 0 {
			shown.WriteString(body)
			if r := checkCallersImport(t, body[:end]).report; r.Translated != r.Allows || len(r.Issues) != 0 {
				t.Errorf("an example of the guide isn't translated: %s", r.Markdown())
			}
		}
	}
	for _, term := range []string{"request.resource.size", "request.resource.contentType", "resource == null"} {
		if !strings.Contains(shown.String(), term) {
			t.Errorf("no example of a storage.rules file in the guide has %s", term)
		}
	}
	for _, term := range []string{"`request.resource`", "`resource`", "resource.name"} {
		if !strings.Contains(guide, term) {
			t.Errorf("the guide doesn't say what %s is", term)
		}
	}
	for _, old := range []string{"such as a file's size or type", "since request.resource isn't translated", "request.resource.size < 1000 |"} {
		if strings.Contains(guide, old) {
			t.Errorf("the guide still says %q", old)
		}
	}
	for _, name := range []string{"storage.md", "migrating-from-firebase.md"} {
		if text := read(name); strings.Contains(text, "paths and methods so far") {
			t.Errorf("%s still says that the import knows paths and methods only", name)
		}
	}
}
