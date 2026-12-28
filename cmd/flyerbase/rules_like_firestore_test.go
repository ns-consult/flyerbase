package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests of the roadmap's item compare-imported-rules-with-firestore: flyerbase rules replay.

// likeFirestoreRules is what the app had in Firestore. All of it is imported in full.
const likeFirestoreRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function me() { return get(/databases/$(database)/documents/users/$(request.auth.uid)).data; }
    match /posts/{id} {
      allow get: if resource.data.published == true || request.auth.uid == resource.data.owner;
      allow create: if request.auth != null && request.resource.data.owner == request.auth.uid
                    && request.resource.data.keys().hasOnly(['owner', 'title', 'published']);
      allow update: if request.auth.uid == resource.data.owner
                    && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['title', 'published']);
      allow delete: if me().role == 'admin';
    }
    match /users/{uid} {
      allow get: if request.auth.uid == uid;
      allow create: if request.auth.uid == uid && request.resource.data.role == 'member';
      allow update: if request.auth.uid == uid && request.resource.data.role == resource.data.role;
    }
    match /teams/{team}/notes/{note} {
      allow get: if request.auth.token.team == team;
      allow create: if request.auth.token.lead == true && request.resource.data.stars > 3;
      allow update: if exists(/databases/$(database)/documents/users/$(request.auth.uid));
    }
    match /rooms/{room}/talks/{talk} {
      allow create: if exists(/databases/$(database)/documents/rooms/$(room)/members/$(request.auth.uid))
                    && get(/databases/$(database)/documents/rooms/$(room)).data.open == true;
    }
    match /rooms/{room} {
      allow get: if resource.data.open == true;
    }
    match /rooms/{room}/members/{uid} {
      allow get: if request.auth.uid == uid;
    }
    match /summer/{id} {
      allow create: if request.time < timestamp.date(2026, 9, 1);
    }
    match /open/{id} {
      allow read, write: if true;
    }
  }
}
`

type likeFirestoreObject = map[string]any

// likeFirestoreOne is a write, such as likeFirestoreOne("update", "posts/p1", likeFirestoreObject{"title": "Hi"}).
func likeFirestoreOne(op, path string, data ...likeFirestoreObject) likeFirestoreObject {
	w := likeFirestoreObject{op: path}
	for _, d := range data {
		w["data"] = d
	}
	return w
}

func likeFirestoreCase(id string, auth, documents likeFirestoreObject, writes ...likeFirestoreObject) likeFirestoreObject {
	c := likeFirestoreObject{"id": id, "writes": writes}
	return likeFirestoreWith(c, auth, documents)
}

func likeFirestoreGet(id string, auth, documents likeFirestoreObject, path string) likeFirestoreObject {
	return likeFirestoreWith(likeFirestoreObject{"id": id, "get": path}, auth, documents)
}

func likeFirestoreWith(c, auth, documents likeFirestoreObject) likeFirestoreObject {
	if auth != nil {
		c["auth"] = auth
	}
	if documents != nil {
		c["documents"] = documents
	}
	return c
}

func likeFirestoreUser(uid string, claims ...any) likeFirestoreObject {
	u := likeFirestoreObject{"uid": uid}
	if len(claims) > 0 {
		all := likeFirestoreObject{}
		for i := 0; i < len(claims); i += 2 {
			all[claims[i].(string)] = claims[i+1]
		}
		u["claims"] = all
	}
	return u
}

const likeFirestoreAt = "2026-07-01T12:00:00Z"

func likeFirestoreAnswer(id string, allowed bool) likeFirestoreObject {
	return likeFirestoreObject{"id": id, "allowed": allowed, "at": likeFirestoreAt}
}

// likeFirestoreLines is one line of JSON for each of these.
func likeFirestoreLines(t *testing.T, all ...likeFirestoreObject) string {
	t.Helper()
	var b strings.Builder
	for _, x := range all {
		line, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func likeFirestoreFile(t *testing.T, name, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// likeFirestoreDir has these rules, imported by the command itself.
func likeFirestoreDir(t *testing.T, rules string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "rules")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", dir, likeFirestoreFile(t, "firestore.rules", rules)}, &out, &errOut); err != nil {
		t.Fatalf("the rules aren't imported in full: %v\n%s%s", err, &out, &errOut)
	}
	return dir
}

// likeFirestoreRun is what a run of the command came to.
type likeFirestoreRun struct {
	args   []string
	stdout string
	stderr string
	err    error
}

func (r likeFirestoreRun) String() string {
	return fmt.Sprintf("flyerbase rules %q prints %.3000q and %.1000q, and ends with %v", r.args, r.stdout, r.stderr, r.err)
}

// likeFirestoreSecret begins every claim and value that no output may have.
const likeFirestoreSecret = "sesame"

func likeFirestoreRuns(t *testing.T, args ...string) likeFirestoreRun {
	t.Helper()
	var out, errOut bytes.Buffer
	r := likeFirestoreRun{args: append([]string{"replay"}, args...)}
	r.err = rulesCmd(slices.Clone(r.args), &out, &errOut)
	r.stdout, r.stderr = out.String(), errOut.String()
	if strings.Contains(fmt.Sprint(r.stdout, r.stderr, r.err), likeFirestoreSecret) {
		t.Errorf("the command prints a claim or a value: %v", r)
	}
	return r
}

// likeFirestoreSaid is what -json prints.
type likeFirestoreSaid struct {
	Cases int
	Agree int
	Rest  []likeFirestoreRest
}

type likeFirestoreRest struct {
	ID, Says, Why string
	Known         *string
}

func (r likeFirestoreRun) said(t *testing.T) likeFirestoreSaid {
	t.Helper()
	var said likeFirestoreSaid
	d := json.NewDecoder(strings.NewReader(r.stdout))
	if err := d.Decode(&said); err != nil || d.More() {
		t.Fatalf("%v: want one object of JSON: %v", r, err)
	}
	if said.Cases != said.Agree+len(said.Rest) {
		t.Errorf("%d agree and there are %d others, of %d: %v", said.Agree, len(said.Rest), said.Cases, r)
	}
	if said.Rest == nil {
		t.Errorf("rest isn't a list: %v", r)
	}
	return said
}

// likeFirestoreDecides says for each case whether the imported rules allow it, "yes" or "no", or what else
// the command says of it. It finds out by telling the command that Firestore said yes, and then no.
func likeFirestoreDecides(t *testing.T, dir string, cases ...likeFirestoreObject) map[string]string {
	t.Helper()
	file := likeFirestoreFile(t, "cases.jsonl", likeFirestoreLines(t, cases...))
	all := map[string]string{}
	for _, firestore := range []bool{true, false} {
		answers := make([]likeFirestoreObject, len(cases))
		for i, c := range cases {
			answers[i] = likeFirestoreAnswer(c["id"].(string), firestore)
		}
		rand.Shuffle(len(answers), func(i, j int) { answers[i], answers[j] = answers[j], answers[i] })
		r := likeFirestoreRuns(t, "-json", "-cases", file, "-firestore", likeFirestoreFile(t, "answers.jsonl", likeFirestoreLines(t, answers...)), dir)
		if r.err != nil {
			t.Fatal(r)
		}
		said, other := r.said(t), map[string]string{}
		if said.Cases != len(cases) {
			t.Errorf("%d cases, want %d: %v", said.Cases, len(cases), r)
		}
		for _, c := range said.Rest {
			other[c.ID] = c.Says
		}
		for _, c := range cases {
			id := c["id"].(string)
			now := other[id]
			switch {
			case now == "" && firestore, now == "now yes" && !firestore:
				now = "yes"
			case now == "" && !firestore, now == "now no" && firestore:
				now = "no"
			}
			if was, there := all[id]; there && was != now {
				t.Errorf("%s: %q if Firestore said yes, and %q if it said no", id, was, now)
			}
			all[id] = now
		}
	}
	return all
}

type likeFirestoreWant struct {
	c    likeFirestoreObject
	want string
}

func likeFirestoreWants(t *testing.T, dir string, wants ...likeFirestoreWant) {
	t.Helper()
	cases := make([]likeFirestoreObject, len(wants))
	for i, w := range wants {
		cases[i] = w.c
	}
	got := likeFirestoreDecides(t, dir, cases...)
	for _, w := range wants {
		if id := w.c["id"].(string); got[id] != w.want {
			t.Errorf("%s: the imported rules say %q, want %q", id, got[id], w.want)
		}
	}
}

// The rules get each kind of request as the Data API puts it to them.
func TestLikeFirestoreDecides(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	alice, bob := likeFirestoreUser("alice"), likeFirestoreUser("bob")
	post := func(owner string, published any) likeFirestoreObject {
		return likeFirestoreObject{"owner": owner, "title": likeFirestoreSecret + " post", "published": published}
	}
	posts := likeFirestoreObject{"posts/p1": post("alice", false), "posts/p2": post("bob", true),
		"users/alice": likeFirestoreObject{"role": "admin"}, "users/bob": likeFirestoreObject{"role": "member"}}
	hi := likeFirestoreObject{"title": likeFirestoreSecret}
	likeFirestoreWants(t, dir,
		likeFirestoreWant{likeFirestoreGet("own draft", alice, posts, "posts/p1"), "yes"},
		likeFirestoreWant{likeFirestoreGet("the uid counts, whatever the claims say", likeFirestoreUser("alice", "sub", "bob", "user_id", "bob"), posts, "posts/p1"), "yes"},
		likeFirestoreWant{likeFirestoreGet("and not the claims", likeFirestoreUser("bob", "sub", "alice", "user_id", "alice", "uid", "alice"), posts, "posts/p1"), "no"},
		likeFirestoreWant{likeFirestoreGet("other's draft", bob, posts, "posts/p1"), "no"},
		likeFirestoreWant{likeFirestoreGet("guest reads a draft", nil, posts, "posts/p1"), "no"},
		likeFirestoreWant{likeFirestoreGet("guest reads what is out", nil, posts, "posts/p2"), "yes"},
		likeFirestoreWant{likeFirestoreGet("published is a text", nil, likeFirestoreObject{"posts/p1": post("alice", "true")}, "posts/p1"), "no"},
		likeFirestoreWant{likeFirestoreGet("a post that isn't there", alice, posts, "posts/p3"), "no"},
		likeFirestoreWant{likeFirestoreGet("nothing there, and open", nil, nil, "open/x"), "yes"},
		likeFirestoreWant{likeFirestoreGet("no rule covers it", alice, likeFirestoreObject{"misc/x": hi}, "misc/x"), "no"},
		likeFirestoreWant{likeFirestoreGet("nor what is below", alice, nil, "posts/p1/comments/c1"), "no"},

		likeFirestoreWant{likeFirestoreCase("create own", alice, posts, likeFirestoreOne("create", "posts/n", post("alice", false))), "yes"},
		likeFirestoreWant{likeFirestoreCase("create for another", bob, posts, likeFirestoreOne("create", "posts/n", post("alice", false))), "no"},
		likeFirestoreWant{likeFirestoreCase("create as a guest", nil, posts, likeFirestoreOne("create", "posts/n", post("alice", false))), "no"},
		likeFirestoreWant{likeFirestoreCase("one field too many", alice, posts, likeFirestoreOne("create", "posts/n", likeFirestoreObject{"owner": "alice", "x": 1})), "no"},
		likeFirestoreWant{likeFirestoreCase("set what isn't there", alice, posts, likeFirestoreOne("set", "posts/n", post("alice", true))), "yes"},
		likeFirestoreWant{likeFirestoreCase("set another's what isn't there", alice, posts, likeFirestoreOne("set", "posts/n", post("bob", true))), "no"},

		// An update names some fields and keeps the others, and a set replaces them all.
		likeFirestoreWant{likeFirestoreCase("update a title", alice, posts, likeFirestoreOne("update", "posts/p1", hi)), "yes"},
		likeFirestoreWant{likeFirestoreCase("update another's title", bob, posts, likeFirestoreOne("update", "posts/p1", hi)), "no"},
		likeFirestoreWant{likeFirestoreCase("a point in a name is no path", alice, posts, likeFirestoreOne("update", "posts/p1", likeFirestoreObject{"title.x": 1})), "no"},
		likeFirestoreWant{likeFirestoreCase("give it away", alice, posts, likeFirestoreOne("update", "posts/p1", likeFirestoreObject{"owner": "bob"})), "no"},
		likeFirestoreWant{likeFirestoreCase("set the same but the title", alice, posts, likeFirestoreOne("set", "posts/p1", likeFirestoreObject{"owner": "alice", "title": "new", "published": false})), "yes"},
		likeFirestoreWant{likeFirestoreCase("set without the owner", alice, posts, likeFirestoreOne("set", "posts/p1", hi)), "no"},
		likeFirestoreWant{likeFirestoreCase("set another owner", alice, posts, likeFirestoreOne("set", "posts/p1", post("bob", false))), "no"},
		likeFirestoreWant{likeFirestoreCase("the role stays", bob, posts, likeFirestoreOne("update", "users/bob", likeFirestoreObject{"name": likeFirestoreSecret})), "yes"},
		likeFirestoreWant{likeFirestoreCase("the role changes", bob, posts, likeFirestoreOne("update", "users/bob", likeFirestoreObject{"role": "admin"})), "no"},
		likeFirestoreWant{likeFirestoreCase("set is an update of what is there", alice, posts, likeFirestoreOne("set", "users/alice", likeFirestoreObject{"role": "admin", "name": "A"})), "yes"},
		likeFirestoreWant{likeFirestoreCase("and not its creation", alice, posts, likeFirestoreOne("set", "users/alice", likeFirestoreObject{"role": "member"})), "no"},
		likeFirestoreWant{likeFirestoreCase("but this one is", bob, likeFirestoreObject{}, likeFirestoreOne("set", "users/bob", likeFirestoreObject{"role": "member"})), "yes"},
		likeFirestoreWant{likeFirestoreCase("the role goes away", bob, posts, likeFirestoreOne("set", "users/bob", likeFirestoreObject{"name": likeFirestoreSecret})), "no"},

		// What get() and exists() find is what is there before.
		likeFirestoreWant{likeFirestoreCase("an admin deletes", alice, posts, likeFirestoreOne("delete", "posts/p2")), "yes"},
		likeFirestoreWant{likeFirestoreCase("a member deletes", bob, posts, likeFirestoreOne("delete", "posts/p2")), "no"},
		likeFirestoreWant{likeFirestoreCase("nobody known deletes", likeFirestoreUser("carol"), posts, likeFirestoreOne("delete", "posts/p2")), "no"},
		likeFirestoreWant{likeFirestoreCase("a guest deletes", nil, posts, likeFirestoreOne("delete", "posts/p2")), "no"},
		likeFirestoreWant{likeFirestoreCase("a note, and there is such a person", bob, likeFirestoreObject{"users/bob": likeFirestoreObject{}, "teams/red/notes/n": likeFirestoreObject{}},
			likeFirestoreOne("update", "teams/red/notes/n", likeFirestoreObject{"a": 1})), "yes"},
		likeFirestoreWant{likeFirestoreCase("a note, and there isn't", bob, likeFirestoreObject{"users/alice": likeFirestoreObject{}, "teams/red/notes/n": likeFirestoreObject{}},
			likeFirestoreOne("update", "teams/red/notes/n", likeFirestoreObject{"a": 1})), "no"},

		likeFirestoreWant{likeFirestoreCase("a member talks in an open room", bob, likeFirestoreObject{"rooms/r1": likeFirestoreObject{"open": true}, "rooms/r1/members/bob": likeFirestoreObject{}},
			likeFirestoreOne("create", "rooms/r1/talks/t", likeFirestoreObject{"a": 1})), "yes"},
		likeFirestoreWant{likeFirestoreCase("and in a closed one", bob, likeFirestoreObject{"rooms/r1": likeFirestoreObject{"open": false}, "rooms/r2": likeFirestoreObject{"open": true}, "rooms/r1/members/bob": likeFirestoreObject{}},
			likeFirestoreOne("create", "rooms/r1/talks/t", likeFirestoreObject{"a": 1})), "no"},
		likeFirestoreWant{likeFirestoreCase("a member of another room", bob, likeFirestoreObject{"rooms/r1": likeFirestoreObject{"open": true}, "rooms/r2": likeFirestoreObject{"open": true}, "rooms/r2/members/bob": likeFirestoreObject{}},
			likeFirestoreOne("create", "rooms/r1/talks/t", likeFirestoreObject{"a": 1})), "no"},
		likeFirestoreWant{likeFirestoreGet("the claim fits", likeFirestoreUser("bob", "team", "red", "x", likeFirestoreSecret), nil, "teams/red/notes/n"), "yes"},
		likeFirestoreWant{likeFirestoreGet("the claim is another", likeFirestoreUser("bob", "team", "blue"), nil, "teams/red/notes/n"), "no"},
		likeFirestoreWant{likeFirestoreGet("the claim isn't there", bob, nil, "teams/red/notes/n"), "no"},
		likeFirestoreWant{likeFirestoreCase("a yes or no and a number", likeFirestoreUser("bob", "lead", true), nil, likeFirestoreOne("create", "teams/red/notes/n", likeFirestoreObject{"stars": 4})), "yes"},
		likeFirestoreWant{likeFirestoreCase("too small a number", likeFirestoreUser("bob", "lead", true), nil, likeFirestoreOne("create", "teams/red/notes/n", likeFirestoreObject{"stars": 3})), "no"},
		likeFirestoreWant{likeFirestoreCase("a number as a text", likeFirestoreUser("bob", "lead", true), nil, likeFirestoreOne("create", "teams/red/notes/n", likeFirestoreObject{"stars": "4"})), "no"},
		likeFirestoreWant{likeFirestoreCase("a text as a yes", likeFirestoreUser("bob", "lead", "true"), nil, likeFirestoreOne("create", "teams/red/notes/n", likeFirestoreObject{"stars": 4})), "no"},
	)
}

// All writes of a case count together, wherever the one is that the rules refuse.
func TestLikeFirestoreWritesTogether(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	alice := likeFirestoreUser("alice")
	good := func(i int) likeFirestoreObject {
		return likeFirestoreOne("set", fmt.Sprintf("open/o%d", i), likeFirestoreObject{"a": likeFirestoreSecret})
	}
	bad := likeFirestoreOne("create", "posts/p", likeFirestoreObject{"owner": "bob"})
	nowhere := likeFirestoreOne("delete", "misc/m")
	var wants []likeFirestoreWant
	for at := range 4 {
		for what, w := range map[string]likeFirestoreObject{"refused": bad, "not covered": nowhere} {
			writes := []likeFirestoreObject{good(0), good(1), good(2), good(3)}
			writes[at] = w
			wants = append(wants, likeFirestoreWant{likeFirestoreCase(fmt.Sprintf("%s at %d", what, at), alice, nil, writes...), "no"})
		}
	}
	many := make([]likeFirestoreObject, 400)
	for i := range many {
		many[i] = good(i)
	}
	wants = append(wants, likeFirestoreWant{likeFirestoreCase("four", alice, nil, good(0), good(1), good(2), good(3)), "yes"},
		likeFirestoreWant{likeFirestoreCase("many", alice, nil, many...), "yes"},
		// exists() sees what was there before, also if the same case writes it.
		likeFirestoreWant{likeFirestoreCase("the person comes with it", alice, likeFirestoreObject{"teams/red/notes/n": likeFirestoreObject{}},
			likeFirestoreOne("create", "users/alice", likeFirestoreObject{"role": "member"}), likeFirestoreOne("update", "teams/red/notes/n", likeFirestoreObject{"a": 1})), "no"},
		likeFirestoreWant{likeFirestoreCase("the admin becomes one", alice, likeFirestoreObject{"users/alice": likeFirestoreObject{"role": "admin"}, "posts/p": likeFirestoreObject{}},
			likeFirestoreOne("update", "users/alice", likeFirestoreObject{"name": "A"}), likeFirestoreOne("delete", "posts/p")), "yes"})
	likeFirestoreWants(t, dir, wants...)
}

// The rules' now is when Firestore was asked, for each case by itself, and not the clock here.
func TestLikeFirestoreTime(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	var cases, answers []likeFirestoreObject
	for i, at := range []struct {
		at      string
		allowed bool
	}{
		{"2026-08-31T23:59:59Z", true}, {"2026-09-01T00:00:00Z", false}, {"2020-01-01T00:00:00Z", true}, {"2031-01-01T00:00:00Z", false},
		{"2026-08-31T23:59:59.999Z", true}, {"2026-09-01T01:30:00+02:00", true}, {"2026-08-31T23:30:00-01:00", false},
	} {
		id := fmt.Sprint("c", i)
		cases = append(cases, likeFirestoreCase(id, nil, nil, likeFirestoreOne("create", "summer/s", likeFirestoreObject{"a": 1})))
		answers = append(answers, likeFirestoreObject{"id": id, "allowed": at.allowed, "at": at.at})
	}
	r := likeFirestoreRuns(t, "-strict", "-json", "-cases", likeFirestoreFile(t, "c", likeFirestoreLines(t, cases...)), "-firestore", likeFirestoreFile(t, "a", likeFirestoreLines(t, answers...)), dir)
	if said := r.said(t); r.err != nil || said.Agree != len(cases) {
		t.Errorf("each case at its own time: %v", r)
	}
}

// likeFirestoreMixed are cases of every kind, what Firestore said, and what the command has to say.
func likeFirestoreMixed(t *testing.T) (cases, answers string) {
	t.Helper()
	open := func(id string) likeFirestoreObject {
		return likeFirestoreGet(id, likeFirestoreUser("alice", "t", likeFirestoreSecret), nil, "open/x")
	}
	shut := func(id string) likeFirestoreObject {
		return likeFirestoreGet(id, nil, likeFirestoreObject{"misc/x": likeFirestoreObject{"v": likeFirestoreSecret}}, "misc/x")
	}
	known := func(c likeFirestoreObject, why string) likeFirestoreObject { c["known"] = why; return c }
	cases = likeFirestoreLines(t, open("z-agrees"), shut("agrees too"), open("b/yes"), shut("a.no"), open("gone"), shut("broken"),
		likeFirestoreGet("odd path", nil, nil, "posts"), known(open("k-yes"), "we want this"), known(shut("k-no"), "as agreed\u202e"),
		known(open("k-agrees"), "not any more"), known(open("k-gone"), "whatever"), open("tab\there"))
	answers = likeFirestoreLines(t, likeFirestoreAnswer("tab\there", false), likeFirestoreAnswer("k-agrees", true), likeFirestoreAnswer("k-no", true), likeFirestoreAnswer("k-yes", false),
		likeFirestoreAnswer("odd path", false), likeFirestoreObject{"id": "broken", "error": "it said " + likeFirestoreSecret},
		likeFirestoreAnswer("a.no", true), likeFirestoreAnswer("b/yes", false), likeFirestoreAnswer("agrees too", false), likeFirestoreAnswer("z-agrees", true))
	return cases, answers
}

func TestLikeFirestoreReport(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	cases, answers := likeFirestoreMixed(t)
	args := []string{"-cases", likeFirestoreFile(t, "cases.jsonl", cases), "-firestore", likeFirestoreFile(t, "answers.jsonl", answers), dir}
	r := likeFirestoreRuns(t, args...)
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	want := []string{"b/yes\tnow yes", "a.no\tnow no", "gone\tno answer", "broken\tno answer", "odd path\tcan't ask\t", "k-yes\tnow yes\tknown: we want this",
		`k-no` + "\tnow no\tknown: as agreed\\u202e", "k-gone\tno answer", `tab\there` + "\tnow yes",
		"12 cases: 3 agree, 2 now yes, 1 now no, 3 no answer, 1 can't ask, 2 known"}
	if r.err != nil || r.stderr != "" || len(lines) != len(want) {
		t.Fatalf("%v\nwant these %d lines: %q", r, len(want), want)
	}
	for i, line := range lines {
		line = strings.Replace(line, `tab\u0009here`, `tab\there`, 1) // either is an escape
		if i == 4 && len(line) > len(want[i]) && strings.HasPrefix(line, want[i]) {
			continue // and any reason
		}
		if line != want[i] {
			t.Errorf("line %d is %q, want %q", i, line, want[i])
		}
	}

	r = likeFirestoreRuns(t, append([]string{"-json"}, args...)...)
	said := r.said(t)
	wantRest := [][3]string{{"b/yes", "now yes"}, {"a.no", "now no"}, {"gone", "no answer"}, {"broken", "no answer"}, {"odd path", "can't ask"},
		{"k-yes", "now yes", "we want this"}, {"k-no", "now no", "as agreed\u202e"}, {"k-gone", "no answer"}, {"tab\there", "now yes"}}
	if r.err != nil || r.stderr != "" || said.Cases != 12 || said.Agree != 3 || len(said.Rest) != len(wantRest) {
		t.Fatalf("%v\nwant 12 cases, 3 that agree and %q", r, wantRest)
	}
	for i, c := range said.Rest {
		known := ""
		if c.Known != nil {
			known = *c.Known
		}
		if got := [3]string{c.ID, c.Says, known}; got != wantRest[i] && (i != 7 || c.ID != "k-gone" || c.Says != "no answer") {
			t.Errorf("number %d of the rest is %q, want %q", i, got, wantRest[i])
		}
		if (c.Why != "") != (c.Says == "can't ask") {
			t.Errorf("%s: %s, with the reason %q", c.ID, c.Says, c.Why)
		}
	}
}

// With -strict only cases that agree, or differ and are known, are no error. The report is the same.
func TestLikeFirestoreStrict(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	yes, no := likeFirestoreGet("x", nil, nil, "open/x"), likeFirestoreGet("x", nil, nil, "misc/x")
	known := func(c likeFirestoreObject) likeFirestoreObject {
		k := likeFirestoreObject{"known": "why"}
		for name, v := range c {
			k[name] = v
		}
		return k
	}
	odd := likeFirestoreGet("x", nil, nil, "open/x/y")
	fine := likeFirestoreGet("fine", nil, nil, "open/f")
	for _, c := range []struct {
		name   string
		c      likeFirestoreObject
		answer likeFirestoreObject
		fails  bool
	}{
		{"yes and yes", yes, likeFirestoreAnswer("x", true), false}, {"no and no", no, likeFirestoreAnswer("x", false), false},
		{"now yes", yes, likeFirestoreAnswer("x", false), true}, {"now no", no, likeFirestoreAnswer("x", true), true},
		{"now yes, known", known(yes), likeFirestoreAnswer("x", false), false}, {"now no, known", known(no), likeFirestoreAnswer("x", true), false},
		{"agrees, known", known(yes), likeFirestoreAnswer("x", true), false},
		{"no answer", yes, nil, true}, {"no answer to a no", no, nil, true}, {"no answer, known", known(yes), nil, true},
		{"an error", no, likeFirestoreObject{"id": "x", "error": "NOT_FOUND"}, true}, {"an error, known", known(no), likeFirestoreObject{"id": "x", "error": "NOT_FOUND"}, true},
		{"an error and a no", no, likeFirestoreObject{"id": "x", "error": "NOT_FOUND", "allowed": false, "at": likeFirestoreAt}, true},
		{"can't ask", odd, likeFirestoreAnswer("x", false), true}, {"can't ask, yes", odd, likeFirestoreAnswer("x", true), true}, {"can't ask, known", known(odd), likeFirestoreAnswer("x", false), true},
	} {
		answers := []likeFirestoreObject{likeFirestoreAnswer("fine", true)}
		if c.answer != nil {
			answers = append(answers, c.answer)
		}
		args := []string{"-cases", likeFirestoreFile(t, "c", likeFirestoreLines(t, c.c, fine)), "-firestore", likeFirestoreFile(t, "a", likeFirestoreLines(t, answers...)), dir}
		if rand.IntN(2) == 0 {
			args = slices.Insert(args, 0, "-json")
		}
		loose, strict := likeFirestoreRuns(t, args...), likeFirestoreRuns(t, slices.Insert(slices.Clone(args), 0, "-strict")...)
		if loose.err != nil || (strict.err != nil) != c.fails {
			t.Errorf("%s: without -strict the error is %v, and with it %v; want one only with it: %v", c.name, loose.err, strict.err, c.fails)
		}
		if loose.stdout != strict.stdout || loose.stdout == "" {
			t.Errorf("%s: with -strict the report is another one: %q, and %q", c.name, strict.stdout, loose.stdout)
		}
	}
}

// One case that isn't as it should be is enough for the error, wherever it is among the others.
func TestLikeFirestoreStrictTogether(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	known := likeFirestoreGet("known", nil, nil, "open/x")
	known["known"] = "why"
	empty := likeFirestoreGet("known without a word", nil, nil, "misc/x")
	empty["known"] = ""
	fine := []likeFirestoreObject{known, likeFirestoreGet("agrees", nil, nil, "open/y"), empty}
	answers := []likeFirestoreObject{likeFirestoreAnswer("known", false), likeFirestoreAnswer("agrees", true), likeFirestoreAnswer("known without a word", true)}
	bad := map[string]likeFirestoreObject{"now yes": likeFirestoreGet("now yes", nil, nil, "open/x"), "now no": likeFirestoreGet("now no", nil, nil, "misc/x"),
		"no answer": likeFirestoreGet("no answer", nil, nil, "open/x"), "can't ask": likeFirestoreGet("can't ask", nil, nil, "open")}
	answers = append(answers, likeFirestoreAnswer("now yes", false), likeFirestoreAnswer("now no", true), likeFirestoreAnswer("can't ask", false))
	answersFile := likeFirestoreFile(t, "a", likeFirestoreLines(t, answers...))
	run := func(cases []likeFirestoreObject, args ...string) likeFirestoreRun {
		return likeFirestoreRuns(t, append(args, "-strict", "-cases", likeFirestoreFile(t, "c", likeFirestoreLines(t, cases...)), "-firestore", answersFile, dir)...)
	}
	r := run(fine)
	if want := "known\tnow yes\tknown: why\nknown without a word\tnow no\tknown: \n3 cases: 1 agree, 0 now yes, 0 now no, 0 no answer, 0 can't ask, 2 known\n"; r.err != nil || r.stdout != want {
		t.Errorf("%v\nwant %q and no error", r, want)
	}
	r = run(fine, "-json")
	if said := r.said(t); r.err != nil || len(said.Rest) != 2 || said.Rest[0].Known == nil || said.Rest[1].Known == nil || *said.Rest[1].Known != "" {
		t.Errorf("%v\nwant two known ones, the second with an empty text, and no error", r)
	}
	for says, c := range bad {
		for at := range len(fine) + 1 {
			cases := slices.Insert(slices.Clone(fine), at, c)
			text, program := run(cases), run(cases, "-json")
			if text.err == nil || program.err == nil {
				t.Errorf("%q is number %d of 4, and with -strict that is no error: %v, %v", says, at+1, text, program)
			}
			if !strings.Contains("\n"+text.stdout, "\n"+says+"\t"+says) || !strings.HasPrefix(text.stdout[strings.LastIndex(strings.TrimSuffix(text.stdout, "\n"), "\n")+1:], "4 cases: 1 agree, ") || !strings.HasSuffix(text.stdout, ", 2 known\n") {
				t.Errorf("%q is number %d of 4: %v", says, at+1, text)
			}
			if said := program.said(t); said.Agree != 1 || len(said.Rest) != 3 {
				t.Errorf("%q is number %d of 4: %v", says, at+1, program)
			}
		}
	}
}

// What nobody could ask in the Data API either isn't a no.
func TestLikeFirestoreCantAsk(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	var wants []likeFirestoreWant
	for i, path := range []string{"open", "open/a/b", "open//b/c", "", "/", "open/", "open/a\x00b", "open/" + strings.Repeat("a", 1100)} {
		wants = append(wants, likeFirestoreWant{likeFirestoreGet(fmt.Sprint("get ", i), nil, nil, path), "can't ask"},
			likeFirestoreWant{likeFirestoreCase(fmt.Sprint("write ", i), nil, nil, likeFirestoreOne("create", "open/z", likeFirestoreObject{}), likeFirestoreOne("create", path, likeFirestoreObject{})), "can't ask"},
			likeFirestoreWant{likeFirestoreCase(fmt.Sprint("refused before ", i), nil, nil, likeFirestoreOne("delete", "misc/m"), likeFirestoreOne("delete", path)), "can't ask"})
	}
	// A path has at most 1024 bytes, however many characters those are.
	long := "open/" + strings.Repeat("\u00e4", 509) + "a"
	wants = append(wants, likeFirestoreWant{likeFirestoreGet("1024 bytes", nil, nil, long), "yes"}, likeFirestoreWant{likeFirestoreGet("1025 bytes", nil, nil, long+"a"), "can't ask"},
		likeFirestoreWant{likeFirestoreCase("1025 bytes written", nil, nil, likeFirestoreOne("delete", long+"a")), "can't ask"})
	wants = append(wants, likeFirestoreWant{likeFirestoreGet("a path among the documents", nil, likeFirestoreObject{"open/x": likeFirestoreObject{}, "open/x/y": likeFirestoreObject{}}, "open/x"), "can't ask"})
	likeFirestoreWants(t, dir, wants...)

	// The reason stays on the case's line and turns nothing around.
	const odd = "x\u202e\t\n\x1b[2J"
	r := likeFirestoreRuns(t, "-cases", likeFirestoreFile(t, "c", likeFirestoreLines(t, likeFirestoreGet("one", nil, nil, odd), likeFirestoreCase("two", nil, nil, likeFirestoreOne("delete", odd)))),
		"-firestore", likeFirestoreFile(t, "a", likeFirestoreLines(t, likeFirestoreAnswer("one", false), likeFirestoreAnswer("two", false))), dir)
	lines := strings.Split(r.stdout, "\n")
	if r.err != nil || len(lines) != 4 || !strings.HasPrefix(lines[0], "one\tcan't ask\t") || !strings.HasPrefix(lines[1], "two\tcan't ask\t") ||
		strings.Count(r.stdout, "\t") != 4 || strings.ContainsAny(r.stdout, "\u202e\x1b") {
		t.Errorf("a path with characters that nobody sees: %v", r)
	}

	// Firestore has no answer to these, so neither yes nor no agrees with it.
	there := likeFirestoreObject{"open/x": likeFirestoreObject{"a": likeFirestoreSecret}}
	got := likeFirestoreDecides(t, dir, likeFirestoreCase("create what is there", nil, there, likeFirestoreOne("create", "open/x", likeFirestoreObject{"a": 1})),
		likeFirestoreCase("update what isn't", nil, there, likeFirestoreOne("update", "open/y", likeFirestoreObject{"a": 1})))
	for id, says := range got {
		if says != "can't ask" {
			t.Errorf("%s: %q, want can't ask", id, says)
		}
	}
}

// A file that isn't right is an error that names it and the line, and then nothing is reported.
func TestLikeFirestoreBadFiles(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	good := []string{`{"id":"g1","get":"open/a"}`, "", "# the second one", `{"id":"g2","get":"open/b"}`}
	goodAnswers := []string{`{"id":"g1","allowed":true,"at":"` + likeFirestoreAt + `"}`, `{"id":"g2","allowed":true,"at":"` + likeFirestoreAt + `","took":5}`}
	run := func(cases, answers []string) (likeFirestoreRun, string, string) {
		c, a := likeFirestoreFile(t, "cases.jsonl", strings.Join(cases, "\n")), likeFirestoreFile(t, "answers.jsonl", strings.Join(answers, "\r\n")+"\r\n")
		args := []string{"-cases", c, "-firestore", a, dir}
		if rand.IntN(2) == 0 {
			args = slices.Insert(args, 0, "-json")
		}
		return likeFirestoreRuns(t, args...), c, a
	}
	if r, _, _ := run(good, goodAnswers); r.err != nil {
		t.Fatalf("an empty line, a last line without its end, and what a program adds to an answer are fine: %v", r)
	}
	wrong := func(r likeFirestoreRun, file string, line int, what string) {
		t.Helper()
		if r.err == nil || r.stdout != "" || !strings.Contains(r.err.Error(), file) || !regexp.MustCompile(fmt.Sprintf(`\b%d\b`, line)).MatchString(strings.ReplaceAll(r.err.Error(), file, "")) {
			t.Errorf("%s: %v\nwant an error that names %s and line %d", what, r, file, line)
		}
	}
	for _, line := range []string{
		`{"id":"g1","get":"open/c"}`, // there twice
		`no json ` + likeFirestoreSecret, `{"id":"x","get":"open/a"`, `{"id":"x","get":"open/a"} {}`, `[]`, `null`, `"x"`,
		`{"get":"open/a"}`, `{"id":"","get":"open/a"}`, `{"id":7,"get":"open/a"}`,
		`{"id":"x"}`, `{"id":"x","writes":[]}`, `{"id":"x","get":"open/a","writes":[{"delete":"open/a"}]}`,
		`{"id":"x","writes":[{}]}`, `{"id":"x","writes":[{"data":{}}]}`, `{"id":"x","writes":[{"replace":"open/a","data":{}}]}`,
		`{"id":"x","writes":[{"delete":"open/a","create":"open/b","data":{}}]}`,
		`{"id":"x","writes":[{"create":"open/a"}]}`, `{"id":"x","writes":[{"update":"open/a","data":{}}]}`, `{"id":"x","writes":[{"delete":"open/a","data":{}}]}`,
		`{"id":"x","writes":[{"delete":"open/a"},{"create":"open/a","data":{}}]}`, `{"id":"x","get":"open/a","known":true}`,
		`{"id":"x","get":"open/a","claims":{"team":"` + likeFirestoreSecret + `"}}`, `{"id":"x","get":"open/a","document":{}}`,
		`{"id":"x","get":"open/a","auth":{}}`, `{"id":"x","get":"open/a","auth":{"uid":""}}`, `{"id":"x","get":"open/a","auth":"` + likeFirestoreSecret + `"}`,
		`{"id":"x","get":"open/a","documents":{"open/a":"` + likeFirestoreSecret + `"}}`, `{"id":"x","writes":[{"create":"open/a","data":"` + likeFirestoreSecret + `"}]}`,
	} {
		r, file, _ := run(append(slices.Clone(good), line), goodAnswers)
		wrong(r, file, 5, "the case "+line)
	}
	for _, line := range []string{
		`{"id":"g1","allowed":true,"at":"` + likeFirestoreAt + `"}`, `{"id":"g2","error":"x"}`, // there twice
		likeFirestoreSecret, `{"id":"x"`, `[]`, `null`, `{"allowed":true,"at":"` + likeFirestoreAt + `"}`, `{"id":"x"}`, `{"id":"x","allowed":null}`, `{"id":"x","allowed":"yes","at":"` + likeFirestoreAt + `"}`,
		`{"id":"x","allowed":true}`, `{"id":"x","allowed":true,"at":"yesterday"}`, `{"id":"x","allowed":true,"at":""}`,
	} {
		r, _, file := run(good, append(slices.Clone(goodAnswers), line))
		wrong(r, file, 3, "the answer "+line)
	}
	for _, none := range [][]string{{}, {"", "# none yet"}} {
		if r, file, _ := run(none, goodAnswers); r.err == nil || r.stdout != "" || !strings.Contains(r.err.Error(), file) {
			t.Errorf("a file without a case: %v, want an error that names it", r)
		}
	}
	if r, _, _ := run(good, nil); r.err != nil {
		t.Errorf("no answers at all: %v, want a report", r)
	}

	// A line can be long, and there can be many.
	long := likeFirestoreCase("long", nil, nil, likeFirestoreOne("create", "open/l", likeFirestoreObject{"a": likeFirestoreSecret + strings.Repeat("x", 3<<20)}))
	cases, answers := []likeFirestoreObject{long}, []likeFirestoreObject{likeFirestoreAnswer("long", true)}
	for i := range 3000 {
		id := fmt.Sprint("n", i)
		cases, answers = append(cases, likeFirestoreGet(id, likeFirestoreUser("alice"), likeFirestoreObject{"posts/p": likeFirestoreObject{"owner": "alice"}}, "posts/p")), append(answers, likeFirestoreAnswer(id, i != 2500))
	}
	began := time.Now()
	r := likeFirestoreRuns(t, "-json", "-cases", likeFirestoreFile(t, "c", likeFirestoreLines(t, cases...)), "-firestore", likeFirestoreFile(t, "a", likeFirestoreLines(t, answers...)), dir)
	if said := r.said(t); r.err != nil || said.Cases != 3001 || said.Agree != 3000 || said.Rest[0].ID != "n2500" {
		t.Errorf("3,001 cases: %v", r)
	}
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("3,001 cases take %v", took)
	}
}

func TestLikeFirestoreFlags(t *testing.T) {
	dir := likeFirestoreDir(t, likeFirestoreRules)
	c, a := likeFirestoreFile(t, "cases.jsonl", `{"id":"g1","get":"open/a"}`), likeFirestoreFile(t, "answers.jsonl", `{"id":"g1","allowed":true,"at":"`+likeFirestoreAt+`"}`)
	if r := likeFirestoreRuns(t, "-strict", "-cases", c, "-firestore", a, dir); r.err != nil || r.stdout != "1 cases: 1 agree, 0 now yes, 0 now no, 0 no answer, 0 can't ask, 0 known\n" {
		t.Fatalf("a case that agrees: %v", r)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	// A ruleset that wasn't imported doesn't say which path is what.
	own := filepath.Join(t.TempDir(), "own")
	if err := os.CopyFS(own, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(own, "paths.json")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		names string
		args  []string
	}{
		{"-cases", []string{"-firestore", a, dir}}, {"-firestore", []string{"-cases", c, dir}}, {"-cases", []string{"-cases", "", "-firestore", a, dir}},
		{"", []string{"-cases", c, "-firestore", a}}, {"", []string{"-cases", c, "-firestore", a, dir, dir}},
		{missing, []string{"-cases", missing, "-firestore", a, dir}}, {missing, []string{"-cases", c, "-firestore", missing, dir}},
		{missing, []string{"-cases", c, "-firestore", a, missing}}, {own, []string{"-cases", c, "-firestore", a, own}},
	} {
		if r := likeFirestoreRuns(t, bad.args...); r.err == nil || r.stdout != "" || !strings.Contains(r.err.Error(), bad.names) {
			t.Errorf("%v: want an error that names %q", r, bad.names)
		}
	}
	var out, errOut bytes.Buffer
	_ = rulesCmd(nil, &out, &errOut)
	docs, err := os.ReadFile("../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"the help of flyerbase rules": out.String() + errOut.String(), "docs/rules-firestore.md": string(docs)} {
		for _, word := range []string{"rules replay", "-cases", "-firestore", "-strict"} {
			if !strings.Contains(text, word) {
				t.Errorf("%s doesn't say %q", where, word)
			}
		}
	}
}

func TestLikeFirestoreDemo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	write := func(name, text string) {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const before = "allow update: if request.auth.uid == resource.data.owner"
	rules := strings.Replace(likeFirestoreRules, before, "allow update: if request.auth != null", 1)
	write("firestore.rules", rules)
	draft := likeFirestoreObject{"posts/p1": likeFirestoreObject{"owner": "alice", "title": "Yoga", "published": false}}
	title := likeFirestoreOne("update", "posts/p1", likeFirestoreObject{"title": "Hi"})
	write("cases.jsonl", likeFirestoreLines(t, likeFirestoreCase("owner-edits", likeFirestoreUser("alice"), draft, title), likeFirestoreCase("other-edits", likeFirestoreUser("bob"), draft, title),
		likeFirestoreGet("guest-reads-draft", nil, draft, "posts/p1"), likeFirestoreGet("owner-reads-draft", likeFirestoreUser("alice"), draft, "posts/p1")))
	write("answers.jsonl", likeFirestoreLines(t, likeFirestoreAnswer("owner-edits", true), likeFirestoreAnswer("other-edits", false), likeFirestoreAnswer("guest-reads-draft", false)))
	run := func(show bool, args ...string) likeFirestoreRun {
		var out bytes.Buffer
		r := likeFirestoreRun{args: args}
		r.err = rulesCmd(args, &out, &out)
		if r.stdout = out.String(); show {
			fmt.Printf("> flyerbase rules %s\n%s", strings.Join(args, " "), r.stdout)
			if r.err != nil {
				fmt.Printf("flyerbase rules: %v\n", r.err)
			}
		}
		return r
	}
	run(false, "import", "-out", "rules", "firestore.rules")
	fmt.Println("Somebody has changed the rules since Firestore was asked: who is signed in may edit. One case is new.")
	r := run(true, "replay", "-strict", "-cases", "cases.jsonl", "-firestore", "answers.jsonl", "rules")
	if want := "other-edits\tnow yes\nowner-reads-draft\tno answer\n4 cases: 2 agree, 1 now yes, 0 now no, 1 no answer, 0 can't ask, 0 known\n"; r.err == nil || r.stdout != want {
		t.Errorf("%v\nwant %q and an error", r, want)
	}
}
