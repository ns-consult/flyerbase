package storage

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	imported "github.com/ns-consult/flyerbase/internal/rules/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// carry copies a file inside its bucket, or moves it.
func (s *lookUpStorageSite) carry(who caller.Claims, from, to string, move bool, want int) {
	s.t.Helper()
	q := url.Values{"copyFrom": {from}}
	if move {
		q.Set("move", "true")
	}
	if got := s.ask(who, "POST", s.bucket, "/"+to+"?"+q.Encode()); got.Code != want {
		s.t.Errorf("%s to %s (move: %t) as %q got %d %s, want %d", from, to, move, who.Sub, got.Code, got.Body, want)
	}
}

// Copying reads the one file and creates the other, and moving deletes the
// first one too. Each of the three asks the document of its own order.
func TestLookUpStorageCopies(t *testing.T) {
	coll, field := "shelf"+checkCallersID(), "f"+checkCallersID()
	doc := "firestore.get(/databases/(default)/documents/" + coll + "/$(id)).data."
	s := lookUpStorage(t, `match /box/{id}/{file} {
 allow get: if `+doc+field+` == request.auth.uid;
 allow create: if `+doc+`open == true;
 allow delete: if `+doc+`state == 'draft';
 }`)
	if s.report.Translated != 3 {
		t.Fatal(s.report.Markdown())
	}
	a, b := checkCallersID(), checkCallersID()
	jo, kim := caller.Claims{Sub: checkCallersID()}, caller.Claims{Sub: checkCallersID()}
	from := "box/" + a + "/plan"
	s.seed(s.bucket, from)

	s.carry(jo, from, "box/"+b+"/one", false, 403) // neither document is there
	s.commit(coll+"/"+a, map[string]any{field: jo.Sub, "state": "sent", "open": false})
	s.carry(jo, from, "box/"+b+"/one", false, 403) // the target's isn't
	s.commit(coll+"/"+b, map[string]any{"open": true})
	s.carry(jo, from, "box/"+b+"/one", false, 201)
	s.carry(jo, from, "box/"+a+"/one", false, 403)
	s.carry(kim, from, "box/"+b+"/two", false, 403)

	s.carry(jo, from, "box/"+b+"/three", true, 403) // it is sent
	s.commit(coll+"/"+a, map[string]any{field: kim.Sub, "state": "draft"})
	s.carry(jo, from, "box/"+b+"/three", true, 403) // it is another's now
	s.carry(kim, from, "box/"+b+"/three", true, 201)
	s.want(kim, "GET", s.bucket, from, 404)

	s.seed(s.bucket, from)
	s.commit(coll+"/"+b, map[string]any{"open": false})
	s.carry(kim, from, "box/"+b+"/four", false, 403)
	s.nc.Close()
	s.carry(kim, from, "box/"+b+"/four", false, 503)
	s.carry(kim, from, "box/"+b+"/four", true, 503)
}

