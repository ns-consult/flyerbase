package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item import-people-again-and-keep-your-changes: flyerbase users
// import -keep-access, and what an import says about access with it and without it.

// importAgain is an environment that people are imported into, with the Firebase project that
// they come from.
type importAgain struct {
	*lookAfterPeople
	firebase string
}

func newImportAgain(t *testing.T) *importAgain {
	t.Helper()
	return &importAgain{newLookAfterPeople(t), "fb-" + lookAfterWord(6)}
}

// twin is another environment with the same people in it.
func (w *importAgain) twin(env string) *importAgain {
	w.t.Helper()
	o := &importAgain{w.other(w.project, env), w.firebase}
	st, err := w.js.Stream(w.t.Context(), w.name())
	if err != nil {
		w.t.Fatal(err)
	}
	from, to := subject.AuthFilter(w.project, w.env), subject.AuthFilter(w.project, env)
	from, to = strings.TrimSuffix(from, ">"), strings.TrimSuffix(to, ">")
	for seq := uint64(1); seq <= w.events(); seq++ {
		m, err := st.GetMsg(w.t.Context(), seq)
		if err != nil {
			w.t.Fatal(err)
		}
		if _, err := w.js.Publish(w.t.Context(), to+strings.TrimPrefix(m.Subject, from), m.Data); err != nil {
			w.t.Fatal(err)
		}
	}
	return o
}

// exported is a person in what firebase auth:export writes.
type exported map[string]any

// attributes are custom claims as an export has them: as text, spaced as whoever set them wrote
// it, and with the keys in any order.
func attributes(claims map[string]any) string {
	var text func(v any) string
	text = func(v any) string {
		var parts []string
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				parts = append(parts, text(k)+": "+text(x))
			}
			return "{ " + strings.Join(parts, ", ") + " }"
		case []any:
			for _, x := range v {
				parts = append(parts, text(x))
			}
			return "[" + strings.Join(parts, " ,") + "]"
		}
		b, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	return text(claims)
}

func (w *importAgain) file(people ...exported) string {
	w.t.Helper()
	b, err := json.Marshal(map[string]any{"users": people})
	if err != nil {
		w.t.Fatal(err)
	}
	file := filepath.Join(w.t.TempDir(), "users.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		w.t.Fatal(err)
	}
	return file
}

// imports runs an import with these flags, each anywhere among the rest.
func (w *importAgain) imports(file string, flags ...string) (string, error) {
	w.t.Helper()
	args := []string{"import", file}
	for _, f := range append(flags, "-firebase-project="+w.firebase) {
		args = slices.Insert(args, rand.IntN(len(args)+1), f)
	}
	return w.run(args...)
}

// imported is what an import prints, which has to succeed.
func (w *importAgain) imported(file string, flags ...string) string {
	w.t.Helper()
	out, err := w.imports(file, flags...)
	if err != nil {
		w.t.Fatalf("flyerbase users import %q: %v, after %q", flags, err, out)
	}
	return out
}

// importSays is what an import says for a program.
type importSays struct {
	DryRun    bool     `json:"dryRun"`
	Created   []string `json:"created"`
	Updated   []string `json:"updated"`
	Unchanged int      `json:"unchanged"`
	Conflicts []struct {
		UID string `json:"uid"`
	} `json:"conflicts"`
	Access []json.RawMessage `json:"access"`
}

// says reads the one JSON object that an import prints with -json.
func (w *importAgain) says(out string) importSays {
	w.t.Helper()
	d := json.NewDecoder(strings.NewReader(out))
	var s importSays
	if err := d.Decode(&s); err != nil {
		w.t.Fatalf("an import with -json prints %q: %v", out, err)
	}
	if _, err := d.Token(); err != io.EOF {
		w.t.Errorf("an import with -json prints more than one JSON value: %q", out)
	}
	if s.Access == nil {
		w.t.Fatalf("an import with -json prints %q, want the list access in it, and [] if it is empty", out)
	}
	return s
}

// access is what is to be said about one person.
type access struct {
	uid      string
	disabled *bool // whether they get blocked, nil if that stays
	from, to []string
	roles    bool // whether these are different
	claims   bool // whether other claims are
}

// line is that for people.
func (a access) line() string {
	var parts []string
	if a.disabled != nil && *a.disabled {
		parts = append(parts, "blocked")
	} else if a.disabled != nil {
		parts = append(parts, "let back in")
	}
	if a.roles {
		list := func(roles []string) string {
			if len(roles) == 0 {
				return "none"
			}
			return strings.Join(roles, ", ")
		}
		parts = append(parts, "roles "+list(a.from)+" -> "+list(a.to))
	}
	if a.claims {
		parts = append(parts, "other claims")
	}
	return "  access " + a.uid + ": " + strings.Join(parts, "; ")
}

// object is that for a program.
func (a access) object() map[string]any {
	list := func(roles []string) []any {
		out := []any{}
		for _, r := range roles {
			out = append(out, r)
		}
		return out
	}
	o := map[string]any{"uid": a.uid}
	if a.disabled != nil {
		o["disabled"] = *a.disabled
	}
	if a.roles {
		o["roles"] = map[string]any{"from": list(a.from), "to": list(a.to)}
	}
	if a.claims {
		o["claims"] = true
	}
	return o
}

