package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item look-after-people-from-a-terminal: flyerbase users show,
// disable, enable and roles.

// This makes the test binary the flyerbase command itself, for what only a program shows.
func init() {
	if os.Getenv("LOOK_AFTER_PEOPLE_MAIN") != "" {
		main()
		os.Exit(0)
	}
}

// lookAfterPeople is an environment with an identity stream, written to as the Auth API does
// and read without any of its code.
type lookAfterPeople struct {
	t            *testing.T
	js           jetstream.JetStream
	url          string
	project, env string
}

// lookAfterRecord is a user's record as the identity stream has it.
type lookAfterRecord map[string]any

func newLookAfterPeople(t *testing.T) *lookAfterPeople {
	t.Helper()
	nc, js := testenv.NATS(t)
	p := &lookAfterPeople{t: t, js: js, url: nc.ConnectedUrl(), project: "p" + lookAfterWord(5), env: "e" + lookAfterWord(4)}
	p.stream()
	return p
}

func (p *lookAfterPeople) name() string { return subject.EnvStream(p.project, p.env, "AUTH") }

func (p *lookAfterPeople) stream() {
	p.t.Helper()
	if _, err := p.js.CreateStream(p.t.Context(), jetstream.StreamConfig{
		Name: p.name(), Subjects: []string{subject.AuthFilter(p.project, p.env)}, Duplicates: 2 * time.Minute,
	}); err != nil {
		p.t.Fatal(err)
	}
}

// empty takes everybody away, as if nobody had ever been there.
func (p *lookAfterPeople) empty() {
	p.t.Helper()
	st, err := p.js.Stream(p.t.Context(), p.name())
	if err == nil {
		err = st.Purge(p.t.Context())
	}
	if err != nil {
		p.t.Fatal(err)
	}
}

// other is another project or environment on the same server.
func (p *lookAfterPeople) other(project, env string) *lookAfterPeople {
	p.t.Helper()
	o := &lookAfterPeople{t: p.t, js: p.js, url: p.url, project: project, env: env}
	o.stream()
	return o
}

// lookAfterWord makes up a word of n small letters.
func lookAfterWord(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + rand.IntN(26))
	}
	return string(b)
}

// lookAfterID makes up an id like those of the Auth API and of Firebase.
func lookAfterID() string {
	return lookAfterWord(3+rand.IntN(6)) + "-" + strings.ToUpper(lookAfterWord(4)) + strconv.Itoa(rand.IntN(90)+10)
}

func (p *lookAfterPeople) message(typ, uid string, data any) []byte {
	ev, err := event.New(typ, "users/"+uid, event.Origin{
		Source: "//auth/" + p.project + "/" + p.env, AuthType: event.AuthSystem, AuthID: "auth", Sensitivity: event.Internal,
	}, data)
	if err != nil {
		p.t.Error(err)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		p.t.Error(err)
	}
	return b
}

// put writes a person's whole record, as each change of it does.
func (p *lookAfterPeople) put(typ string, r lookAfterRecord) {
	p.t.Helper()
	uid := r["uid"].(string)
	if _, err := p.js.Publish(context.Background(), subject.AuthUser(p.project, p.env, uid), p.message(typ, uid, r)); err != nil {
		p.t.Error(err)
	}
}

// link records whose a provider's account is, as each sign-in with a new one does.
func (p *lookAfterPeople) link(uid string) {
	p.t.Helper()
	if _, err := p.js.Publish(context.Background(), subject.AuthLink(p.project, p.env, "https://accounts.google.com", lookAfterWord(9)),
		p.message(event.IdentityLinked, uid, lookAfterRecord{"uid": uid})); err != nil {
		p.t.Error(err)
	}
}

func (p *lookAfterPeople) remove(uid string) {
	p.t.Helper()
	p.put(event.UserDeleted, lookAfterRecord{"uid": uid, "deletedAt": "2026-12-01T10:00:00Z"})
}

// last is the person's newest event, and their record in it.
func (p *lookAfterPeople) last(uid string) (event.Event, lookAfterRecord) {
	p.t.Helper()
	st, err := p.js.Stream(p.t.Context(), p.name())
	if err != nil {
		p.t.Fatal(err)
	}
	m, err := st.GetLastMsgForSubject(p.t.Context(), subject.AuthUser(p.project, p.env, uid))
	if err != nil {
		p.t.Fatalf("the newest event of %q: %v", uid, err)
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		p.t.Fatal(err)
	}
	var r lookAfterRecord
	if err := json.Unmarshal(ev.Data, &r); err != nil {
		p.t.Fatal(err)
	}
	return ev, r
}

// events is how many events the environment has had.
func (p *lookAfterPeople) events() uint64 {
	p.t.Helper()
	st, err := p.js.Stream(p.t.Context(), p.name())
	if err != nil {
		p.t.Fatal(err)
	}
	return st.CachedInfo().State.LastSeq
}

// run runs flyerbase users in this environment, with each flag before, after or between the rest.
func (p *lookAfterPeople) run(args ...string) (string, error) {
	p.t.Helper()
	return p.runAt(p.url, args...)
}

