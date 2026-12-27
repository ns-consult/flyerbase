package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// schedulesEnv has this test binary be flyerbase itself.
const schedulesEnv = "FLYERBASE_TEST_SCHEDULES"

func init() {
	if os.Getenv(schedulesEnv) != "" {
		_ = os.Unsetenv(schedulesEnv)
		main()
		os.Exit(0)
	}
}

const (
	schedulesNotFired = "not yet, or no longer kept"
	schedulesNoNext   = "not known yet"
)

// schedulesCloud is an environment whose schedules a dispatcher has applied.
type schedulesCloud struct {
	t   *testing.T
	url string
	e   schedule.Env
}

func newSchedulesCloud(t *testing.T) *schedulesCloud {
	t.Helper()
	nc, js := testenv.NATS(t)
	c := &schedulesCloud{t: t, url: nc.ConnectedUrl(), e: schedule.Env{JS: js, Project: schedulesWord("p"), Env: schedulesWord("e")}}
	c.ensure()
	return c
}

func (c *schedulesCloud) ensure() {
	c.t.Helper()
	if err := c.e.Ensure(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
}

// other is another project or environment on the same server.
func (c *schedulesCloud) other(project, env string) *schedulesCloud {
	c.t.Helper()
	o := &schedulesCloud{t: c.t, url: c.url, e: schedule.Env{JS: c.e.JS, Project: project, Env: env}}
	o.ensure()
	return o
}

func (c *schedulesCloud) apply(specs ...schedule.Spec) {
	c.t.Helper()
	if err := c.e.Apply(c.t.Context(), specs); err != nil {
		c.t.Fatal(err)
	}
}

func (c *schedulesCloud) stream() jetstream.Stream {
	c.t.Helper()
	st, err := c.e.JS.Stream(c.t.Context(), c.e.Stream())
	if err != nil {
		c.t.Fatal(err)
	}
	return st
}

// messages are all messages on a subject of the schedules stream, oldest first.
func (c *schedulesCloud) messages(subj string) []*jetstream.RawStreamMsg {
	c.t.Helper()
	st := c.stream()
	var all []*jetstream.RawStreamMsg
	for seq := uint64(1); ; {
		m, err := st.GetMsg(c.t.Context(), seq, jetstream.WithGetMsgSubject(subj))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return all
		}
		if err != nil {
			c.t.Fatal(err)
		}
		all = append(all, m)
		seq = m.Sequence + 1
	}
}

// byTimetable are the events that NATS itself fired for a schedule.
func (c *schedulesCloud) byTimetable(name string) []*jetstream.RawStreamMsg {
	c.t.Helper()
	return slices.DeleteFunc(c.messages(c.e.FiredSubject(name)), func(m *jetstream.RawStreamMsg) bool {
		return m.Header.Get("Nats-Scheduler") == ""
	})
}

// byHand are the other events there.
func (c *schedulesCloud) byHand(name string) []*jetstream.RawStreamMsg {
	c.t.Helper()
	return slices.DeleteFunc(c.messages(c.e.FiredSubject(name)), func(m *jetstream.RawStreamMsg) bool {
		return m.Header.Get("Nats-Scheduler") != ""
	})
}

// fires applies all these schedules with a cron for the next seconds in each of the first n, and waits until the
// timetable has fired those. Whoever is so slow that a cron has gone by before it was there tries again.
func (c *schedulesCloud) fires(n int, specs ...schedule.Spec) {
	c.t.Helper()
	for try := range 6 {
		due := time.Now().Add(time.Duration(1200+1500*try) * time.Millisecond)
		for i := range specs[:n] {
			specs[i].Cron = schedulesAt(due.In(schedulesZone(c.t, specs[i].TimeZone)))
		}
		c.apply(specs...)
		for left := specs[:n]; time.Since(due) < 1500*time.Millisecond; time.Sleep(10 * time.Millisecond) {
			for len(left) > 0 && len(c.byTimetable(left[0].Name)) > 0 {
				left = left[1:]
			}
			if len(left) == 0 {
				return
			}
		}
	}
	c.t.Fatal("NATS doesn't fire the schedules")
}

