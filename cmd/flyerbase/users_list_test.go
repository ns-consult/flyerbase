package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item list-people-from-a-terminal: flyerbase users list. The
// environment and its people are those of look_after_people_test.go.

// usersListPerson is what the list may say about somebody.
type usersListPerson struct {
	id, email string
	roles     []string // sorted, each once
	blocked   bool
}

// record is a person's record, with more in it than a list may show.
func (u usersListPerson) record() lookAfterRecord {
	r := lookAfterRecord{"uid": u.id, "anonymous": u.email == "", "displayName": "secretname " + lookAfterWord(5), "createdAt": "2026-03-04T05:06:07Z",
		"claims":    map[string]any{"team": "secretclaim", "roles": []any{"secretrole"}, "blocked": true, "email": "secretmail@example.com"},
		"providers": []any{map[string]any{"issuer": "https://secretissuer.example", "sub": "secretsub"}}}
	if u.email != "" {
		r["email"] = u.email
	}
	if len(u.roles) > 0 {
		var roles []any
		for _, role := range u.roles {
			roles = append(roles, role)
		}
		roles = append(roles, u.roles[0])
		rand.Shuffle(len(roles), func(i, j int) { roles[i], roles[j] = roles[j], roles[i] })
		r["roles"] = roles
	}
	if u.blocked || rand.IntN(3) == 0 {
		r["disabled"] = u.blocked
	}
	return r
}

func usersListSorted(people []usersListPerson) []usersListPerson {
	return slices.SortedFunc(slices.Values(people), func(a, b usersListPerson) int { return strings.Compare(a.id, b.id) })
}

// usersListRun runs flyerbase users in the environment, with its flags in any order and place.
// The first plain is how many of args come first and are no flags.
func usersListRun(p *lookAfterPeople, url string, plain int, args ...string) (out, notes string, err error) {
	p.t.Helper()
	flags := [][]string{{"-nats", url}, {"-project", p.project}, {"-env", p.env}}
	words := args[:plain]
	for rest := args[plain:]; len(rest) > 0; {
		n := 1
		if slices.Contains([]string{"-role", "-limit", "-after", "-firebase-project"}, rest[0]) {
			n = 2
		} else if !strings.HasPrefix(rest[0], "-") {
			words = append(slices.Clone(words), rest[0])
			rest = rest[1:]
			continue
		}
		f := slices.Clone(rest[:n])
		if n == 2 && rand.IntN(2) == 0 {
			f = []string{f[0] + "=" + f[1]}
		}
		flags, rest = append(flags, f), rest[n:]
	}
	rand.Shuffle(len(flags), func(i, j int) { flags[i], flags[j] = flags[j], flags[i] })
	at := make([][]string, len(words)+1)
	for _, f := range flags {
		i := rand.IntN(len(at))
		at[i] = append(at[i], f...)
	}
	var all []string
	for i, f := range at {
		if all = append(all, f...); i < len(words) {
			all = append(all, words[i])
		}
	}
	var b bytes.Buffer
	done := make(chan struct{})
	notes = lookAfterQuietly(p.t, func() {
		go func() {
			defer close(done)
			err = usersCmd(all, strings.NewReader(""), &b)
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			p.t.Fatalf("flyerbase users %q doesn't end", all)
		}
	})
	return b.String(), notes, err
}

// usersList runs flyerbase users list, and returns what it prints and what it says beside that.
func usersList(p *lookAfterPeople, args ...string) (out, notes string, err error) {
	p.t.Helper()
	return usersListAt(p, p.url, args...)
}

func usersListAt(p *lookAfterPeople, url string, args ...string) (out, notes string, err error) {
	p.t.Helper()
	before := p.events()
	out, notes, err = usersListRun(p, url, 1, append([]string{"list"}, args...)...)
	if err != nil && out != "" {
		p.t.Errorf("flyerbase users list %q fails with %q, and prints %q besides", args, err, out)
	}
	if n := p.events(); n != before {
		p.t.Errorf("flyerbase users list %q writes %d events", args, n-before)
	}
	return out, notes, err
}

var usersListGap = regexp.MustCompile(` {2,}`)

