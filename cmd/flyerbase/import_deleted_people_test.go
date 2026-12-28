package main

import (
	"bufio"
	"bytes"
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

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item import-goes-on-past-deleted-people: flyerbase users import
// leaves out who was deleted here, says so, and goes on with everybody else.

// deletedPeople is an environment that people are imported into, some of whom were deleted
// there. It knows which of the identity stream's events are its own.
type deletedPeople struct {
	*importAgain
	mu  sync.Mutex
	own map[uint64]bool
}

func newDeletedPeople(t *testing.T) *deletedPeople {
	t.Helper()
	return &deletedPeople{importAgain: newImportAgain(t), own: map[uint64]bool{}}
}

// deletedSays is what an import says for a program, with whom it left out.
type deletedSays struct {
	importSays
	Deleted []string `json:"deleted"`
}

func (w *deletedPeople) saysDeleted(out string) deletedSays {
	w.t.Helper()
	s := deletedSays{importSays: w.says(out)}
	if err := json.Unmarshal([]byte(out), &struct{ *deletedSays }{&s}); err != nil {
		w.t.Fatalf("an import with -json prints %q: %v", out, err)
	}
	if s.Deleted == nil {
		w.t.Fatalf("an import with -json prints %.2000q, want the list deleted in it, and [] if it is empty", out)
	}
	return s
}

// deletedLines is what an import says for people about those whom it left out.
func deletedLines(uids ...string) []string {
	if len(uids) == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("deleted people not imported: %d (an import never brings anybody back)", len(uids))}
	for _, uid := range uids {
		lines = append(lines, "  deleted "+uid)
	}
	return lines
}

// erase deletes somebody as the platform does: only that they were deleted stays of them.
func (w *deletedPeople) erase(uid string) {
	w.t.Helper()
	dir := &auth.Directory{JS: w.js, Project: w.project, Env: w.env, Source: "//auth/" + w.project + "/" + w.env}
	if did, err := dir.EraseUser(w.t.Context(), uid, event.Origin{AuthType: event.AuthSystem, AuthID: "erasure", Sensitivity: event.Internal}, 15*time.Second); err != nil || !did.Deleted {
		w.t.Fatalf("%s isn't deleted: %+v, %v", uid, did, err)
	}
}

// messages are those that the stream still has with these subjects.
func (w *deletedPeople) messages(filter string) (all []*jetstream.RawStreamMsg) {
	w.t.Helper()
	st, err := w.js.Stream(w.t.Context(), w.name())
	if err != nil {
		w.t.Fatal(err)
	}
	for from := uint64(1); ; from = all[len(all)-1].Sequence + 1 {
		m, err := st.GetMsg(w.t.Context(), from, jetstream.WithGetMsgSubject(filter))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return all
		}
		if err != nil {
			w.t.Fatal(err)
		}
		all = append(all, m)
	}
}

// about is every event about somebody that the stream still has, with its sequence.
func (w *deletedPeople) about(uid string) (seqs []uint64, evs []event.Event) {
	w.t.Helper()
	for _, m := range w.messages(subject.AuthUser(w.project, w.env, uid)) {
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			w.t.Fatal(err)
		}
		seqs, evs = append(seqs, m.Sequence), append(evs, ev)
	}
	return seqs, evs
}

// second is another environment with all that is still here.
func (w *deletedPeople) second(env string) *deletedPeople {
	w.t.Helper()
	o := &deletedPeople{importAgain: &importAgain{w.other(w.project, env), w.firebase}, own: map[uint64]bool{}}
	from, to := subject.AuthFilter(w.project, w.env), subject.AuthFilter(w.project, env)
	for _, m := range w.messages(from) {
		if _, err := w.js.Publish(w.t.Context(), strings.TrimSuffix(to, ">")+strings.TrimPrefix(m.Subject, strings.TrimSuffix(from, ">")), m.Data); err != nil {
			w.t.Fatal(err)
		}
	}
	return o
}