func (p *lookAfterPeople) runAt(url string, args ...string) (string, error) {
	p.t.Helper()
	at := make([][]string, len(args)+1)
	for _, f := range [][]string{{"-nats", url}, {"-project", p.project}, {"-env", p.env}} {
		i := rand.IntN(len(at))
		at[i] = append(at[i], f...)
	}
	var all []string
	for i, flags := range at {
		if all = append(all, flags...); i < len(args) {
			all = append(all, args[i])
		}
	}
	args = all
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		var out bytes.Buffer
		err := usersCmd(args, strings.NewReader(""), &out)
		done <- result{out.String(), err}
	}()
	select {
	case r := <-done:
		return r.out, r.err
	case <-time.After(30 * time.Second):
		p.t.Fatalf("flyerbase users %q doesn't end", args)
		return "", nil
	}
}

// ok runs a command that has to succeed.
func (p *lookAfterPeople) ok(args ...string) string {
	p.t.Helper()
	out, err := p.run(args...)
	if err != nil {
		p.t.Fatalf("flyerbase users %q: %v", args, err)
	}
	return out
}

// refused runs a command that has to fail, print nothing and change nothing. It returns the
// error's words.
func (p *lookAfterPeople) refused(args ...string) string {
	p.t.Helper()
	before := p.events()
	out, err := p.run(args...)
	if err == nil {
		p.t.Fatalf("flyerbase users %q succeeds and prints %q, want an error", args, out)
	}
	if out != "" {
		p.t.Errorf("flyerbase users %q fails with %q, and prints %q besides", args, err, out)
	}
	if n := p.events(); n != before {
		p.t.Fatalf("flyerbase users %q fails with %q, and writes %d events", args, err, n-before)
	}
	return err.Error()
}

var (
	lookAfterBlocks = regexp.MustCompile(`(?i)\b(disabled|blocked)\b`)
	lookAfterLetsIn = regexp.MustCompile(`(?i)\b(enabled|unblocked|not blocked)\b`)
)

// changes runs a command that has to write one event, which changes just one field of one
// person's record. It returns that field's new value.
func (p *lookAfterPeople) changes(uid, field string, args ...string) any {
	p.t.Helper()
	_, was := p.last(uid)
	before := p.events()
	out := p.ok(args...)
	if strings.Contains(out, "nothing changed") || !strings.Contains(out, uid) || strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		p.t.Errorf("flyerbase users %q prints %q, want a line with the id %s that says what changed", args, out, uid)
	}
	if n := p.events() - before; n != 1 {
		p.t.Fatalf("flyerbase users %q writes %d events, want 1", args, n)
	}
	ev, is := p.last(uid)
	if ev.Type != event.UserUpdated || ev.Subject != "users/"+uid || ev.Source != "//auth/"+p.project+"/"+p.env ||
		ev.AuthType != event.AuthSystem || ev.AuthID != "flyerbase-cli" || ev.Sensitivity != event.Internal {
		p.t.Errorf("flyerbase users %q writes the event %+v, want a userUpdated one like that of an import", args, ev)
	}
	// Whoever reads the line has to be able to tell which way it went.
	switch in := lookAfterLetsIn.MatchString(out); {
	case args[0] == "disable" && (in || !lookAfterBlocks.MatchString(out)):
		t := "want \"disabled\" or \"blocked\" in it, and nothing that says the opposite"
		p.t.Errorf("flyerbase users %q prints %q, %s", args, out, t)
	case args[0] == "enable" && !in:
		p.t.Errorf("flyerbase users %q prints %q, want \"enabled\", \"unblocked\" or \"not blocked\" in it", args, out)
	}
	value := is[field]
	was, is = maps.Clone(was), maps.Clone(is)
	delete(was, field)
	delete(is, field)
	if !reflect.DeepEqual(was, is) {
		p.t.Errorf("flyerbase users %q changes more than %s\n was %v\n is  %v", args, field, was, is)
	}
	return value
}

// keeps runs a command that finds everything as it should be.
func (p *lookAfterPeople) keeps(uid string, args ...string) {
	p.t.Helper()
	before := p.events()
	out := p.ok(args...)
	if !strings.Contains(out, "nothing changed") || !strings.Contains(out, uid) || strings.Count(out, "\n") != 1 {
		p.t.Errorf("flyerbase users %q prints %q, want a line with the id %s that says \"nothing changed\"", args, out, uid)
	}
	if n := p.events(); n != before {
		p.t.Errorf("flyerbase users %q writes %d events, want none", args, n-before)
	}
}