// run calls the command in this process, with each flag before, between or after the rest.
func (c *schedulesCloud) run(args ...string) (string, error) {
	places := make([][]string, len(args)+1)
	for _, f := range [][]string{{"-nats", c.url}, {"-project", c.e.Project}, {"-env", c.e.Env}} {
		i := rand.IntN(len(places))
		places[i] = append(places[i], f...)
	}
	all := places[0]
	for i, a := range args {
		all = append(append(all, a), places[i+1]...)
	}
	var out bytes.Buffer
	err := schedulesCmd(all, &out)
	return out.String(), err
}

// lists checks all that list prints, a line of five columns for each of these.
func (c *schedulesCloud) lists(want ...[]string) {
	c.t.Helper()
	out, err := c.run("list")
	if err != nil {
		c.t.Fatalf("flyerbase schedules list: %v", err)
	}
	want = slices.Clone(want)
	slices.SortFunc(want, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	want = slices.Insert(want, 0, []string{"NAME", "TIMETABLE", "TIME ZONE", "LAST FIRED", "NEXT"})
	if got := schedulesColumns(out); !reflect.DeepEqual(got, want) {
		c.t.Errorf("flyerbase schedules list prints\n%s\nwant these columns\n%q", out, want)
	}
}

func schedulesColumns(out string) [][]string {
	var lines [][]string
	for line := range strings.Lines(out) {
		lines = append(lines, regexp.MustCompile(`  +`).Split(strings.TrimRight(line, " \n"), -1))
	}
	return lines
}

// start starts a schedule by hand and gives the id that is printed.
func (c *schedulesCloud) start(name string) string {
	c.t.Helper()
	out, err := c.run("run", name)
	if err != nil {
		c.t.Fatalf("flyerbase schedules run %s: %v", name, err)
	}
	id := strings.TrimSuffix(out, "\n")
	if id == "" || out != id+"\n" || strings.ContainsAny(id, " \t\r\n") {
		c.t.Fatalf("flyerbase schedules run %s prints %q, want the event's id on a line", name, out)
	}
	return id
}

// startMany starts a schedule 120 times by hand.
func (c *schedulesCloud) startMany(name string) {
	c.t.Helper()
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for range 20 {
				if _, err := c.run("run", name); err != nil {
					c.t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

// manyMore leaves n more events like the one of a schedule's last start by hand, as weeks of them would.
func (c *schedulesCloud) manyMore(name string, n int) {
	c.t.Helper()
	all := c.byHand(name)
	last := all[len(all)-1]
	for range n {
		m := &nats.Msg{Subject: last.Subject, Header: maps.Clone(last.Header), Data: last.Data}
		m.Header.Del(nats.MsgIdHdr)
		// With 4,000 on their way it waits for NATS, on a busy machine for longer than the 200 ms that it would by itself.
		if _, err := c.e.JS.PublishMsgAsync(m, jetstream.WithStallWait(30*time.Second)); err != nil {
			c.t.Fatal(err)
		}
	}
	select {
	case <-c.e.JS.PublishAsyncComplete():
	case <-time.After(30 * time.Second):
		c.t.Fatalf("%d events aren't stored after 30 seconds", n)
	}
}

// refused runs a command that has to fail, print nothing and leave the stream as it is.
func (c *schedulesCloud) refused(args ...string) string {
	c.t.Helper()
	before := c.stream().CachedInfo().State.LastSeq
	out, err := c.run(args...)
	if err == nil || out != "" {
		c.t.Fatalf("flyerbase schedules %q prints %q, with the error %v: want nothing, and an error", args, out, err)
	}
	if after := c.stream().CachedInfo().State.LastSeq; after != before {
		c.t.Fatalf("flyerbase schedules %q fails with %v, and writes %d messages", args, err, after-before)
	}
	return err.Error()
}

// schedulesWord makes up a word, another one at each call.
func schedulesWord(begin string) string {
	b := []byte(begin)
	for range 5 + rand.IntN(6) {
		b = append(b, byte('a'+rand.IntN(26)))
	}
	return string(b)
}

// schedulesName makes up the name of a schedule.
func schedulesName() string {
	return schedulesWord([]string{"a", "z-", "fn-", "m_", "7"}[rand.IntN(5)])
}

func schedulesZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// schedulesAt is a cron for this second, and for no other within months.
func schedulesAt(at time.Time) string {
	other := (int(at.Month())+5)%12 + 1
	return fmt.Sprintf("%d %d %d %d %d,%d *", at.Second(), at.Minute(), at.Hour(), at.Day(), int(at.Month()), other)
}

// row is what list has to say of a schedule that has fired, going by what NATS has kept.
func (c *schedulesCloud) row(name, timetable, zone string, loc *time.Location) []string {
	c.t.Helper()
	all := c.byTimetable(name)
	last := all[len(all)-1]
	next, err := time.Parse(time.RFC3339Nano, last.Header.Get("Nats-Schedule-Next"))
	if err != nil {
		c.t.Fatal(err)
	}
	return []string{name, timetable, zone, last.Time.In(loc).Format(time.RFC3339), next.In(loc).Format(time.RFC3339)}
}

// Before the timetable has fired a schedule, list has its timetable, and says that the rest
// isn't known.
func TestSchedulesListBeforeTheyFire(t *testing.T) {
	c := newSchedulesCloud(t)
	if out, err := c.run("list"); err != nil || out != "no schedules\n" {
		t.Errorf("without a schedule, list prints %q: %v", out, err)
	}
	specs := []schedule.Spec{
		{Cron: "0 0 2 * * *", TimeZone: "America/New_York"}, {Cron: "0 30 9 * * MON-FRI"}, {Cron: "@daily"},
		{Cron: "@yearly", TimeZone: "Asia/Kolkata"}, {Cron: "0 0 0 1 1 *", TimeZone: "UTC"}, {Every: "15m"}, {Every: "36h"}, {Every: "1h30m"},
	}
	var want [][]string
	for i := range specs {
		s := &specs[i]
		s.Name = schedulesName()
		timetable, zone := s.Cron, s.TimeZone
		if s.Every != "" {
			timetable = "every " + s.Every
		}
		if zone == "" {
			zone = "UTC"
		}
		want = append(want, []string{s.Name, timetable, zone, schedulesNotFired, schedulesNoNext})
	}
	c.apply(specs[0])
	c.lists(want[0])
	c.apply(specs...)
	c.lists(want...)

	// Another environment has others.
	for _, o := range []*schedulesCloud{c.other(c.e.Project, c.e.Env+"x"), c.other(c.e.Project+"x", c.e.Env)} {
		o.apply(schedule.Spec{Name: "elsewhere", Every: "2h"})
		o.lists([]string{"elsewhere", "every 2h", "UTC", schedulesNotFired, schedulesNoNext})
	}
	c.lists(want...)

	// One that is taken away isn't there any more.
	c.apply(specs[1:]...)
	c.lists(want[1:]...)
}

// The last and the next time are those of the timetable, in the schedule's own time zone.
func TestSchedulesListAfterTheyFired(t *testing.T) {
	t.Parallel()
	c := newSchedulesCloud(t)
	zones := map[string]string{}
	var specs []schedule.Spec
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "Australia/Lord_Howe", "Europe/London", "UTC", ""} {
		s := schedule.Spec{Name: schedulesName(), TimeZone: zone}
		zones[s.Name] = zone
		specs = append(specs, s)
	}
	loc := map[string]*time.Location{}
	for i := range specs {
		s := &specs[i]
		loc[s.Name] = schedulesZone(t, s.TimeZone)
	}
	never := schedule.Spec{Name: schedulesName(), Every: "3h"}
	kept, busy := specs[1].Name, specs[2].Name
	c.apply(never)

	// Starts by hand don't count, neither before the timetable fires nor after.
	c.start(never.Name)
	specs = append(specs, never)
	c.fires(len(specs)-1, specs...)
	specs = specs[:len(specs)-1]
	rows := func() map[string][]string {
		all := map[string][]string{never.Name: {never.Name, "every 3h", "UTC", schedulesNotFired, schedulesNoNext}}
		for _, s := range specs {
			zone := s.TimeZone
			if zone == "" {
				zone = "UTC"
			}
			all[s.Name] = c.row(s.Name, s.Cron, zone, loc[s.Name])
		}
		return all
	}
	want := rows()
	c.lists(slices.Collect(maps.Values(want))...)
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1010 * time.Millisecond))) // so that a start by hand is in another second
	for _, s := range specs[1:4] {
		c.start(s.Name)
	}
	c.startMany(busy)
	c.start(never.Name)
	if n := len(c.byHand(busy)); n != 121 {
		t.Fatalf("121 starts by hand leave %d events", n)
	}
	c.manyMore(specs[3].Name, 5000)
	c.lists(slices.Collect(maps.Values(want))...)

	// With a new timetable or time zone, what NATS said about the next time doesn't hold any more. That the
	// old one fired does. One that is taken out isn't there, whatever it has fired.
	changed, moved, again := specs[0], specs[4], specs[5]
	changed.Cron, moved.TimeZone = "0 0 5 * * *", "Asia/Tokyo"
	want[changed.Name][1], want[changed.Name][4] = changed.Cron, schedulesNoNext
	want[moved.Name] = c.row(moved.Name, moved.Cron, moved.TimeZone, schedulesZone(t, moved.TimeZone))
	want[moved.Name][4] = schedulesNoNext
	had := want[again.Name]
	delete(want, again.Name)
	others := append([]schedule.Spec{changed, moved, never}, specs[1:4]...)
	c.apply(others...)
	c.lists(slices.Collect(maps.Values(want))...)
	if msg := c.refused("run", again.Name); strings.Count(msg, again.Name) > 1 {
		t.Errorf("the error names a schedule that is gone: %q", msg)
	}
	// If it comes back as it was, it has a new timetable.
	want[again.Name] = append(had[:4:4], schedulesNoNext)
	c.apply(append(others, again)...)
	c.lists(slices.Collect(maps.Values(want))...)

	// The event of the last time is no longer kept.
	for _, name := range []string{kept, busy} {
		all := c.byTimetable(name)
		if err := c.stream().DeleteMsg(t.Context(), all[len(all)-1].Sequence); err != nil {
			t.Fatal(err)
		}
		want[name][3], want[name][4] = schedulesNotFired, schedulesNoNext
	}
	c.lists(slices.Collect(maps.Values(want))...)

	// The machine's own time zone makes no difference.
	cmd := schedulesProgram(t, c, "list")
	cmd.Env = append(cmd.Env, "TZ=Asia/Tokyo")
	inTokyo, err := cmd.Output()
	if here, herr := c.run("list"); err != nil || herr != nil || string(inTokyo) != here {
		t.Errorf("on a machine in Tokyo, list prints\n%s, and here\n%s: %v, %v", inTokyo, here, err, herr)
	}
}