// Whoever was deleted here is left out, however far their erasure is, and whoever has their
// account by now. Everybody else comes in as if they weren't in the export.
func TestImportDeletedPeopleAreLeftOut(t *testing.T) {
	w := newDeletedPeople(t)
	c := makeCrowd(w.firebase)
	w.arrive(c)
	odd := []string{"with space", "a.b.c", "*", ">", "ü-Ω", "50%", "#1"}
	is := map[string]string{} // everybody who was deleted, and how
	for i := range 130 {
		uid := lookAfterID() + "-" + lookAfterWord(6)
		if i < len(odd) {
			uid = odd[i]
		}
		google := "g" + lookAfterWord(12)
		links := []any{map[string]any{"issuer": importTokens + w.firebase, "sub": uid}, map[string]any{"issuer": importGoogle, "sub": google}}
		w.put(event.UserCreated, lookAfterRecord{"uid": uid, "anonymous": false, "email": uid + "@example.com", "displayName": "D", "createdAt": "2026-01-02T03:04:05Z", "providers": links})
		w.theirs(uid, importTokens+w.firebase, uid)
		w.theirs(uid, importGoogle, google)
		switch i % 4 {
		case 0:
			w.erase(uid)
			is[uid] = "and their data is gone"
		case 1:
			w.remove(uid)
			is[uid] = "and their data is still here"
		case 2:
			w.erase(uid)
			again := "again-" + lookAfterWord(8)
			w.theirs(again, importGoogle, google)
			w.put(event.UserCreated, lookAfterRecord{"uid": again, "anonymous": false, "email": uid + "@example.com", "createdAt": "2026-02-02T03:04:05Z",
				"providers": []any{links[1]}})
			is[uid] = "and has come again by themselves, under another id"
		case 3:
			w.put(event.UserUpdated, lookAfterRecord{"uid": uid, "anonymous": false, "disabled": true, "createdAt": "2026-01-02T03:04:05Z", "providers": links})
			w.remove(uid)
			is[uid] = "after they were blocked"
		}
		e := exported{"localId": uid, "email": uid + "@example.com", "displayName": "D"}
		switch rand.IntN(4) {
		case 0:
			e["disabled"] = true
		case 1:
			e["customAttributes"] = attributes(map[string]any{"roles": []string{"r"}, "n": 1})
		case 2: // the export doesn't say who they are
			e = exported{"localId": uid}
		}
		if i%4 == 2 || rand.IntN(2) == 0 {
			e["providerUserInfo"] = []any{map[string]any{"providerId": "google.com", "rawId": google}}
		}
		c.export = slices.Insert(c.export, rand.IntN(len(c.export)+1), e)
	}
	var want []string
	for _, e := range c.export {
		if uid := e["localId"].(string); is[uid] != "" {
			want = append(want, uid)
		}
	}
	same := len(c.here) - len(c.updated)
	keep, file, links := w.second("keep"), w.file(c.export...), w.links()
	envs := map[*deletedPeople]uint64{w: w.events(), keep: keep.events()}

	check := func(w *deletedPeople, dry bool, flags ...string) {
		t.Helper()
		s := w.saysDeleted(w.imported(file, append(flags, "-json")...))
		if !slices.Equal(s.Deleted, want) {
			for i, uid := range want {
				if i >= len(s.Deleted) || s.Deleted[i] != uid {
					t.Fatalf("with %q an import says that %d were deleted here, and number %d of them isn't %q, who was, %s. It says %.300q, want %.300q",
						flags, len(s.Deleted), i+1, uid, is[uid], s.Deleted, want)
				}
			}
			t.Fatalf("with %q an import says that %d were deleted here, want %d: %q", flags, len(s.Deleted), len(want), s.Deleted[len(want):])
		}
		updated, unchanged, changes := c.updated, same, c.changes
		if slices.Contains(flags, "-keep-access") {
			updated, unchanged, changes = c.profile, len(c.here)-len(c.profile), nil
		}
		w.counts(s.importSays, dry, c.fresh, updated, unchanged, 0)
		w.objects(s.importSays, changes)
	}
	check(w, true, "-dry-run")
	check(w, true, "-dry-run", "-keep-access")
	if n := w.events() - envs[w]; n > 0 {
		t.Fatalf("a dry run writes %d events", n)
	}
	check(w, false)
	check(keep, false, "-keep-access")

	for w, before := range envs {
		for uid := range is {
			seqs, evs := w.about(uid)
			if n := len(evs) - 1; evs[n].Type != event.UserDeleted || seqs[n] > before {
				t.Fatalf("after an import there is a %s about %q, who was deleted here, %s", evs[n].Type, uid, is[uid])
			}
		}
		for l, uid := range w.links() {
			if is[uid] != "" && links[l] != uid {
				t.Fatalf("an import says that the account %s belongs to %q, who was deleted here, %s", l, uid, is[uid])
			}
		}
	}

	// It did what it said, so it says the same about them again, and there is nothing else to do.
	out := w.imported(file)
	if want := firstLine("imported", 0, 0, len(c.here)+len(c.fresh), 0) + strings.Join(deletedLines(want...), "\n") + "\n"; out != want {
		t.Errorf("a second import says\n%.600s\nwant\n%.600s", out, want)
	}
}