// lines checks what an import for people says about access: right after its first line, and
// nowhere else. It returns the lines after that.
func (w *importAgain) lines(out string, want []access) []string {
	w.t.Helper()
	first, rest, _ := strings.Cut(out, "\n")
	if !strings.Contains(first, "imported: ") && !strings.Contains(first, "would import: ") {
		w.t.Fatalf("the first line is %q, want the counts", first)
	}
	var lines []string
	for _, a := range want {
		lines = append(lines, a.line())
	}
	var got []string
	for l := range strings.Lines(rest) {
		got = append(got, strings.TrimSuffix(l, "\n"))
	}
	for i, l := range lines {
		if i >= len(got) || got[i] != l {
			at := "nothing"
			if i < len(got) {
				at = fmt.Sprintf("%q", got[i])
			}
			w.t.Fatalf("line %d about access is %s, want %q. All of it:\n%.3000s", i+1, at, l, out)
		}
	}
	for _, l := range got[len(lines):] {
		if strings.HasPrefix(l, "  access ") {
			w.t.Errorf("there is a line more about access than %d: %q", len(lines), l)
		}
	}
	return got[len(lines):]
}

// objects checks what an import says about access for a program.
func (w *importAgain) objects(s importSays, want []access) {
	w.t.Helper()
	if len(s.Access) != len(want) {
		w.t.Errorf("access has %d people with -json, want %d", len(s.Access), len(want))
	}
	for i, raw := range s.Access[:min(len(s.Access), len(want))] {
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			w.t.Fatalf("access has %s: %v", raw, err)
		}
		if o := want[i].object(); !reflect.DeepEqual(got, o) {
			b, _ := json.Marshal(o)
			w.t.Fatalf("person %d in access is %s with -json, want %s", i+1, raw, b)
		}
	}
}

// record is somebody's record with its numbers as they are written.
func (w *importAgain) record(uid string) map[string]any {
	w.t.Helper()
	ev, _ := w.last(uid)
	d := json.NewDecoder(bytes.NewReader(ev.Data))
	d.UseNumber()
	var r map[string]any
	if err := d.Decode(&r); err != nil {
		w.t.Fatal(err)
	}
	return r
}

// splitAccess takes somebody's access out of their record. What says nothing isn't there.
func splitAccess(r map[string]any) (access, rest map[string]any) {
	access, rest = map[string]any{}, maps.Clone(r)
	for _, k := range []string{"disabled", "roles", "claims"} {
		v := reflect.ValueOf(rest[k])
		if v.IsValid() && !v.IsZero() && (v.Kind() == reflect.Bool || v.Len() > 0) {
			access[k] = rest[k]
		}
		delete(rest, k)
	}
	return access, rest
}

// links are whose each provider's account is, by the end of the link's subject.
func (w *importAgain) links() map[string]string {
	w.t.Helper()
	st, err := w.js.Stream(w.t.Context(), w.name())
	if err != nil {
		w.t.Fatal(err)
	}
	prefix := strings.TrimSuffix(subject.AuthFilter(w.project, w.env), ">") + "link."
	info, err := st.Info(w.t.Context(), jetstream.WithSubjectFilter(prefix+">"))
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]string{}
	for s := range info.State.Subjects {
		m, err := st.GetLastMsgForSubject(w.t.Context(), s)
		if err != nil {
			w.t.Fatal(err)
		}
		var ev struct {
			Data struct {
				UID string `json:"uid"`
			} `json:"data"`
		}
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			w.t.Fatal(err)
		}
		out[strings.TrimPrefix(s, prefix)] = ev.Data.UID
	}
	return out
}

// theirs records whose a provider's account is, as a sign-in with it does.
func (w *importAgain) theirs(uid, issuer, sub string) {
	w.t.Helper()
	if _, err := w.js.Publish(w.t.Context(), subject.AuthLink(w.project, w.env, issuer, sub), w.message(event.IdentityLinked, uid, lookAfterRecord{"uid": uid})); err != nil {
		w.t.Fatal(err)
	}
}

const (
	importGoogle = "https://accounts.google.com"
	importTokens = "https://securetoken.google.com/"
)

// crowd is people with each way in which their access here and in an export can differ, and
// what an import of that export does to them.
type crowd struct {
	here    []lookAfterRecord
	links   [][3]string // issuer, sub and uid of the accounts that are linked
	export  []exported
	changes []access // what it changes about anybody's access
	fresh   []string // who is new
	profile []string // about whom it changes something else
	updated []string // about whom it changes anything
}

