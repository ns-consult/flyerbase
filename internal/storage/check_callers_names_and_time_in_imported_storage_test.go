package storage

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	imported "github.com/ns-consult/flyerbase/internal/rules/storage"
)

func checkCallersID() string {
	var b [6]byte
	rand.Read(b[:])
	return "u" + hex.EncodeToString(b[:])
}

// The only external service an upload or delete needs here is an event acknowledgement.
type checkCallersLog struct{ jetstream.JetStream }

func (checkCallersLog) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return &jetstream.PubAck{Sequence: 1}, nil
}

// Keep the real rules client and its JSON encoding, without opening a socket.
type checkCallersWire struct{ http.Handler }

func (wire checkCallersWire) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	w := httptest.NewRecorder()
	wire.ServeHTTP(w, r)
	return w.Result(), nil
}

type checkCallersSite struct {
	t       *testing.T
	handler http.Handler
	store   *LocalStore
	report  *firestore.Report
	clock   *time.Time // what time it is for the rules
	api     *API
}

func checkCallersImport(t *testing.T, body string) checkCallersSite {
	t.Helper()
	s, err := checkCallersTry(t, body)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// checkCallersTry also gives the error of a file that can't be imported.
func checkCallersTry(t *testing.T, body string) (checkCallersSite, error) {
	t.Helper()
	f, err := firestore.Parse("rules_version = '2';\nservice firebase.storage {\n" + body + "\n}")
	if err != nil {
		return checkCallersSite{}, err
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	result, err := imported.TranslateFile(f, opts)
	if err != nil {
		return checkCallersSite{}, err
	}
	dir := t.TempDir()
	if err := result.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := imported.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	clock := new(time.Time)
	now := func() time.Time {
		if clock.IsZero() {
			return time.Now()
		}
		return *clock
	}
	engine := rules.New(rs)
	engine.Now = now
	wire := checkCallersWire{rules.Handler(engine)}
	client := &rules.Client{BaseURL: "https://rules.invalid", HTTP: &http.Client{Transport: wire}}
	api := &API{Project: "demo", Env: "dev", Source: "urn:test:files", Blobs: store, JS: checkCallersLog{}, Rules: client, Firebase: m, Auth: caller.Authenticator{TrustPayloadHeader: true}}
	if own := reflect.ValueOf(api).Elem().FieldByName("Now"); own.IsValid() {
		own.Set(reflect.ValueOf(now)) // the clock of flyerbase-storage itself, if it has one
	}
	return checkCallersSite{t, api.Handler(), store, result.Report, clock, api}, nil
}

func (s checkCallersSite) seed(bucket, name string) {
	s.t.Helper()
	if err := s.store.PutGeneration(s.t.Context(), bucket+"/"+name, strings.NewReader("abc"), 3, "text/plain", checkCallersID()); err != nil {
		s.t.Fatal(err)
	}
}

func (s checkCallersSite) ask(who caller.Claims, method, bucket, path string) *httptest.ResponseRecorder {
	s.t.Helper()
	body := ""
	if method == "PUT" {
		body = "abc"
	}
	r := httptest.NewRequest(method, "/v1/buckets/"+bucket+"/objects"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "text/plain")
	if who.Sub != "" {
		data, err := json.Marshal(who)
		if err != nil {
			s.t.Fatal(err)
		}
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(data))
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func (s checkCallersSite) want(who caller.Claims, method, bucket, name string, want int) {
	s.t.Helper()
	got := s.ask(who, method, bucket, "/"+(&url.URL{Path: name}).EscapedPath())
	if got.Code != want {
		s.t.Errorf("%s %s/%s as %q got %d %s, want %d", method, bucket, name, who.Sub, got.Code, got.Body.String(), want)
	}
}

func TestCheckCallersOwner(t *testing.T) {
	s := checkCallersImport(t, `match /b/{where}/o/personal/{owner}/{leaf} {
   allow get, create: if request.auth != null && owner == request.auth.uid;
   allow delete: if request.auth.uid == leaf && owner != leaf;
 }`)
	s.seed("photos", "personal/jo/note")
	a := s.ask(caller.Claims{Sub: "jo"}, "GET", "photos", "/personal/jo/note").Code
	b := s.ask(caller.Claims{Sub: "lee"}, "GET", "photos", "/personal/jo/note").Code
	fmt.Printf("GET personal/jo/note as jo -> %d, as lee -> %d\n", a, b)
	if a != 307 || b != 403 {
		t.Errorf("want 307 for jo, 403 for lee")
	}
	for range 2 {
		bucket, uid, local := checkCallersID(), checkCallersID(), checkCallersID()
		owner := caller.Claims{Sub: local, FirebaseUID: uid, Token: map[string]any{"sub": uid}}
		other := caller.Claims{Sub: checkCallersID()}
		name := "personal/" + uid + "/" + other.Sub
		s.want(other, "PUT", bucket, name, 403)
		s.want(owner, "PUT", bucket, name, 201)
		s.want(owner, "GET", bucket, name, 307)
		s.want(other, "GET", bucket, name, 403)
		s.want(caller.Claims{}, "GET", bucket, name, 403)
		s.want(owner, "PUT", bucket, "personal/"+local+"/"+uid, 403)
		s.want(owner, "DELETE", bucket, name, 403)
		s.want(other, "DELETE", bucket, name, 200)
	}
}

func TestCheckCallersNames(t *testing.T) {
	bucket, folder, file := checkCallersID(), checkCallersID(), checkCallersID()
	s := checkCallersImport(t, fmt.Sprintf(`match /b/{box}/o {
  match /albums/{team} {
   match /{photo} { allow get: if box == '%s' && team == '%s' && photo in ['cover', '%s']; }
  }
  match /tree/{rest=**} { allow get: if rest == '%s/%s'; }
  match /tree/{prefix=**}/public/{leaf} { allow get: if leaf == '%s'; }
  match /pair/{x}/{y} { allow get: if x == y; }
  match /pair/{y}/{x} { allow create: if x == '%s'; }
 }`, bucket, folder, file, folder, file, file, file))
	guest := caller.Claims{}
	for _, tc := range []struct {
		box, name string
		status    int
	}{
		{bucket, "albums/" + folder + "/" + file, 307}, {bucket, "albums/" + folder + "/cover", 307},
		{bucket + "x", "albums/" + folder + "/" + file, 403}, {bucket, "albums/" + folder + "x/" + file, 403},
		{bucket, "albums/" + folder + "/" + file + "x", 403}, {bucket, "albums/" + file + "/" + folder, 403},
		{bucket, "tree/" + folder + "/" + file, 403}, {bucket, "tree/public/" + file, 307},
		{bucket, "tree/a/b/public/" + file, 307}, {bucket, "tree/a/b/public/" + folder, 403},
		{bucket, "pair/" + file + "/" + file, 307}, {bucket, "pair/" + folder + "/" + file, 403},
	} {
		s.seed(tc.box, tc.name)
		s.want(guest, "GET", tc.box, tc.name, tc.status)
	}
	s.want(guest, "PUT", bucket, "pair/"+file+"/"+folder, 403)
	s.want(guest, "PUT", bucket, "pair/"+folder+"/"+file, 201)
}

func TestCheckCallersClaims(t *testing.T) {
	box, team, claim := checkCallersID(), checkCallersID(), checkCallersID()
	s := checkCallersImport(t, fmt.Sprintf(`match /b/{b}/o {
  match /roles/{group}/{file} {
   allow get: if request.auth.token.%s == group &&
     request.auth.token.rank >= 3 && request.auth.token.rank < 7 &&
     request.auth.token.role in ['editor', 'owner'] && !request.auth.token.suspended;
  }
  match /groups/{group} { allow get: if group in request.auth.token.teams; }
  match /open/{file} { allow get: if request.auth == null; }
  match /member/{file} { allow get: if request.auth != null; }
 }`, claim))
	path := "roles/" + team + "/a"
	for _, name := range []string{path, "groups/" + team, "open/a", "member/a"} {
		s.seed(box, name)
	}
	uid := checkCallersID()
	for _, tc := range []struct {
		group, role string
		rank        any
		suspended   bool
		code        int
	}{
		{team, "editor", 3, false, 307}, {team, "owner", 6, false, 307}, {team, "owner", 7, false, 403},
		{team, "owner", 2, false, 403}, {team, "reader", 4, false, 403}, {team, "editor", 4, true, 403},
		{team + "x", "owner", 4, false, 403}, {team, "owner", "4", false, 403},
	} {
		user := caller.Claims{Sub: uid, Custom: map[string]any{claim: tc.group, "role": tc.role, "rank": tc.rank, "suspended": tc.suspended}}
		s.want(user, "GET", box, path, tc.code)
	}
	for _, tc := range []struct {
		teams []string
		code  int
	}{
		{[]string{"other", team}, 307}, {[]string{team + "x"}, 403}, {[]string{}, 403},
	} {
		s.want(caller.Claims{Sub: uid, Custom: map[string]any{"teams": tc.teams}}, "GET", box, "groups/"+team, tc.code)
	}
	for _, user := range []caller.Claims{{Sub: uid}, {Sub: uid, Anonymous: true}} {
		s.want(user, "GET", box, "member/a", 307)
		s.want(user, "GET", box, "open/a", 403)
	}
	// What a token says of a person by itself is there too.
	mail := checkCallersImport(t, `match /b/{b}/o {
  match /{f} { allow get: if request.auth.token.email == 'jo@example.com' && request.auth.token.email_verified; }
 }`)
	mail.seed(box, "a")
	yes, no := true, false
	mail.want(caller.Claims{Sub: uid, Email: "jo@example.com", EmailVerified: &yes}, "GET", box, "a", 307)
	mail.want(caller.Claims{Sub: uid, Email: "jo@example.com", EmailVerified: &no}, "GET", box, "a", 403)
	mail.want(caller.Claims{Sub: uid, Email: "lee@example.com", EmailVerified: &yes}, "GET", box, "a", 403)
	mail.want(caller.Claims{Sub: uid}, "GET", box, "a", 403)

	s.want(caller.Claims{}, "GET", box, "open/a", 307)
	s.want(caller.Claims{}, "GET", box, "member/a", 403)
}

func TestCheckCallersMissing(t *testing.T) {
	box, uid, key := checkCallersID(), checkCallersID(), checkCallersID()
	s := checkCallersImport(t, strings.ReplaceAll(`match /b/{b}/o {
  match /neg/{f} { allow get: if !(request.auth.token.KEY == 'banned'); }
  match /neq/{f} { allow get: if request.auth.token.KEY != 'banned'; }
  match /member/{f} { allow get: if !(request.auth.token.KEY in ['banned']); }
  match /absent/{f} { allow get: if !(request.auth.uid == 'nobody'); }
  match /either/{f} { allow get: if request.auth.token.KEY == 'staff' || f == 'public'; }
 }`, "KEY", key))
	ok := caller.Claims{Sub: uid, Custom: map[string]any{key: "staff"}}
	empty := caller.Claims{Sub: uid}
	for _, dir := range []string{"neg", "neq", "member", "absent", "either"} {
		path := dir + "/" + uid
		s.seed(box, path)
		s.want(ok, "GET", box, path, 307)
		s.want(caller.Claims{}, "GET", box, path, 403)
		if dir != "absent" {
			s.want(empty, "GET", box, path, 403)
			s.want(caller.Claims{Sub: uid, Custom: map[string]any{key: "banned"}}, "GET", box, path, 403)
		}
	}
	s.seed(box, "either/public")
	s.want(empty, "GET", box, "either/public", 307)
}

func TestCheckCallersFunctions(t *testing.T) {
	box, team, uid := checkCallersID(), checkCallersID(), checkCallersID()
	s := checkCallersImport(t, `function isMember(group) {
  let actual = request.auth.token.team;
  return actual == group;
 }
 match /b/{bucket}/o {
  match /projects/{team} {
   function canSee(name, person) {
    let mine = person == name;
    let teamAccess = isMember(team) && !request.auth.token.blocked;
    return mine || teamAccess;
   }
   match /{file} { allow get: if request.auth != null && canSee(file, request.auth.uid); }
  }
  match /archive/{team} {
   function canSee(name, person) { return name != person && isMember(team); }
   match /{file} { allow get: if canSee(file, request.auth.uid); }
  }
 }`)
	user := caller.Claims{Sub: uid, Custom: map[string]any{"team": team, "blocked": false}}
	blocked := caller.Claims{Sub: uid, Custom: map[string]any{"team": team, "blocked": true}}
	for _, tc := range []struct {
		name            string
		normal, blocked int
	}{
		{"projects/" + team + "/a", 307, 403}, {"projects/" + team + "x/a", 403, 403},
		{"projects/" + team + "x/" + uid, 307, 307}, {"archive/" + team + "/" + uid, 403, 403},
		{"archive/" + team + "/a", 307, 307},
	} {
		s.seed(box, tc.name)
		s.want(user, "GET", box, tc.name, tc.normal)
		s.want(blocked, "GET", box, tc.name, tc.blocked)
		s.want(caller.Claims{}, "GET", box, tc.name, 403)
	}
}

func TestCheckCallersListing(t *testing.T) {
	box, uid := checkCallersID(), checkCallersID()
	s := checkCallersImport(t, `match /b/{b}/o {
  match /index/{owner}/{f} { allow list: if request.auth.uid == owner && b != 'blocked'; }
  match /same/{owner}/{f} { allow read: if owner == request.auth.uid && f == owner; }
  match /not/{owner}/{f} { allow read: if !(f == 'private'); }
  match /diff/{owner}/{f} { allow read: if f != 'private'; }
  match /known/{owner}/{f} { allow read: if isFile(f, owner) || !isFile(f, 'q'); }
  match /tree/{owner}/{f=**} { allow read: if f != 'private'; }
  match /pass/{owner}/{f} { allow read: if owner == request.auth.uid || f == 'x'; }
  function isFile(name, other) { let mine = name; return mine == other; }
 }`)
	user := caller.Claims{Sub: uid}
	for _, dir := range []string{"index", "same", "not", "diff", "known", "tree", "pass"} {
		folder := dir + "/" + uid
		name := folder + "/" + uid
		s.seed(box, name)
		code := 307
		if dir == "index" {
			code = 403
		}
		s.want(user, "GET", box, name, code)
		for _, who := range []caller.Claims{user, {Sub: uid + "x"}} {
			got := s.ask(who, "GET", box, "?folder="+folder)
			var page Listing
			if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &page) != nil {
				t.Fatalf("list %s: %d %s", folder, got.Code, got.Body.String())
			}
			if (dir == "index" || dir == "pass") && who.Sub == uid {
				if len(page.Files) != 1 || page.Files[0].Name != name {
					t.Errorf("owner list: want %s, got %+v", name, page)
				}
			} else if len(page.Files)+len(page.Folders) != 0 {
				t.Errorf("unexpected files for %s, %s: %+v", folder, who.Sub, page)
			}
		}
	}
}

// The clock stands still for each request, so that the very moment of a timestamp.date counts too.
func TestCheckCallersTime(t *testing.T) {
	box := checkCallersID()
	s := checkCallersImport(t, `match /b/{b}/o {
  match /lt/{f} { allow get: if request.time < timestamp.date(2031, 1, 1); }
  match /le/{f} { allow get: if request.time <= timestamp.date(2031, 1, 1); }
  match /gt/{f} { allow get: if request.time > timestamp.date(2031, 1, 1); }
  match /ge/{f} { allow get: if request.time >= timestamp.date(2031, 1, 1); }
  match /eq/{f} { allow get: if request.time == timestamp.date(2031, 1, 1); }
  match /ne/{f} { allow get: if request.time != timestamp.date(2031, 1, 1); }
  match /notlt/{f} { allow get: if !(request.time < timestamp.date(2031, 1, 1)); }
  match /notge/{f} { allow get: if !(request.time >= timestamp.date(2031, 1, 1)); }
  match /turned/{f} { allow get: if timestamp.date(2031, 1, 1) < request.time; }
  match /day/{f} { allow get: if request.time >= timestamp.date(2031, 1, 1) && request.time < timestamp.date(2031, 1, 2); }
 }`)
	if s.report.Translated != 10 {
		t.Error(s.report.Markdown())
	}
	dirs := []string{"lt", "le", "gt", "ge", "eq", "ne", "notlt", "notge", "turned", "day"}
	for _, dir := range dirs {
		s.seed(box, dir+"/a")
	}
	start := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at  time.Time
		yes string
	}{
		{start.AddDate(-1, 0, 0), "lt le ne notge"},
		{start.Add(-time.Millisecond), "lt le ne notge"},
		{start, "le ge eq notlt day"},
		{start.Add(time.Millisecond), "gt ge ne notlt turned day"},
		{start.Add(17 * time.Hour), "gt ge ne notlt turned day"},
		{start.Add(24*time.Hour - time.Millisecond), "gt ge ne notlt turned day"},
		{start.Add(24 * time.Hour), "gt ge ne notlt turned"},
		{start.AddDate(1, 0, 0), "gt ge ne notlt turned"},
		// Time goes on, or back, for a server that runs already.
		{start.Add(-time.Hour), "lt le ne notge"},
	} {
		for _, zone := range []*time.Location{time.UTC, time.FixedZone("east", 9*3600), time.FixedZone("west", -9*3600)} {
			*s.clock = tc.at.In(zone)
			for _, dir := range dirs {
				code := 403
				if slices.Contains(strings.Fields(tc.yes), dir) {
					code = 307
				}
				if got := s.ask(caller.Claims{}, "GET", box, "/"+dir+"/a").Code; got != code {
					t.Errorf("%s at %s got %d, want %d", dir, s.clock.Format(time.RFC3339Nano), got, code)
				}
			}
		}
	}
	// Without a clock of a test it is the real time.
	*s.clock = time.Time{}
	day := func(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format("2006, 1, 2") }
	today := checkCallersImport(t, fmt.Sprintf(`match /b/{b}/o {
  match /now/{f} { allow get: if request.time > timestamp.date(%s) && request.time < timestamp.date(%s); }
 }`, day(-1), day(2)))
	if own := reflect.ValueOf(today.api).Elem().FieldByName("Now"); own.IsValid() {
		own.SetZero()
	}
	today.seed(box, "now/a")
	today.want(caller.Claims{}, "GET", box, "now/a", 307)
}

func TestCheckCallersReport(t *testing.T) {
	box, uid := checkCallersID(), checkCallersID()
	body := fmt.Sprintf(`match /b/{b}/o {
  match /one/{f} { allow get: if request.auth.uid == f; }
  match /two/{f} { allow get: if b == '%s' && request.auth != null; }
  match /three/{f} { allow get: if request.auth.token.role in ['reader','owner']; }
  match /four/{f} { allow get: if request.time > timestamp.date(2000,1,1); }
  match /bad/{f} { allow get: if request.auth.uid == f || math.abs(1.5) != 7.5; }
  match /worse/{f} { allow get: if !(hashing.md5('%s').toHexString() == 'no'); }
  match /after/{f} { allow get: if true; }
 }`, box, uid)
	s := checkCallersImport(t, body)
	r := s.report
	if r.Allows != 7 || r.Translated != 5 || r.Dropped+r.Partial != 2 || r.Coverage() != 5.0/7.0 {
		t.Error(r.Markdown())
	}
	lines := map[int]bool{}
	for _, issue := range r.Issues {
		if issue.Msg == "" || (issue.Line != 8 && issue.Line != 9) {
			t.Errorf("unexpected report entry %+v", issue)
		}
		lines[issue.Line] = true
	}
	if !lines[8] || !lines[9] {
		t.Errorf("missing lines 8 or 9: %s", r.Markdown())
	}
	for _, dir := range []string{"one", "two", "three", "four", "bad", "worse", "after"} {
		name := dir + "/" + uid
		s.seed(box, name)
		code := 307
		if dir == "bad" || dir == "worse" {
			code = 403
		}
		s.want(caller.Claims{Sub: uid, Custom: map[string]any{"role": "reader"}}, "GET", box, name, code)
	}
}

// A rule that calls a function is translated only if all that the function does is.
func TestCheckCallersReportFunctions(t *testing.T) {
	s := checkCallersImport(t, `function good(x) { let y = x; return y == request.auth.uid; }
 function odd(x) { return math.abs(1.5) != 7.5; }
 function oddLet(x) { let y = hashing.md5(x); return true; }
 function calls(x) { return !odd(x); }
 match /b/{b}/o {
  match /one/{f} { allow get: if good(f); }
  match /two/{f} { allow get: if odd(f); }
  match /three/{f} { allow get: if oddLet(f) || good(f); }
  match /four/{f} { allow get: if !calls(f); }
  match /five/{f} { allow get: if good(f) && request.time > timestamp.date(2000, 1, 1); }
 }`)
	r := s.report
	if r.Allows != 5 || r.Translated != 2 || r.Dropped+r.Partial != 3 {
		t.Error(r.Markdown())
	}
	// Each of the three has its line, or that of the function with what isn't translated.
	named := map[int]bool{}
	for _, issue := range r.Issues {
		named[issue.Line] = true
	}
	for _, lines := range [][]int{{9, 4}, {10, 5}, {11, 4, 6}} {
		if !slices.ContainsFunc(lines, func(l int) bool { return named[l] }) {
			t.Errorf("no word about line %d: %s", lines[0], r.Markdown())
		}
	}
	for _, line := range []int{8, 12, 3} {
		if named[line] {
			t.Errorf("line %d is fine: %s", line, r.Markdown())
		}
	}
	for dir, code := range map[string]int{"one": 307, "two": 403, "four": 403, "five": 307} {
		s.seed("bkt", dir+"/jo")
		s.want(caller.Claims{Sub: "jo"}, "GET", "bkt", dir+"/jo", code)
	}
}

func TestCheckCallersGuide(t *testing.T) {
	data, err := os.ReadFile("../../docs/rules-storage.md")
	if err != nil {
		t.Fatal(err)
	}
	guide := string(data)
	for _, term := range []string{"request.auth.uid", "request.auth.token", "request.time", "function", "let "} {
		if !strings.Contains(guide, term) {
			t.Errorf("show how to use %s in the Storage rules guide", term)
		}
	}
	// The examples are ones that the import translates.
	var shown strings.Builder
	for _, block := range regexp.MustCompile("(?s)```[a-z]*\n(.*?)```").FindAllStringSubmatch(guide, -1) {
		_, body, ok := strings.Cut(block[1], "service firebase.storage {")
		if end := strings.LastIndex(body, "}"); ok && end >= 0 {
			shown.WriteString(body)
			if r := checkCallersImport(t, body[:end]).report; r.Translated != r.Allows || len(r.Issues) != 0 {
				t.Errorf("an example of the guide isn't translated: %s", r.Markdown())
			}
		}
	}
	for _, term := range []string{"request.auth.uid", "request.auth.token", "request.time", "timestamp.date", "function ", "let "} {
		if !strings.Contains(shown.String(), term) {
			t.Errorf("no example of a storage.rules file in the guide has %s", term)
		}
	}
	if strings.Contains(guide, "Every other condition\ncounts as no") || strings.Contains(guide, "only true and false are translated") {
		t.Error("guide still limits conditions to constants")
	}
}

// checkCallersAnswers are conditions and those of the four callers below whom they let
// in, by Google's own rules runtime for Cloud Storage (1.1.3). The file is d/f in the
// bucket bkt, it is noon on 2026-06-15, and T is request.auth.token.
const checkCallersAnswers = `
request.auth == null => guest
request.auth != null => ann ben cat
!(request.auth == null) => ann ben cat
null == request.auth => guest
request.auth.uid == 'Ann' => ann
request.auth.uid == 'ann' => cat
request.auth.uid != 'Ann' => ben cat
!(request.auth.uid == 'Ann') => ben cat
request.auth.uid in ['Ann', 'ben'] => ann ben
!(request.auth.uid in ['Ann', 'ben']) => cat
request.auth.uid == null =>
request.auth.uid != null => ann ben cat
request.auth == null || request.auth.uid == 'ben' => guest ben
request.auth.uid == 'ben' || request.auth == null => guest ben
request.auth != null && request.auth.uid != 'ben' => ann cat
T.n == 5 => ann
T.n != 5 => cat
!(T.n == 5) => cat
T.n == '5' => cat
T.n != '5' => ann
T.n > 4 => ann
T.n > 5 =>
T.n >= 5 => ann
T.n >= 6 =>
T.n < 5 =>
T.n < 6 => ann
T.n <= 5 => ann
T.n <= 4 =>
!(T.n > 4) =>
!(T.n < 5) => ann
!(T.n >= 6) => ann
!(T.n <= 4) => ann
5 <= T.n => ann
5 >= T.n && 5 <= T.n => ann
4.5 < T.n && T.n < 5.5 => ann
T.n > '4' => cat
!(T.n > '4') =>
T.n in [4, 5] => ann
!(T.n in [4, 5]) => cat
T.n in ['5'] => cat
T.s == 'a' => ann
T.s == 'A' =>
T.s != 'a' => cat
T.s < 'b' => ann
T.s <= 'a' => ann
T.s > 'a' =>
T.s >= 'a' => ann
T.s in ['a ', ' a', 'A'] =>
T.yes => ann
!T.yes =>
T.no =>
!T.no => ann
T.yes == true => ann
T.yes != true => cat
T.no != true => ann cat
T.nul == null => ann
T.nul != null => cat
T.none == null =>
T.none != null =>
!(T.none == null) =>
!(T.none != null) =>
!T.none =>
T.none != T.nothing =>
T.none == T.nothing =>
'x' in T.l => ann
!('x' in T.l) =>
'X' in T.l =>
'z' in T.l =>
!('z' in T.l) => ann
T.l == ['x', 'y'] => ann
T.l == ['y', 'x'] =>
T.l != ['x', 'y'] => cat
5 in T.li => ann
!('5' in T.li) => ann
'q' in T.m => ann cat
!('z' in T.m) => ann cat
T.m.q == 'z' => ann
T.m.k.i == 1 => ann
!(T.m.none == 'z') =>
T.m.none.i != 1 =>
T.team == dir => ann
!(T.team == dir) => cat
T.team != file => ann cat
dir in [T.team] => ann
!(dir in [T.none]) =>
T.yes || T.none => ann
T.none || T.yes => ann
T.none || request.auth == null => guest
T.no && T.none =>
!(T.no && T.none) => ann
!(T.none && T.no) => ann
!(T.yes || T.none) =>
!(T.none || T.no) =>
T.yes && T.none =>
!(T.yes && T.none) =>
T.s || T.yes => ann
T.s && T.yes =>
!(T.s && T.no) => ann
T.yes == T.no =>
T.yes != T.no => ann cat
T.none == 'x' || dir == 'd' => guest ann ben cat
dir == 'd' || T.none == 'x' => guest ann ben cat
!(T.none == 'x') || file == 'g' =>
true || T.none == 'x' => guest ann ben cat
!(false && T.none == 'x') => guest ann ben cat
dir != 'D' && file != 'F' => guest ann ben cat
dir < 'e' && file > 'e' => guest ann ben cat
bucket == 'bkt' => guest ann ben cat
bucket != 'bkt' =>
bucket in ['BKT', 'bkt '] =>
nope == 'x' =>
nope != 'x' =>
!(nope == 'x') =>
request.nope != 'x' =>
request.auth.nope != 'x' =>
request.time != null => guest ann ben cat
request.time > '2020' =>
!(request.time > '2020') =>
request.time < timestamp.date(2026, 13, 1) =>
!(request.time > timestamp.date(2026, 13, 1)) =>
request.time > timestamp.date(2026, 2, 30) =>
!(request.time < timestamp.date(2026, 0, 1)) =>
request.time < timestamp.date(T.n, 1, 1) || T.none =>
request.time > timestamp.date(T.n, 1, 1) => ann
timestamp.date(2026, 6, 15) == timestamp.date(2026, 6, 15) => guest ann ben cat
timestamp.date(2026, 6, 15) != timestamp.date(2026, 6, 16) => guest ann ben cat
request.time > timestamp.date(2026, 6, 15) && request.time < timestamp.date(2026, 6, 16) => guest ann ben cat
`

func checkCallersPeople() map[string]caller.Claims {
	return map[string]caller.Claims{
		"guest": {},
		"ann": {Sub: "Ann", Custom: map[string]any{
			"n": 5, "s": "a", "yes": true, "no": false, "nul": nil, "l": []any{"x", "y"}, "li": []any{5, 7},
			"m": map[string]any{"q": "z", "k": map[string]any{"i": 1}}, "team": "d",
		}},
		"ben": {Sub: "ben"},
		// The claims of cat are of other kinds than the rules expect.
		"cat": {Sub: "ann", Custom: map[string]any{
			"n": "5", "s": 5, "yes": "true", "no": nil, "nul": 0, "l": "x", "li": []any{"5"}, "m": []any{"q"}, "team": []any{"d"},
		}},
	}
}

func TestCheckCallersAsFirebase(t *testing.T) {
	type answer struct {
		cond string
		yes  []string
	}
	var all []answer
	var together strings.Builder
	together.WriteString("match /b/{bucket}/o {\n")
	for line := range strings.Lines(strings.TrimSpace(checkCallersAnswers)) {
		cond, yes, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " =>")
		if !ok {
			t.Fatal(line)
		}
		cond = strings.ReplaceAll(cond, "T.", "request.auth.token.")
		fmt.Fprintf(&together, "  match /c%d/{dir}/{file} { allow get: if %s; }\n", len(all), cond)
		all = append(all, answer{cond, strings.Fields(yes)})
	}
	together.WriteString(" }")
	noon := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	people := checkCallersPeople()
	ask := func(s checkCallersSite, a answer, name, how string) {
		s.seed("bkt", name)
		for who, claims := range people {
			code := 403
			if slices.Contains(a.yes, who) {
				code = 307
			}
			if got := s.ask(claims, "GET", "bkt", "/"+name); got.Code != code {
				t.Errorf("%s, %s: %s got %d %s, want %d", a.cond, how, who, got.Code, strings.TrimSpace(got.Body.String()), code)
			}
		}
	}
	for _, a := range all {
		s := checkCallersImport(t, "match /b/{bucket}/o {\n  match /{dir}/{file} { allow get: if "+a.cond+"; }\n }")
		*s.clock = noon
		ask(s, a, "d/f", "alone")
		if len(a.yes) > 0 && (s.report.Translated != 1 || len(s.report.Issues) != 0) {
			t.Errorf("%s: %s", a.cond, s.report.Markdown())
		}
	}
	// What a rule says doesn't depend on what the others compare the same claim with.
	s := checkCallersImport(t, together.String())
	*s.clock = noon
	for i, a := range all {
		ask(s, a, fmt.Sprintf("c%d/d/f", i), "beside the others")
	}
}