// shows checks all that show prints: a word, any number of spaces and the value on each line.
func (p *lookAfterPeople) shows(who string, want ...string) {
	p.t.Helper()
	before := p.events()
	out := p.ok("show", who)
	var got []string
	for line := range strings.Lines(out) {
		word, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		got = append(got, word+" "+strings.TrimLeft(value, " "))
	}
	for i, word := range []string{"id", "name", "email", "sign-in", "roles", "blocked", "since"} {
		want[i] = word + " " + want[i]
	}
	if !slices.Equal(got, want) {
		p.t.Errorf("flyerbase users show %q prints\n%s\nwant\n%s", who, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := p.events(); n != before {
		p.t.Errorf("flyerbase users show %q writes %d events", who, n-before)
	}
}

// everything is a person with something in each field.
func lookAfterEverything(uid, email string) lookAfterRecord {
	return lookAfterRecord{
		"uid": uid, "anonymous": false, "email": email, "emailVerified": true, "displayName": "Åsa " + lookAfterWord(6),
		"providers": []any{
			map[string]any{"issuer": "https://" + lookAfterWord(6) + ".example/realms/x", "sub": lookAfterWord(7)},
			map[string]any{"issuer": "https://accounts.google.com", "sub": lookAfterWord(8)},
		},
		"roles":     []any{"r-" + lookAfterWord(5)},
		"claims":    map[string]any{"team": lookAfterWord(6), "level": 3.5, "roles": []any{"not", "these"}, "in": map[string]any{"deep": []any{nil, true}}},
		"createdAt": "2025-03-04T05:06:07.123456789Z", "upgradedAt": "2025-04-05T06:07:08Z",
	}
}

func TestLookAfterPeopleShow(t *testing.T) {
	p := newLookAfterPeople(t)
	google, apple := "https://accounts.google.com", "https://appleid.apple.com"
	link := func(issuers ...string) []any {
		var ls []any
		for _, i := range issuers {
			ls = append(ls, map[string]any{"issuer": i, "sub": lookAfterWord(6)})
		}
		return ls
	}
	company := "https://" + lookAfterWord(6) + ".example/realms/" + lookAfterWord(4)
	firebase := "https://securetoken.google.com/" + lookAfterWord(8)
	ana, bo, cy, dee, eli := lookAfterID(), lookAfterID(), lookAfterID(), lookAfterID(), lookAfterID()
	name, mail := "Ana "+lookAfterWord(6)+" Łoś", "Ana."+lookAfterWord(5)+"@Example.com"
	roles := []string{"a" + lookAfterWord(4), "k" + lookAfterWord(3), "z" + lookAfterWord(5)}

	// What somebody was before isn't what they are.
	p.put(event.UserCreated, lookAfterRecord{"uid": ana, "anonymous": true, "createdAt": "2020-01-01T00:00:00Z", "disabled": true, "roles": []any{"old"}})
	p.put(event.UserUpdated, lookAfterRecord{"uid": ana, "anonymous": false, "email": mail, "displayName": name,
		"providers": link(company, google, apple), "roles": []any{roles[2], roles[0], roles[1]},
		"claims": map[string]any{"roles": []any{"claimed"}}, "createdAt": "2026-03-01T01:30:09.987+02:00", "upgradedAt": "2026-05-01T00:00:00Z"})
	p.put(event.UserCreated, lookAfterRecord{"uid": bo, "anonymous": true, "createdAt": "2026-11-30T23:59:59Z"})
	p.put(event.UserCreated, lookAfterRecord{"uid": cy, "anonymous": false, "email": "cy@example.com", "providers": link(apple),
		"disabled": true, "roles": []any{roles[1]}, "createdAt": "2024-02-29T12:00:00Z"})
	p.put(event.UserLinked, lookAfterRecord{"uid": dee, "anonymous": false, "displayName": "Dee", "providers": link(firebase, google), "createdAt": "2026-07-08T09:10:11Z"})
	p.put(event.UserCreated, lookAfterRecord{"uid": eli, "anonymous": false, "email": "eli@example.com", "providers": link(google), "createdAt": "2026-07-08T09:10:12Z"})

	for _, who := range []string{ana, mail, strings.ToUpper(mail), strings.ToLower(mail)} {
		p.shows(who, ana, name, mail, company+", Google, Apple", strings.Join(roles, ", "), "no", "2026-02-28T23:30:09Z")
	}
	p.shows(bo, bo, "-", "-", "-", "-", "no", "2026-11-30T23:59:59Z")
	p.shows("cy@example.com", cy, "-", "cy@example.com", "Apple", roles[1], "yes", "2024-02-29T12:00:00Z")
	p.shows(dee, dee, "Dee", "-", firebase+", Google", "-", "no", "2026-07-08T09:10:11Z")
	p.shows(eli, eli, "-", "eli@example.com", "Google", "-", "no", "2026-07-08T09:10:12Z")

	// Whoever only sounds like Google or Apple isn't.
	fay, gil := lookAfterID(), lookAfterID()
	others := []string{google + ".example", google + "/", apple + ".example/" + lookAfterWord(3), "https://" + lookAfterWord(4) + ".example/" + google, "https://" + lookAfterWord(4) + ".appleid.apple.com"}
	p.put(event.UserCreated, lookAfterRecord{"uid": fay, "anonymous": false, "providers": link(others...), "createdAt": "0001-01-01T00:00:00Z"})
	p.shows(fay, fay, "-", "-", strings.Join(others, ", "), "-", "no", "-")
	p.put(event.UserCreated, lookAfterRecord{"uid": gil, "anonymous": true}) // without a time
	p.shows(gil, gil, "-", "-", "-", "-", "no", "-")

	// What people call themselves can't steer the terminal, nor pass for another line.
	eve, twin, twins := lookAfterID(), lookAfterID(), "twins"+lookAfterWord(5)+"@example.com"
	odd := eve + "\nblocked   no\x1b[2J"
	p.put(event.UserCreated, lookAfterRecord{"uid": odd, "anonymous": false, "email": twins, "displayName": "Eve\nblocked   no\x1b[2J\u009b1m\x7f\t.",
		"providers": link("https://a.example\r\nroles b"), "roles": []any{"c\x1b[1m\nsince d"}, "disabled": true, "createdAt": "2026-07-08T09:10:12Z"})
	p.put(event.UserCreated, lookAfterRecord{"uid": twin, "anonymous": false, "email": twins + "\r\u0085\x07", "createdAt": "2026-07-08T09:10:12Z"})
	plain := func(what, out string, lines int, has string) {
		t.Helper()
		if strings.Count(out, "\n") != lines || strings.ContainsFunc(strings.ReplaceAll(out, "\n", ""), unicode.IsControl) || !strings.Contains(out, has) {
			t.Errorf("%s has control characters in it: %q is printed, want %d lines without any, and %s", what, out, lines, has)
		}
	}
	plain("a name", p.ok("show", odd), 7, "Eve")
	plain("an address", p.ok("show", twin), 7, twins)
	plain("an id", p.ok("disable", odd), 1, eve)
	plain("an id", p.ok("enable", odd), 1, eve)
	plain("a role", p.ok("roles", odd, "e\x1b[1m\nf"), 1, eve)
	p.put(event.UserUpdated, lookAfterRecord{"uid": twin, "anonymous": false, "email": twins, "createdAt": "2026-07-08T09:10:12Z"})
	// An error may have several lines, but none that somebody else has begun.
	harmless := func(what, s string, has ...string) {
		t.Helper()
		if strings.Contains(s, "\nblocked") || strings.ContainsFunc(strings.ReplaceAll(s, "\n", ""), unicode.IsControl) {
			t.Errorf("the error for %s has control characters of it: %q", what, s)
		}
		for _, h := range has {
			if !strings.Contains(s, h) {
				t.Errorf("the error for %s is %q, want %s in it", what, s, h)
			}
		}
	}
	harmless("an address that two people have", p.refused("show", twins), eve, twin)
	who := lookAfterWord(6)
	harmless("an address that nobody has", p.refused("show", who+"\nblocked   no\x1b[2J\u009b1m\r\x7f@example.com"), "no user", who)
	for _, uid := range []string{fay, gil} {
		p.put(event.UserUpdated, lookAfterRecord{"uid": uid, "anonymous": false, "email": who + "\nblocked   no\x1b[2J", "createdAt": "2026-07-08T09:10:12Z"})
	}
	harmless("an address with control characters", p.refused("show", who+"\nblocked   no\x1b[2J"), fay, gil)
}

// watch follows the environment's people as each running service does.
func (p *lookAfterPeople) watch() func(uid string, blocked bool, roles ...string) {
	p.t.Helper()
	w := &liveauth.Watcher{JS: p.js, Project: p.project, Env: p.env}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = w.Run(ctx) })
	p.t.Cleanup(func() { cancel(); wg.Wait() })
	if !w.WaitReady(ctx, 10*time.Second) {
		p.t.Fatal("the service doesn't read who is there")
	}
	return func(uid string, blocked bool, roles ...string) {
		p.t.Helper()
		slices.Sort(roles)
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			u, ok := w.Lookup(uid)
			got := slices.Sorted(slices.Values(u.Roles))
			if ok && u.Disabled == blocked && slices.Equal(got, roles) {
				return
			}
			if time.Now().After(end) {
				p.t.Fatalf("a running service has %s as blocked %v with the roles %q, want %v and %q", uid, u.Disabled, got, blocked, roles)
			}
		}
	}
}

