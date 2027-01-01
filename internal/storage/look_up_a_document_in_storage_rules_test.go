package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	imported "github.com/ns-consult/flyerbase/internal/rules/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

type lookUpStorageSite struct {
	checkCallersSite
	nc        *nats.Conn
	log       *commitlog.Log
	bucket    string
	decisions atomic.Int64
}

func (s *lookUpStorageSite) Record(context.Context, rules.Request, rules.Decision) {
	s.decisions.Add(1)
}

// Use the actual committed stream with no projection. The HTTP transport
// keeps the Storage and rules services on opposite sides of the JSON API.
func lookUpStorage(t *testing.T, body string) *lookUpStorageSite {
	t.Helper()
	f, err := firestore.Parse("rules_version = '2';\nservice firebase.storage {\n match /b/{bucket}/o {\n" + body + "\n }\n}")
	if err != nil {
		t.Fatal(err)
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	result, err := imported.TranslateFile(f, opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := result.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	matcher, err := imported.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := server.NewServer(&server.Options{DontListen: true, NoSigs: true, NoLog: true, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("commit log did not start")
	}
	nc, err := nats.Connect(nats.DefaultURL, nats.InProcessServer(ns))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	log := &commitlog.Log{JS: js, Scope: scope}
	if err := log.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	loader := &ruledata.Imported{From: ruledata.Loader{Log: log}}
	if err := loader.Add(dir); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	site := &lookUpStorageSite{nc: nc, log: log, bucket: checkCallersID()}
	engine := rules.New(rs)
	engine.Loader = loader
	engine.Sink = site
	client := &rules.Client{BaseURL: "https://rules.invalid", HTTP: &http.Client{Transport: checkCallersWire{Handler: rules.Handler(engine)}}}
	api := &API{Project: scope.Project, Env: scope.Env, Source: "urn:test:files", Blobs: store, JS: checkCallersLog{}, Rules: client, Firebase: matcher, Auth: caller.Authenticator{TrustPayloadHeader: true}}
	site.checkCallersSite = checkCallersSite{t: t, handler: api.Handler(), store: store, report: result.Report, api: api}
	return site
}

func (s *lookUpStorageSite) commit(path string, data map[string]any) {
	s.t.Helper()
	kind := event.DocumentUpdated
	if data == nil {
		kind = event.DocumentDeleted
	}
	ev, err := event.New(kind, "documents/"+path, event.Origin{Source: "urn:test:orders", AuthType: event.AuthSystem}, event.DocumentData{New: data})
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.log.Append(s.t.Context(), path, commitlog.Any, ev); err != nil {
		s.t.Fatal(err)
	}
}

func TestLookUpStorageOrders(t *testing.T) {
	s := lookUpStorage(t, `match /orders/{orderId}/{file} {
 allow read: if request.auth.token.team in firestore.get(/databases/(default)/documents/orders/$(orderId)).data.teams;
 allow delete: if firestore.get(/databases/(default)/documents/orders/$(orderId)).data.status == 'draft';
 }`)
	id, team, other := checkCallersID(), checkCallersID(), checkCallersID()
	name := "orders/" + id + "/bill.pdf"
	s.seed(s.bucket, name)
	a := caller.Claims{Sub: checkCallersID(), Custom: map[string]any{"team": team}}
	b := caller.Claims{Sub: checkCallersID(), Custom: map[string]any{"team": other}}
	s.commit("orders/"+id, map[string]any{"teams": []any{"red", team}, "status": "draft"})
	first := s.ask(a, "GET", s.bucket, "/"+name)
	fmt.Printf("Open the invoice as a member of the team: HTTP %d\n", first.Code)
	if first.Code != 307 {
		t.Fatalf("member: %s, import: %s", first.Body, s.report.Markdown())
	}
	s.want(b, "GET", s.bucket, name, 403)
	s.want(caller.Claims{}, "GET", s.bucket, name, 403)
	s.commit("orders/"+id, map[string]any{"teams": []any{other}, "status": "sent"})
	old := s.ask(a, "GET", s.bucket, "/"+name)
	current := s.ask(b, "GET", s.bucket, "/"+name)
	del := s.ask(b, "DELETE", s.bucket, "/"+name)
	fmt.Printf("Order transferred and sent. Former team: %d, new team: %d, delete: %d\n", old.Code, current.Code, del.Code)
	if old.Code != 403 || current.Code != 307 || del.Code != 403 {
		t.Fatal("the latest order did not control both operations")
	}
	s.commit("orders/"+id, map[string]any{"status": "draft", "teams": []any{team}})
	s.want(a, "DELETE", s.bucket, name, 200)
	// The other order is not covered by the first order's grant.
	second := checkCallersID()
	another := "orders/" + second + "/bill.pdf"
	s.seed(s.bucket, another)
	s.commit("orders/"+second, map[string]any{"status": "closed", "teams": []any{other}})
	s.want(a, "GET", s.bucket, another, 403)
	s.want(b, "GET", s.bucket, another, 307)
	s.want(b, "DELETE", s.bucket, another, 403)
}

func TestLookUpStorageFunctions(t *testing.T) {
	s := lookUpStorage(t, `
 function member(group, person) {
   let uid = person;
   let entry = firestore.get(/databases/(default)/documents/groups/$(group)/members/$(uid));
   return entry.data.active == true;
 }
 match /groups/{g}/{file} {
   allow get: if member(g, request.auth.uid) && firestore.exists(/databases/(default)/documents/ready/global);
   allow create: if firestore.exists(/databases/(default)/documents/users/$(request.auth.uid));
 }`)
	if s.report.Translated != 2 {
		t.Fatal(s.report.Markdown())
	}
	g := checkCallersID()
	user := caller.Claims{Sub: checkCallersID()}
	name := "groups/" + g + "/report"
	s.seed(s.bucket, name)
	path := "groups/" + g + "/members/" + user.Sub
	s.commit(path, map[string]any{"active": true})
	s.want(user, "GET", s.bucket, name, 403)
	s.commit("ready/global", map[string]any{"v": true})
	s.want(user, "GET", s.bucket, name, 307)
	s.want(caller.Claims{Sub: checkCallersID()}, "GET", s.bucket, name, 403)
	s.commit(path, map[string]any{"active": false})
	s.want(user, "GET", s.bucket, name, 403)
	s.want(user, "PUT", s.bucket, name+"2", 403)
	s.commit("users/"+user.Sub, map[string]any{"role": "writer"})
	s.want(user, "PUT", s.bucket, name+"2", 201)
	s.commit("users/"+user.Sub, nil)
	s.want(user, "PUT", s.bucket, name+"3", 403)
}

func TestLookUpStorageAbsent(t *testing.T) {
	s := lookUpStorage(t, `
 match /check/{id} { allow get: if firestore.get(/databases/(default)/documents/acl/$(id)).data.mode != 'private'; }
 match /reverse/{id} { allow get: if 'private' != firestore.get(/databases/(default)/documents/acl/$(id)).data.mode; }
 match /unless/{id} { allow get: if !firestore.exists(/databases/(default)/documents/acl/$(id)); }
 match /either/{id} { allow get: if firestore.get(/databases/(default)/documents/acl/$(id)).data.mode == 'private' || request.auth != null; }`)
	if s.report.Translated != 4 {
		t.Fatal(s.report.Markdown())
	}
	id := checkCallersID()
	user := caller.Claims{Sub: checkCallersID()}
	for _, prefix := range []string{"check/", "reverse/", "unless/", "either/"} {
		s.seed(s.bucket, prefix+id)
	}
	for _, tc := range []struct {
		data                map[string]any
		want, unless, guest int
	}{
		{nil, 403, 307, 403}, {map[string]any{"other": true}, 403, 403, 403},
		{map[string]any{"mode": true}, 403, 403, 403}, {map[string]any{"mode": 23}, 403, 403, 403},
		{map[string]any{"mode": []any{"open"}}, 403, 403, 403}, {map[string]any{"mode": "private"}, 403, 403, 307},
		{map[string]any{"mode": "open"}, 307, 403, 403}, {nil, 403, 307, 403},
	} {
		s.commit("acl/"+id, tc.data)
		s.want(user, "GET", s.bucket, "check/"+id, tc.want)
		s.want(user, "GET", s.bucket, "reverse/"+id, tc.want)
		s.want(user, "GET", s.bucket, "unless/"+id, tc.unless)
		s.want(user, "GET", s.bucket, "either/"+id, 307)
		s.want(caller.Claims{}, "GET", s.bucket, "either/"+id, tc.guest)
	}
}

func TestLookUpStorageListing(t *testing.T) {
	s := lookUpStorage(t, `match /catalog/{item} {
 allow list: if firestore.get(/databases/(default)/documents/entries/$(item)).data.owner == request.auth.uid;
 }`)
	uid := checkCallersID()
	user := caller.Claims{Sub: uid}
	var names []string
	for i := range 7 {
		id := fmt.Sprintf("item-%d-%s", i, checkCallersID())
		names = append(names, id)
		s.seed(s.bucket, "catalog/"+id)
		if i != 3 {
			s.commit("entries/"+id, map[string]any{"owner": []string{uid, "other"}[i%2]})
		}
	}
	check := func(ix ...int) {
		t.Helper()
		var got, want []string
		for _, i := range ix {
			want = append(want, "catalog/"+names[i])
		}
		next := ""
		for range len(names) + 1 {
			r := s.ask(user, "GET", s.bucket, "?folder=catalog&pageSize=2&pageToken="+next)
			var page Listing
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &page) != nil || len(page.Folders) != 0 {
				t.Fatalf("listing: %d %s", r.Code, r.Body)
			}
			for _, f := range page.Files {
				got = append(got, f.Name)
			}
			next = page.NextPageToken
			if next == "" {
				break
			}
		}
		if next != "" || !slices.Equal(got, want) {
			t.Fatalf("listed %q, want %q", got, want)
		}
	}
	check(0, 2, 4, 6)
	s.commit("entries/"+names[2], nil)
	s.commit("entries/"+names[3], map[string]any{"owner": uid})
	check(0, 3, 4, 6)
	s.want(user, "GET", s.bucket, "catalog/"+names[0], 403)
}

func TestLookUpStorageLogFailure(t *testing.T) {
	s := lookUpStorage(t, `
 match /files/{id} {
 allow read: if firestore.exists(/databases/(default)/documents/grants/$(id));
 allow delete: if request.auth != null;
 }
 match /public/{id} {allow get: if request.auth != null;}
 match /private/{id} { allow get: if firestore.get(/databases/(default)/documents/grants/$(id)).data.read == true; }
 match /free/{id} { allow get: if !firestore.exists(/databases/(default)/documents/blocked/$(id)); }`)
	id := checkCallersID()
	u := caller.Claims{Sub: checkCallersID()}
	name := "files/" + id
	s.seed(s.bucket, name)
	s.seed(s.bucket, "public/"+id)
	s.seed(s.bucket, "private/"+id)
	s.seed(s.bucket, "free/"+id)
	s.commit("grants/"+id, map[string]any{"read": true})
	s.want(u, "GET", s.bucket, name, 307)
	s.want(u, "GET", s.bucket, "private/"+id, 307)
	s.want(u, "GET", s.bucket, "free/"+id, 307)
	sent := s.nc.Stats().OutMsgs
	s.want(u, "GET", s.bucket, "public/"+id, 307)
	s.want(caller.Claims{}, "DELETE", s.bucket, name, 403)
	if s.nc.Stats().OutMsgs != sent {
		t.Fatal("unrelated actions read documents")
	}
	s.nc.Close()
	before := s.decisions.Load()
	s.want(u, "GET", s.bucket, name, 503)
	s.want(u, "GET", s.bucket, "private/"+id, 503)
	s.want(u, "GET", s.bucket, "free/"+id, 503)
	if got := s.ask(u, "GET", s.bucket, "?folder=files"); got.Code != 503 {
		t.Errorf("list during outage: %d %s", got.Code, got.Body)
	}
	if s.decisions.Load() != before {
		t.Error("an unavailable lookup recorded a decision")
	}
	s.want(u, "GET", s.bucket, "public/"+id, 307)
	s.want(u, "DELETE", s.bucket, name, 200)
}

func TestLookUpStorageRejectedPaths(t *testing.T) {
	body := strings.Repeat("// pad\n", int(fbSDKUploadRandBytes(1)[0]%8)) + `
 match /good/{id} { allow get: if firestore.exists(/databases/(default)/documents/access/$(id)); }
 match /other/{id} { allow get: if !firestore.exists(/databases/second/documents/access/$(id)); }
 match /claim/{id} { allow get: if !firestore.exists(/databases/(default)/documents/access/$(request.auth.token.team)); }
 match /expr/{id} { allow get: if !firestore.exists(/databases/(default)/documents/access/$(id + 'x')); }`
	s := lookUpStorage(t, body)
	if s.report.Translated != 1 || s.report.Dropped != 3 {
		t.Fatal(s.report.Markdown())
	}
	lines := map[int]bool{}
	for _, issue := range s.report.Issues {
		if issue.Msg != "" {
			lines[issue.Line] = true
		}
	}
	id := checkCallersID()
	user := caller.Claims{Sub: checkCallersID(), Custom: map[string]any{"team": id}}
	for _, folder := range []string{"other", "claim", "expr"} {
		line := 4 + strings.Count(strings.Split(body, "match /"+folder)[0], "\n")
		if !lines[line] {
			t.Errorf("missing issue on line %d: %s", line, s.report.Markdown())
		}
		s.seed(s.bucket, folder+"/"+id)
		s.want(user, "GET", s.bucket, folder+"/"+id, 403)
	}
	s.commit("access/"+id, map[string]any{"ok": true})
	s.seed(s.bucket, "good/"+id)
	s.want(user, "GET", s.bucket, "good/"+id, 307)
}

func TestLookUpStorageGuide(t *testing.T) {
	b, err := os.ReadFile("../../docs/rules-storage.md")
	if err != nil {
		t.Fatal(err)
	}
	guide := strings.ToLower(string(b))
	for _, term := range []string{"firestore.get(", "firestore.exists(", "-project", "-env", "-nats"} {
		if !strings.Contains(guide, term) {
			t.Errorf("missing %s in Storage rules guide", term)
		}
	}
	if !strings.Contains(guide, "commit") && !strings.Contains(guide, "latest") && !strings.Contains(guide, "up to date") {
		t.Error("explain which committed version of the document the rules see")
	}
}