// Any text can be a uid or a file's name, and each letter counts.
func TestCheckCallersOddNames(t *testing.T) {
	s := checkCallersImport(t, `match /b/{b}/o {
  match /own/{who}/{f} { allow read, create: if request.auth.uid == who; }
  match /list/{who}/{f} { allow get: if who in request.auth.token.friends; }
  match /deep/{who}/x/{f=**} { allow get: if request.auth.uid == who; }
 }`)
	box, tail := checkCallersID(), checkCallersID()
	odd := []string{"Jo" + tail, "jo" + tail, "JO" + tail, "jo " + tail, "jo%20" + tail, "o'k" + tail, `o"k` + tail, `o\k` + tail,
		"*" + tail, "{who}" + tail, "{who=**}" + tail, "jö" + tail, "request.auth.uid", "null", "true", "5"}
	for _, owner := range odd {
		for _, uid := range odd {
			who := caller.Claims{Sub: uid, Custom: map[string]any{"friends": []string{uid, "nobody"}}}
			get, put := 403, 403
			if uid == owner {
				get, put = 307, 201
			}
			s.want(who, "PUT", box, "own/"+owner+"/a", put)
			if uid != owner {
				s.seed(box, "own/"+owner+"/a")
			}
			s.want(who, "GET", box, "own/"+owner+"/a", get)
			s.seed(box, "list/"+owner+"/a")
			s.want(who, "GET", box, "list/"+owner+"/a", get)
			s.seed(box, "deep/"+owner+"/x/1/2")
			s.want(who, "GET", box, "deep/"+owner+"/x/1/2", get)
		}
	}
}

