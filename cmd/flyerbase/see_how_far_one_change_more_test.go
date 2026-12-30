package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// seeOneState wants that out has one line about the function name, with this word for its
// state.
func seeOneState(t *testing.T, out, name, state string) {
	t.Helper()
	n := 0
	for _, line := range strings.Split(out, "\n") {
		words := strings.Fields(line)
		if len(words) < 2 || words[0] != name {
			continue
		}
		n++
		if got := strings.Join(words[1:], " "); got != state && !strings.HasPrefix(got, state+" ") {
			t.Errorf("%s is %q, want %q in:\n%s", name, got, state, out)
		}
	}
	if n != 1 {
		t.Errorf("%d lines about %s, want one in:\n%s", n, name, out)
	}
}

// says wants the same states with -json and in words.
func (h *seeOneChange) says(w historyWrite, change string, want map[string]string) {
	h.t.Helper()
	version := strconv.FormatUint(w.version, 10)
	h.report(w, change, want, "-version", version)
	out, err := h.run(h.path, "-version", version)
	seeOneOK(h.t, err)
	seeOneLine(h.t, out, h.path, version, change)
	for name, state := range want {
		seeOneState(h.t, out, name, state)
	}
}

// A function that began to listen after a change never gets it, however much it has done since.
func TestSeeHowFarOneChangeLate(t *testing.T) {
	h := seeOneNew(t, 1)
	early, late := historyWord("fn-early"), historyWord("fn-late")
	first := h.listen(early, h.path)
	old := h.change(event.DocumentCreated, time.Time{})
	time.Sleep(20 * time.Millisecond)
	second := h.listen(late, h.path)
	time.Sleep(20 * time.Millisecond)
	mid := h.change(event.DocumentUpdated, time.Time{})
	last := h.change(event.DocumentUpdated, time.Time{})
	h.says(old, "created", map[string]string{early: "waiting", late: "newer"})

	held := h.take(second, false)
	h.says(old, "created", map[string]string{early: "waiting", late: "newer"})
	h.says(mid, "updated", map[string]string{early: "waiting", late: "given"})
	seeOneOK(t, held.DoubleAck(t.Context()))
	h.says(old, "created", map[string]string{early: "waiting", late: "newer"})
	h.says(mid, "updated", map[string]string{early: "waiting", late: "finished"})
	h.says(last, "updated", map[string]string{early: "waiting", late: "waiting"})

	h.take(second, true)
	h.take(first, true)
	h.says(old, "created", map[string]string{early: "finished", late: "newer"})
	h.says(mid, "updated", map[string]string{early: "waiting", late: "finished"})
	h.says(last, "updated", map[string]string{early: "waiting", late: "finished"})
}

// A function that is at work on one change still waits for the ones that it hasn't got.
func TestSeeHowFarOneChangeHeld(t *testing.T) {
	h := seeOneNew(t, 1)
	name := historyWord("fn-held")
	c := h.listen(name, h.path)
	var changes []historyWrite
	for range 4 {
		changes = append(changes, h.change(event.DocumentUpdated, time.Time{}))
	}
	states := func(want ...string) {
		t.Helper()
		for i, w := range changes {
			h.says(w, "updated", map[string]string{name: want[i]})
		}
	}
	states("waiting", "waiting", "waiting", "waiting")
	first := h.take(c, false)
	states("given", "waiting", "waiting", "waiting")
	second := h.take(c, false)
	states("given", "given", "waiting", "waiting")
	// NATS says only up to where all are done.
	seeOneOK(t, second.DoubleAck(t.Context()))
	states("given", "given", "waiting", "waiting")
	seeOneOK(t, first.DoubleAck(t.Context()))
	states("finished", "finished", "waiting", "waiting")
	h.take(c, false)
	states("finished", "finished", "given", "waiting")
}

// To erase a document is a change too, and the one after a deletion.
func TestSeeHowFarOneChangeErased(t *testing.T) {
	h := seeOneNew(t, 2)
	name, other := historyWord("fn-erased"), historyWord("fn-done")
	h.listen(name, h.path)
	done := h.listen(other, h.path)
	created := h.change(event.DocumentCreated, time.Time{})
	at := historyTime().Truncate(time.Second)
	erased := h.write(h.path, historyWrite{typ: event.DocumentErased, at: at, by: event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-erasure"}})
	h.take(done, true)
	h.report(erased, "erased", map[string]string{name: "waiting", other: "waiting"})
	h.take(done, true)
	h.report(erased, "erased", map[string]string{name: "waiting", other: "finished"})
	h.says(erased, "erased", map[string]string{name: "waiting", other: "finished"})
	h.says(created, "created", map[string]string{name: "waiting", other: "finished"})
}

// A listener to one document doesn't listen to another whose path begins or ends the same.
func TestSeeHowFarOneChangeNeighbours(t *testing.T) {
	h := seeOneNew(t, 1)
	path := h.path
	coll, id, _ := strings.Cut(path, "/")
	names := map[string]string{}
	for _, p := range []string{path, path + "x", path + "/lines/" + id, coll + "x/" + id, coll + "/{id}", coll + "x/{id}"} {
		names[p] = historyWord("fn-near")
		h.path = strings.NewReplacer("{id}", id).Replace(p)
		h.listen(names[p], p)
	}
	for p, listeners := range map[string][]string{
		path:                   {path, coll + "/{id}"},
		path + "x":             {path + "x", coll + "/{id}"},
		path + "xy":            {coll + "/{id}"},
		path[:len(path)-1]:     {coll + "/{id}"},
		path + "/lines/" + id:  {path + "/lines/" + id},
		path + "/lines/" + "y": nil,
		coll + "x/" + id:       {coll + "x/" + id, coll + "x/{id}"},
	} {
		h.path = p
		w := h.change(event.DocumentCreated, time.Time{})
		want := map[string]string{}
		for _, l := range listeners {
			want[names[l]] = "waiting"
		}
		h.says(w, "created", want)
	}
}
