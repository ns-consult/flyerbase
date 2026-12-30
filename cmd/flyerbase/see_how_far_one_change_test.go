package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Use the real history fixture, but drive the dispatcher's durable consumers
// explicitly. This keeps a delivery in flight until the test acknowledges it.
type seeOneChange struct {
	*historyLog
	path, secret string
	listeners    []jetstream.Consumer
}
type seeOneRow struct {
	Name, State, ID, Reason string
	Status, Attempts        int
}
type seeOneReport struct {
	Path, Change string
	Time         time.Time
	Version      uint64
	Functions    []seeOneRow
}

func seeOneOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func seeOneNew(t *testing.T, shards int) *seeOneChange {
	t.Helper()
	h := newHistoryLog(t, shards)
	return &seeOneChange{historyLog: h, path: historyWord("orders") + "/" + historyWord("id."), secret: historyWord("private")}
}

func (h *seeOneChange) change(typ string, at time.Time) historyWrite {
	if at.IsZero() {
		at = historyTime().Truncate(time.Second)
	}
	data := `{"new":{"paid":true,"buyer":"` + h.secret + `"}}`
	if typ == event.DocumentDeleted {
		data = `{"old":{"buyer":"` + h.secret + `"}}`
	}
	return h.write(h.path, historyWrite{typ: typ, at: at, data: data})
}

func (h *seeOneChange) listen(name, pattern string) jetstream.Consumer {
	h.t.Helper()
	filter, err := h.scope.DocumentPattern(pattern)
	seeOneOK(h.t, err)
	ts, err := dispatch.WithShards(h.scope.Project, h.scope.Env, h.shards, []dispatch.Trigger{{Name: name, Stream: h.scope.Stream(), Filter: filter}})
	seeOneOK(h.t, err)
	shard, err := h.scope.ShardFor(h.path, h.shards)
	seeOneOK(h.t, err)
	var target jetstream.Consumer
	for _, tr := range ts {
		c, err := h.js.CreateConsumer(h.t.Context(), tr.Stream, jetstream.ConsumerConfig{Durable: tr.Name, FilterSubject: tr.Filter, AckPolicy: jetstream.AckExplicitPolicy, DeliverPolicy: jetstream.DeliverNewPolicy, AckWait: time.Minute, MaxDeliver: 5, MaxAckPending: 20})
		seeOneOK(h.t, err)
		h.listeners = append(h.listeners, c)
		if tr.Stream == shard.Stream() {
			target = c
		}
	}
	if target == nil {
		h.t.Fatal("no consumer on document shard")
	}
	return target
}

func (h *seeOneChange) take(c jetstream.Consumer, ack bool) jetstream.Msg {
	h.t.Helper()
	m, err := c.Next(jetstream.FetchMaxWait(2 * time.Second))
	seeOneOK(h.t, err)
	if ack {
		seeOneOK(h.t, m.DoubleAck(h.t.Context()))
	}
	return m
}

func (h *seeOneChange) snapshot() string {
	var b strings.Builder
	for _, c := range h.listeners {
		i, err := c.Info(h.t.Context())
		seeOneOK(h.t, err)
		fmt.Fprintf(&b, "%s %d %d %d %d %d %d\n", i.Name, i.Delivered.Stream, i.Delivered.Consumer, i.AckFloor.Stream, i.AckFloor.Consumer, i.NumPending, i.NumAckPending)
	}
	return b.String()
}

func (h *seeOneChange) run(path string, options ...string) (string, error) {
	h.t.Helper()
	flags := h.flags()
	if h.scope.Database == "default" && h.shards == 1 {
		flags = flags[:len(flags)-2]
	}
	args := append([]string{"reached", path}, flags...)
	before := h.snapshot()
	var out strings.Builder
	err := functionsCmd(append(args, options...), &out)
	if strings.Contains(fmt.Sprint(out.String(), err), h.secret) || strings.Contains(out.String(), "\"buyer\"") {
		h.t.Fatal("printed document contents")
	}
	if after := h.snapshot(); after != before {
		h.t.Fatalf("delivery changed from %s to %s", before, after)
	}
	return out.String(), err
}