// usersListIs checks that a list has just these people, in the order of their ids, as text and as JSON.
// It returns what is said beside it, which has to be the same kind of thing for both.
func usersListIs(p *lookAfterPeople, want []usersListPerson, args ...string) (notes []string) {
	p.t.Helper()
	want = usersListSorted(want)
	out, note, err := usersList(p, args...)
	if err != nil {
		p.t.Fatalf("flyerbase users list %q: %v", args, err)
	}
	var got, wanted []string
	for line := range strings.Lines(out) {
		got = append(got, strings.Join(usersListGap.Split(strings.TrimSuffix(line, "\n"), -1), "|"))
	}
	for _, u := range want {
		f := []string{u.id, u.email, strings.Join(u.roles, ", "), map[bool]string{true: "blocked"}[u.blocked]}
		for i := range f {
			if f[i] == "" {
				f[i] = "-"
			}
		}
		wanted = append(wanted, strings.Join(f, "|"))
	}
	usersListSame(p.t, fmt.Sprintf("flyerbase users list %q", args), got, wanted)
	if out != "" && !strings.HasSuffix(out, "\n") {
		p.t.Errorf("flyerbase users list %q doesn't end its last line", args)
	}

	whole := append(slices.Clone(args), "-json")
	jsonOut, jsonNote, err := usersList(p, whole...)
	if err != nil {
		p.t.Fatalf("flyerbase users list %q: %v", whole, err)
	}
	got, wanted = nil, nil
	for line := range strings.Lines(jsonOut) {
		var o map[string]any
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			p.t.Fatalf("flyerbase users list %q prints the line %q: %v", whole, line, err)
		}
		b, _ := json.Marshal(o)
		got = append(got, string(b))
	}
	for _, u := range want {
		roles := u.roles
		if roles == nil {
			roles = []string{}
		}
		b, _ := json.Marshal(map[string]any{"id": u.id, "email": u.email, "roles": roles, "blocked": u.blocked})
		wanted = append(wanted, string(b))
	}
	usersListSame(p.t, fmt.Sprintf("flyerbase users list %q", whole), got, wanted)
	return []string{note, jsonNote}
}

func usersListSame(t *testing.T, what string, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		g, w := "nothing", "nothing"
		if i < len(got) {
			g = got[i]
		}
		if i < len(want) {
			w = want[i]
		}
		if g != w {
			t.Fatalf("%s prints %d people, want %d. Number %d is\n%s\nwant\n%s", what, len(got), len(want), i+1, g, w)
		}
	}
}

// usersListAll checks a list that has everybody who is asked for: nothing is said beside it.
func usersListAll(p *lookAfterPeople, want []usersListPerson, args ...string) {
	p.t.Helper()
	for _, note := range usersListIs(p, want, args...) {
		if len(want) > 0 && note != "" {
			p.t.Errorf("flyerbase users list %q says %q beside its people, though there are no more", args, note)
		}
		if len(want) == 0 && !strings.Contains(note, "no people") {
			p.t.Errorf("flyerbase users list %q finds nobody and says %q, want \"no people\" in it", args, note)
		}
	}
}

// usersListMore checks a list that has more behind it: it says so, and how to go on.
func usersListMore(p *lookAfterPeople, want []usersListPerson, args ...string) {
	p.t.Helper()
	last := usersListSorted(want)[len(want)-1].id
	for _, note := range usersListIs(p, want, args...) {
		if !strings.Contains(note, "more") || !strings.Contains(note+" ", "-after "+last+" ") && !strings.Contains(note, "-after "+last+"\n") {
			p.t.Errorf("flyerbase users list %q says %q beside its people, want that there are \"more\", and \"-after %s\"", args, note, last)
		}
	}
}

func usersListCount(p *lookAfterPeople, want int, args ...string) {
	p.t.Helper()
	args = slices.Insert(slices.Clone(args), 0, "-count")
	out, note, err := usersList(p, args...)
	if err != nil || out != strconv.Itoa(want)+"\n" || note != "" {
		p.t.Errorf("flyerbase users list %q prints %q, says %q and fails with %v, want just %d", args, out, note, err, want)
	}
}

// usersListMakeUp makes up n people, each with some of the roles.
func usersListMakeUp(n int, roles []string) []usersListPerson {
	var out []usersListPerson
	seen := map[string]bool{}
	for len(out) < n {
		u := usersListPerson{id: lookAfterID(), blocked: rand.IntN(3) == 0}
		if seen[u.id] {
			continue
		}
		seen[u.id] = true
		if rand.IntN(4) > 0 {
			u.email = strings.ToUpper(lookAfterWord(1)) + lookAfterWord(4) + "@example.com"
		}
		for _, r := range slices.Sorted(slices.Values(roles)) {
			if rand.IntN(3) == 0 {
				u.roles = append(u.roles, r)
			}
		}
		out = append(out, u)
	}
	return out
}