// The names of collections and fields are the app's own. A value can lie
// inside of maps, and is compared as what it is.
func TestLookUpStorageAnyDocument(t *testing.T) {
	for _, coll := range []string{"c" + checkCallersID(), "Team-" + checkCallersID(), "my_" + checkCallersID()} {
		sub, outer, inner := "s"+checkCallersID(), "o"+checkCallersID(), "i"+checkCallersID()
		doc := "firestore.get(/databases/(default)/documents/" + coll + "/$(id)).data"
		deep := "firestore.get(/databases/(default)/documents/" + coll + "/$(id)/" + sub + "/fixed/last/$(file)).data"
		s := lookUpStorage(t, `
 match /role/{id}/{file} { allow get: if `+doc+`.`+outer+`.`+inner+` == 'editor'; }
 match /more/{id}/{file} { allow get: if `+doc+`.a.b.c == request.auth.uid; }
 match /number/{id}/{file} { allow get: if `+doc+`.n > 3; }
 match /yes/{id}/{file} { allow get: if `+doc+`.yes; }
 match /not/{id}/{file} { allow get: if !`+doc+`.yes; }
 match /deep/{id}/{file} { allow get: if `+deep+`.ok == true; }
 match /both/{id}/{file} { allow get: if `+doc+`.pal == request.auth.uid && `+deep+`.ok == true; }
 match /self/{id}/{file} { allow get: if !firestore.exists(/databases/(default)/documents/`+coll+`/$(request.auth.uid)); }`)
		if s.report.Translated != 8 {
			t.Fatal(s.report.Markdown())
		}
		id, file := checkCallersID(), checkCallersID()
		user := caller.Claims{Sub: checkCallersID()}
		all := []string{"role", "more", "number", "yes", "not", "deep", "both", "self"}
		for _, dir := range all {
			s.seed(s.bucket, dir+"/"+id+"/"+file)
		}
		check := func(step string, allowed ...string) {
			t.Helper()
			may := map[string]bool{"self": true}
			for _, dir := range allowed {
				may[dir] = true
			}
			for _, dir := range all {
				want := 403
				if may[dir] {
					want = 307
				}
				if got := s.ask(user, "GET", s.bucket, "/"+dir+"/"+id+"/"+file); got.Code != want {
					t.Errorf("%s: %s with %s: %d %s, want %d", coll, dir, step, got.Code, got.Body, want)
				}
			}
			// Without a caller there is no uid to look up, or to be equal to.
			for _, dir := range []string{"more", "both", "self"} {
				s.want(caller.Claims{}, "GET", s.bucket, dir+"/"+id+"/"+file, 403)
			}
		}
		check("no document")
		s.commit(coll+"/"+id, map[string]any{outer: map[string]any{inner: "editor"}, "n": 4, "yes": true, "pal": user.Sub})
		check("the first fields", "role", "number", "yes")
		s.commit(coll+"/"+id, map[string]any{
			outer: map[string]any{inner: "reader"}, inner: "editor", "n": 2.5, "yes": false, "pal": user.Sub,
			"a": map[string]any{"b": map[string]any{"c": user.Sub}},
		})
		check("other values", "more", "not")
		s.commit(coll+"/"+id+"/"+sub+"/fixed/last/"+file, map[string]any{"ok": true})
		check("the nested document", "more", "not", "deep", "both")
		s.commit(coll+"/"+id, map[string]any{outer: "editor", "n": "4", "yes": "true", "pal": []any{user.Sub}, "a": map[string]any{"b": user.Sub}})
		check("fields of other kinds", "deep")
		s.commit(coll+"/"+id, map[string]any{outer: map[string]any{"other": "editor"}, "n": nil, "yes": nil, "a": []any{}})
		check("null and other keys", "deep")
		s.commit(coll+"/"+id, nil)
		check("the document gone", "deep")
	}
}

// What a file's document says counts anew for each page of a listing, also
// where a field goes away or becomes another kind.
func TestLookUpStorageListingChanges(t *testing.T) {
	coll := "l" + checkCallersID()
	s := lookUpStorage(t, `match /shop/{item} {
 allow list: if firestore.get(/databases/(default)/documents/`+coll+`/$(item)).data.info.owner != request.auth.uid;
 }
 match /open/{item} { allow list: if request.auth != null; }`)
	user := caller.Claims{Sub: checkCallersID()}
	names := []string{"a" + checkCallersID(), "b" + checkCallersID(), "c" + checkCallersID()}
	for _, name := range names {
		s.seed(s.bucket, "shop/"+name)
		s.seed(s.bucket, "open/"+name)
		s.commit(coll+"/"+name, map[string]any{"info": map[string]any{"owner": "somebody"}})
	}
	check := func(step string, want ...string) {
		t.Helper()
		got := s.ask(user, "GET", s.bucket, "?folder=shop")
		if got.Code != 200 {
			t.Fatalf("%s: %d %s", step, got.Code, got.Body)
		}
		listed := map[string]bool{}
		for _, name := range want {
			listed[name] = true
		}
		for _, name := range names {
			if has := bytes.Contains(got.Body.Bytes(), []byte("shop/"+name)); has != listed[name] {
				t.Errorf("%s: %s is listed: %t, want %t", step, name, has, listed[name])
			}
		}
	}
	check("somebody's", names...)
	s.commit(coll+"/"+names[0], map[string]any{"info": map[string]any{"owner": user.Sub}})
	s.commit(coll+"/"+names[1], map[string]any{"info": map[string]any{"name": "x"}})
	check("one's own, and one without the field", names[2])
	s.commit(coll+"/"+names[1], map[string]any{"info": map[string]any{"owner": "somebody"}})
	s.commit(coll+"/"+names[2], map[string]any{"info": "somebody"})
	check("the field is back, and one of another kind", names[1])

	sent := s.nc.Stats().OutMsgs
	if got := s.ask(user, "GET", s.bucket, "?folder=open"); got.Code != 200 || !bytes.Contains(got.Body.Bytes(), []byte(names[2])) {
		t.Errorf("the other folder: %d %s", got.Code, got.Body)
	}
	if s.nc.Stats().OutMsgs != sent {
		t.Error("a listing whose rules look nothing up read documents")
	}
}