func (h *seeOneChange) report(w historyWrite, change string, want map[string]string, options ...string) seeOneReport {
	h.t.Helper()
	raw, err := h.run(h.path, append([]string{"-json"}, options...)...)
	seeOneOK(h.t, err)
	var fields map[string]json.RawMessage
	seeOneOK(h.t, json.Unmarshal([]byte(raw), &fields))
	for _, key := range []string{"path", "version", "change", "time", "functions"} {
		if fields[key] == nil {
			h.t.Fatalf("missing JSON key %s in %s", key, raw)
		}
	}
	var functions []map[string]json.RawMessage
	seeOneOK(h.t, json.Unmarshal(fields["functions"], &functions))
	for _, row := range functions {
		if row["name"] == nil || row["state"] == nil {
			h.t.Fatalf("missing name or state in %s", raw)
		}
		if string(row["state"]) == `"failed"` {
			for _, key := range []string{"id", "reason", "status", "attempts"} {
				if row[key] == nil {
					h.t.Fatalf("missing failure key %s in %s", key, raw)
				}
			}
		}
	}
	var got seeOneReport
	seeOneOK(h.t, json.Unmarshal([]byte(raw), &got))
	if got.Path != h.path || got.Version != w.version || got.Change != change || !got.Time.Equal(w.at) || got.Functions == nil {
		h.t.Fatalf("want %s version %d %s %s and a functions array, got %s", h.path, w.version, change, w.at, raw)
	}
	rows := map[string]string{}
	for _, r := range got.Functions {
		if _, ok := rows[r.Name]; ok {
			h.t.Fatalf("duplicate function %q", r.Name)
		}
		rows[r.Name] = r.State
	}
	if !maps.Equal(rows, want) {
		h.t.Fatalf("want %v, got %s", want, raw)
	}
	return got
}

func seeOneLine(t *testing.T, out string, words ...string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		match := true
		for _, word := range words {
			match = match && strings.Contains(line, word)
		}
		if match {
			return
		}
	}
	t.Fatalf("no line with %q in %q", words, out)
}

func TestSeeHowFarOneChangeDemo(t *testing.T) {
	h := seeOneNew(t, 1)
	h.scope.Database = "default"
	h.open()
	h.path = "orders/o1"
	h.listen("fn-mail", "orders/{id}")
	stock := h.listen("fn-stock", "orders/{id}")
	w := h.change(event.DocumentUpdated, time.Date(2027, 1, 3, 8, 0, 0, 0, time.UTC))
	h.take(stock, true)
	out, err := h.run(h.path)
	fmt.Print(out)
	seeOneOK(t, err)
	seeOneLine(t, out, h.path, strconv.FormatUint(w.version, 10), "updated", w.at.Format(time.RFC3339))
	seeOneLine(t, out, "fn-mail", "waiting")
	seeOneLine(t, out, "fn-stock", "finished")
}