// A schedule that fires often has the newest time, not the first.
func TestSchedulesListAnInterval(t *testing.T) {
	t.Parallel()
	c := newSchedulesCloud(t)
	name := schedulesName()
	c.apply(schedule.Spec{Name: name, Every: "1s"})
	fires := func(n int) {
		t.Helper()
		n += len(c.byTimetable(name))
		for end := time.Now().Add(20 * time.Second); len(c.byTimetable(name)) < n; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("NATS doesn't fire it again")
			}
		}
	}
	fires(1)
	c.startMany(name) // and the timetable goes on after them
	fires(1)
	byHand := false
	for range 50 {
		before := c.row(name, "every 1s", "UTC", time.UTC)
		if byHand {
			c.start(name)
		}
		out, err := c.run("list")
		if err != nil {
			t.Fatal(err)
		}
		if after := c.row(name, "every 1s", "UTC", time.UTC); !slices.Equal(before, after) {
			continue // it fired meanwhile
		}
		if got := schedulesColumns(out); len(got) != 2 || !slices.Equal(got[1], before) {
			t.Errorf("list prints\n%s\nwant %q", out, before)
		}
		if byHand {
			// Another interval: the last time is still known, and the next one isn't.
			c.apply(schedule.Spec{Name: name, Every: "2h"})
			row := c.row(name, "every 2h", "UTC", time.UTC)
			row[4] = schedulesNoNext
			c.lists(row)
			return
		}
		byHand = true // and once more right after a start by hand
	}
	t.Fatal("it fired during almost each of 50 lists")
}