func TestLookAfterPeopleBlock(t *testing.T) {
	p := newLookAfterPeople(t)
	ana, bo := lookAfterID(), lookAfterID()
	mail := lookAfterWord(6) + "@Example.com"
	full := lookAfterEverything(ana, mail)
	role := full["roles"].([]any)[0].(string)
	p.put(event.UserCreated, full)
	p.put(event.UserCreated, lookAfterRecord{"uid": bo, "anonymous": true, "createdAt": "2026-01-02T03:04:05Z"})
	service := p.watch()

	p.keeps(ana, "enable", ana)
	service(ana, false, role)
	if v := p.changes(ana, "disabled", "disable", strings.ToUpper(mail)); v != true {
		t.Errorf("disabled is %v after disable", v)
	}
	service(ana, true, role)
	p.keeps(ana, "disable", ana)
	p.keeps(ana, "disable", mail)
	service(bo, false)
	if v := p.changes(bo, "disabled", "disable", bo); v != true {
		t.Errorf("disabled is %v after disable", v)
	}
	service(bo, true)
	if v := p.changes(ana, "disabled", "enable", ana); v != nil && v != false {
		t.Errorf("disabled is %v after enable", v)
	}
	service(ana, false, role)
	service(bo, true)
	p.keeps(ana, "enable", strings.ToLower(mail))
	if v := p.changes(ana, "disabled", "disable", ana); v != true {
		t.Errorf("disabled is %v after the second disable", v)
	}
	service(ana, true, role)

}