func usersListWho(people []usersListPerson, ok func(usersListPerson) bool) []usersListPerson {
	return slices.DeleteFunc(slices.Clone(people), func(u usersListPerson) bool { return !ok(u) })
}

func TestUsersListShowsPeople(t *testing.T) {
	p := newLookAfterPeople(t)
	first := usersListPerson{id: lookAfterID(), email: "Ana." + lookAfterWord(4) + "@Example.com", roles: []string{"Editor", "admin", "zoo keeper"}}
	p.put(event.UserCreated, first.record())
	p.link(first.id)
	usersListAll(p, []usersListPerson{first})

	// Capital letters come first, as in the ids themselves, and a number isn't one.
	people := []usersListPerson{first, {id: "Zed"}, {id: "abe", blocked: true}, {id: "Abe", email: "abe@example.com"}, {id: "a"}, {id: "a-1"}, {id: "a_1"},
		{id: "10", roles: []string{"admin"}}, {id: "9", roles: []string{"admin"}, blocked: true}, {id: "a.b"}, {id: "a b"}, {id: "a*"}, {id: "émile"}, {id: "a/b~2E"}, {id: "-x", email: "x@example.com"}}
	for _, u := range people[1:] {
		p.put(event.UserCreated, u.record())
		p.link(u.id)
	}
	usersListAll(p, people)

	// What somebody was before isn't what they are.
	for i := range people {
		u := &people[i]
		switch i % 5 {
		case 0:
			u.blocked = !u.blocked
		case 1:
			u.roles = []string{"r" + lookAfterWord(3), "s" + lookAfterWord(3)}
		case 2:
			u.email = lookAfterWord(5) + "@example.org"
		case 3:
			u.roles, u.email = nil, ""
		default:
			continue
		}
		p.put([]string{event.UserUpdated, event.UserLinked}[rand.IntN(2)], u.record())
	}
	// Whoever is deleted is gone, and whoever came back is there.
	gone, back := people[3], people[5]
	p.remove(gone.id)
	p.remove(back.id)
	p.remove(lookAfterID()) // erased: nothing else is left of them
	people = slices.Delete(people, 3, 4)
	back.email = "back@example.com"
	people[slices.IndexFunc(people, func(u usersListPerson) bool { return u.id == back.id })] = back
	p.put(event.UserCreated, back.record())

	// The people of others are none of this environment's.
	for _, o := range []*lookAfterPeople{p.other(p.project, p.env+"2"), p.other(p.project+"2", p.env)} {
		o.put(event.UserCreated, usersListPerson{id: lookAfterID()}.record())
	}
	usersListAll(p, people)
	usersListCount(p, len(people))

	for _, args := range [][]string{nil, {"-json"}} {
		out, notes, err := usersList(p, args...)
		if err != nil || strings.Contains(out+notes, "secret") {
			t.Errorf("flyerbase users list %q shows what isn't asked for: %v\n%s%s", args, err, out, notes)
		}
	}
}

func TestUsersListFilters(t *testing.T) {
	p := newLookAfterPeople(t)
	role := "r" + lookAfterWord(4)
	roles := []string{role, role + "s", "x" + role, strings.ToUpper(role), role + ", " + role + "s", "admin"}
	people := usersListMakeUp(60, roles)
	people = append(people, usersListPerson{id: "one", roles: []string{role}, blocked: true}, usersListPerson{id: "two", roles: []string{role}},
		usersListPerson{id: role, email: role + "@example.com"}, usersListPerson{id: "blocked", email: "blocked@example.com"})
	for _, u := range people {
		if rand.IntN(4) == 0 { // they were otherwise once
			p.put(event.UserCreated, usersListPerson{id: u.id, roles: []string{role}, blocked: !u.blocked}.record())
		}
		p.put(event.UserUpdated, u.record())
	}
	for _, blocked := range []bool{true, false} { // they had it, and are gone
		u := usersListPerson{id: lookAfterID(), roles: []string{role}, blocked: blocked}
		p.put(event.UserCreated, u.record())
		p.remove(u.id)
	}
	blocked := func(u usersListPerson) bool { return u.blocked }
	usersListAll(p, usersListWho(people, blocked), "-blocked")
	usersListCount(p, len(usersListWho(people, blocked)), "-blocked")
	for _, r := range append(slices.Clone(roles), "secretrole", "nobody", "blocked", "-", role[:3], role+" ") {
		has := usersListWho(people, func(u usersListPerson) bool { return slices.Contains(u.roles, r) })
		usersListAll(p, has, "-role", r)
		usersListCount(p, len(has), "-role", r)
		both := usersListWho(has, blocked)
		usersListAll(p, both, "-role", r, "-blocked")
		usersListAll(p, both, "-blocked", "-role", r)
		usersListCount(p, len(both), "-blocked", "-role", r)
	}
}