// Somebody who only has something about a deletion in their record is here like everybody else.
func TestImportDeletedPeopleOnlyWhoWasDeleted(t *testing.T) {
	w := newDeletedPeople(t)
	for _, keep := range []string{"-keep-access", "-keep-access=false"} {
		here, fresh := "h-"+lookAfterWord(8), "f-"+lookAfterWord(8)
		about := map[string]any{"deletedAt": "2026-12-01T10:00:00Z", "deleted": true, "type": event.UserDeleted}
		w.oneHere(here, lookAfterRecord{"displayName": `"deletedAt":`, "claims": about})
		s := w.saysDeleted(w.imported(w.file(
			exported{"localId": here, "displayName": event.UserDeleted, "customAttributes": attributes(about)},
			exported{"localId": fresh, "displayName": "deleted", "customAttributes": attributes(about)}), keep, "-json"))
		if len(s.Deleted) > 0 {
			t.Errorf("with %s an import says that %q were deleted here, want nobody", keep, s.Deleted)
		}
		w.counts(s.importSays, false, []string{fresh}, []string{here}, 0, 0)
		if r := w.record(here); r["displayName"] != event.UserDeleted || r["claims"] == nil {
			t.Errorf("with %s an import leaves %v, want the name of the export and the claims", keep, r)
		}
	}

	// The other commands still know nothing of somebody who was deleted, and an address that
	// was the id of one is the address of whoever has it now.
	gone, uid := "g-"+lookAfterWord(8)+"@example.com", "i-"+lookAfterWord(8)
	w.oneHere(gone, lookAfterRecord{})
	w.remove(gone)
	for _, args := range [][]string{{"show", gone}, {"disable", gone}, {"enable", gone}, {"roles", gone, "r"}} {
		if s := w.refused(args...); !strings.Contains(s, "no user") || !strings.Contains(s, gone) {
			t.Errorf("flyerbase users %q fails with %q once they were deleted, want one that says that there is no user %s", args, s, gone)
		}
	}
	w.oneHere(uid, lookAfterRecord{"email": gone})
	if s := w.ok("show", gone); !strings.Contains(s, uid) {
		t.Errorf("flyerbase users show %s prints %q, want %s, who has that address", gone, s, uid)
	}
}

// What an import says about them for people comes after the conflicts and before what else
// wasn't imported. It is neither a conflict nor an error.
func TestImportDeletedPeopleAreNamed(t *testing.T) {
	w := newDeletedPeople(t)
	steers := "e\x1b[2J\nf\r\u009b\u202e\u2028\u2029\u2066%s"
	w.oneHere("ana", lookAfterRecord{"disabled": true})
	for _, uid := range []string{"cem", steers, "10"} {
		w.oneHere(uid, nil)
		w.remove(uid)
	}
	export := []exported{
		{"localId": steers, "email": "e@example.com"},
		{"localId": "bo", "passwordHash": "aGFzaA==", "providerUserInfo": []any{map[string]any{"providerId": "phone"}}},
		{"localId": "a/b"},
		{"localId": "cem"},
		{"localId": "ana", "email": "ana@example.com"},
		{"localId": "10"},
	}
	spelled := `e\u001b[2J\u000af\u000d\u009b\u202e\u2028\u2029\u2066%s`
	rest := []string{"password hashes not imported: 1 (these users keep signing in through Firebase)", "provider links not imported: phone 1"}
	conflict := "  conflict a/b: uid must be 1 to 128 characters with no /"
	no := false
	for _, c := range []struct {
		name  string
		flags []string
		file  string
		want  []string
	}{
		{"with everything else that there is to say", []string{"-dry-run"}, w.file(export...),
			slices.Concat([]string{firstLine("would import", 1, 1, 0, 1), access{uid: "ana", disabled: &no}.line(), conflict}, deletedLines(spelled, "cem", "10"), rest)},
		{"with -keep-access", []string{"-dry-run", "-keep-access"}, w.file(export...),
			slices.Concat([]string{firstLine("would import", 1, 1, 0, 1), conflict}, deletedLines(spelled, "cem", "10"), rest)},
		{"when it really imports with -keep-access", []string{"-keep-access"}, w.file(export[0], export[3], export[4]),
			slices.Concat([]string{firstLine("imported", 0, 1, 0, 0)}, deletedLines(spelled, "cem"))},
		{"with one and nothing else", nil, w.file(export[3]), slices.Concat([]string{firstLine("imported", 0, 0, 0, 0)}, deletedLines("cem"))},
		{"with nobody who was deleted", nil, w.file(export[1], export[4]),
			slices.Concat([]string{firstLine("imported", 1, 1, 0, 0), access{uid: "ana", disabled: &no}.line()}, rest)},
	} {
		out, err := w.imports(c.file, c.flags...)
		c.want[0] = strings.TrimSuffix(c.want[0], "\n")
		if want := strings.Join(c.want, "\n") + "\n"; out != want {
			t.Errorf("%s: an import says\n%s\nwant\n%s", c.name, out, want)
		}
		if conflicts := slices.Contains(c.want, conflict); (err != nil) != conflicts {
			t.Errorf("%s: an import ends with %v, want an error only for the conflict", c.name, err)
		}
	}
	for _, flags := range [][]string{nil, {"-dry-run"}, {"-keep-access"}} {
		if s := w.saysDeleted(w.imported(w.file(export[1], export[4]), append(flags, "-json")...)); len(s.Deleted) > 0 {
			t.Errorf("with %q an import says that %q were deleted here, want nobody", flags, s.Deleted)
		}
	}
	if s := w.saysDeleted(w.imported(w.file(export[0], export[5]), "-json")); !slices.Equal(s.Deleted, []string{steers, "10"}) {
		t.Errorf("an import says that %q were deleted here, want their ids as they are, %q", s.Deleted, []string{steers, "10"})
	}
}