// A path that isn't translated is reported for get() too, and the reason
// isn't the name of the collection.
func TestLookUpStorageRejectedGets(t *testing.T) {
	coll := "r" + checkCallersID()
	s := lookUpStorage(t, `match /good/{id} { allow get: if firestore.get(/databases/(default)/documents/`+coll+`/$(id)).data.v != 'x'; }
 match /base/{id} { allow get: if firestore.get(/databases/other/documents/`+coll+`/$(id)).data.v != 'x'; }
 match /claim/{id} { allow get: if firestore.get(/databases/(default)/documents/`+coll+`/$(request.auth.token.team)).data.v != 'x'; }
 match /collection/{id} { allow get: if !firestore.exists(/databases/(default)/documents/`+coll+`); }
 match /half/{id} { allow get: if !firestore.exists(/databases/(default)/documents/`+coll+`/$(id)/sub); }
 match /outside/{id} { allow get: if !firestore.exists(/databases/(default)/files/`+coll+`/$(id)); }
 match /or/{id} { allow get: if request.auth != null || firestore.exists(/databases/other/documents/`+coll+`/$(id)); }`)
	if s.report.Translated != 1 || s.report.Dropped != 6 {
		t.Fatal(s.report.Markdown())
	}
	id := checkCallersID()
	user := caller.Claims{Sub: checkCallersID(), Custom: map[string]any{"team": id}}
	s.commit(coll+"/"+id, map[string]any{"v": "y"})
	for dir, want := range map[string]int{"good": 307, "base": 403, "claim": 403, "collection": 403, "half": 403, "outside": 403, "or": 403} {
		s.seed(s.bucket, dir+"/"+id)
		s.want(user, "GET", s.bucket, dir+"/"+id, want)
	}
}

// The rules service itself, started as the guide says, reads the documents.
func TestLookUpStorageRulesService(t *testing.T) {
	coll := "p" + checkCallersID()
	f, err := firestore.Parse(`rules_version = '2';
service firebase.storage { match /b/{bucket}/o {
 match /paper/{id} { allow get: if firestore.get(/databases/(default)/documents/` + coll + `/$(id)).data.meta.owner == request.auth.uid; }
 match /free/{id} { allow get: if !firestore.exists(/databases/(default)/documents/` + coll + `/$(id)); }
 match /public/{id} { allow get; }
} }`)
	if err != nil {
		t.Fatal(err)
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	result, err := imported.TranslateFile(f, opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "files")
	if err := result.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	matcher, err := imported.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "flyerbase-rules")
	if out, err := exec.Command("go", "build", "-o", program, "../../cmd/flyerbase-rules").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("commit log did not start")
	}
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	log := &commitlog.Log{JS: js, Scope: subject.Scope{Project: "demo", Env: "dev", Database: "default"}}
	if err := log.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}

	addr := testenv.FreeAddr(t)
	cmd := exec.Command(program, "-addr", addr, "-rules", dir, "-imported", "-nats", ns.ClientURL(), "-project", "demo", "-env", "dev")
	said, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = said, said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	var why error
	go func() {
		defer close(ended)
		why = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-ended
		_ = said.Close()
	})
	for deadline := time.Now().Add(time.Minute); ; {
		c := http.Client{Timeout: time.Second}
		if res, err := c.Get("http://" + addr + "/"); err == nil {
			_ = res.Body.Close()
			break
		}
		select {
		case <-ended:
			out, _ := os.ReadFile(said.Name())
			t.Fatalf("the rules service ended: %v\n%s", why, out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the rules service doesn't answer")
		}
		time.Sleep(20 * time.Millisecond)
	}

	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	api := &API{Project: "demo", Env: "dev", Source: "urn:test:files", Blobs: store, JS: checkCallersLog{}, Rules: &rules.Client{BaseURL: "http://" + addr}, Firebase: matcher, Auth: caller.Authenticator{TrustPayloadHeader: true}}
	s := &lookUpStorageSite{checkCallersSite: checkCallersSite{t: t, handler: api.Handler(), store: store, report: result.Report, api: api}, nc: nc, log: log, bucket: checkCallersID()}

	id := checkCallersID()
	jo, kim := caller.Claims{Sub: checkCallersID()}, caller.Claims{Sub: checkCallersID()}
	for _, name := range []string{"paper", "free", "public"} {
		s.seed(s.bucket, name+"/"+id)
	}
	s.want(jo, "GET", s.bucket, "public/"+id, 307)
	s.want(jo, "GET", s.bucket, "paper/"+id, 403)
	s.want(jo, "GET", s.bucket, "free/"+id, 307)
	s.commit(coll+"/"+id, map[string]any{"meta": map[string]any{"owner": jo.Sub}})
	s.want(jo, "GET", s.bucket, "paper/"+id, 307)
	s.want(kim, "GET", s.bucket, "paper/"+id, 403)
	s.want(jo, "GET", s.bucket, "free/"+id, 403)
	s.commit(coll+"/"+id, map[string]any{"meta": map[string]any{"owner": kim.Sub}})
	s.want(jo, "GET", s.bucket, "paper/"+id, 403)
	s.want(kim, "GET", s.bucket, "paper/"+id, 307)
}