func TestUsersListInPages(t *testing.T) {
	p := newLookAfterPeople(t)
	const n = 1300 // more than one answer of NATS has
	people := usersListSorted(usersListMakeUp(n, []string{"admin", "editor"}))
	for _, i := range rand.Perm(n) {
		p.put(event.UserCreated, people[i].record())
	}
	usersListMore(p, people[:100])
	usersListCount(p, n)
	usersListMore(p, people[:100], "-limit", "100")
	usersListMore(p, people[:101], "-limit", "101")
	usersListMore(p, people[:1], "-limit", "1")
	usersListMore(p, people[:n-1], "-limit", strconv.Itoa(n-1))
	usersListAll(p, people, "-limit", strconv.Itoa(n))
	usersListAll(p, people, "-limit", "1000000000")

	// Behind somebody, up to the last.
	at := 200 + rand.IntN(500)
	usersListMore(p, people[at+1:at+101], "-after", people[at].id)
	usersListMore(p, people[at+1:at+8], "-after", people[at].id, "-limit", "7")
	usersListAll(p, people[n-100:], "-after", people[n-101].id)
	usersListMore(p, people[n-101:n-1], "-after", people[n-102].id)
	usersListAll(p, people[n-1:], "-after", people[n-2].id)
	usersListAll(p, nil, "-after", people[n-1].id)
	usersListAll(p, nil, "-after", "zzzzzzzzzzz")
	// It goes on where somebody was who is gone by now, or never was.
	p.remove(people[at].id)
	usersListMore(p, people[at+1:at+4], "-after", people[at].id, "-limit", "3")
	usersListMore(p, people[at+1:at+4], "-after", people[at].id+"!", "-limit", "3")
	people = slices.Delete(people, at, at+1)
	usersListMore(p, people[:2], "-after", "!", "-limit", "2")

	// The limit counts those who are asked for, and so does what is said of more.
	admins := usersListWho(people, func(u usersListPerson) bool { return slices.Contains(u.roles, "admin") && u.blocked })
	args := []string{"-role", "admin", "-blocked"}
	usersListMore(p, admins[:100], args...)
	usersListAll(p, admins, append(args, "-limit", strconv.Itoa(len(admins)))...)
	usersListMore(p, admins[:len(admins)-1], append(args, "-limit", strconv.Itoa(len(admins)-1))...)
	var seen []usersListPerson
	const page = 40
	for after := []string(nil); ; after = []string{"-after", seen[len(seen)-1].id} {
		rest := admins[len(seen):]
		args := slices.Concat(args, after, []string{"-limit", strconv.Itoa(page)})
		if len(rest) <= page {
			usersListAll(p, rest, args...)
			break
		}
		usersListMore(p, rest[:page], args...)
		seen = append(seen, rest[:page]...)
	}
	usersListCount(p, len(admins), args...)
}