// deletedLine is a line to a NATS server on which before is called right before each message
// that the other end sends, with the message's subject.
func deletedLine(t *testing.T, server string, before func(subject string)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = l.Close(); wg.Wait() })
	var mu sync.Mutex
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
				mu.Lock()
				before(f[1])
				mu.Unlock()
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

// meanwhile writes an event as somebody else does, unless there is one after that sequence.
// It returns the sequence of its own.
func (w *deletedPeople) meanwhile(subj string, seq uint64, typ, uid string, data any) (uint64, bool) {
	ack, err := w.js.Publish(w.t.Context(), subj, w.message(typ, uid, data), jetstream.WithExpectLastSequencePerSubject(seq))
	var api *jetstream.APIError
	if errors.As(err, &api) && api.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
		return 0, false
	}
	if err != nil {
		w.t.Error(err)
		return 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.own[ack.Sequence] = true
	return ack.Sequence, true
}

// accessOf is what a change of somebody's record does to their access.
func accessOf(uid string, from, to map[string]any) *access {
	a := access{uid: uid}
	was, is := from["disabled"] == true, to["disabled"] == true
	if was != is {
		a.disabled = &is
	}
	roles := func(r map[string]any) (out []string) {
		list, _ := r["roles"].([]any)
		for _, x := range list {
			out = append(out, x.(string))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	if a.from, a.to = roles(from), roles(to); !slices.Equal(a.from, a.to) {
		a.roles = true
	}
	x, _ := from["claims"].(map[string]any)
	y, _ := to["claims"].(map[string]any)
	a.claims = len(x)+len(y) > 0 && !reflect.DeepEqual(x, y)
	if a.disabled == nil && !a.roles && !a.claims {
		return nil
	}
	return &a
}

// tells checks what an import of somebody and of one more person after them says, against
// what it wrote: at most one event about them, on top of the newest that others wrote.
func (w *deletedPeople) tells(what string, s deletedSays, uid, after string, keep bool) {
	w.t.Helper()
	seqs, evs := w.about(uid)
	records := make([]map[string]any, len(evs))
	var wrote []int
	for i, ev := range evs {
		if err := json.Unmarshal(ev.Data, &records[i]); err != nil {
			w.t.Fatal(err)
		}
		if !w.own[seqs[i]] {
			wrote = append(wrote, i)
		}
	}
	created, updated, deleted, unchanged := []string{}, []string{}, []string{}, 0
	var access []access
	switch {
	case len(wrote) > 1:
		w.t.Fatalf("%s: the import writes %d events about them", what, len(wrote))
	case len(wrote) == 1 && evs[wrote[0]].Type == event.UserCreated:
		created = append(created, uid)
	case len(wrote) == 1 && wrote[0] == 0:
		w.t.Fatalf("%s: the import writes a %s about somebody new", what, evs[0].Type)
	case len(wrote) == 1:
		updated = append(updated, uid)
		was, is := records[wrote[0]-1], records[wrote[0]]
		a := accessOf(uid, was, is)
		if keep && a != nil {
			w.t.Errorf("%s: an import with -keep-access changes their access from %v to %v", what, was, is)
		} else if a != nil {
			access = append(access, *a)
		}
		links, _ := is["providers"].([]any)
		had, _ := was["providers"].([]any)
		for _, l := range had {
			if !slices.ContainsFunc(links, func(x any) bool { return reflect.DeepEqual(x, l) }) {
				w.t.Errorf("%s: the import forgets that they have the account %v: %v", what, l, is)
			}
		}
	case evs[len(evs)-1].Type == event.UserDeleted:
		deleted = append(deleted, uid)
	default:
		unchanged = 1
	}
	created = append(created, after)
	if !slices.Equal(s.Deleted, deleted) {
		w.t.Errorf("%s: the import says that %q were deleted here, want %q", what, s.Deleted, deleted)
	}
	w.counts(s.importSays, false, created, updated, unchanged, 0)
	w.objects(s.importSays, access)
	if w.t.Failed() {
		w.t.Fatalf("%s: that is wrong about this. The newest event about them is a %s with %v, and the import wrote %d", what, evs[len(evs)-1].Type, records[len(evs)-1], len(wrote))
	}
}

// If somebody signs in, is changed or is deleted while the import is at work, it reads them
// again and goes on, whichever two of its messages that lands between. It says what it did
// with them in the end, once.
func TestImportDeletedPeopleMeanwhile(t *testing.T) {
	w := newDeletedPeople(t)
	signIn := func(uid string, seq uint64) (uint64, bool) {
		seq, ok := w.meanwhile(subject.AuthUser(w.project, w.env, uid), seq, event.UserCreated, uid, lookAfterRecord{"uid": uid, "anonymous": false,
			"email": uid + "@example.com", "displayName": "By themselves", "createdAt": "2026-03-02T03:04:05Z", "roles": []any{"new"},
			"providers": []any{map[string]any{"issuer": importTokens + w.firebase, "sub": uid}}})
		if ok {
			w.meanwhile(subject.AuthLink(w.project, w.env, importTokens+w.firebase, uid), 0, event.IdentityLinked, uid, lookAfterRecord{"uid": uid})
		}
		return seq, ok
	}
	remove := func(uid string, seq uint64) bool {
		_, ok := w.meanwhile(subject.AuthUser(w.project, w.env, uid), seq, event.UserDeleted, uid, lookAfterRecord{"uid": uid, "deletedAt": "2026-12-01T10:00:00Z"})
		return ok
	}
	for _, c := range []struct {
		what string
		here bool
		do   func(uid string, seq uint64, r map[string]any) bool
	}{
		{"signs in for the first time", false, func(uid string, _ uint64, _ map[string]any) bool {
			_, ok := signIn(uid, 0)
			return ok
		}},
		{"signs in for the first time and is deleted at once", false, func(uid string, _ uint64, _ map[string]any) bool {
			seq, ok := signIn(uid, 0)
			return ok && remove(uid, seq)
		}},
		{"becomes just what the export says", true, func(uid string, seq uint64, r map[string]any) bool {
			google := map[string]any{"issuer": importGoogle, "sub": "g" + uid}
			r["displayName"], r["roles"], r["providers"] = "Name", []any{"theirs"}, append(r["providers"].([]any), google)
			_, ok := w.meanwhile(subject.AuthUser(w.project, w.env, uid), seq, event.UserUpdated, uid, r)
			if ok {
				w.meanwhile(subject.AuthLink(w.project, w.env, importGoogle, "g"+uid), 0, event.IdentityLinked, uid, lookAfterRecord{"uid": uid})
			}
			return ok
		}},
		{"is blocked and gets a role", true, func(uid string, seq uint64, r map[string]any) bool {
			r["disabled"], r["roles"] = true, []any{"r", "new"}
			_, ok := w.meanwhile(subject.AuthUser(w.project, w.env, uid), seq, event.UserUpdated, uid, r)
			return ok
		}},
		{"signs in with one more account", true, func(uid string, seq uint64, r map[string]any) bool {
			r["providers"] = append(r["providers"].([]any), map[string]any{"issuer": "https://appleid.apple.com", "sub": "own" + uid})
			_, ok := w.meanwhile(subject.AuthUser(w.project, w.env, uid), seq, event.UserLinked, uid, r)
			return ok
		}},
		{"is deleted", true, func(uid string, seq uint64, _ map[string]any) bool { return remove(uid, seq) }},
	} {
		for _, keep := range []bool{false, true} {
			landed := 0
			for nth := 1; ; nth++ {
				if nth > 60 {
					t.Fatalf("somebody %s before each of 60 messages, and the import hasn't written about them yet", c.what)
				}
				uid, after := fmt.Sprintf("u%d-%s", nth, lookAfterWord(5)), fmt.Sprintf("v%d-%s", nth, lookAfterWord(5))
				r, seq := map[string]any{}, uint64(0)
				if c.here {
					r = map[string]any{"uid": uid, "anonymous": false, "displayName": "Here", "createdAt": "2026-01-02T03:04:05Z", "roles": []any{"r"},
						"providers": []any{map[string]any{"issuer": importTokens + w.firebase, "sub": uid}}}
					seq, _ = w.meanwhile(subject.AuthUser(w.project, w.env, uid), 0, event.UserCreated, uid, r)
					w.theirs(uid, importTokens+w.firebase, uid)
				}
				n, did := 0, false
				url := deletedLine(t, w.url, func(string) {
					if n++; n == nth {
						did = c.do(uid, seq, maps.Clone(r))
					}
				})
				file := w.file(exported{"localId": uid, "displayName": "Name", "customAttributes": attributes(map[string]any{"roles": []string{"theirs"}}),
					"providerUserInfo": []any{map[string]any{"providerId": "google.com", "rawId": "g" + uid}}}, exported{"localId": after})
				args := []string{"import", file, "-firebase-project=" + w.firebase, "-json"}
				if keep {
					args = append(args, "-keep-access")
				}
				what := fmt.Sprintf("somebody %s before message %d of an import (-keep-access %t)", c.what, nth, keep)
				out, err := w.runAt(url, args...)
				if err != nil {
					t.Fatalf("%s, and it ends with %v, after %q", what, err, out)
				}
				w.tells(what, w.saysDeleted(out), uid, after, keep)
				ev, got := w.last(uid)
				if !did { // the import had written about them before
					break
				}
				landed++
				if ev.Type == event.UserDeleted {
					if owner := w.links()[strings.TrimPrefix(subject.AuthLink(w.project, w.env, importGoogle, "g"+uid), strings.TrimSuffix(subject.AuthFilter(w.project, w.env), ">")+"link.")]; owner != "" {
						t.Fatalf("%s, and then it says whose their Google account is: %s", what, owner)
					}
				} else if strings.Contains(c.what, "deleted") || got["displayName"] != "Name" {
					t.Fatalf("%s, and their newest event is a %s with %v then, want the name of the export", what, ev.Type, got)
				}
			}
			if landed < 2 {
				t.Errorf("somebody %s: the import sends %d messages up to its write about them, want one that reads and one that writes", c.what, landed)
			}
		}
	}
}

// Several changes in a row don't stop it either, nor a deletion after them. If they go on and on
// it may give up, but not without an error.
func TestImportDeletedPeopleMeanwhileAgain(t *testing.T) {
	w := newDeletedPeople(t)
	for _, c := range []struct {
		times  int
		delete bool
	}{{1, false}, {2, false}, {4, false}, {0, true}, {1, true}, {4, true}, {40, false}} {
		for _, keep := range []bool{false, true} {
			uid, after := "u-"+lookAfterWord(8), "v-"+lookAfterWord(8)
			mine := subject.AuthUser(w.project, w.env, uid)
			r := map[string]any{"uid": uid, "anonymous": false, "displayName": "Here", "createdAt": "2026-01-02T03:04:05Z"}
			seq, _ := w.meanwhile(mine, 0, event.UserCreated, uid, r)
			times, deleted := 0, false
			url := deletedLine(t, w.url, func(subj string) {
				if subj != mine {
					return
				}
				switch {
				case times < c.times:
					times++
					r["disabled"], r["claims"] = times%2 == 1, map[string]any{"n": strconv.Itoa(times)}
					seq, _ = w.meanwhile(mine, seq, event.UserUpdated, uid, r)
				case c.delete && !deleted:
					deleted = true
					w.meanwhile(mine, seq, event.UserDeleted, uid, lookAfterRecord{"uid": uid, "deletedAt": "2026-12-01T10:00:00Z"})
				}
			})
			args := []string{"import", w.file(exported{"localId": uid, "displayName": "Name"}, exported{"localId": after}), "-firebase-project=" + w.firebase, "-json"}
			if keep {
				args = append(args, "-keep-access")
			}
			what := fmt.Sprintf("somebody is changed right before each of the import's first %d writes about them (-keep-access %t), and deleted before the next: %t", c.times, keep, c.delete)
			out, err := w.runAt(url, args...)
			if err != nil && c.times > 4 {
				if seqs, _ := w.about(after); len(seqs) > 0 {
					t.Fatalf("%s, and the import gives up with %v, but goes on with the next in the export: %q", what, err, out)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s, and it ends with %v, after %q", what, err, out)
			}
			if times != c.times || deleted != c.delete {
				t.Fatalf("%s, and it succeeds after %d of these writes with %q", what, times, out)
			}
			w.tells(what, w.saysDeleted(out), uid, after, keep)
			if ev, _ := w.last(uid); (ev.Type == event.UserDeleted) != c.delete {
				t.Fatalf("%s, and their newest event is a %s then", what, ev.Type)
			}
		}
	}
}

// Somebody can sign in with an account under an id of their own while the import is about to
// give it to the id that the export has. Then that one is a conflict, as it is if they came
// before, and the import goes on.
func TestImportDeletedPeopleAccountsMeanwhile(t *testing.T) {
	w := newDeletedPeople(t)
	for _, c := range []struct {
		issuer string
		here   bool
	}{{importGoogle, false}, {importGoogle, true}, {"https://appleid.apple.com", true}, {importTokens + w.firebase, false}} {
		landed := 0
		for nth := 1; ; nth++ {
			if nth > 60 {
				t.Fatal("somebody signs in before each of 60 messages, and the import hasn't given anybody the account yet")
			}
			uid, after, other := fmt.Sprintf("u%d-%s", nth, lookAfterWord(5)), fmt.Sprintf("v%d-%s", nth, lookAfterWord(5)), fmt.Sprintf("x%d-%s", nth, lookAfterWord(5))
			if c.here {
				w.oneHere(uid, nil)
			}
			sub := map[string]string{importGoogle: "g" + uid, "https://appleid.apple.com": "a" + uid}[c.issuer]
			if sub == "" { // the account that everybody in an export has with Firebase
				sub = uid
			}
			n, did := 0, false
			url := deletedLine(t, w.url, func(string) {
				if n++; n != nth {
					return
				}
				if _, did = w.meanwhile(subject.AuthLink(w.project, w.env, c.issuer, sub), 0, event.IdentityLinked, other, lookAfterRecord{"uid": other}); did {
					w.meanwhile(subject.AuthUser(w.project, w.env, other), 0, event.UserCreated, other, lookAfterRecord{"uid": other, "anonymous": false,
						"createdAt": "2026-03-02T03:04:05Z", "providers": []any{map[string]any{"issuer": c.issuer, "sub": sub}}})
				}
			})
			file := w.file(exported{"localId": uid, "displayName": "Name", "providerUserInfo": []any{map[string]any{"providerId": "google.com", "rawId": "g" + uid},
				map[string]any{"providerId": "apple.com", "rawId": "a" + uid}}}, exported{"localId": after})
			out, err := w.runAt(url, "import", file, "-firebase-project="+w.firebase, "-json")
			s := w.saysDeleted(out)
			what := fmt.Sprintf("somebody signs in with the account %s %s before message %d", c.issuer, sub, nth)
			if ev, _ := w.last(after); ev.Type != event.UserCreated || !slices.Contains(s.Created, after) {
				t.Fatalf("%s, and the one after them in the export isn't here: %q, %v", what, out, err)
			}
			if len(s.Deleted) > 0 {
				t.Fatalf("%s, and the import says that %q were deleted here", what, s.Deleted)
			}
			if !did { // the account was the import's by then
				if err != nil || len(s.Conflicts) > 0 {
					t.Fatalf("an import that nobody was faster than says %q and %v", out, err)
				}
				break
			}
			landed++
			if err == nil || len(s.Conflicts) != 1 || s.Conflicts[0].UID != uid {
				t.Fatalf("%s, and the import says %q and %v, want the one in the export as a conflict", what, out, err)
			}
			var why struct {
				Conflicts []struct {
					Reason string `json:"reason"`
				} `json:"conflicts"`
			}
			if err := json.Unmarshal([]byte(out), &why); err != nil {
				t.Fatal(err)
			}
			if r := why.Conflicts[0].Reason; !strings.Contains(r, sub) && !strings.Contains(r, other) && !strings.Contains(r, c.issuer) {
				t.Fatalf("%s, and the reason for the conflict is %q, want one that says which account it is, or whose", what, r)
			}
		}
		if landed < 2 {
			t.Errorf("the import sends %d messages before it gives somebody their account with %s, want at least one that looks whose it is and one that takes it", landed, c.issuer)
		}
	}
}

// Only somebody else's change is a reason to try again. When nothing can be written, neither
// a person nor whose an account is, the import ends there with an error, as ever.
func TestImportDeletedPeopleStillStops(t *testing.T) {
	w := newDeletedPeople(t)
	w.oneHere("cem", nil)
	w.remove("cem")
	w.oneHere("ana", nil)
	// Everything about bea is as the export has it, but her account isn't anybody's yet.
	w.oneHere("bea", lookAfterRecord{"providers": []any{map[string]any{"issuer": importTokens + w.firebase, "sub": "bea"}}})
	st, err := w.js.Stream(t.Context(), w.name())
	if err != nil {
		t.Fatal(err)
	}
	full := st.CachedInfo().Config
	full.MaxMsgSize = 100
	if _, err := w.js.UpdateStream(t.Context(), full); err != nil {
		t.Fatal(err)
	}
	for _, export := range [][]exported{
		{{"localId": "bo"}, {"localId": "cem"}, {"localId": "zoe"}},
		{{"localId": "ana", "displayName": "Ana"}, {"localId": "cem"}, {"localId": "zoe"}},
		{{"localId": "bea", "email": "a-bea@example.com", "displayName": "Here"}, {"localId": "cem"}, {"localId": "zoe"}},
	} {
		uid := export[0]["localId"].(string)
		for _, flags := range [][]string{nil, {"-keep-access"}, {"-json"}} {
			var mu sync.Mutex
			sent := map[string]int{}
			url := deletedLine(t, w.url, func(subj string) {
				mu.Lock()
				defer mu.Unlock()
				sent[subj]++
			})
			out, err := w.runAt(url, append([]string{"import", w.file(export...), "-firebase-project=" + w.firebase}, flags...)...)
			if err == nil {
				t.Errorf("an import with %q of %s, about whom nothing can be written, succeeds and prints %q", flags, uid, out)
			}
			mu.Lock()
			about := func(uid string) int { return sent[subject.AuthUser(w.project, w.env, uid)] }
			if n := about("zoe"); n > 0 {
				t.Errorf("nothing can be written about %s, and an import with %q goes on with the next in the export: %q, %v", uid, flags, out, err)
			}
			if n := about(uid); n > 1 {
				t.Errorf("an import with %q sends its event about %s %d times, though the server refuses it for another reason than somebody else's change", flags, uid, n)
			}
			mu.Unlock()
		}
	}
	// Nobody has to be written for these.
	if s := w.saysDeleted(w.imported(w.file(exported{"localId": "cem", "disabled": true}), "-json")); !slices.Equal(s.Deleted, []string{"cem"}) {
		t.Errorf("an import of cem, who was deleted, says %+v", s)
	}
}

func TestImportDeletedPeopleIsInTheHelp(t *testing.T) {
	help := lookAfterQuietly(t, func() { _ = usersCmd([]string{"-h"}, strings.NewReader(""), io.Discard) })
	docs, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	visible := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, section, _ := strings.Cut(visible, "\n### Importing users\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range map[string]string{"the help of flyerbase users": help, "docs/auth-api.md, under Importing users,": section} {
		if !regexp.MustCompile(`(?i)\bdeleted\b`).MatchString(text) {
			t.Errorf("%s says nothing about people who were deleted:\n%s", where, text)
		}
	}
	if !strings.Contains(section, "`deleted`") {
		t.Errorf("docs/auth-api.md, under Importing users, doesn't name the list `deleted` that -json has:\n%s", section)
	}
}

// The program itself ends well when all that it left out are people who were deleted.
func TestImportDeletedPeopleProgram(t *testing.T) {
	w := newDeletedPeople(t)
	for _, uid := range []string{"cem", "dia"} {
		w.oneHere(uid, nil)
		w.erase(uid)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "users", "import", "-", "-firebase-project", w.firebase, "-project", w.project, "-env", w.env)
	cmd.Env = append(os.Environ(), "LOOK_AFTER_PEOPLE_MAIN=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+w.url)
	cmd.Stdin = strings.NewReader(`{"users": [{"localId": "ana"}, {"localId": "cem"}, {"localId": "bo"}, {"localId": "dia"}]}`)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	want := firstLine("imported", 2, 0, 0, 0) + strings.Join(deletedLines("cem", "dia"), "\n") + "\n"
	if err := cmd.Run(); err != nil || errOut.Len() > 0 || out.String() != want {
		t.Errorf("flyerbase users import: %v, %q and\n%s\nwant\n%s", err, errOut.String(), out.String(), want)
	}
}

func TestImportDeletedPeopleDemo(t *testing.T) {
	nc, js := testenv.NATS(t)
	w := &deletedPeople{importAgain: &importAgain{&lookAfterPeople{t: t, js: js, url: nc.ConnectedUrl(), project: "acme", env: "prod"}, "acme-prod"}, own: map[uint64]bool{}}
	w.stream()
	for _, uid := range []string{"ana", "bo"} {
		w.oneHere(uid, nil)
	}
	w.erase("bo")
	file := w.file(
		exported{"localId": "ana", "email": "ana@example.com", "displayName": "Ana Costa"},
		exported{"localId": "bo", "email": "bo@example.com", "displayName": "Bo Lind"},
		exported{"localId": "cem", "email": "cem@example.com", "displayName": "Cem Oz"})
	fmt.Println("Bo asked to be deleted. The export from Firebase is older, and still has them.")
	show := func(args ...string) string {
		var out string
		var err error
		args = append(args, "-firebase-project="+w.firebase)
		lookAfterQuietly(t, func() { out, err = w.run(args...) })
		fmt.Printf("\n$ flyerbase users %s\n%s", strings.ReplaceAll(strings.Join(args, " "), file, "users.json"), out)
		if err != nil {
			fmt.Printf("error: %v\n", err)
		}
		return out
	}
	before := show("import", file, "-dry-run")
	after := show("import", file)
	fmt.Println()
	for _, uid := range []string{"ana", "bo", "cem"} {
		if out, err := w.run("show", uid); err != nil {
			fmt.Println(uid + ": " + err.Error())
		} else {
			name := regexp.MustCompile(`(?m)^name\s+(.*)$`).FindStringSubmatch(out)
			if name == nil {
				t.Fatalf("flyerbase users show %s prints %q", uid, out)
			}
			fmt.Println(uid + ": " + name[1])
		}
	}
	for verb, out := range map[string]string{"would import": before, "imported": after} {
		if want := firstLine(verb, 1, 1, 0, 0) + strings.Join(deletedLines("bo"), "\n") + "\n"; out != want {
			t.Fatalf("an import says %q, want %q", out, want)
		}
	}
	if ev, _ := w.last("bo"); ev.Type != event.UserDeleted {
		t.Fatalf("bo is here again: %s", ev.Type)
	}
}