func TestLookAfterPeopleRoles(t *testing.T) {
	p := newLookAfterPeople(t)
	ana, bo := lookAfterID(), lookAfterID()
	mail := lookAfterWord(6) + "@Example.com"
	full := lookAfterEverything(ana, mail)
	old := full["roles"].([]any)[0].(string)
	full["disabled"] = true
	p.put(event.UserCreated, full)
	p.put(event.UserCreated, lookAfterRecord{"uid": bo, "anonymous": true, "createdAt": "2026-01-02T03:04:05Z"})
	service := p.watch()
	set := func(uid, who string, want []string, args ...string) {
		t.Helper()
		v := p.changes(uid, "roles", slices.Concat([]string{"roles", who}, args)...)
		got := []string{}
		if v != nil {
			for _, r := range v.([]any) {
				got = append(got, r.(string))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("flyerbase users roles %q leaves the roles %q, want %q, each once", args, got, want)
		}
		service(uid, uid == ana, slices.Clone(want)...)
	}
	a, b, c := "a"+lookAfterWord(4), "M"+lookAfterWord(6), "z:"+lookAfterWord(3)+".é"

	set(ana, ana, []string{b}, b) // the old one goes
	set(ana, strings.ToUpper(mail), []string{a, b, c}, c, a, b)
	p.keeps(ana, "roles", ana, b, c, a)
	p.keeps(ana, "roles", mail, a, b, a, c, c)
	set(ana, ana, []string{a, c}, c, a)       // fewer
	set(ana, ana, []string{a, b}, a, b, a, b) // as many, one of them another
	set(ana, ana, []string{a, strings.ToUpper(a)}, a, strings.ToUpper(a))
	set(ana, mail, nil, "-none")
	p.keeps(ana, "roles", ana, "-none")
	service(bo, false)
	p.keeps(bo, "roles", bo, "-none")
	set(bo, bo, []string{old}, old, old)
	service(ana, true)

	// Records that have a role twice, or in another order, are as wanted already.
	p.put(event.UserUpdated, lookAfterRecord{"uid": bo, "anonymous": true, "roles": []any{c, a, c}, "createdAt": "2026-01-02T03:04:05Z"})
	p.keeps(bo, "roles", bo, a, c)
	set(bo, bo, []string{a, b, c}, a, b, c)

	out := p.ok("roles", bo, a, c)
	if !strings.Contains(out, a) || !strings.Contains(out, c) || strings.Contains(out, b) {
		t.Errorf("roles prints %q, want the roles %s and %s in it", out, a, c)
	}
}

func TestLookAfterPeopleFindsThem(t *testing.T) {
	p := newLookAfterPeople(t)
	person := func(uid, email string, disabled bool) lookAfterRecord {
		return lookAfterRecord{"uid": uid, "anonymous": email == "", "email": email, "disabled": disabled, "createdAt": "2026-01-02T03:04:05Z"}
	}
	commands := func(who string) [][]string {
		return [][]string{{"show", who}, {"disable", who}, {"enable", who}, {"roles", who, "admin"}, {"roles", who, "-none"}}
	}
	nobody := func(who string) {
		t.Helper()
		for _, c := range commands(who) {
			if s := p.refused(c...); !strings.Contains(s, "no user") || !strings.Contains(s, who) {
				t.Errorf("flyerbase users %q fails with %q, want one that says there is \"no user\" %s", c, s, who)
			}
		}
	}
	several := func(who string, ids []string, not ...string) {
		t.Helper()
		for _, c := range commands(who) {
			s := p.refused(c...)
			for _, id := range ids {
				if !strings.Contains(s, id) {
					t.Fatalf("flyerbase users %q fails with %q, want the ids of all %d who have the address: %s isn't there", c, s, len(ids), id)
				}
			}
			for _, id := range not {
				if strings.Contains(s, id) {
					t.Errorf("flyerbase users %q fails with %q, but %s doesn't have the address", c, s, id)
				}
			}
			if strings.Contains(s, "no user") {
				t.Errorf("flyerbase users %q fails with %q, but there are some", c, s)
			}
		}
	}

	nobody(lookAfterWord(5) + "@example.com") // nobody is there at all
	nobody(lookAfterID())
	p.link(lookAfterID()) // the stream has other events than those of people
	nobody(lookAfterWord(5) + "@example.com")

	mail := lookAfterWord(7) + "@example.com"
	was, gone, same, off, plain := lookAfterID(), lookAfterID(), lookAfterID(), lookAfterID(), lookAfterID()
	p.put(event.UserCreated, person(was, mail, false))
	p.put(event.UserCreated, person(gone, mail, false))
	p.put(event.UserCreated, person(plain, "", false))
	p.link(plain)
	p.remove(gone)
	p.link(gone)
	p.put(event.UserUpdated, person(was, "new-"+mail, false))
	nobody(mail) // one has another address now, and one isn't there any more
	nobody(gone)
	nobody(strings.ToLower(plain)) // capital letters matter in an id

	p.put(event.UserCreated, person(same, strings.ToUpper(mail), false))
	p.shows(mail, same, "-", strings.ToUpper(mail), "-", "-", "no", "2026-01-02T03:04:05Z")
	nobody(strings.TrimSuffix(mail, "m")) // part of an address
	nobody(mail[1:])
	nobody("x" + mail)
	nobody(mail + "m")
	p.put(event.UserCreated, person(off, mail, true)) // blocked, and still somebody
	several(mail, []string{same, off}, was, gone, plain)
	several(strings.ToTitle(mail), []string{same, off}, was, gone, plain)
	third := lookAfterID()
	p.put(event.UserCreated, person(third, mail, false))
	several(mail, []string{same, off, third}, was, gone, plain)
	p.remove(off)
	p.remove(third)
	p.changes(same, "disabled", "disable", mail)

	// An id counts before an address.
	p.put(event.UserCreated, person(mail, "other-"+mail, false))
	p.shows(mail, mail, "-", "other-"+mail, "-", "-", "no", "2026-01-02T03:04:05Z")
	p.changes(mail, "disabled", "disable", mail)

	// The same person elsewhere is somebody else.
	for _, o := range []*lookAfterPeople{p.other(p.project, p.env+"x"), p.other(p.project+"x", p.env)} {
		o.put(event.UserCreated, person(plain, "plain@example.com", true))
		n := p.events()
		o.changes(plain, "disabled", "enable", "plain@example.com")
		if p.events() != n {
			t.Error("a change in one environment writes to another")
		}
	}
	nobody("plain@example.com")
	p.shows(plain, plain, "-", "-", "-", "-", "no", "2026-01-02T03:04:05Z")

	// Many people come after the first who has the address, and before the second. Few commands
	// here, since one that asks for each person by themselves is right, too.
	first, second := lookAfterID(), lookAfterID()
	mail = "many-" + mail
	p.put(event.UserCreated, person(first, mail, false))
	many := func(n int) {
		t.Helper()
		for range n {
			uid := lookAfterID() + lookAfterWord(8)
			// More than 4,000 of them may be on their way when the machine is busy, and then this waits.
			if _, err := p.js.PublishAsync(subject.AuthUser(p.project, p.env, uid), p.message(event.UserCreated, uid, person(uid, uid+"@example.com", false)), jetstream.WithStallWait(30*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-p.js.PublishAsyncComplete():
		case <-time.After(30 * time.Second):
			t.Fatal("the people don't get there")
		}
	}
	many(5500)
	p.link(first)
	p.changes(first, "disabled", "disable", mail)
	p.put(event.UserCreated, person(second, mail, false))
	if s := p.refused("enable", mail); !strings.Contains(s, first) || !strings.Contains(s, second) {
		t.Errorf("of many people two have the address, and the error is %q, want the ids %s and %s", s, first, second)
	}
	p.remove(first)
	p.changes(second, "disabled", "disable", mail)
}

func TestLookAfterPeopleRefuses(t *testing.T) {
	p := newLookAfterPeople(t)
	ana, bo, mail := lookAfterID(), lookAfterID(), lookAfterWord(5)+"@example.com"
	p.put(event.UserCreated, lookAfterEverything(ana, mail))
	p.put(event.UserCreated, lookAfterRecord{"uid": bo, "anonymous": true, "createdAt": "2026-01-02T03:04:05Z"})
	for _, args := range [][]string{
		{"roles", ana}, {"roles", mail}, // could be a slip
		{"roles", ana, "admin", "-none"}, {"roles", "-none", ana, "admin"},
		{"roles", ana, ""}, {"roles", ana, "admin", ""},
		{"show"}, {"disable"}, {"enable"}, {"roles"}, {"roles", "-none"},
		{"show", ""}, {"disable", ""}, {"enable", ""}, {"roles", "", "admin"}, {"roles", "", "-none"}, // bo has no address
		{"show", ana, bo}, {"disable", ana, bo}, {"enable", ana, bo},
		{"block", ana}, {"disabled", ana}, {ana},
	} {
		// The help may be printed beside the error.
		lookAfterQuietly(t, func() { _ = p.refused(args...) })
	}
	// It is a flag of import: it may be refused here, or say what would happen, but never be
	// passed over, whether by the command or by what it says.
	off := lookAfterID()
	p.put(event.UserCreated, lookAfterRecord{"uid": off, "anonymous": true, "disabled": true, "roles": []any{"r"}, "createdAt": "2026-01-02T03:04:05Z"})
	for _, args := range [][]string{{"disable", ana}, {"disable", mail}, {"enable", off}, {"roles", ana, "admin"}, {"roles", off, "-none"}} {
		for at := range len(args) + 1 {
			before := p.events()
			dry := slices.Insert(slices.Clone(args), at, "-dry-run")
			var out string
			var err error
			lookAfterQuietly(t, func() { out, err = p.run(dry...) })
			if n := p.events(); n != before {
				t.Errorf("flyerbase users %q writes %d events", dry, n-before)
			}
			if err != nil && out != "" || err == nil && !strings.Contains(out, "would") {
				t.Errorf("flyerbase users %q prints %q, %v, want an error, or a line that says what \"would\" happen", dry, out, err)
			}
		}
	}
	// The commands work, so what is refused above isn't refused for another reason.
	p.changes(ana, "disabled", "disable", ana)
	p.changes(ana, "roles", "roles", ana, "admin")

	// Without the Auth API there is nobody to look after, and the commands don't make its stream.
	none := &lookAfterPeople{t: t, js: p.js, url: p.url, project: p.project, env: "none"}
	for _, args := range [][]string{{"show", ana}, {"disable", mail}, {"roles", ana, "admin"}} {
		if out, err := none.run(args...); err == nil || out != "" || strings.Contains(err.Error(), "no user") {
			t.Errorf("flyerbase users %q without an identity stream: %q, %v, want an error that isn't about the person", args, out, err)
		}
	}
	if _, err := p.js.Stream(t.Context(), none.name()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("the identity stream of an environment without an Auth API: %v, want none", err)
	}
}

// lookAfterQuietly runs f with the error output swapped, and returns what f wrote there.
func lookAfterQuietly(t *testing.T, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	old := os.Stderr
	os.Stderr = file
	defer func() { os.Stderr = old }()
	f()
	b, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lookAfterProxy passes everything on to the NATS server, and calls meanwhile just before it
// passes on each message that a client sends, with how many that makes.
func lookAfterProxy(t *testing.T, server string, meanwhile func(nth int)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = l.Close(); wg.Wait() })
	var mu sync.Mutex
	sent := 0
	message := func() {
		mu.Lock()
		defer mu.Unlock()
		sent++
		meanwhile(sent)
	}
	serve := func(client net.Conn) {
		defer func() { _ = client.Close() }()
		srv, err := net.Dial("tcp", strings.TrimPrefix(server, "nats://"))
		if err != nil {
			return
		}
		defer func() { _ = srv.Close() }()
		wg.Go(func() {
			_, _ = io.Copy(client, srv)
			_ = client.Close()
		})
		r := bufio.NewReader(client)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			f := strings.Fields(line)
			body := 0
			if len(f) > 2 && (strings.EqualFold(f[0], "PUB") || strings.EqualFold(f[0], "HPUB")) {
				if body, err = strconv.Atoi(f[len(f)-1]); err != nil {
					return
				}
				body += 2
				message()
			}
			if _, err := io.WriteString(srv, line); err != nil {
				return
			}
			if _, err := io.CopyN(srv, r, int64(body)); err != nil {
				return
			}
		}
	}
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { serve(c) })
		}
	})
	return "nats://" + l.Addr().String()
}