// Each of several statements about one file has its own condition for its own methods.
func TestCheckCallersStatements(t *testing.T) {
	s := checkCallersImport(t, `match /b/{b}/o {
  match /{owner}/{f} {
   allow get: if request.auth.uid == owner;
   allow get: if request.auth.token.role == 'reader';
   allow create: if request.auth.token.role == 'writer';
   allow delete: if request.auth.uid == owner && request.auth.token.role == 'writer';
  }
  match /{team}/{g} { allow get: if request.auth.token.team == team; }
  match /{rest=**} { allow delete: if request.auth.token.role == 'admin'; allow update: if true; }
 }`)
	box, owner := checkCallersID(), checkCallersID()
	name := owner + "/a"
	for _, tc := range []struct {
		uid, role, team      string
		get, create, removes int
	}{
		{owner, "", "", 307, 403, 403}, {"x" + owner, "", "", 403, 403, 403}, {"x", "reader", "", 307, 403, 403},
		{"x", "writer", "", 403, 201, 403}, {owner, "writer", "", 307, 201, 200}, {"x", "admin", "", 403, 403, 200},
		{"x", "", owner, 307, 403, 403}, {"x", "", "x", 403, 403, 403},
	} {
		who := caller.Claims{Sub: tc.uid, Custom: map[string]any{"role": tc.role, "team": tc.team}}
		s.seed(box, name)
		s.want(who, "GET", box, name, tc.get)
		s.want(who, "PUT", box, name, tc.create)
		s.want(who, "DELETE", box, name, tc.removes)
	}
}