func makeCrowd(firebase string) *crowd {
	c := &crowd{}
	a, b, x := "r-"+lookAfterWord(4), "s-"+lookAfterWord(4), "Z"+lookAfterWord(3)
	roles := []struct {
		here, there []any
		from, to    []string
		changed     bool
	}{
		{nil, nil, nil, nil, false},
		{nil, []any{}, nil, nil, false},
		{[]any{a}, []any{a}, nil, nil, false},
		{[]any{b, a}, []any{a, b}, nil, nil, false},          // in another order
		{[]any{a, b, a}, []any{b, a, b, b}, nil, nil, false}, // more than once
		{nil, []any{b, a, x}, nil, []string{x, a, b}, true},
		{[]any{b, a}, nil, []string{a, b}, nil, true},
		{[]any{b, a}, []any{a}, []string{a, b}, []string{a}, true},
		{[]any{a}, []any{x, a, x}, []string{a}, []string{x, a}, true},
		{[]any{a}, []any{b}, []string{a}, []string{b}, true},
		{[]any{a}, []any{strings.ToUpper(a)}, []string{a}, []string{strings.ToUpper(a)}, true},
	}
	deep := func(last ...any) map[string]any {
		return map[string]any{"team": "t" + a, "level": 3.5, "in": map[string]any{"list": append([]any{nil, true}, last...), "z": "", "a": 0}}
	}
	claims := []struct {
		here, there map[string]any
		changed     bool
	}{
		{nil, nil, false},
		{deep("x"), deep("x"), false},
		{map[string]any{}, nil, false}, // no claims either way
		{nil, map[string]any{}, false},
		{nil, map[string]any{"beta": false}, true},
		{map[string]any{"beta": nil}, nil, true},
		{map[string]any{"beta": true}, map[string]any{"beta": "true"}, true},
		{deep("x"), deep("y"), true},
		{deep("x"), deep("x", "x"), true},
		{deep("x", "y"), deep("y", "x"), true},
		{map[string]any{"one": 1, "two": 2}, map[string]any{"one": 1}, true},
		{map[string]any{"one": 1}, map[string]any{"one": 1, "two": 2}, true},
	}
	no, yes := false, true
	blocks := []struct {
		here, there bool
		changed     *bool
	}{{false, false, nil}, {true, true, nil}, {false, true, &yes}, {true, false, &no}}
	turn := rand.IntN(4)
	for i, r := range roles {
		for j, cl := range claims {
			block := blocks[(i+j+turn)%len(blocks)]
			uid := lookAfterID() + "-" + lookAfterWord(6)
			mail := uid + "@example.com"
			links := []any{map[string]any{"issuer": importTokens + firebase, "sub": uid}}
			h := lookAfterRecord{"uid": uid, "anonymous": false, "email": mail, "displayName": "N " + uid, "createdAt": "2026-01-02T03:04:05Z", "providers": links}
			e := exported{"localId": uid, "email": mail, "displayName": "N " + uid, "createdAt": "1700000000000"}
			if block.there || rand.IntN(2) == 0 {
				e["disabled"] = block.there
			}
			if block.here {
				h["disabled"] = true
			}
			if r.here != nil {
				h["roles"] = r.here
			}
			if cl.here != nil {
				h["claims"] = cl.here
			}
			if attrs := maps.Clone(cl.there); r.there != nil || attrs != nil {
				if attrs == nil {
					attrs = map[string]any{}
				}
				if r.there != nil {
					attrs["roles"] = r.there
				}
				e["customAttributes"] = attributes(attrs)
			}
			own := map[string]any{"issuer": importGoogle, "sub": "own" + uid} // an account that they linked here
			other := true                                                     // whether something else about them changes as well
			switch rand.IntN(16) {
			case 0:
				e["displayName"] = "New " + uid
			case 1:
				e["email"] = "new-" + mail
			case 2:
				e["emailVerified"] = true
			case 3:
				e["providerUserInfo"] = []any{map[string]any{"providerId": "google.com", "rawId": "g" + uid}}
			case 4: // they came by themselves, before any import
				delete(h, "providers")
				links = nil
			case 5: // and without saying who they are
				h["anonymous"] = true
				delete(h, "email")
			case 6: // what the export doesn't have goes
				delete(e, "displayName")
			case 7:
				delete(e, "email")
				e["phoneNumber"] = "+15550100"
			case 8:
				h["anonymous"] = true
				delete(h, "email")
				delete(e, "email")
				e["phoneNumber"] = "+15550100"
			case 9: // the export doesn't say who they are any more
				delete(e, "email")
			case 10, 11: // the export doesn't know of it, and it stays
				links = [][]any{{links[0], own}, {own, links[0]}}[rand.IntN(2)]
				other = false
			case 12: // nor that they have another one there
				links = append(links, own)
				e["providerUserInfo"] = []any{map[string]any{"providerId": "google.com", "rawId": "g" + uid}, map[string]any{"providerId": "apple.com", "rawId": "a" + uid}}
			default:
				other = false
			}
			if links != nil {
				h["providers"] = links
			}
			c.here = append(c.here, h)
			for _, l := range links {
				c.links = append(c.links, [3]string{l.(map[string]any)["issuer"].(string), l.(map[string]any)["sub"].(string), uid})
			}
			c.export = append(c.export, e)
			if ch := (access{uid: uid, disabled: block.changed, from: r.from, to: r.to, roles: r.changed, claims: cl.changed}); ch.disabled != nil || ch.roles || ch.claims {
				c.changes = append(c.changes, ch)
			}
			if other {
				c.profile = append(c.profile, uid)
			}
			if other || block.changed != nil || cl.changed || len(r.here)+len(r.there) > 0 && !reflect.DeepEqual(r.here, r.there) {
				c.updated = append(c.updated, uid)
			}
			if j%5 == 2 { // somebody new among them, with the same access
				n := maps.Clone(e)
				n["localId"], n["email"] = "new-"+uid, "b-"+mail
				delete(n, "providerUserInfo")
				delete(n, "phoneNumber")
				c.export = append(c.export, n)
				c.fresh = append(c.fresh, "new-"+uid)
			}
		}
	}
	return c
}

// arrive puts everybody of a crowd here, in any order.
func (w *importAgain) arrive(c *crowd) {
	w.t.Helper()
	for _, i := range rand.Perm(len(c.here)) {
		w.put(event.UserCreated, c.here[i])
	}
	for _, l := range c.links {
		w.theirs(l[2], l[0], l[1])
	}
}

// counts checks what an import says about how many people it changes, and who they are.
func (w *importAgain) counts(s importSays, dry bool, created, updated []string, unchanged, conflicts int) {
	w.t.Helper()
	if s.DryRun != dry || !slices.Equal(s.Created, created) || !slices.Equal(s.Updated, updated) || s.Unchanged != unchanged || len(s.Conflicts) != conflicts {
		w.t.Errorf("an import (-dry-run %t) says dryRun %t, created %d, updated %d, unchanged %d and conflicts %d, want %d created, %d updated, %d unchanged and %d conflicts. Updated are\n%q\nwant\n%q",
			dry, s.DryRun, len(s.Created), len(s.Updated), s.Unchanged, len(s.Conflicts), len(created), len(updated), unchanged, conflicts, s.Updated, updated)
	}
}