// Nobody's id, address or role can steer the terminal, or pass for another line.
func TestUsersListIsPlain(t *testing.T) {
	p := newLookAfterPeople(t)
	var odd []rune
	for r := range rune(0x3000) {
		if unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control, unicode.Zl, unicode.Zp) {
			odd = append(odd, r)
		}
	}
	bad := func(s string) bool {
		return strings.ContainsFunc(strings.ReplaceAll(s, "\n", ""), func(r rune) bool { return slices.Contains(odd, r) })
	}
	want := map[string]usersListPerson{}
	for i, r := range odd {
		u := usersListPerson{id: fmt.Sprintf("p%03d", i), email: fmt.Sprintf("m%03d@example.com", i), roles: []string{fmt.Sprintf("r%03d", i)}}
		switch c := string(r); i % 3 {
		case 0:
			u.id += c + "x"
		case 1:
			u.email += c + "x"
		default:
			u.roles[0] += c + "x"
		}
		// Each kind of odd thing is in each place once, whatever is in the others.
		if i < 3 {
			u.id, u.email, u.roles[0] = u.id+"\n\x1b[2J\u009b1m\u202e", u.email+"\r\n\x1b[2J\u2066", u.roles[0]+"\nz\x7f\u2028"
		}
		want[u.id] = u
		p.put(event.UserCreated, u.record())
	}
	out, notes, err := usersList(p)
	if err != nil || strings.Count(out, "\n") != len(want) || bad(out) || notes != "" {
		t.Errorf("a list of %d people with odd names has %d lines, control characters: %t, and %v, %q beside it:\n%q", len(want), strings.Count(out, "\n"), bad(out), err, notes, out)
	}
	for i := range odd {
		if !regexp.MustCompile(fmt.Sprintf(`(?m)^p%03d.* {2,}m%03d@example\.com.* {2,}r%03d.* {2,}-$`, i, i, i)).MatchString(out) {
			t.Fatalf("the list has no line for the person with %U:\n%q", odd[i], out)
		}
	}
	out, _, err = usersList(p, "-json")
	if err != nil || bad(out) {
		t.Errorf("-json has control characters in it, or fails: %v\n%q", err, out)
	}
	for line := range strings.Lines(out) {
		var o struct {
			ID, Email string
			Roles     []string
			Blocked   bool
		}
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			t.Fatalf("the line %q: %v", line, err)
		}
		if u, ok := want[o.ID]; !ok || !reflect.DeepEqual(u, usersListPerson{o.ID, o.Email, o.Roles, o.Blocked}) {
			t.Errorf("-json says %+v, want %+v", o, u)
		}
		delete(want, o.ID)
	}
	if len(want) > 0 {
		t.Errorf("-json leaves out %d people", len(want))
	}
	if _, notes, err = usersList(p, "-limit", "1"); err != nil || bad(notes) || !strings.Contains(notes, "more") || strings.Count(strings.TrimSpace(notes), "\n") > 2 {
		t.Errorf("behind somebody with an odd id is said %q, %v", notes, err)
	}
	// What was asked for comes back in what is said, too.
	for _, args := range [][]string{{"-role", "a\x1b[2J\nb"}, {"-after", "z\x1b[2J\nb"}} {
		if out, notes, err := usersList(p, args...); err != nil || out != "" || bad(notes) || !strings.Contains(notes, "no people") {
			t.Errorf("flyerbase users list %q prints %q, says %q, %v", args, out, notes, err)
		}
	}
}

func TestUsersListRefuses(t *testing.T) {
	p := newLookAfterPeople(t)
	ana := usersListPerson{id: lookAfterID(), email: "ana@example.com", roles: []string{"admin"}, blocked: true}
	p.put(event.UserCreated, ana.record())
	for _, args := range [][]string{
		{ana.id}, {""}, {"-role", "admin", "editor"}, {"list"},
		{"-role", ""}, {"-after", ""}, {"-role="}, {"-after="},
		{"-limit", "0"}, {"-limit", "-1"}, {"-limit", "x"}, {"-limit", ""}, {"-limit", "1.5"},
		{"-count", "-limit", "5"}, {"-count", "-limit", "100"}, {"-count", "-after", "a"}, {"-count", "-json"},
		{"-none"}, {"-dry-run"}, {"-keep-access"}, {"-firebase-project", "x"},
	} {
		if out, _, err := usersList(p, args...); err == nil {
			t.Errorf("flyerbase users list %q succeeds and prints %q, want an error", args, out)
		}
	}
	// Its flags are its own.
	for _, command := range [][]string{{"show", ana.id}, {"disable", ana.id}, {"enable", ana.id}, {"roles", ana.id, "editor"}, {"import", "-", "-firebase-project", "x"}} {
		for _, f := range [][]string{{"-role", "admin"}, {"-blocked"}, {"-limit", "5"}, {"-limit", "100"}, {"-after", "a"}, {"-count"}} {
			args := slices.Concat(command, f)
			before := p.events()
			if out, _, err := usersListRun(p, p.url, 2, args...); err == nil || out != "" || !strings.Contains(err.Error(), f[0]) || p.events() != before {
				t.Errorf("flyerbase users %q prints %q, writes %d events and fails with %v, want just an error that names %s", args, out, p.events()-before, err, f[0])
			}
		}
	}
	usersListAll(p, []usersListPerson{ana}, "-role", "admin", "-blocked", "-limit", "1", "-after", "!")
}