// schedulesEvent is an event as a function gets it.
func schedulesEvent(t *testing.T, m *jetstream.RawStreamMsg) map[string]any {
	t.Helper()
	raw := schedule.Stamp(m.Header, m.Data, m.Sequence, m.Time)
	eventtest.CheckRaw(t, raw)
	var ev map[string]any
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

// A start by hand is one more event like those of the timetable, with an id and a time of its own.
func TestSchedulesRunStartsOneNow(t *testing.T) {
	t.Parallel()
	c := newSchedulesCloud(t)
	soon := schedule.Spec{Name: schedulesName(), TimeZone: "Asia/Kolkata"}
	often := schedule.Spec{Name: schedulesName(), Every: "7h"}
	both := []schedule.Spec{soon, often}
	c.fires(1, both...)
	soon = both[0]
	fired := len(c.byTimetable(soon.Name))
	elsewhere := c.other(c.e.Project, c.e.Env+"x")
	elsewhere.apply(soon)

	ids := map[string]bool{}
	begin := time.Now()
	start := func(name, as string) map[string]any {
		t.Helper()
		before, defs := c.stream().CachedInfo().State.LastSeq, c.messages("fb."+c.e.Project+"."+c.e.Env+".schedule.def.>")
		id := c.start(as)
		if ids[id] {
			t.Errorf("two starts have the id %s", id)
		}
		ids[id] = true
		if n := c.stream().CachedInfo().State.LastSeq - before; n != 1 {
			t.Fatalf("a start writes %d messages, want 1", n)
		}
		// The definition is what the timetable goes by: written anew, an interval would start over.
		if now := c.messages("fb." + c.e.Project + "." + c.e.Env + ".schedule.def.>"); !reflect.DeepEqual(now, defs) {
			t.Error("a start changes the timetables")
		}
		all := c.byHand(name)
		if len(all) == 0 {
			t.Fatalf("a start of %s has no event where its function looks for them", as)
		}
		ev := schedulesEvent(t, all[len(all)-1])
		// The dispatcher that is running now doesn't know of starts by hand: the event has to be whole as it is stored.
		var stored map[string]any
		if err := json.Unmarshal(all[len(all)-1].Data, &stored); err != nil || !reflect.DeepEqual(stored, ev) {
			t.Fatalf("a start stores %s, which isn't yet the event that the function should get, %v", all[len(all)-1].Data, ev)
		}
		if ev["id"] != id {
			t.Errorf("the event's id is %v, and %s is printed", ev["id"], id)
		}
		if ev["correlationid"] != id {
			t.Errorf("the event's chain is %v, want one of its own, %s", ev["correlationid"], id)
		}
		at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(ev["time"]))
		if err != nil || at.Before(begin.Add(-time.Second)) || at.After(time.Now().Add(time.Second)) {
			t.Errorf("the event's time is %v, want now", ev["time"])
		}
		return ev
	}
	own := func(ev map[string]any) map[string]any {
		ev = maps.Clone(ev)
		for _, k := range []string{"id", "correlationid", "time"} {
			delete(ev, k)
		}
		return ev
	}
	regular := schedulesEvent(t, c.byTimetable(soon.Name)[0])
	for range 12 { // several within a second
		if ev := start(soon.Name, soon.Name); !reflect.DeepEqual(own(ev), own(regular)) || ev["id"] == regular["id"] {
			t.Fatalf("a start by hand gives the event\n%v\nand the timetable\n%v", ev, regular)
		}
	}
	data := func(ev map[string]any, s schedule.Spec) {
		t.Helper()
		want := map[string]any{"schedule": s.Name, "cron": s.Cron, "every": s.Every, "timeZone": s.TimeZone}
		if !reflect.DeepEqual(ev["data"], want) || ev["subject"] != "schedules/"+s.Name || ev["type"] != event.ScheduleFired {
			t.Errorf("the event is %v, want the data %v", ev, want)
		}
	}
	data(start(often.Name, often.Name), often)
	often.Every = "9h"
	c.apply(soon, often)
	data(start(often.Name, often.Name), often)
	if n := len(elsewhere.byHand(soon.Name)); n != 0 {
		t.Errorf("starts in one environment start %d in another", n)
	}
	if n := len(c.byTimetable(soon.Name)); n != fired {
		t.Errorf("the timetable has fired %d times, want %d", n, fired)
	}

	// Starts of programs of their own, which know nothing of each other.
	for range 3 {
		out, err := schedulesProgram(t, c, "run", soon.Name).Output()
		if id := strings.TrimSuffix(string(out), "\n"); err != nil || id == "" || ids[id] {
			t.Errorf("the program prints %q, which another start has printed too, or fails: %v", out, err)
		} else {
			ids[id] = true
		}
	}

	// Starts at the same time, each with an id of its own.
	var wg sync.WaitGroup
	var mu sync.Mutex
	for range 8 {
		wg.Go(func() {
			for range 10 {
				out, err := c.run("run", soon.Name)
				mu.Lock()
				out = strings.TrimSuffix(out, "\n")
				if err != nil || ids[out] {
					t.Errorf("one of many starts prints %q, which another has printed too, or fails: %v", out, err)
				}
				ids[out] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if n := len(c.byHand(soon.Name)); n != 12+3+80 {
		t.Errorf("%d starts leave %d events", 12+3+80, n)
	}
}

// A Function's schedule goes by fn- and the Function's name. Either name starts it.
func TestSchedulesRunFindsItByName(t *testing.T) {
	c := newSchedulesCloud(t)
	word, both, plain := schedulesWord("w"), schedulesWord("b"), schedulesWord("q")
	s := func(name string) schedule.Spec { return schedule.Spec{Name: name, Every: "5h"} }
	nobody := func(name string) {
		t.Helper()
		names := []string{"fn-" + word, both, "fn-" + both, plain}
		slices.Sort(names)
		if msg := c.refused("run", name); !strings.Contains(msg, name) || !strings.Contains(msg, strings.Join(names, ", ")) {
			t.Errorf("for %s, which doesn't exist, the error is %q, want one with the names %s", name, msg, strings.Join(names, ", "))
		}
	}
	if msg := c.refused("run", word); !strings.Contains(msg, word) || !strings.Contains(msg, "no schedules") {
		t.Errorf("where there is no schedule at all, the error is %q, want one that says there are no schedules", msg)
	}
	c.apply(s("fn-"+word), s(both), s("fn-"+both), s(plain))
	started := func(as, name string) {
		t.Helper()
		before := len(c.byHand(name))
		c.start(as)
		if n := len(c.byHand(name)); n != before+1 {
			t.Errorf("run %s starts something else than %s", as, name)
		}
	}
	started(word, "fn-"+word)
	started("fn-"+word, "fn-"+word)
	started(both, both)
	started("fn-"+both, "fn-"+both)
	started(plain, plain)
	nobody(word + "x")
	nobody(word[:len(word)-1])
	nobody("fn-" + plain)
	nobody(strings.ToUpper(plain))
	nobody("fn-fn-" + word)
	for _, odd := range []string{"*", ">", plain + ".x", "a b"} {
		nobody(odd)
	}
	c.apply(s(plain)) // the others are gone
	if msg := c.refused("run", word); strings.Contains(msg, "fn-"+both) || !strings.Contains(msg, plain) {
		t.Errorf("the error names schedules that are gone: %q", msg)
	}
}

// The function gets a start by hand as it gets the others, and once more if it fails.
func TestSchedulesRunReachesTheFunction(t *testing.T) {
	c := newSchedulesCloud(t)
	ctx := t.Context()
	if _, err := c.e.JS.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig("FB_TEST_DLQ", "fb.test.dlq", 1)); err != nil {
		t.Fatal(err)
	}
	type call struct {
		header http.Header
		body   string
	}
	calls := make(chan call, 10)
	var mu sync.Mutex
	first := true
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		fails := first
		first = false
		mu.Unlock()
		if fails {
			w.WriteHeader(http.StatusInternalServerError)
		}
		calls <- call{r.Header.Clone(), string(b)}
	}))
	defer fn.Close()
	name := schedulesName()
	d := &dispatch.Dispatcher{JS: c.e.JS, DeadLetterStream: "FB_TEST_DLQ", DeadLetterPrefix: "fb.test.dlq"}
	defer d.Stop()
	ts, specs := dispatch.WithSchedules(c.e, []dispatch.Trigger{{Name: name, URL: fn.URL, Schedule: &schedule.Spec{Every: "4h"},
		Backoff: []time.Duration{20 * time.Millisecond}, Timeout: 5 * time.Second}})
	if err := d.Apply(ctx, ts); err != nil {
		t.Fatal(err)
	}
	c.apply(specs...)
	next := func() call {
		t.Helper()
		select {
		case got := <-calls:
			return got
		case <-time.After(10 * time.Second):
			t.Fatal("the function doesn't get it")
			return call{}
		}
	}
	id := c.start(name)
	for attempt := 1; attempt <= 2; attempt++ {
		got := next()
		if got.header.Get("Ce-Id") != id || got.header.Get("Ce-Type") != event.ScheduleFired || got.header.Get("Ce-Subject") != "schedules/"+name ||
			got.header.Get("Flyerbase-Delivery-Attempt") != fmt.Sprint(attempt) || !strings.Contains(got.body, `"4h"`) {
			t.Errorf("of the start %s, the function gets as attempt %d %v\n%s", id, attempt, got.header, got.body)
		}
	}
	again := c.start(name)
	if got := next(); got.header.Get("Ce-Id") != again || again == id {
		t.Errorf("of a second start, %s after %s, the function gets %v", again, id, got.header)
	}
	select {
	case more := <-calls:
		t.Errorf("the function gets one more, %v", more.header)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSchedulesRefuses(t *testing.T) {
	c := newSchedulesCloud(t)
	name := schedulesName()
	c.apply(schedule.Spec{Name: name, Every: "6h"})
	c.start(name)
	for _, args := range [][]string{{}, {"run"}, {"run", ""}, {"run", name, name}, {"list", name}, {"start", name}, {name}, {"run", name, "-now"}} {
		_ = c.refused(args...)
	}

	// Where no dispatcher has ever run, there is no stream: an error, and none is made.
	none := &schedulesCloud{t: t, url: c.url, e: schedule.Env{JS: c.e.JS, Project: c.e.Project, Env: "none"}}
	gone := &schedulesCloud{t: t, url: "nats://127.0.0.1:1", e: c.e}
	for what, o := range map[string]*schedulesCloud{"without a stream": none, "without NATS": gone} {
		for _, args := range [][]string{{"list"}, {"run", name}} {
			if out, err := o.run(args...); err == nil || out != "" {
				t.Errorf("%s, flyerbase schedules %q prints %q, with the error %v: want nothing, and an error", what, args, out, err)
			}
		}
	}
	if _, err := c.e.JS.Stream(t.Context(), none.e.Stream()); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("the stream of an environment without a dispatcher: %v, want none", err)
	}
}

// schedulesProgram is flyerbase schedules as a program of its own.
func schedulesProgram(t *testing.T, c *schedulesCloud, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), self, append([]string{"schedules"}, args...)...)
	cmd.Env = append(os.Environ(), schedulesEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+c.url)
	if c.e.Project != "demo" { // which is what it is without the flags, with the environment dev
		cmd.Args = append(cmd.Args, "-project", c.e.Project, "-env", c.e.Env)
	}
	return cmd
}