// firstLine is what an import for people begins with.
func firstLine(verb string, created, updated, unchanged, conflicts int) string {
	return fmt.Sprintf("%s: %d created, %d updated, %d unchanged, %d conflicts\n", verb, created, updated, unchanged, conflicts)
}

// An import says whose access it changes, and how: the dry run before it, and the import
// itself, for people and for a program.
func TestImportAgainSaysWhoseAccessChanges(t *testing.T) {
	w := newImportAgain(t)
	c := makeCrowd(w.firebase)
	w.arrive(c)
	same := len(c.here) - len(c.updated)
	twin := w.twin("twin")
	file, before := w.file(c.export...), w.events()

	out := w.imported(file, "-dry-run")
	if want := firstLine("would import", len(c.fresh), len(c.updated), same, 0); !strings.HasPrefix(out, want) {
		t.Errorf("a dry run says %.200q, want %q first", out, want)
	}
	w.lines(out, c.changes)
	s := w.says(w.imported(file, "-dry-run", "-json"))
	w.counts(s, true, c.fresh, c.updated, same, 0)
	w.objects(s, c.changes)
	if n := w.events(); n != before {
		t.Fatalf("a dry run writes %d events", n-before)
	}

	out = twin.imported(file)
	if want := firstLine("imported", len(c.fresh), len(c.updated), same, 0); !strings.HasPrefix(out, want) {
		t.Errorf("an import says %.200q, want %q first", out, want)
	}
	twin.lines(out, c.changes)
	s = w.says(w.imported(file, "-json"))
	w.counts(s, false, c.fresh, c.updated, same, 0)
	w.objects(s, c.changes)

	// It did what it said, so there is nothing more to say.
	s = w.says(w.imported(file, "-json"))
	w.counts(s, false, []string{}, []string{}, len(c.export), 0)
	w.objects(s, nil)
	twin.lines(twin.imported(file, "-dry-run"), nil)
}

// With -keep-access the import leaves everybody's access as it is, and does all the rest that
// it does without the flag.
func TestImportAgainKeepsAccess(t *testing.T) {
	w := newImportAgain(t)
	c := makeCrowd(w.firebase)
	w.arrive(c)
	was := map[string]map[string]any{}
	for _, h := range c.here {
		was[h["uid"].(string)] = w.record(h["uid"].(string))
	}
	without := w.twin("without")
	file, before := w.file(c.export...), w.events()

	same := len(c.here) - len(c.profile)
	out := w.imported(file, "-keep-access", "-dry-run")
	if want := firstLine("would import", len(c.fresh), len(c.profile), same, 0); !strings.HasPrefix(out, want) {
		t.Errorf("a dry run with -keep-access says %.200q, want %q first", out, want)
	}
	w.lines(out, nil)
	s := w.says(w.imported(file, "-dry-run", "-json", "-keep-access"))
	w.counts(s, true, c.fresh, c.profile, same, 0)
	w.objects(s, nil)
	if n := w.events(); n != before {
		t.Fatalf("a dry run with -keep-access writes %d events", n-before)
	}
	s = w.says(w.imported(file, "-json", "-keep-access"))
	w.counts(s, false, c.fresh, c.profile, same, 0)
	w.objects(s, nil)
	without.imported(file)

	for _, e := range c.export {
		uid := e["localId"].(string)
		ev, _ := w.last(uid)
		access, rest := splitAccess(w.record(uid))
		plain, plainRest := splitAccess(without.record(uid))
		want := event.UserUpdated
		if old, here := was[uid]; here {
			oldAccess, _ := splitAccess(old)
			if !reflect.DeepEqual(access, oldAccess) {
				t.Errorf("-keep-access makes the access of %s %v, want it as it was: %v", uid, access, oldAccess)
			}
			if !slices.Contains(c.profile, uid) {
				want = event.UserCreated // the event that they arrived with
			}
		} else {
			want = event.UserCreated
			if !reflect.DeepEqual(access, plain) {
				t.Errorf("somebody new, %s, comes in with -keep-access with %v, want what the export has: %v", uid, access, plain)
			}
		}
		if ev.Type != want {
			t.Errorf("the last event of %s is %s, want %s", uid, ev.Type, want)
		}
		if (rest["upgradedAt"] == nil) != (plainRest["upgradedAt"] == nil) {
			t.Errorf("of %s, upgradedAt is %v with -keep-access and %v without", uid, rest["upgradedAt"], plainRest["upgradedAt"])
		}
		delete(rest, "upgradedAt")
		delete(plainRest, "upgradedAt")
		if !reflect.DeepEqual(rest, plainRest) {
			t.Errorf("-keep-access leaves the rest of %s as\n%v\nwithout it there is\n%v", uid, rest, plainRest)
		}
	}
	if a, b := w.links(), without.links(); !maps.Equal(a, b) || len(a) < len(c.export) {
		t.Errorf("with -keep-access there are %d links to accounts, and without %d, want the same ones for all %d people", len(a), len(b), len(c.export))
	}

	// An import after that leaves everybody's access as well, also of those whom the first one
	// brought in.
	var again []exported
	var all int
	for _, e := range c.export {
		n := maps.Clone(e)
		blocked, _ := e["disabled"].(bool)
		n["disabled"], n["customAttributes"] = !blocked, attributes(map[string]any{"roles": []any{"another"}, "another": all})
		again = append(again, n)
		all++
	}
	written := w.events()
	s = w.says(w.imported(w.file(again...), "-keep-access", "-json"))
	w.counts(s, false, []string{}, []string{}, all, 0)
	w.objects(s, nil)
	if n := w.events(); n != written {
		t.Errorf("an import with -keep-access, of an export that has other access only, writes %d events", n-written)
	}

	// Without it everybody is what the import has always made of them.
	here := map[string]lookAfterRecord{}
	for _, h := range c.here {
		here[h["uid"].(string)] = h
	}
	for _, e := range c.export {
		uid := e["localId"].(string)
		got := said(without.record(uid))
		if got["upgradedAt"] != nil {
			got["upgradedAt"] = true
		}
		if want := without.becomes(here[uid], e); !reflect.DeepEqual(got, want) {
			t.Errorf("without -keep-access %s becomes\n%v\nwant, as ever,\n%v", uid, got, want)
		}
	}
}