// putAfter writes a person's record as somebody else does, unless the command has written to
// it since the event with that sequence. It returns the sequence of its own event.
func (p *lookAfterPeople) putAfter(seq uint64, typ string, r lookAfterRecord) (uint64, bool) {
	uid := r["uid"].(string)
	ack, err := p.js.Publish(context.Background(), subject.AuthUser(p.project, p.env, uid), p.message(typ, uid, r), jetstream.WithExpectLastSequencePerSubject(seq))
	var api *jetstream.APIError
	if errors.As(err, &api) && api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
		return 0, false
	}
	if err != nil {
		p.t.Error(err)
		return 0, false
	}
	return ack.Sequence, true
}

// What somebody else changes while a command is at work isn't lost, whichever two steps of the
// command it lands between, nor if they go on changing it.
func TestLookAfterPeopleMeanwhile(t *testing.T) {
	all := newLookAfterPeople(t)
	const forever = 40 // so many changes by somebody else that a command may give up
	for i, c := range []struct {
		field string // what the command changes
		value any
		args  []string
		other string // what somebody else changes meanwhile
		to    any
	}{
		{"disabled", true, []string{"disable"}, "roles", []any{"new"}},
		{"disabled", true, []string{"disable"}, "email", "moved@example.com"},
		{"disabled", nil, []string{"enable"}, "roles", []any{"new"}},
		{"disabled", nil, []string{"enable"}, "claims", map[string]any{"new": "claim"}},
		{"roles", []any{"admin"}, []string{"roles", "admin"}, "disabled", true},
		{"roles", []any{"admin"}, []string{"roles", "admin"}, "claims", map[string]any{"new": "claim"}},
		{"roles", nil, []string{"roles", "-none"}, "displayName", "Somebody Else"},
		{"disabled", true, []string{"disable"}, "", nil}, // they delete the person
		{"disabled", nil, []string{"enable"}, "", nil},
		{"roles", nil, []string{"roles", "-none"}, "", nil},
	} {
		for _, byMail := range []bool{false, true} {
			p := all.other(all.project, fmt.Sprintf("m%d%v", i, byMail))
			landed := 0
			// First they change it once, before the command's nth message. In the end they go on
			// and on: before each message, as nth 0, and before some, as nth -1 and -2.
			for nth := 1; nth >= -2; {
				p.empty()
				uid := lookAfterID()
				mail := uid + "@example.com"
				was := lookAfterEverything(uid, mail)
				if c.args[0] == "enable" {
					was["disabled"] = true
				}
				p.put(event.UserCreated, was)
				seq := p.events()
				var mu sync.Mutex
				theirs, times := was, 0
				url := lookAfterProxy(t, p.url, func(n int) {
					mu.Lock()
					defer mu.Unlock()
					if nth > 0 && n != nth || nth < 0 && times > 0 && rand.IntN(2) == 0 || times == forever {
						return
					}
					typ, r := event.UserUpdated, maps.Clone(was)
					if c.other == "" {
						typ, r = event.UserDeleted, lookAfterRecord{"uid": uid, "deletedAt": "2026-12-01T10:00:00Z"}
					} else {
						r[c.other] = c.to
						r["upgradedAt"] = fmt.Sprintf("2026-05-01T00:00:%02dZ", n%60)
					}
					if s, ok := p.putAfter(seq, typ, r); ok {
						seq, theirs = s, r
						times++
					}
				})
				who := uid
				if byMail {
					who = mail
				}
				args := slices.Insert(slices.Clone(c.args), 1, who)
				out, err := p.runAt(url, args...)
				if err != nil && out != "" {
					t.Errorf("flyerbase users %q fails with %q, and prints %q", args, err, out)
				}
				// Something that the command has sent last can still be on its way.
				ev, is, theirs, times := func() (event.Event, lookAfterRecord, lookAfterRecord, int) {
					mu.Lock()
					defer mu.Unlock()
					ev, is := p.last(uid)
					return ev, is, theirs, times
				}()
				if times == 0 { // it was done before
					if err != nil {
						t.Fatalf("flyerbase users %q: %v", args, err)
					}
					if nth <= 0 {
						t.Fatalf("flyerbase users %q changes somebody without a message", args)
					}
					nth = 0
					if c.other == "" {
						break
					}
					continue
				}
				if c.other == "" {
					if ev.Type != event.UserDeleted || err == nil {
						t.Errorf("flyerbase users %q, while somebody deletes the person before its message %d: prints %q, %v, and the last event is %s", args, nth, out, err, ev.Type)
					}
				} else {
					want := maps.Clone(theirs)
					if err == nil {
						want[c.field] = c.value
					}
					for _, r := range []lookAfterRecord{is, want} {
						if v, there := r[c.field]; there && (v == nil || v == false) {
							delete(r, c.field)
						}
					}
					if !reflect.DeepEqual(is, want) {
						t.Errorf("flyerbase users %q, while somebody else changes %s %d times, before its message %d (0 is each one, and less is some): %v\n is   %v\n want %v", args, c.other, times, nth, err, is, want)
					}
				}
				if nth <= 0 {
					nth--
					continue
				}
				landed++
				nth++
			}
			if landed < 2 {
				t.Errorf("flyerbase users %q sends %d messages up to its write, want one that reads and one that writes", c.args, landed)
			}
		}
	}
}