func TestDemoSchedules(t *testing.T) {
	c := newSchedulesCloud(t).other("demo", "dev")
	c.apply(schedule.Spec{Name: "fn-nightly-digest", Cron: "0 0 2 * * *", TimeZone: "America/New_York"}, schedule.Spec{Name: "fn-sync-venues", Every: "15m"})
	show := func(args ...string) (string, string, int) {
		cmd := schedulesProgram(t, c, args...)
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		_ = cmd.Run()
		return out.String(), errs.String(), cmd.ProcessState.ExitCode()
	}
	out, errs, exit := show("list")
	fmt.Printf("$ flyerbase schedules list\n%s%s", out, errs)
	if want := [][]string{{"NAME", "TIMETABLE", "TIME ZONE", "LAST FIRED", "NEXT"},
		{"fn-nightly-digest", "0 0 2 * * *", "America/New_York", schedulesNotFired, schedulesNoNext},
		{"fn-sync-venues", "every 15m", "UTC", schedulesNotFired, schedulesNoNext}}; exit != 0 || errs != "" || !reflect.DeepEqual(schedulesColumns(out), want) {
		t.Fatalf("list exits with %d and prints\n%s%s", exit, out, errs)
	}
	out, errs, exit = show("run", "nightly-digest")
	all := c.byHand("fn-nightly-digest")
	if exit != 0 || errs != "" || len(all) != 1 {
		t.Fatalf("run exits with %d, prints %q and %q, and starts it %d times", exit, out, errs, len(all))
	}
	ev := schedulesEvent(t, all[0])
	if out != fmt.Sprintf("%s\n", ev["id"]) {
		t.Fatalf("run prints %q, and the event's id is %v", out, ev["id"])
	}
	fmt.Printf("$ flyerbase schedules run nightly-digest\n(the event's id)\nThe function gets %v for %v: %v\n", ev["type"], ev["subject"], schedulesJSON(ev["data"]))
	out, errs, exit = show("run", "nightly")
	fmt.Printf("$ flyerbase schedules run nightly\n%s%s", out, errs)
	if exit != 1 || out != "" || !strings.HasPrefix(errs, "flyerbase schedules: ") || !strings.Contains(errs, "fn-nightly-digest, fn-sync-venues") {
		t.Errorf("for a name that doesn't exist, it exits with %d and prints %q and %q", exit, out, errs)
	}

	// -nats goes before the environment's variable.
	cmd := schedulesProgram(t, c, "list", "-nats", c.url)
	cmd.Env = append(cmd.Env, "FLYERBASE_NATS_URL=nats://127.0.0.1:1")
	if out, err := cmd.Output(); err != nil || !strings.Contains(string(out), "fn-sync-venues") {
		t.Errorf("list with -nats and another address in the environment prints %q: %v", out, err)
	}

	if out, errs, _ := show("-h"); !regexp.MustCompile(`\blist\b`).MatchString(out+errs) || !regexp.MustCompile(`\brun\b`).MatchString(out+errs) {
		t.Errorf("flyerbase schedules -h doesn't name list and run:\n%s%s", out, errs)
	}
	docs, err := os.ReadFile("../../docs/functions.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"flyerbase schedules list", "flyerbase schedules run"} {
		if !strings.Contains(string(docs), s) {
			t.Errorf("docs/functions.md doesn't name %s", s)
		}
	}
}

// schedulesJSON is an event's data as JSON.
func schedulesJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