func TestSeeHowFarOneChangeProgress(t *testing.T) {
	h := seeOneNew(t, 1)
	coll, _, _ := strings.Cut(h.path, "/")
	first, second, third := historyWord("fn-a"), historyWord("fn-b"), historyWord("fn-c")
	wait := h.listen(first, coll+"/{id}")
	work := h.listen(second, h.path)
	done := h.listen(third, coll+"/{all=**}")
	other := historyWord("fn-ignore")
	h.listen(other, coll+"/{id}/lines/{line}")
	h.listen("metrics", h.path)
	// Stream sequence and the position in a filtered consumer differ.
	h.write("else/x", historyWrite{typ: event.DocumentCreated})
	old := h.change(event.DocumentCreated, time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
	later := historyWord("fn-new")
	h.listen(later, h.path)
	// Event time is not the order in the log, nor when a listener started.
	latest := h.change(event.DocumentUpdated, old.at.Add(-time.Minute))
	outstanding := h.take(work, false)
	h.take(work, true)
	h.take(done, true)
	h.take(done, true)
	want := map[string]string{first: "waiting", second: "given", third: "finished", later: "waiting"}
	h.report(latest, "updated", want)
	want[later] = "newer"
	h.report(old, "created", want, "-version", strconv.FormatUint(old.version, 10))
	seeOneOK(t, outstanding.DoubleAck(t.Context()))
	h.take(wait, true)
	want[second] = "finished"
	want[first] = "finished"
	h.report(old, "created", want, "-version", strconv.FormatUint(old.version, 10))
	want[first] = "waiting"
	want[later] = "waiting"
	h.report(latest, "updated", want)
	out, err := h.run(h.path, "-version", strconv.FormatUint(old.version, 10))
	seeOneOK(t, err)
	seeOneLine(t, out, later, "newer")
	if strings.Contains(out, other) || strings.Contains(out, h.secret) {
		t.Fatal("unrelated listener or document printed")
	}
}

func TestSeeHowFarOneChangeSelection(t *testing.T) {
	h := seeOneNew(t, 4)
	// A function on another database, a bucket, a queue and a schedule
	// are all live, but none listens to this document.
	root := "fb." + h.scope.Project + "." + h.scope.Env + "."
	for _, suffix := range []string{"db.default.doc.>", "bucket.images.obj.>", "task.q.mail", "schedule.fired.daily"} {
		subject := root + suffix
		st, e := h.js.CreateStream(t.Context(), jetstream.StreamConfig{Name: historyWord("misc"), Subjects: []string{subject}})
		seeOneOK(t, e)
		c, e := st.CreateConsumer(t.Context(), jetstream.ConsumerConfig{Durable: historyWord("fn-skip"), FilterSubject: subject, AckPolicy: jetstream.AckExplicitPolicy})
		seeOneOK(t, e)
		h.listeners = append(h.listeners, c)
	}
	first := h.change(event.DocumentCreated, time.Time{})
	h.report(first, "created", map[string]string{})
	out, err := h.run(h.path)
	seeOneOK(t, err)
	lower := strings.ToLower(out)
	if !strings.Contains(lower, "listen") && !strings.Contains(lower, "no function") && !strings.Contains(lower, "none") {
		t.Fatalf("no explanation for no listeners in %q", out)
	}
	name := historyWord("fn-watch")
	listener := h.listen(name, "{all=**}")
	// A subcollection shares this shard, but its version is not on this document.
	other := h.write(h.path+"/lines/one", historyWrite{typ: event.DocumentCreated})
	last := h.change(event.DocumentDeleted, time.Time{})
	h.report(last, "deleted", map[string]string{name: "waiting"})
	h.report(first, "created", map[string]string{name: "newer"}, "-version", strconv.FormatUint(first.version, 10))
	for range 2 {
		m := h.take(listener, true)
		md, e := m.Metadata()
		seeOneOK(t, e)
		if md.Sequence.Stream == commitlog.DecodeVersion(last.version, h.shards).Seq {
			break
		}
	}
	h.report(last, "deleted", map[string]string{name: "finished"})
	for _, version := range []uint64{other.version, first.version ^ 1, last.version + 4000} {
		v := strconv.FormatUint(version, 10)
		out, err = h.run(h.path, "-version", v)
		if err == nil || !strings.Contains(out+err.Error(), v) {
			t.Fatalf("missing version %s: %q, %v", v, out, err)
		}
	}
	missing := historyWord("absent") + "/unknown"
	out, err = h.run(missing)
	if err == nil || !strings.Contains(out+err.Error(), missing) {
		t.Fatalf("missing document %s: %q, %v", missing, out, err)
	}
}

func TestSeeHowFarOneChangeFailures(t *testing.T) {
	h := seeOneNew(t, 2)
	name := historyWord("fn-mail")
	plain := historyWord("fn-stock")
	c := h.listen(name, h.path)
	stock := h.listen(plain, h.path)
	first := h.change(event.DocumentCreated, time.Time{})
	last := h.change(event.DocumentUpdated, time.Time{})
	h.take(c, true)
	h.take(stock, true)
	msg := h.take(c, true)
	h.take(stock, true)
	md, err := msg.Metadata()
	seeOneOK(t, err)
	stream, prefix := dispatch.DeadLetterNames(h.scope.Project, h.scope.Env)
	dlq, err := h.js.CreateStream(t.Context(), dispatch.DeadLetterConfig(stream, prefix, 1))
	seeOneOK(t, err)
	send := func(source string, seq uint64, status, attempts int) uint64 {
		t.Helper()
		m := nats.NewMsg(prefix + "." + name)
		m.Data = msg.Data()
		m.Header.Set("Flyerbase-Trigger", name)
		m.Header.Set("Flyerbase-Reason", dispatch.ReasonRetriesExhausted)
		m.Header.Set("Flyerbase-Status", strconv.Itoa(status))
		m.Header.Set("Flyerbase-Attempts", strconv.Itoa(attempts))
		m.Header.Set("Flyerbase-Source-Stream", source)
		m.Header.Set("Flyerbase-Source-Sequence", strconv.FormatUint(seq, 10))
		pa, e := h.js.PublishMsg(t.Context(), m)
		seeOneOK(t, e)
		return pa.Sequence
	}
	// The failure sequence is independent of the source sequence.
	status := 502 + int(last.version%3)
	attempts := 3 + int(last.version%5)
	seq := send(md.Stream, md.Sequence.Stream, status, attempts)
	failures := dispatch.Failures{JS: h.js, Stream: stream, Prefix: prefix}
	all, err := failures.List(t.Context(), name)
	seeOneOK(t, err)
	if len(all) != 1 {
		t.Fatalf("setup failures: %v", all)
	}
	id := all[0].ID
	// The same source sequence on another stream must not take precedence.
	send(md.Stream+"_other", md.Sequence.Stream, 401, 1)
	send(md.Stream+"_other", commitlog.DecodeVersion(first.version, h.shards).Seq, 403, 1)
	before, err := dlq.Info(t.Context())
	seeOneOK(t, err)
	h.report(first, "created", map[string]string{name: "finished", plain: "finished"}, "-version", strconv.FormatUint(first.version, 10))
	got := h.report(last, "updated", map[string]string{name: "failed", plain: "finished"})
	for _, r := range got.Functions {
		if r.Name == name && (r.ID != id || r.Status != status || r.Attempts != attempts || r.Reason != dispatch.ReasonRetriesExhausted) {
			t.Fatalf("failure %s has wrong details: %+v", id, r)
		}
	}
	out, err := h.run(h.path)
	seeOneOK(t, err)
	seeOneLine(t, out, name, "failed", id, dispatch.ReasonRetriesExhausted, "status "+strconv.Itoa(status), strconv.Itoa(attempts)+" attempts")
	after, err := dlq.Info(t.Context())
	seeOneOK(t, err)
	if before.State.Msgs != after.State.Msgs || before.State.LastSeq != after.State.LastSeq {
		t.Fatal("failures changed during inspection")
	}
	subject := prefix + "." + name + ".resend." + strconv.FormatUint(seq, 10)
	retry, err := h.js.Publish(t.Context(), subject, nil)
	seeOneOK(t, err)
	h.report(last, "updated", map[string]string{name: "sent again", plain: "finished"})
	out, err = h.run(h.path)
	seeOneOK(t, err)
	seeOneLine(t, out, name, "sent again")
	failed := nats.NewMsg(prefix + "." + name + ".failed." + strconv.FormatUint(seq, 10))
	failed.Header.Set("Flyerbase-Resend-Request", strconv.FormatUint(retry.Sequence, 10))
	failed.Header.Set("Flyerbase-Reason", dispatch.ReasonRejected)
	failed.Header.Set("Flyerbase-Status", "422")
	failed.Header.Set("Flyerbase-Attempts", "1")
	_, err = h.js.PublishMsg(t.Context(), failed)
	seeOneOK(t, err)
	got = h.report(last, "updated", map[string]string{name: "failed", plain: "finished"})
	for _, r := range got.Functions {
		if r.Name == name && (r.ID != id || r.Status != 422 || r.Attempts != 1 || r.Reason != dispatch.ReasonRejected) {
			t.Fatalf("stale failure after resend: %+v", r)
		}
	}
}