// A path of several parts is no text, wherever it is compared. The answers are Google's.
func TestCheckCallersPaths(t *testing.T) {
	for _, tc := range []struct{ cond, yes, no string }{
		{"p == 'a/b'", "", "a/b a"},
		{"p == 'a'", "", "a/b a"},
		{"p in ['a/b', 'a']", "", "a/b a"},
		{"p in request.auth.token.names", "", "a/b a"},
		{"p == request.auth.token.name", "", "a/b a"},
		{"p != 'a/b' && request.auth.token.name == 'none'", "", "a/b a"},
		{"p == p", "a/b a", ""},
	} {
		s := checkCallersImport(t, "match /b/{b}/o {\n  match /{p=**} { allow get: if "+tc.cond+"; }\n }")
		who := caller.Claims{Sub: "a", Custom: map[string]any{"name": "a/b", "names": []string{"a", "a/b"}}}
		for _, name := range strings.Fields(tc.yes) {
			s.seed("bkt", name)
			s.want(who, "GET", "bkt", name, 307)
		}
		for _, name := range strings.Fields(tc.no) {
			s.seed("bkt", name)
			s.want(who, "GET", "bkt", name, 403)
		}
	}
}

// What a name in a function means follows from where the function stands, not from where it
// is called. The answers are Google's.
func TestCheckCallersScopes(t *testing.T) {
	who := caller.Claims{Sub: "ann"}
	for _, tc := range []struct{ what, body, yes, no string }{
		{"the nearest function counts", `function f() { return false; }
 match /b/{b}/o {
  function f() { return true; }
  match /{x} { allow get: if f(); }
  match /q/{x} { function f() { return false; } allow get: if f(); }
 }`, "GET a", "GET q/a"},
		{"a function calls the one that it can see", `function g() { return f(); }
 function f() { return false; }
 match /b/{b}/o {
  function f() { return true; }
  match /{x} { allow get: if g(); }
 }`, "", "GET a"},
		{"a function doesn't see the names of a match below it", `match /b/{b}/o {
  function g() { return x == 'a'; }
  function h() { return b == 'bkt'; }
  match /{x} { allow get: if g(); allow delete: if !g(); allow create: if h(); }
 }`, "PUT a", "GET a, DELETE a"},
		{"the name of the inner match counts", `match /b/{b}/o {
  match /{x} {
   function g() { return x == 'a'; }
   match /{x} { allow get: if x == 'c'; allow create: if g(); }
  }
 }`, "PUT a/c, GET a/c", "PUT c/a, GET c/a"},
		{"a function of one match isn't there in another", `match /b/{b}/o {
  match /{x} { function g() { return true; } }
  match /q/{x} { allow get: if g(); }
 }`, "", "GET q/a"},
		{"an argument hides a name of the path", `match /b/{b}/o {
  match /{x} {
   function g(x) { let y = x; return y == 'z'; }
   allow get: if g('z');
   allow create: if g(x);
  }
 }`, "GET a, PUT z", "PUT a"},
		{"a let is there in its own function only", `match /b/{b}/o {
  match /{x} { function g() { let y = x; return y == 'a'; } allow get: if g() && y == 'a'; }
  match /q/{x} {
   function h() { return y == 'a'; }
   function g() { let y = x; return h(); }
   allow get: if g();
   allow delete: if !g();
  }
 }`, "", "GET a, GET q/a, DELETE q/a"},
		{"a let can use those before it, not those after it", `match /b/{b}/o {
  match /{x} {
   function g() { let y = x; let z = y; return z == 'a'; }
   allow get: if g();
  }
  match /q/{x} {
   function g() { let y = z; let z = x; return y == 'a'; }
   allow get: if g();
   allow delete: if !g();
  }
 }`, "GET a", "GET b, GET q/a, DELETE q/a"},
		{"what is missing matters where it is used", `match /b/{b}/o {
  function g(p) { let q = request.auth.token.none; return b == 'bkt'; }
  function h(p) { return p == 'x'; }
  match /{x} {
   allow get: if g(request.auth.token.none);
   allow create: if h(request.auth.token.none);
   allow delete: if !h(request.auth.token.none);
  }
 }`, "GET a", "PUT a, DELETE a"},
		{"the number of arguments has to fit", `match /b/{b}/o {
  function g(p, q) { return p == 'x'; }
  function h() { return true; }
  match /{x} { allow get: if g('x'); allow create: if !g('y'); allow delete: if h(1); }
 }`, "", "GET a, PUT a, DELETE a"},
		{"a function that nobody knows says no", `match /b/{b}/o {
  function g() { return unknown(1); }
  match /{x} { allow get: if true; allow create: if g(); allow delete: if !g(); }
 }`, "GET a", "PUT a, DELETE a"},
	} {
		s := checkCallersImport(t, tc.body)
		for i, asks := range []string{tc.yes, tc.no} {
			for ask := range strings.SplitSeq(asks, ", ") {
				method, name, _ := strings.Cut(ask, " ")
				if method == "" {
					continue
				}
				if method != "PUT" {
					s.seed("bkt", name)
				}
				code := 403
				if i == 0 {
					code = map[string]int{"GET": 307, "PUT": 201, "DELETE": 200}[method]
				}
				if got := s.ask(who, method, "bkt", "/"+name).Code; got != code {
					t.Errorf("%s: %s got %d, want %d", tc.what, ask, got, code)
				}
			}
		}
	}
	// Firebase refuses functions that call each other in a circle. The import may too, or
	// say no to the rule, but it has to end, and so has a request.
	defer time.AfterFunc(20*time.Second, func() { panic("functions that call each other in a circle never end") }).Stop()
	for _, body := range []string{
		"function f() { return f(); }\n match /b/{b}/o { match /{x} { allow get: if f(); allow delete: if !f(); } }",
		"function f(a) { return g(a); }\n function g(a) { return f(a) || f(a); }\n match /b/{b}/o { match /{x} { allow get: if f(1); allow delete: if !f(1); } }",
	} {
		s, err := checkCallersTry(t, body)
		if err != nil {
			continue
		}
		s.seed("bkt", "a")
		s.want(who, "GET", "bkt", "a", 403)
		s.want(who, "DELETE", "bkt", "a", 403)
	}
}