func TestUsersListOfNobody(t *testing.T) {
	p := newLookAfterPeople(t)
	filters := [][]string{nil, {"-role", "admin"}, {"-blocked"}, {"-after", "a"}, {"-limit", "3"}}
	nobody := func() {
		t.Helper()
		for _, args := range filters {
			usersListAll(p, nil, args...)
		}
		usersListCount(p, 0)
		usersListCount(p, 0, "-role", "admin", "-blocked")
	}
	nobody()
	p.link(lookAfterID()) // whose sign-in it is comes first, the person right after
	nobody()
	uid := lookAfterID()
	p.put(event.UserCreated, usersListPerson{id: uid, roles: []string{"admin"}, blocked: true}.record())
	usersListCount(p, 1)
	p.remove(uid)
	nobody()

	// Without the Auth API there is no list, which isn't the same as nobody.
	none := &lookAfterPeople{t: t, js: p.js, url: p.url, project: p.project, env: "none"}
	for _, args := range [][]string{{"list"}, {"list", "-count"}, {"list", "-json"}} {
		out, notes, err := usersListRun(none, none.url, 1, args...)
		if err == nil || out != "" || strings.Contains(notes+err.Error(), "no people") || !strings.Contains(err.Error(), none.name()) {
			t.Errorf("flyerbase users %q without an identity stream prints %q, says %q and fails with %v, want an error that names %s", args, out, notes, err, none.name())
		}
	}
	if _, err := p.js.Stream(t.Context(), none.name()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("the identity stream of an environment without an Auth API: %v, want none", err)
	}
}

// People change while they are read.
func TestUsersListMeanwhile(t *testing.T) {
	p := newLookAfterPeople(t)
	people := usersListSorted(usersListMakeUp(900, []string{"admin"}))
	for _, u := range people {
		p.put(event.UserCreated, u.record())
	}
	// Others write before each step of the command, and until it has the list.
	var mu sync.Mutex
	leaves, changes := map[string]bool{}, map[string]bool{}
	next, over := 0, false
	url := lookAfterProxy(t, p.url, func(int) {
		mu.Lock()
		defer mu.Unlock()
		for range 20 {
			u := people[(next*7)%len(people)]
			switch next++; {
			case over, next > 600:
				return
			case next%4 == 0:
				leaves[u.id] = true
				p.remove(u.id)
			default:
				changes[u.id] = true
				u.email = "new@example.com"
				p.put(event.UserUpdated, u.record())
			}
		}
	})
	before := p.events()
	out, _, err := usersListRun(p, url, 1, "list", "-limit", "5000", "-json")
	mu.Lock() // a step that the command didn't wait for may be on its way still
	defer mu.Unlock()
	over = true
	if err != nil || p.events() == before {
		t.Fatalf("the list while %d events are written: %v", p.events()-before, err)
	}
	got := map[string]string{}
	last := ""
	for line := range strings.Lines(out) {
		var o struct{ ID, Email string }
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			t.Fatal(err)
		}
		if o.ID <= last {
			t.Fatalf("%s comes after %s", o.ID, last)
		}
		last, got[o.ID] = o.ID, o.Email
	}
	for _, u := range people {
		email, ok := got[u.id]
		if !ok && !leaves[u.id] {
			t.Fatalf("%s isn't on the list, who was there all the time", u.id)
		}
		if ok && email != u.email && (!changes[u.id] || email != "new@example.com") {
			t.Fatalf("%s is on the list with %q, and was never so", u.id, email)
		}
	}
}