func TestLookAfterPeopleProgram(t *testing.T) {
	help := lookAfterQuietly(t, func() { _ = usersCmd([]string{"-h"}, strings.NewReader(""), io.Discard) })
	docs, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"import", "show", "disable", "enable", "roles"} {
		if !regexp.MustCompile(`\b` + c + `\b`).MatchString(help) {
			t.Errorf("the help of flyerbase users doesn't name %s:\n%s", c, help)
		}
		if !strings.Contains(string(docs), "flyerbase users "+c) {
			t.Errorf("docs/auth-api.md doesn't name flyerbase users %s", c)
		}
	}
	if !strings.Contains(help, "-none") {
		t.Errorf("the help of flyerbase users doesn't name -none:\n%s", help)
	}

	p := newLookAfterPeople(t)
	uid := lookAfterID()
	p.put(event.UserCreated, lookAfterRecord{"uid": uid, "anonymous": true, "createdAt": "2026-01-02T03:04:05Z"})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(who string) (string, string, int) {
		cmd := exec.Command(exe, "users", "disable", who, "-project", p.project, "-env", p.env)
		cmd.Env = append(os.Environ(), "LOOK_AFTER_PEOPLE_MAIN=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+p.url)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		_ = cmd.Run()
		return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
	}
	if out, errOut, code := run("no-" + uid); code != 1 || out != "" || !strings.Contains(errOut, "no user") {
		t.Errorf("for somebody who doesn't exist the program exits with %d and prints %q, and %q as an error", code, out, errOut)
	}
	if out, errOut, code := run(uid); code != 0 || !strings.Contains(out, uid) || errOut != "" {
		t.Errorf("the program exits with %d and prints %q, and %q as an error", code, out, errOut)
	}
	if _, r := p.last(uid); r["disabled"] != true {
		t.Errorf("the program leaves %v", r)
	}
}