// An agent that acts for somebody has that person's uid, none of their claims and none of
// its own, and is no visitor. A workload may do everything.
func TestCheckCallersAgents(t *testing.T) {
	s := checkCallersImport(t, `match /b/{b}/o {
  match /own/{who}/{f} { allow get: if request.auth.uid == who; }
  match /not/{who}/{f} { allow get: if request.auth.uid != who; }
  match /open/{f} { allow get: if request.auth == null; }
  match /member/{f} { allow get: if request.auth != null; }
  match /team/{f} { allow get: if request.auth.token.team == 'x'; }
  match /unteam/{f} { allow get: if request.auth.token.team != 'y'; }
 }`)
	uid, bot := checkCallersID(), checkCallersID()
	agent := caller.Claims{Sub: bot, Kind: "agent", ActOnBehalf: uid, Custom: map[string]any{"team": "x"}}
	for name, code := range map[string]int{
		"own/" + uid + "/a": 307, "own/" + bot + "/a": 403, "own/other/a": 403,
		"not/" + uid + "/a": 403, "not/" + bot + "/a": 307,
		"open/a": 403, "member/a": 307, "team/a": 403, "unteam/a": 403,
	} {
		s.seed("bkt", name)
		s.want(agent, "GET", "bkt", name, code)
		s.want(caller.Claims{Sub: "job", Kind: "workload"}, "GET", "bkt", name, 307)
	}
}