// becomes is what an import without -keep-access has always made of the record of somebody who
// is here, or of nobody: what the export has goes over what is here, but for when they came, and
// each way to sign in is added to theirs. The time of an upgrade is a yes.
func (w *importAgain) becomes(here lookAfterRecord, e exported) map[string]any {
	w.t.Helper()
	text := func(k string) string { s, _ := e[k].(string); return s }
	accounts, _ := e["providerUserInfo"].([]any)
	r := map[string]any{"uid": e["localId"], "createdAt": "2023-11-14T22:13:20Z"}
	anonymous := text("email") == "" && text("phoneNumber") == "" && len(accounts) == 0
	var links []any
	if here != nil {
		r["createdAt"] = here["createdAt"]
		links, _ = here["providers"].([]any)
		was, _ := here["anonymous"].(bool)
		r["upgradedAt"] = was && !anonymous
		anonymous = was && anonymous
	}
	links = slices.Clone(links)
	add := func(issuer, sub string) {
		if l := (map[string]any{"issuer": issuer, "sub": sub}); !slices.ContainsFunc(links, func(x any) bool { return reflect.DeepEqual(x, l) }) {
			links = append(links, l)
		}
	}
	add(importTokens+w.firebase, text("localId"))
	for _, a := range accounts {
		add(map[string]string{"google.com": importGoogle, "apple.com": "https://appleid.apple.com"}[a.(map[string]any)["providerId"].(string)], a.(map[string]any)["rawId"].(string))
	}
	r["anonymous"], r["providers"], r["email"], r["displayName"], r["emailVerified"], r["disabled"] = anonymous, links, text("email"), text("displayName"), e["emailVerified"], e["disabled"]
	if text("customAttributes") != "" {
		claims := map[string]any{}
		d := json.NewDecoder(strings.NewReader(text("customAttributes")))
		d.UseNumber()
		if err := d.Decode(&claims); err != nil {
			w.t.Fatal(err)
		}
		r["roles"] = claims["roles"]
		delete(claims, "roles")
		r["claims"] = claims
	}
	return said(r)
}

// said is a record without what says nothing in it: no, none and an empty text.
func said(r map[string]any) map[string]any {
	r = maps.Clone(r)
	maps.DeleteFunc(r, func(_ string, v any) bool {
		is := reflect.ValueOf(v)
		return !is.IsValid() || is.IsZero() || (is.Kind() == reflect.Map || is.Kind() == reflect.Slice) && is.Len() == 0
	})
	return r
}

// oneHere is a person who is here, with this access.
func (w *importAgain) oneHere(uid string, access lookAfterRecord) lookAfterRecord {
	w.t.Helper()
	r := lookAfterRecord{"uid": uid, "anonymous": false, "email": "a-" + uid + "@example.com", "displayName": "Here", "createdAt": "2026-01-02T03:04:05Z"}
	maps.Copy(r, access)
	w.put(event.UserCreated, r)
	return r
}