func TestLookAfterPeopleDemo(t *testing.T) {
	nc, js := testenv.NATS(t)
	p := &lookAfterPeople{t: t, js: js, url: nc.ConnectedUrl(), project: "acme", env: "prod"}
	p.stream()
	p.put(event.UserCreated, lookAfterRecord{"uid": "u1", "anonymous": false, "email": "Ana@example.com", "displayName": "Ana Costa",
		"providers": []any{map[string]any{"issuer": "https://accounts.google.com", "sub": "g1"}}, "roles": []any{"editor"},
		"claims": map[string]any{"team": "events"}, "createdAt": "2026-03-01T09:30:00Z"})
	show := func(args ...string) string {
		out, err := "", error(nil)
		lookAfterQuietly(t, func() { out, err = p.run(args...) })
		fmt.Printf("> flyerbase users %s\n%s", strings.Join(args, " "), out)
		if err != nil {
			fmt.Printf("error: %v\n", err)
		}
		return out
	}
	first := show("show", "ana@example.com")
	show("disable", "ana@example.com")
	show("roles", "ana@example.com", "approver", "editor")
	second := show("show", "ana@example.com")
	for _, c := range []struct{ out, blocked, roles string }{{first, "no", "editor"}, {second, "yes", "approver, editor"}} {
		if !regexp.MustCompile(`(?m)^roles +`+c.roles+`$`).MatchString(c.out) || !regexp.MustCompile(`(?m)^blocked +`+c.blocked+`$`).MatchString(c.out) {
			t.Fatalf("show prints %q, want blocked %s and the roles %s", c.out, c.blocked, c.roles)
		}
	}
	if _, r := p.last("u1"); !reflect.DeepEqual(r["claims"], map[string]any{"team": "events"}) {
		t.Fatalf("the claims are %v", r["claims"])
	}
}
