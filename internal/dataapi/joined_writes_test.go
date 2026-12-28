package dataapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/share"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// joinedWorld is a Data API that has a log and nothing else: no projection, and no other store.
type joinedWorld struct {
	t   *testing.T
	api *API
	url string
	js  jetstream.JetStream // straight to the server
	// Whatever the API asks of the log goes through ask, with a number. An error is the answer then.
	asked atomic.Int64
	fails atomic.Int64 // the first request that fails, or 0
	word  string       // is in every document
}

const joinedRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /{doc=**} { allow read, write: if true; }
  }
}`

func newJoinedWorld(t *testing.T, shards int) *joinedWorld {
	t.Helper()
	nc, direct := testenv.NATS(t)
	w := &joinedWorld{t: t, js: direct, word: fmt.Sprintf("secret-%x", rand.Uint64())}
	// The log's requests take a way of their own, where they are counted and can be refused.
	prefix := fmt.Sprintf("JOINED%x.API", rand.Uint32())
	sub, err := nc.Subscribe(prefix+".>", func(m *nats.Msg) {
		n := w.asked.Add(1)
		if at := w.fails.Load(); at > 0 && n >= at {
			_ = m.Respond([]byte(`{"error":{"code":503,"err_code":10008,"description":"joined: the store is away"}}`))
			return
		}
		out := nats.NewMsg("$JS.API" + strings.TrimPrefix(m.Subject, prefix))
		out.Reply, out.Header, out.Data = m.Reply, m.Header, m.Data
		_ = nc.PublishMsg(out)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	js, err := jetstream.NewWithAPIPrefix(nc, prefix)
	if err != nil {
		t.Fatal(err)
	}
	w.api = &API{Source: "//test/joined", TrustPayloadHeader: true}
	if shards > 1 {
		s, err := commitlog.NewSharded(js, scope, shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Ensure(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		w.api.Shards = s
	} else {
		l := &commitlog.Log{JS: js, Scope: scope}
		if err := l.Ensure(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		w.api.Log = l
	}
	res, err := firestore.Translate(joinedRules, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if w.api.Firestore, err = firestore.LoadManifest(dir); err != nil {
		t.Fatal(err)
	}
	w.api.Rules = rules.New(rs)
	srv := httptest.NewServer(w.api.Handler())
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w
}

var joinedServer = &Claims{Sub: "bridge", Kind: "workload"}

func (w *joinedWorld) send(who *Claims, method, path string, body any) (int, string) {
	w.t.Helper()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			w.t.Fatal(err)
		}
		in = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(w.t.Context(), method, w.url+path, in)
	if err != nil {
		w.t.Fatal(err)
	}
	if who != nil {
		b, _ := json.Marshal(who)
		req.Header.Set(PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.StatusCode, string(out)
}

// joinedWrite is one event of a commit, and joinedCommit all of them, as the log got them.
type joinedWrite struct {
	path    string
	version uint64
	id      string
	kind    string
}

type joinedCommit struct {
	id     string
	writes []joinedWrite
}

func (w *joinedWorld) data() map[string]any {
	return map[string]any{w.word: w.word, "n": rand.Int64N(1 << 40)}
}

// commit sends a batch, or a transaction if it has reads, and says what it wrote. Those that change nothing are given as same.
func (w *joinedWorld) commit(reads []ReadVersion, writes []BatchWrite, kinds []string, same ...int) joinedCommit {
	w.t.Helper()
	path, body := "/v1/batch", map[string]any{"writes": writes}
	if reads != nil {
		path, body["reads"] = "/v1/transactions/commit", reads
	}
	status, said := w.send(joinedServer, http.MethodPost, path, body)
	var r CommitResult
	if err := json.Unmarshal([]byte(said), &r); err != nil || status != http.StatusOK || r.TransactionID == "" || len(r.Writes) != len(writes) {
		w.t.Fatalf("a batch of %d writes: %d %.500s", len(writes), status, said)
	}
	c := joinedCommit{id: r.TransactionID}
	for i, one := range r.Writes {
		if !slices.Contains(same, i) {
			c.writes = append(c.writes, joinedWrite{one.Path, one.Version, one.EventID, kinds[i]})
		}
	}
	return c
}

// solo writes one document, or deletes it if there is no data, as a request for it alone does.
func (w *joinedWorld) solo(path string, data map[string]any, kind string) joinedCommit {
	w.t.Helper()
	method, body := http.MethodPut, any(data)
	if data == nil {
		method, body = http.MethodDelete, nil
	}
	segs := strings.Split(path, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	status, said := w.send(joinedServer, method, "/v1/documents/"+strings.Join(segs, "/"), body)
	var got struct {
		Version uint64
		EventID string
	}
	if err := json.Unmarshal([]byte(said), &got); err != nil || status/100 != 2 || got.Version == 0 || got.EventID == "" {
		w.t.Fatalf("%s of %q: %d %s", method, path, status, said)
	}
	return joinedCommit{writes: []joinedWrite{{path, got.Version, got.EventID, kind}}}
}

func joinedAsk(path string, version uint64) string {
	return "/v1/transactions?" + url.Values{"path": {path}, "version": {strconv.FormatUint(version, 10)}}.Encode()
}

// is asks what was written together with one write of a commit. gone are those that the log no longer has.
func (w *joinedWorld) is(about string, c joinedCommit, by joinedWrite, gone ...int) {
	w.t.Helper()
	status, said := w.send(joinedServer, http.MethodGet, joinedAsk(by.path, by.version), nil)
	writes := []any{}
	for i, one := range c.writes {
		if !slices.Contains(gone, i) {
			writes = append(writes, map[string]any{"path": one.path, "version": json.Number(strconv.FormatUint(one.version, 10)), "eventId": one.id, "type": one.kind})
		}
	}
	want := map[string]any{"transactionId": c.id, "size": json.Number(strconv.Itoa(len(c.writes))), "complete": len(gone) == 0, "writes": writes}
	got := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(said))
	dec.UseNumber()
	err := dec.Decode(&got)
	// The commit's own, which may be there too, and are right then.
	at, _ := got["time"].(string)
	when, bad := time.Parse(time.RFC3339Nano, at)
	for more, fine := range map[string]bool{"time": bad == nil && time.Since(when).Abs() < 10*time.Minute, "authtype": got["authtype"] == "workload", "authid": got["authid"] == joinedServer.Sub} {
		if v, there := got[more]; there && !fine {
			w.t.Errorf("%s: the commit's %s is %v, and the server %s wrote it just now", about, more, v, joinedServer.Sub)
		}
		delete(got, more)
	}
	if err != nil || status != http.StatusOK || !reflect.DeepEqual(got, want) {
		b, _ := json.Marshal(want)
		w.t.Errorf("%s: what was written with version %d of %q is %d %.1200s\nwant 200 %.1200s", about, by.version, by.path, status, said, b)
	}
	if strings.Contains(said, w.word) {
		w.t.Errorf("%s: the answer has something of a document in it: %.600s", about, said)
	}
}

// refuses checks for a status, with an error in JSON that has nothing of a write in it.
func (w *joinedWorld) refuses(about string, who *Claims, address string, want int) {
	w.t.Helper()
	status, said := w.send(who, http.MethodGet, address, nil)
	var got map[string]any
	_ = json.Unmarshal([]byte(said), &got)
	if why, _ := got["error"].(string); status != want || why == "" || got["writes"] != nil || got["transactionId"] != nil {
		w.t.Errorf("%s: %s is %d %.500s, want %d with an error", about, address, status, said, want)
	}
}

// lose takes one write out of the log, as an erasure does.
func (w *joinedWorld) lose(one joinedWrite) {
	w.t.Helper()
	stream, seq := scope.Stream(), one.version
	if w.api.Shards != nil {
		l, err := w.api.Shards.Log(one.path)
		if err != nil {
			w.t.Fatal(err)
		}
		stream, seq = l.Shard.Stream(), commitlog.DecodeVersion(one.version, w.api.Shards.N()).Seq
	}
	s, err := w.js.Stream(context.Background(), stream)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := s.SecureDeleteMsg(context.Background(), seq); err != nil {
		w.t.Fatal(err)
	}
}

// joinedPaths are documents, some of which are easily taken for others.
func joinedPaths() []string {
	x := fmt.Sprintf("x%x", rand.Uint32())
	return []string{"items/" + x, "items/" + x + "/lines/" + x, "lines/" + x, "items/" + x + ".y", "items/" + x + " ü/lines/%2F *>", "Items/" + x, "items/documents", "documents/items", "items/" + x + "&version=1", "a+b/c?d#e",
		"items/" + x + "1", "users/" + x + "@example.com", "items/" + strings.Repeat("long", 60)}
}

// Whichever of its events somebody asks with, the answer is the whole commit, and nothing of the ones around it.
func TestJoinedCommits(t *testing.T) {
	w := newJoinedWorld(t, 1)
	paths := joinedPaths()
	there := map[string]map[string]any{}
	version := map[string]uint64{}
	var all []joinedCommit
	var checks []uint64
	next := func(path string) (BatchWrite, string) {
		data := w.data()
		switch {
		case there[path] == nil:
			there[path] = data
			return BatchWrite{Op: []string{"set", "create"}[rand.IntN(2)], Path: path, Data: data}, event.DocumentCreated
		case rand.IntN(3) == 0:
			there[path] = nil
			return BatchWrite{Op: "delete", Path: path}, event.DocumentDeleted
		}
		there[path] = data
		return BatchWrite{Op: "set", Path: path, Data: data}, event.DocumentUpdated
	}
	for i := range 60 {
		order := rand.Perm(len(paths))
		n := 1 + rand.IntN(6)
		var writes []BatchWrite
		var kinds []string
		var same []int
		alone := i%5 == 4 || i%15 > 10 // a few of them one behind the other, too
		if alone {
			order = append(order[:0:0], order[n:]...)
			n = 0
		}
		for _, k := range order[:n] {
			// One that is as it was before: it is no event. There is another one that is.
			if there[paths[k]] != nil && rand.IntN(4) == 0 && len(writes) > len(same) {
				same = append(same, len(writes))
				writes, kinds = append(writes, BatchWrite{Op: "set", Path: paths[k], Data: maps.Clone(there[paths[k]])}), append(kinds, "")
				continue
			}
			b, kind := next(paths[k])
			writes, kinds = append(writes, b), append(kinds, kind)
		}
		var c joinedCommit
		switch {
		case alone: // a write on its own, as a request for one document makes it
			b, kind := next(paths[order[n]])
			c = w.solo(b.Path, b.Data, kind)
		case i%5 == 2 && version[paths[order[n]]] > 0: // a transaction that read others leaves checks of them in the log
			read := paths[order[n]]
			at := version[read]
			if there[read] == nil {
				at = 0
			}
			c = w.commit([]ReadVersion{{Path: read, Version: at}, {Path: "never/was", Version: 0}}, writes, kinds, same...)
			checks = append(checks, c.writes[0].version-1)
		default:
			c = w.commit(nil, writes, kinds, same...)
		}
		for _, one := range c.writes {
			version[one.path] = one.version
		}
		all = append(all, c)
	}
	for i, c := range all {
		for _, one := range c.writes {
			w.is(fmt.Sprintf("commit %d of %d writes", i, len(c.writes)), c, one)
		}
	}
	// A version is one of this document or of none, and what a transaction checked is no write.
	at := map[uint64]string{}
	last := uint64(0)
	for _, c := range all {
		for _, one := range c.writes {
			at[one.version], last = one.path, max(last, one.version)
		}
	}
	for v, path := range at {
		other := paths[rand.IntN(len(paths))]
		if other != path {
			w.refuses("the version of "+path, joinedServer, joinedAsk(other, v), http.StatusNotFound)
		}
	}
	for _, v := range append(checks, last+1, last+1000, 1<<40) {
		if len(checks) == 0 {
			t.Fatal("no transaction had a check")
		}
		for _, path := range []string{paths[0], paths[1], "never/was"} {
			w.refuses("no version of a document", joinedServer, joinedAsk(path, v), http.StatusNotFound)
		}
	}
}

// What the log no longer has is told, and the rest is still listed.
func TestJoinedGone(t *testing.T) {
	w := newJoinedWorld(t, 1)
	some := func(n int) joinedCommit {
		t.Helper()
		var writes []BatchWrite
		var kinds []string
		for range n {
			writes, kinds = append(writes, BatchWrite{Op: "create", Path: fmt.Sprintf("items/%x", rand.Uint64()), Data: w.data()}), append(kinds, event.DocumentCreated)
		}
		return w.commit(nil, writes, kinds)
	}
	for _, lost := range [][]int{{0}, {1}, {4}, {0, 1}, {3, 4}, {1, 2, 3}, {0, 2, 4}, {0, 1, 2, 3}, {1, 2, 3, 4}, {0, 1, 3, 4}} {
		before, c, after := some(2), some(5), some(3)
		if rand.IntN(2) == 0 { // the one behind it has nothing left at its beginning
			w.lose(after.writes[0])
		}
		for _, i := range lost {
			w.lose(c.writes[i])
		}
		for i, one := range c.writes {
			if about := fmt.Sprintf("%v of 5 are gone", lost); slices.Contains(lost, i) {
				w.refuses(about, joinedServer, joinedAsk(one.path, one.version), http.StatusNotFound)
			} else {
				w.is(about, c, one, lost...)
			}
		}
		w.is("the commit before one that lost some", before, before.writes[1])
	}
	// As many as a batch can have, of which only the first, one in the middle and the last are left.
	many := some(commitlog.MaxBatch)
	w.is("a full batch, by its first", many, many.writes[0])
	w.is("a full batch, by one of it", many, many.writes[1+rand.IntN(len(many.writes)-2)])
	w.is("a full batch, by its last", many, many.writes[len(many.writes)-1])
	middle := 100 + rand.IntN(300)
	var lost []int
	for i, one := range many.writes {
		if i != 0 && i != middle && i != len(many.writes)-1 {
			w.lose(one)
			lost = append(lost, i)
		}
	}
	for _, i := range []int{0, middle, len(many.writes) - 1} {
		w.is("a full batch with three left", many, many.writes[i], lost...)
	}
	// With a lot gone around it, it still looks only as far as the commit can be.
	asks := func(about string, most int64, ask func()) {
		t.Helper()
		n := w.asked.Load()
		ask()
		if n = w.asked.Load() - n; n > most {
			t.Errorf("%s: the log is asked %d times, want at most %d", about, n, most)
		}
	}
	for range 2 {
		before, c := some(commitlog.MaxBatch), some(3)
		alone, after := w.solo("items/alone", w.data(), event.DocumentUpdated), some(commitlog.MaxBatch)
		if alone.writes[0].version < 3000 {
			alone.writes[0].kind = event.DocumentCreated
		}
		for _, one := range slices.Concat(before.writes, after.writes) {
			w.lose(one)
		}
		asks("a write on its own with 500 gone behind it", 15, func() { w.is("a write on its own beside a gap", alone, alone.writes[0]) })
		w.lose(alone.writes[0])
		lost := []int{0}
		if rand.IntN(2) == 0 {
			lost = []int{2}
		}
		w.lose(c.writes[lost[0]])
		for i, one := range c.writes {
			if !slices.Contains(lost, i) {
				asks("a commit of three between gaps of 500", 15, func() { w.is("a commit between two gaps", c, one, lost...) })
			}
		}
	}
	full := some(commitlog.MaxBatch)
	asks("a commit of 500 writes", 1500, func() { w.is("a full batch", full, full.writes[250]) })
	// A write on its own that is gone, beside one that isn't.
	one := some(1)
	w.is("one that is alone in its batch", one, one.writes[0])
	w.lose(one.writes[0])
	w.refuses("the only one is gone", joinedServer, joinedAsk(one.writes[0].path, one.writes[0].version), http.StatusNotFound)
}

// In a database of several shards a version names its shard, in the question and in the answer.
func TestJoinedShards(t *testing.T) {
	w := newJoinedWorld(t, 4)
	shards := map[int]joinedWrite{}
	for range 25 {
		root := fmt.Sprintf("items/%x", rand.Uint32())
		writes := []BatchWrite{{Op: "create", Path: root, Data: w.data()}, {Op: "create", Path: root + "/lines/b", Data: w.data()}, {Op: "create", Path: root + "/lines/a", Data: w.data()}}
		kinds := []string{event.DocumentCreated, event.DocumentCreated, event.DocumentCreated}
		c := w.commit(nil, writes, kinds)
		for _, one := range c.writes {
			w.is("a batch in one of four shards", c, one)
		}
		k := commitlog.DecodeVersion(c.writes[0].version, 4).Shard
		if other, ok := shards[(k+1)%4]; ok {
			w.refuses("a version of another shard", joinedServer, joinedAsk(root, other.version), http.StatusNotFound)
		}
		w.refuses("the version of another of the batch", joinedServer, joinedAsk(root, c.writes[1].version), http.StatusNotFound)
		shards[k] = c.writes[0]
		w.lose(c.writes[1])
		w.is("one of three is gone", c, c.writes[0], 1)
	}
	// The smallest versions are of no event, whichever shard they name.
	for v := uint64(1); v < 12; v++ {
		for _, one := range shards {
			if v != one.version {
				w.refuses("a version that is too small", joinedServer, joinedAsk(one.path, v), http.StatusNotFound)
			}
		}
	}
	for range 8 { // writes on their own, and a transaction that has read something
		path := fmt.Sprintf("items/%x", rand.Uint32())
		one, two := w.solo(path, w.data(), event.DocumentCreated), w.solo(path, w.data(), event.DocumentUpdated)
		c := w.commit([]ReadVersion{{Path: path, Version: two.writes[0].version}}, []BatchWrite{{Op: "set", Path: path + "/lines/a", Data: w.data()}, {Op: "delete", Path: path}},
			[]string{event.DocumentCreated, event.DocumentDeleted})
		w.is("a write on its own in a shard", one, one.writes[0])
		w.is("the next one in a shard", two, two.writes[0])
		w.is("a transaction in a shard", c, c.writes[0])
		w.is("a transaction in a shard, by its delete", c, c.writes[1])
	}
	if len(shards) < 2 {
		t.Fatalf("25 documents are all in one shard: %v", shards)
	}
}

// Who may ask, and what can't be asked.
func TestJoinedAsked(t *testing.T) {
	w := newJoinedWorld(t, 1)
	c := w.commit(nil, []BatchWrite{{Op: "create", Path: "items/a", Data: w.data()}, {Op: "create", Path: "items/b", Data: w.data()}}, []string{event.DocumentCreated, event.DocumentCreated})
	good, unknown := joinedAsk("items/a", c.writes[0].version), joinedAsk("items/a", 77)
	for what, who := range map[string]*Claims{"a user": {Sub: "u1"}, "a user with another role": {Sub: "u1", Roles: []string{"Admin", "support"}}, "an anonymous sign-in": {Sub: "u2", Anonymous: true},
		"an agent": {Sub: "a1", Kind: "agent"}, "an agent that acts for a user": {Sub: "a1", Kind: "agent", ActOnBehalf: "u1"}, "nobody who is signed in": nil} {
		w.refuses(what, who, good, http.StatusForbidden)
		w.refuses(what+", about a version that isn't there", who, unknown, http.StatusForbidden)
	}
	for what, who := range map[string]*Claims{"a server": joinedServer, "an admin": {Sub: "root", Roles: []string{"support", "admin"}}} {
		if status, said := w.send(who, http.MethodGet, good, nil); status != http.StatusOK || !strings.Contains(said, c.writes[1].id) {
			t.Errorf("%s: %d %s, want the commit", what, status, said)
		}
		w.refuses(what, who, unknown, http.StatusNotFound)
	}
	// Somebody of another project, with which this one shares the collection, isn't one of its servers.
	set, err := share.Parse([]byte(`[{"name": "items-for-shop", "collection": "items", "to": [{"project": "shop", "env": "prod", "issuer": "https://auth.example"}], "principals": ["user", "workload"]}]`))
	if err != nil {
		t.Fatal(err)
	}
	api := &API{Log: w.api.Log, Rules: w.api.Rules, Firestore: w.api.Firestore, Source: w.api.Source, Shares: share.NewLive(set), Verifier: joinedTokens("fb-acme-dev"),
		SharedVerifier: NewSharedVerifiers(func(g share.Grantee) caller.TokenVerifier { return joinedTokens(g.Aud()) })}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	for _, k := range []struct {
		aud, claims string
		want        int
	}{
		{"fb-acme-dev", `"kind": "workload"`, http.StatusOK},
		{"fb-shop-prod", `"kind": "workload"`, http.StatusForbidden},
		{"fb-shop-prod", `"roles": ["admin"]`, http.StatusForbidden},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+good, nil)
		req.Header.Set("Authorization", "Bearer e30."+base64.RawURLEncoding.EncodeToString([]byte(`{"iss": "https://auth.example", "aud": "`+k.aud+`", "sub": "sync", `+k.claims+`}`))+".sig")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		said, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != k.want || (k.want == http.StatusOK) != strings.Contains(string(said), c.writes[1].id) {
			t.Errorf("a token for %s with %s: %d %s, want %d", k.aud, k.claims, res.StatusCode, said, k.want)
		}
	}
	for _, version := range []string{"", "0", "-1", "x", "1.5", "1e0", "0x1", "1 ", "18446744073709551616", "1,2", "null"} {
		w.refuses("no version", joinedServer, "/v1/transactions?path=items/a&version="+url.QueryEscape(version), http.StatusBadRequest)
	}
	for _, path := range []string{"", "items", "items/a/lines", "items//a/b", "/", "items/\x00", "items/\xff", "items/" + strings.Repeat("x", 7000)} {
		w.refuses("no document", joinedServer, "/v1/transactions?path="+url.QueryEscape(path)+"&version=1", http.StatusBadRequest)
	}
	w.refuses("no path at all", joinedServer, "/v1/transactions?version=1", http.StatusBadRequest)
}

// joinedTokens takes tokens for one audience, without a look at who signed them.
type joinedTokens string

func (aud joinedTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("no token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c struct{ Aud string }
	if err := json.Unmarshal(raw, &c); err != nil || c.Aud != string(aud) {
		return nil, errors.New("a token for somebody else")
	}
	return raw, nil
}

// The same call with after, in place of version, lists the commits of a document as it did before.
func TestJoinedBesideAfter(t *testing.T) {
	w := newJoinedWorld(t, 1)
	path := fmt.Sprintf("items/%x", rand.Uint32())
	var of []joinedCommit
	kind := event.DocumentCreated
	for i := range 6 {
		w.solo(fmt.Sprintf("others/%d", i), w.data(), event.DocumentCreated)
		if i%2 == 0 {
			of = append(of, w.solo(path, w.data(), kind))
		} else {
			of = append(of, w.commit(nil, []BatchWrite{{Op: "create", Path: fmt.Sprintf("lines/%d", i), Data: w.data()}, {Op: "set", Path: path, Data: w.data()}}, []string{event.DocumentCreated, kind}))
		}
		kind = event.DocumentUpdated
	}
	mine := func(c joinedCommit) joinedWrite { return c.writes[len(c.writes)-1] }
	for _, k := range []struct {
		from, limit int
	}{{0, 100}, {2, 100}, {0, 1}, {3, 2}, {5, 1}, {6, 5}} {
		after := uint64(0)
		if k.from > 0 {
			after = mine(of[k.from-1]).version
		}
		status, said := w.send(joinedServer, http.MethodGet, fmt.Sprintf("/v1/transactions?path=%s&after=%d&limit=%d", path, after, k.limit), nil)
		var got struct {
			Transactions []struct {
				TransactionID string
				Size          int
				Complete      bool
				Writes        []struct{ EventID string }
			}
			More bool
		}
		if err := json.Unmarshal([]byte(said), &got); err != nil || status != http.StatusOK {
			t.Errorf("after %d: %d %s", after, status, said)
			continue
		}
		want := of[k.from:min(k.from+k.limit, len(of))]
		fine := len(got.Transactions) == len(want) && got.More == (k.from+k.limit < len(of))
		for i := range want {
			if !fine {
				break
			}
			g := got.Transactions[i]
			fine = g.TransactionID == want[i].id && g.Size == len(want[i].writes) && g.Complete && len(g.Writes) == g.Size && g.Writes[g.Size-1].EventID == mine(want[i]).id
		}
		if !fine {
			t.Errorf("after %d, at most %d: %s, want %+v", after, k.limit, said, want)
		}
	}
	for _, c := range of {
		w.is("a commit that is also listed", c, mine(c))
	}
	w.refuses("a page for somebody who may not", &Claims{Sub: "u1"}, "/v1/transactions?after=0&path="+path, http.StatusForbidden)
	for _, q := range []string{"after=-1", "after=x", "after=0&limit=0", "after=0&limit=101"} {
		w.refuses("no page", joinedServer, "/v1/transactions?path="+path+"&"+q, http.StatusBadRequest)
	}
}

// It reads the events of the commit and not the log, and what the log can't say isn't told as if it were gone.
func TestJoinedReads(t *testing.T) {
	w := newJoinedWorld(t, 1)
	batch := func(n int) joinedCommit {
		var writes []BatchWrite
		var kinds []string
		for range n {
			writes, kinds = append(writes, BatchWrite{Op: "create", Path: fmt.Sprintf("items/%x", rand.Uint64()), Data: w.data()}), append(kinds, event.DocumentCreated)
		}
		return w.commit(nil, writes, kinds)
	}
	small := []joinedCommit{batch(3)}
	for range 4 {
		batch(commitlog.MaxBatch)
		small = append(small, batch(3))
	}
	batch(commitlog.MaxBatch)
	bytes := func(ask func()) (requests int64, size uint64) {
		n, b := w.asked.Load(), w.js.Conn().Stats().InBytes
		ask()
		return w.asked.Load() - n, w.js.Conn().Stats().InBytes - b
	}
	for i, c := range small {
		for _, one := range c.writes {
			if n, size := bytes(func() { w.is("three in a long log", c, one) }); n > 15 || size > 60_000 {
				t.Errorf("for commit %d of three writes among 2,500 the log is asked %d times for %d bytes, want little", i, n, size)
			}
		}
	}

	c := small[2]
	for at := int64(1); at <= 40; at++ {
		w.asked.Store(0)
		w.fails.Store(at)
		one := c.writes[at%3]
		status, said := w.send(joinedServer, http.MethodGet, joinedAsk(one.path, one.version), nil)
		reached := w.asked.Load() >= at
		w.fails.Store(0)
		if !reached {
			if at == 1 {
				t.Error("the log isn't asked at all")
			}
			w.is("the log answers all that is asked", c, one)
			return
		}
		var is struct{ Error string }
		if err := json.Unmarshal([]byte(said), &is); err != nil || status < 500 || is.Error == "" || strings.Contains(said, "writes") {
			t.Errorf("the log fails from the %dth request on: %d %s, want a server's error", at, status, said)
		}
	}
	t.Error("the log is asked more than 40 times for three writes")
}

// docs/data-api.md has the call.
func TestJoinedDocs(t *testing.T) {
	b, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	page := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(b), "")
	at := regexp.MustCompile("GET /v1/transactions\\?path=[^&\\s`]+&version=").FindStringIndex(page)
	if at == nil {
		t.Fatal("docs/data-api.md doesn't show GET /v1/transactions?path=…&version=…")
	}
	part := page[max(0, strings.LastIndex(page[:at[0]], "\n#")):]
	if end := strings.Index(part[at[0]-(len(page)-len(part)):], "\n#"); end >= 0 {
		part = part[:at[0]-(len(page)-len(part))+end]
	}
	for _, word := range []string{`"transactionId"`, `"size"`, `"complete"`, `"writes"`, "404"} {
		if !strings.Contains(part, word) {
			t.Errorf("docs/data-api.md doesn't have %s where it shows GET /v1/transactions?path=…&version=…", word)
		}
	}
}