// Somebody with several events is erased while the command reads: they are said to be
// deleted, and their older events go from the stream.
func TestUsersListWhileSomebodyIsErased(t *testing.T) {
	p := newLookAfterPeople(t)
	people := usersListMakeUp(1300, []string{"admin"})
	for _, u := range people {
		p.put(event.UserCreated, u.record())
	}
	st, err := p.js.Stream(t.Context(), p.name())
	if err != nil {
		t.Fatal(err)
	}
	// Those who come behind them on the stream, or nobody.
	for _, behind := range []int{40, 0} {
		for i := range 12 {
			nth, args := i/2+1, [][]string{{"-json", "-limit", "5000"}, {"-count"}}[i%2]
			gone := lookAfterID()
			var events []uint64
			for i := range 5 {
				p.put([]string{event.UserCreated, event.UserUpdated}[min(i, 1)], lookAfterRecord{"uid": gone, "email": "gone@example.com"})
				info, err := st.Info(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				events = append(events, info.State.LastSeq)
			}
			for _, u := range people[:behind] {
				p.put(event.UserUpdated, u.record())
			}
			erased := false
			url := lookAfterProxy(t, p.url, func(n int) {
				if n != nth {
					return
				}
				erased = true
				p.remove(gone)
				for _, seq := range events {
					if err := st.SecureDeleteMsg(context.Background(), seq); err != nil {
						t.Error(err)
					}
				}
			})
			out, _, err := usersListRun(p, url, 1, append([]string{"list"}, args...)...)
			if err != nil {
				t.Fatalf("the list while somebody is erased: %v", err)
			}
			if !erased { // it was through by then
				p.remove(gone)
				break
			}
			if args[0] == "-count" {
				if n := strings.TrimSpace(out); n != "1300" && n != "1301" {
					t.Fatalf("somebody was erased before the command's message %d, with %d people behind them: it counts %s people, and 1300 were there all the time", nth, behind, n)
				}
				continue
			}
			got := map[string]bool{}
			for line := range strings.Lines(out) {
				var o struct{ ID string }
				if err := json.Unmarshal([]byte(line), &o); err != nil {
					t.Fatal(err)
				}
				got[o.ID] = true
			}
			for _, u := range people {
				if !got[u.id] {
					t.Fatalf("somebody was erased before the command's message %d, with %d people behind them: the list has %d people and not %s, who was there all the time", nth, behind, len(got), u.id)
				}
			}
		}
	}
}

// usersListBroken takes n bytes, and then fails.
type usersListBroken struct{ n int }

var errUsersListFull = errors.New("no space left on device")

func (w *usersListBroken) Write(b []byte) (int, error) {
	if len(b) > w.n {
		n := w.n
		w.n = 0
		return n, errUsersListFull
	}
	w.n -= len(b)
	return len(b), nil
}

// A list that isn't whole is an error.
func TestUsersListFails(t *testing.T) {
	p := newLookAfterPeople(t)
	people := usersListMakeUp(80, []string{"admin"})
	for _, u := range people {
		p.put(event.UserCreated, u.record())
	}
	usersListAll(p, people)
	for _, f := range [][]string{{"list"}, {"list", "-json"}, {"list", "-count"}} {
		args := append(slices.Clone(f), "-nats", p.url, "-project", p.project, "-env", p.env)
		var whole bytes.Buffer
		lookAfterQuietly(t, func() {
			if err := usersCmd(args, strings.NewReader(""), &whole); err != nil {
				t.Error(err)
			}
		})
		for _, n := range []int{0, whole.Len() / 2, whole.Len() - 1} {
			lookAfterQuietly(t, func() {
				if err := usersCmd(args, strings.NewReader(""), &usersListBroken{n}); !errors.Is(err, errUsersListFull) {
					t.Errorf("flyerbase users %q with room for %d of %d bytes: %v, want %v", f, n, whole.Len(), err, errUsersListFull)
				}
			})
		}
	}
	// Somebody's record can't be read.
	odd := lookAfterID()
	for _, data := range []string{`{"type":"auth.v1.userUpdated","data":{"uid":"` + odd + `","email":7}}`, `{{`} {
		if _, err := p.js.Publish(t.Context(), subject.AuthUser(p.project, p.env, odd), []byte(data)); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{nil, {"-count"}, {"-json"}, {"-limit", "1"}} {
			if out, notes, err := usersList(p, args...); err == nil {
				t.Errorf("flyerbase users list %q with a record that can't be read prints %q and says %q, want an error", args, out, notes)
			}
		}
	}
	p.remove(odd)
	usersListAll(p, people)

	// Nobody is there to ask.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if _, _, err := usersListAt(p, "nats://"+l.Addr().String()); err == nil {
		t.Error("without NATS the list succeeds")
	}
}