// Whoever the import passes over keeps their access, so nothing is said about it. It says what
// it changes about everybody else, however many they are, and then the rest as ever.
func TestImportAgainPassesSomePeopleOver(t *testing.T) {
	w := newImportAgain(t)
	taken := lookAfterWord(9)
	w.theirs("somebody", importGoogle, taken)
	w.oneHere("somebody", nil)
	const people, few = 1040, 40
	var export []exported
	var want []access
	var conflicts []string
	yes := true
	for i := range people {
		uid := fmt.Sprintf("%s-%d", lookAfterWord(5), i)
		e := exported{"localId": uid, "disabled": true, "customAttributes": attributes(map[string]any{"roles": []string{"r"}})}
		here := lookAfterRecord{"uid": uid, "anonymous": false, "displayName": "Here", "createdAt": "2026-01-02T03:04:05Z"}
		switch i % 31 {
		case 7:
			here["claims"] = map[string]any{"a": 1}
			e["providerUserInfo"] = []any{map[string]any{"providerId": "google.com", "rawId": taken}}
			conflicts = append(conflicts, "  conflict "+uid+": "+importGoogle+" "+taken+" is linked to user somebody")
		default:
			want = append(want, access{uid: uid, disabled: &yes, to: []string{"r"}, roles: true})
		}
		export = append(export, e)
		if _, err := w.js.PublishAsync(subject.AuthUser(w.project, w.env, uid), w.message(event.UserCreated, uid, here)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-w.js.PublishAsyncComplete():
	case <-time.After(15 * time.Second):
		t.Fatal("the people aren't here after 15 s")
	}
	export = append(export, exported{"localId": "a/b", "disabled": true})
	conflicts = append(conflicts, "  conflict a/b: uid must be 1 to 128 characters with no /")
	for _, i := range []int{3, 11} {
		export[i]["passwordHash"] = "aGFzaA=="
		export[i]["providerUserInfo"] = []any{map[string]any{"providerId": "password", "rawId": "x"}, map[string]any{"providerId": "phone"}}
	}
	imports := func(file string, conflicts int, flags ...string) string {
		t.Helper()
		out, err := w.imports(file, flags...)
		if err == nil {
			t.Errorf("an import with %q that passes %d people over succeeds, want an error as ever", flags, conflicts)
		}
		return out
	}

	file := w.file(export...)
	rest := append(slices.Clone(conflicts), "password hashes not imported: 2 (these users keep signing in through Firebase)",
		"provider links not imported: password 2", "provider links not imported: phone 2")
	if got := w.lines(imports(file, len(conflicts), "-dry-run"), want); !slices.Equal(got, rest) {
		t.Errorf("after what it says about access an import says\n%s\nwant, as ever,\n%s", strings.Join(got, "\n"), strings.Join(rest, "\n"))
	}
	s := w.says(imports(file, len(conflicts), "-dry-run", "-json"))
	if len(s.Conflicts) != len(conflicts) {
		t.Errorf("an import with -json says %d conflicts, want %d", len(s.Conflicts), len(conflicts))
	}
	w.objects(s, want)

	file = w.file(append(export[:few:few], export[people])...)
	w.objects(w.says(imports(file, 3, "-json", "-keep-access")), nil)
	w.objects(w.says(imports(file, 3, "-json")), want[:few-2])
	if r := w.record(export[7]["localId"].(string)); r["disabled"] != nil || r["roles"] != nil || r["claims"] == nil {
		t.Errorf("somebody whom the import passes over is %v now", r)
	}
}

// Roles are what the import makes of them: a list of strings. Anything else stays one of the
// other claims.
func TestImportAgainRolesThatAreNone(t *testing.T) {
	w := newImportAgain(t)
	var export []exported
	var want []access
	for i, roles := range []any{"r", []any{"r", 1}, []any{}, map[string]any{"r": true}, nil} {
		uid := fmt.Sprintf("u%d", i)
		w.oneHere(uid, lookAfterRecord{"roles": []any{"r"}})
		export = append(export, exported{"localId": uid, "customAttributes": attributes(map[string]any{"roles": roles})})
		want = append(want, access{uid: uid, from: []string{"r"}, roles: true, claims: i != 2})
	}
	file := w.file(export...)
	w.lines(w.imported(file, "-dry-run"), want)
	w.objects(w.says(w.imported(file, "-json")), want)
}

// Claims stay as they are stored with -keep-access, also a number that has more digits than a
// float64 holds.
func TestImportAgainKeepsNumbers(t *testing.T) {
	w := newImportAgain(t)
	big := fmt.Sprintf("9%018d", rand.Int64N(1e18))
	claims := map[string]any{"account": json.Number(big), "small": json.Number("0.1"), "in": []any{map[string]any{"n": json.Number("-" + big)}}}
	w.oneHere("ana", lookAfterRecord{"claims": claims, "roles": []any{"r"}})
	file := w.file(exported{"localId": "ana", "displayName": "Ana", "customAttributes": attributes(map[string]any{"other": 1})})
	w.imported(file, "-keep-access")
	r := w.record("ana")
	if !reflect.DeepEqual(r["claims"], claims) {
		t.Errorf("-keep-access makes the claims %v, want them as they were: %v", r["claims"], claims)
	}
	if r["displayName"] != "Ana" {
		t.Errorf("the name is %v after an import that has Ana", r["displayName"])
	}
}

// People choose neither their ids nor their roles, but whoever does can put anything into them.
// What would steer a terminal is spelled, as everywhere in flyerbase users, and that changes
// neither the order of roles nor which of them are the same.
func TestImportAgainSpellsWhatSteersATerminal(t *testing.T) {
	w := newImportAgain(t)
	var steers []rune
	for r := rune(1); r < 0xffff; r++ {
		if unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control, unicode.Zl, unicode.Zp) {
			steers = append(steers, r)
		}
	}
	spelled := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if slices.Contains(steers, r) {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	u, r := lookAfterWord(4), lookAfterWord(4)
	uids := []string{"u\x1b[2J\n%d\u009b" + u}
	for part := range slices.Chunk(steers, 30) { // an id has at most 128 bytes
		uids = append(uids, u+string(part))
	}
	all := "a" + string(steers) + "z"
	// By their bytes, and not by how they are spelled: \u0009 would come after z then.
	from, to := []string{"r\r\u202e%s\u2028" + r}, []string{"\t" + r, "!" + r, `\u0009` + r, all, "r\r\u202e%s\u2028" + r, "z\n", "\u202e" + r}
	var export []exported
	var said, want []access
	for _, uid := range uids {
		w.oneHere(uid, lookAfterRecord{"roles": []any{from[0]}})
		there := slices.Clone(to)
		rand.Shuffle(len(there), func(i, j int) { there[i], there[j] = there[j], there[i] })
		export = append(export, exported{"localId": uid, "customAttributes": attributes(map[string]any{"roles": there})})
		want = append(want, access{uid: uid, roles: true, from: from, to: to})
		line := access{uid: spelled(uid), roles: true, from: []string{spelled(from[0])}}
		for _, x := range to {
			line.to = append(line.to, spelled(x))
		}
		said = append(said, line)
	}
	file := w.file(export...)
	w.lines(w.imported(file, "-dry-run"), said)
	w.objects(w.says(w.imported(file, "-json")), want)
}

// What somebody else changes about a person's access while the import is at work isn't lost
// with -keep-access, whichever two of its messages it lands between, nor if they go on changing it.
func TestImportAgainMeanwhile(t *testing.T) {
	w := newImportAgain(t)
	for what, change := range map[string]func(n int) map[string]any{
		"blocks them": func(n int) map[string]any { return map[string]any{"disabled": n%2 == 1} },
		"sets a role": func(n int) map[string]any { return map[string]any{"roles": []any{"new", fmt.Sprint(n)}} },
		"sets a claim": func(n int) map[string]any {
			return map[string]any{"claims": map[string]any{"a": 1.5, "b": fmt.Sprint(n)}}
		},
		"changes all of it": func(n int) map[string]any {
			return map[string]any{"disabled": n%2 == 1, "roles": []any{fmt.Sprint(n)}, "claims": map[string]any{"n": fmt.Sprint(n)}}
		},
	} {
		for _, on := range []bool{false, true} { // whether they go on
			landed := 0
			for nth := 1; ; nth++ {
				if nth > 60 {
					t.Fatalf("somebody else %s before each of 60 messages, and the import hasn't written yet", what)
				}
				uid := fmt.Sprintf("u%d-%s", nth, lookAfterWord(4))
				is := map[string]any(w.oneHere(uid, lookAfterRecord{"roles": []any{"r"}, "claims": map[string]any{"a": 1.5}}))
				seq, times := w.events(), 0
				url := lookAfterProxy(t, w.url, func(n int) {
					if n < nth || n > nth && !on || n > nth+40 {
						return
					}
					next := maps.Clone(is)
					maps.Copy(next, change(times+1))
					if s, done := w.putAfter(seq, event.UserUpdated, next); done {
						seq, is, times = s, next, times+1
					}
				})
				file := w.file(exported{"localId": uid, "displayName": "Name", "customAttributes": attributes(map[string]any{"roles": []string{"theirs"}})})
				out, err := w.runAt(url, "import", file, "-firebase-project="+w.firebase, "-keep-access")
				_, got := w.last(uid)
				gotAccess, _ := splitAccess(got)
				if want, _ := splitAccess(is); !reflect.DeepEqual(gotAccess, want) {
					t.Errorf("somebody else %s from message %d of an import with -keep-access on, %d times (%v), and the person's access is %v then, want %v", what, nth, times, err, gotAccess, want)
				}
				if err == nil && got["displayName"] != "Name" {
					t.Errorf("an import with -keep-access succeeds and leaves the name %v", got["displayName"])
				}
				if times == 0 { // the import had written before that
					if err != nil {
						t.Fatalf("an import with -keep-access: %q, %v", out, err)
					}
					break
				}
				landed++
			}
			if landed < 2 {
				t.Errorf("the import sends %d messages up to its write, want one that reads and one that writes", landed)
			}
		}
	}
}

// Nobody comes back who was deleted here, before an import or while it is at work, with the flag
// and without it. What the import says about them, and whether it goes on, is open.
func TestImportAgainBringsNobodyBack(t *testing.T) {
	w := newImportAgain(t)
	for _, flags := range [][]string{{"-keep-access"}, {"-keep-access=false"}, {"-keep-access", "-json"}, {"-keep-access", "-dry-run"}} {
		for nth := 0; ; nth++ {
			if nth > 60 {
				t.Fatal("somebody was deleted before each of 60 messages, and the import hasn't written yet")
			}
			uid := fmt.Sprintf("u%d-%s", nth, lookAfterWord(4))
			w.oneHere(uid, lookAfterRecord{"roles": []any{"r"}})
			w.theirs(uid, importTokens+w.firebase, uid)
			seq, deleted := w.events()-1, false
			remove := func() {
				_, deleted = w.putAfter(seq, event.UserDeleted, lookAfterRecord{"uid": uid, "deletedAt": "2026-12-01T10:00:00Z"})
			}
			if nth == 0 {
				remove()
			}
			url := lookAfterProxy(t, w.url, func(n int) {
				if n == nth {
					remove()
				}
			})
			file := w.file(exported{"localId": uid, "displayName": "Back", "customAttributes": attributes(map[string]any{"roles": []string{"r"}})})
			out, err := w.runAt(url, slices.Concat([]string{"import", file, "-firebase-project=" + w.firebase}, flags)...)
			if !deleted { // the import had written before that, or sent its last message
				if err != nil {
					t.Fatalf("an import with %q of somebody who is here: %q, %v", flags, out, err)
				}
				break
			}
			if ev, r := w.last(uid); ev.Type != event.UserDeleted {
				t.Errorf("somebody is deleted before message %d of an import with %q (0: before all of it), which says %q and %v, and then they are here again: %s %v", nth, flags, out, err, ev.Type, r)
			}
		}
	}
}

// The flag is one of the import only, may stand anywhere, and can be switched off.
func TestImportAgainFlags(t *testing.T) {
	w := newImportAgain(t)
	was := w.oneHere("ana", lookAfterRecord{"disabled": true, "roles": []any{"r"}})
	for _, args := range [][]string{{"show", "ana"}, {"enable", "ana"}, {"disable", "ana"}, {"roles", "ana", "admin"}, {"roles", "ana", "-none"}} {
		for at := range len(args) + 1 {
			with := slices.Insert(slices.Clone(args), at, []string{"-keep-access", "-keep-access=false"}[rand.IntN(2)])
			lookAfterQuietly(t, func() {
				if msg := w.refused(with...); !strings.Contains(msg, "keep-access") {
					t.Errorf("flyerbase users %q fails with %q, want an error that names -keep-access", with, msg)
				}
			})
		}
	}
	file := w.file(exported{"localId": "ana", "displayName": "Ana"})
	for range 6 { // anywhere among the rest
		w.objects(w.says(w.imported(file, "-keep-access", "-json", "-dry-run")), nil)
		w.objects(w.says(w.imported(file, "-keep-access=true", "-json", "-dry-run")), nil)
	}
	w.imported(file, "-keep-access")
	if r := w.record("ana"); r["displayName"] != "Ana" || r["disabled"] != true || !reflect.DeepEqual(r["roles"], was["roles"]) {
		t.Errorf("after an import with -keep-access ana is %v", r)
	}
	no := false
	w.lines(w.imported(file, "-keep-access=false"), []access{{uid: "ana", disabled: &no, from: []string{"r"}, roles: true}})
	if r := w.record("ana"); r["disabled"] != nil || r["roles"] != nil {
		t.Errorf("after an import with -keep-access=false ana is %v, want what the export says", r)
	}
}

func TestImportAgainIsInTheHelp(t *testing.T) {
	help := lookAfterQuietly(t, func() { _ = usersCmd([]string{"-h"}, strings.NewReader(""), io.Discard) })
	docs, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	visible := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, section, _ := strings.Cut(visible, "\n### Importing users\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range map[string]string{"the help of flyerbase users": help, "docs/auth-api.md, under Importing users,": section} {
		if !regexp.MustCompile(`(^|[^\w-])-keep-access\b`).MatchString(text) {
			t.Errorf("%s doesn't name -keep-access:\n%s", where, text)
		}
	}
}

// The program itself, with the export on its standard input.
func TestImportAgainProgram(t *testing.T) {
	w := newImportAgain(t)
	w.oneHere("ana", lookAfterRecord{"disabled": true})
	export := `{"users": [{"localId": "ana", "displayName": "Ana", "customAttributes": "{\"roles\": [\"a\"]}"}]}`
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(flags ...string) importSays {
		t.Helper()
		cmd := exec.Command(exe, append([]string{"users", "import", "-", "-json", "-firebase-project", w.firebase, "-project", w.project, "-env", w.env}, flags...)...)
		cmd.Env = append(os.Environ(), "LOOK_AFTER_PEOPLE_MAIN=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+w.url)
		cmd.Stdin = strings.NewReader(export)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil || errOut.Len() > 0 {
			t.Fatalf("flyerbase users import %q: %v, %q and %q", flags, err, out.String(), errOut.String())
		}
		return w.says(out.String())
	}
	s := run("-keep-access")
	w.counts(s, false, []string{}, []string{"ana"}, 0, 0)
	w.objects(s, nil)
	if r := w.record("ana"); r["disabled"] != true || r["roles"] != nil || r["displayName"] != "Ana" {
		t.Errorf("after an import with -keep-access ana is %v", r)
	}
	no := false
	w.objects(run(), []access{{uid: "ana", disabled: &no, to: []string{"a"}, roles: true}})
	if r := w.record("ana"); r["disabled"] != nil || !reflect.DeepEqual(r["roles"], []any{"a"}) {
		t.Errorf("after an import without -keep-access ana is %v", r)
	}
}

func TestImportAgainDemo(t *testing.T) {
	nc, js := testenv.NATS(t)
	w := &importAgain{&lookAfterPeople{t: t, js: js, url: nc.ConnectedUrl(), project: "acme", env: "prod"}, "acme-prod"}
	w.stream()
	for uid, access := range map[string]lookAfterRecord{"ana": {"roles": []any{"approver", "editor"}}, "bo": {"disabled": true}} {
		w.oneHere(uid, access)
	}
	file := w.file(
		exported{"localId": "ana", "email": "ana@example.com", "displayName": "Ana Costa", "customAttributes": `{"roles":["editor"]}`},
		exported{"localId": "bo", "email": "bo@example.com", "displayName": "Bo Lind"},
		exported{"localId": "cem", "email": "cem@example.com", "displayName": "Cem Oz"})
	fmt.Println("Since the last import you have made ana an approver and blocked bo.")
	show := func(args ...string) string {
		var out string
		var err error
		args = append(args, "-firebase-project="+w.firebase)
		lookAfterQuietly(t, func() { out, err = w.run(args...) })
		fmt.Printf("\n> flyerbase users %s\n%s", strings.ReplaceAll(strings.Join(args, " "), file, "users.json"), out)
		if err != nil {
			fmt.Printf("error: %v\n", err)
		}
		return out
	}
	without := show("import", file, "-dry-run")
	with := show("import", file, "-keep-access")
	fmt.Println()
	for _, uid := range []string{"ana", "bo", "cem"} {
		out, err := w.run("show", uid)
		if err != nil {
			t.Fatal(err)
		}
		line := []string{}
		for l := range strings.Lines(out) {
			if f := strings.Fields(l); slices.Contains([]string{"id", "name", "roles", "blocked"}, f[0]) {
				line = append(line, f[0]+" "+strings.Join(f[1:], " "))
			}
		}
		fmt.Println(strings.Join(line, " | "))
	}
	no := false
	w.lines(without, []access{{uid: "ana", from: []string{"approver", "editor"}, to: []string{"editor"}, roles: true}, {uid: "bo", disabled: &no}})
	w.lines(with, nil)
	if a, b := w.record("ana"), w.record("bo"); !reflect.DeepEqual(a["roles"], []any{"approver", "editor"}) || a["displayName"] != "Ana Costa" || b["disabled"] != true {
		t.Fatalf("after the import ana is %v and bo %v", a, b)
	}
}