// The demo: an order and its two lines are written at once, and somebody gets the event of one line.
func TestJoinedDemo(t *testing.T) {
	w := newJoinedWorld(t, 1)
	created := event.DocumentCreated
	c := w.commit(nil, []BatchWrite{{Op: "create", Path: "orders/7", Data: w.data()}, {Op: "create", Path: "orders/7/lines/1", Data: w.data()}, {Op: "create", Path: "orders/7/lines/2", Data: w.data()}}, []string{created, created, created})
	show := func(path string, version uint64) (complete bool, paths []string) {
		fmt.Printf("GET /v1/transactions?path=%s&version=%d\n", path, version)
		status, said := w.send(joinedServer, http.MethodGet, joinedAsk(path, version), nil)
		var got struct {
			Size     int
			Complete bool
			Writes   []struct {
				Path    string
				Version uint64
				Type    string
			}
		}
		_ = json.Unmarshal([]byte(said), &got)
		fmt.Printf("%d, %d written together, all there: %v\n", status, got.Size, got.Complete)
		for _, one := range got.Writes {
			fmt.Printf("  %s version %d %s\n", one.Path, one.Version, one.Type)
			paths = append(paths, one.Path)
		}
		return got.Complete, paths
	}
	line := c.writes[1]
	if all, paths := show(line.path, line.version); !all || !slices.Equal(paths, []string{"orders/7", "orders/7/lines/1", "orders/7/lines/2"}) {
		t.Errorf("the line's commit is %v, all of it: %v", paths, all)
	}
	w.lose(c.writes[2])
	fmt.Println("The log loses orders/7/lines/2.")
	if all, paths := show(line.path, line.version); all || !slices.Equal(paths, []string{"orders/7", "orders/7/lines/1"}) {
		t.Errorf("the line's commit is %v, all of it: %v, want two, and not all", paths, all)
	}
	if status, _ := w.send(joinedServer, http.MethodGet, joinedAsk("orders/8", line.version), nil); status != http.StatusNotFound {
		t.Errorf("another document's version: %d, want 404", status)
	}
}