func TestUsersListProgram(t *testing.T) {
	help := lookAfterQuietly(t, func() { _ = usersCmd([]string{"-h"}, strings.NewReader(""), io.Discard) })
	for _, w := range []string{`(?m)^ +list\b`, `-role\b`, `-blocked\b`, `-limit\b`, `-after\b`, `-count\b`, `-json\b`} {
		if !regexp.MustCompile(w).MatchString(help) {
			t.Errorf("the help of flyerbase users has nothing like %s:\n%s", w, help)
		}
	}
	docs, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`(?m)^flyerbase users list\b`, `flyerbase users list\b.* -role admin\b`, `-blocked\b`, `-after\b`, `-count\b`} {
		if !regexp.MustCompile(w).Match(docs) {
			t.Errorf("docs/auth-api.md has nothing like %s", w)
		}
	}

	p := newLookAfterPeople(t)
	people := usersListSorted(usersListMakeUp(3, []string{"admin"}))
	for _, u := range people {
		p.put(event.UserCreated, u.record())
	}
	st, err := p.js.Stream(t.Context(), p.name())
	if err != nil {
		t.Fatal(err)
	}
	was := *st.CachedInfo()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string, int) {
		cmd := exec.Command(exe, append([]string{"users", "list", "-project", p.project}, args...)...)
		cmd.Env = append(os.Environ(), "LOOK_AFTER_PEOPLE_MAIN=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+p.url)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		_ = cmd.Run()
		return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
	}
	if out, errOut, code := run("-env", p.env); code != 0 || errOut != "" || strings.Count(out, "\n") != 3 || !strings.HasPrefix(out, people[0].id+" ") {
		t.Errorf("the program exits with %d and prints %q, and %q as an error", code, out, errOut)
	}
	if out, errOut, code := run("-env", p.env, "-after", people[2].id); code != 0 || out != "" || !strings.Contains(errOut, "no people") {
		t.Errorf("behind the last the program exits with %d and prints %q, and %q beside it", code, out, errOut)
	}
	if out, errOut, code := run("-env", "nowhere"); code != 1 || out != "" || errOut == "" {
		t.Errorf("without an identity stream the program exits with %d and prints %q, and %q as an error", code, out, errOut)
	}
	is, err := st.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if is.State.LastSeq != was.State.LastSeq || is.State.Msgs != was.State.Msgs || !reflect.DeepEqual(is.Config, was.Config) {
		t.Errorf("a list leaves the identity stream with %+v, want %+v", is.State, was.State)
	}
	for c := range st.ListConsumers(t.Context()).Info() {
		if c.Config.Durable != "" || c.Config.InactiveThreshold > 10*time.Minute {
			t.Errorf("a list leaves the consumer %+v", c.Config)
		}
	}
}

func TestUsersListDemo(t *testing.T) {
	nc, js := testenv.NATS(t)
	p := &lookAfterPeople{t: t, js: js, url: nc.ConnectedUrl(), project: "acme", env: "prod"}
	p.stream()
	people := []usersListPerson{
		{id: "u1", email: "ana@example.com", roles: []string{"admin", "editor"}},
		{id: "u2", email: "bo@example.com", roles: []string{"editor"}},
		{id: "u3", email: "cy@example.com", roles: []string{"admin"}, blocked: true},
		{id: "u4"},
	}
	for _, u := range people {
		p.put(event.UserCreated, u.record())
	}
	p.put(event.UserCreated, usersListPerson{id: "u5", email: "gone@example.com"}.record())
	p.remove("u5")
	show := func(want string, args ...string) {
		t.Helper()
		out, notes, err := usersList(p, args...)
		fmt.Printf("> flyerbase users list %s\n%s%s", strings.Join(args, " "), out, notes)
		var ids []string
		for line := range strings.Lines(out) {
			ids = append(ids, strings.Fields(line)[0])
		}
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Fatalf("flyerbase users list %q lists %q, %v, want %q", args, got, err, want)
		}
	}
	fmt.Println("acme has four people, and a fifth was deleted.")
	show("u1 u2 u3 u4")
	show("u1 u3", "-role", "admin")
	show("u3", "-role", "admin", "-blocked")
	show("u1 u2", "-limit", "2")
	show("u3 u4", "-after", "u2")
	show("4", "-count")
}
