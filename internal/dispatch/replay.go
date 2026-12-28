package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Replay sends a recorded slice of a trigger's events to two revisions of a
// function as dry runs and compares the writes each would make. It is the
// offline twin of a mirrored rollout step: a preview environment uses it to
// show what a pull request's candidate would do with real traffic before any
// of that traffic reaches it (issue #92). Nothing is written: both
// deliveries carry the dry-run marker.
type Replay struct {
	JS jetstream.JetStream
	// Trigger selects the events (Stream, Filter, Types) and bounds each
	// delivery (Timeout). Its URL is not used.
	Trigger Trigger
	// StableURL and CandidateURL are the two revisions, such as Knative's
	// tagged current- and candidate- URLs.
	StableURL, CandidateURL string
	// FromSeq or FromTime is where the slice starts; neither means the
	// first event in the stream.
	FromSeq  uint64
	FromTime time.Time
	// Archive, if set, is read instead of the stream: the log archive's
	// Parquet segments under ArchivePrefix (see docs/archive.md), which
	// keep events the stream's retention has dropped.
	Archive       archive.Store
	ArchivePrefix string
	// Shards is the commit log shards of the trigger's database
	// (ADR-0013). Above 1, a document trigger is replayed from every
	// shard's stream, taking up to Limit/Shards events from each, and
	// sequences in the report are API versions, seq*Shards+shard. FromSeq
	// does not work with it; use FromTime.
	Shards int
	// Limit is the most events to replay. Default 100.
	Limit int
	// MaxExamples is the most differences kept with their writes. Default 10.
	MaxExamples int
	Client      *http.Client
}

// ReplayReport is the outcome of a Replay.
type ReplayReport struct {
	Trigger  string             `json:"trigger"`
	FirstSeq uint64             `json:"firstSeq,omitempty"`
	LastSeq  uint64             `json:"lastSeq,omitempty"`
	Events   int                `json:"events"`
	Results  map[string]int     `json:"results"` // match, differ, unsupported, failed
	Examples []ReplayDifference `json:"examples,omitempty"`
}

// ReplayDifference is one event the two revisions answered differently.
type ReplayDifference struct {
	Seq       uint64   `json:"seq"`
	EventID   string   `json:"eventId"`
	Type      string   `json:"type"`
	Subject   string   `json:"subject,omitempty"`
	Result    string   `json:"result"`
	Stable    []string `json:"stable,omitempty"`
	Candidate []string `json:"candidate,omitempty"`
}

// Differs reports whether any event got a different answer, or no
// comparable answer, from the candidate.
func (r *ReplayReport) Differs() bool {
	return r.Results[comparisonDiffer]+r.Results[comparisonUnsupported]+r.Results[comparisonFailed] > 0
}

// Run replays the slice. It reads the stream up to the last event present
// when it starts, so a busy stream does not keep it going.
func (r Replay) Run(ctx context.Context) (*ReplayReport, error) {
	t := r.Trigger.withDefaults()
	if t.Stream == "" || t.Filter == "" {
		return nil, errors.New("replay: trigger stream and filter are required")
	}
	for _, u := range []string{r.StableURL, r.CandidateURL} {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return nil, fmt.Errorf("replay: url %q", u)
		}
	}
	limit := r.Limit
	if limit <= 0 {
		limit = 100
	}
	maxEx := r.MaxExamples
	if maxEx <= 0 {
		maxEx = 10
	}
	client := r.Client
	if client == nil {
		client = &http.Client{}
	}

	parts, err := r.parts(t)
	if err != nil {
		return nil, err
	}
	perPart := ceilDiv(limit, len(parts))

	rep := &ReplayReport{Trigger: t.Name, Results: map[string]int{}}
	w := &worker{t: t, client: client, log: slog.New(slog.DiscardHandler)}
	fields := t.fieldPaths()
	// each compares one recorded event; false stops the read.
	each := func(seq uint64, raw []byte) bool {
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil || ev.ID == "" {
			return true
		}
		if len(t.Types) > 0 && !slices.Contains(t.Types, ev.Type) {
			return true
		}
		if len(fields) > 0 && !fieldsChanged(&ev, fields) {
			return true
		}
		if rep.FirstSeq == 0 || seq < rep.FirstSeq {
			rep.FirstSeq = seq
		}
		rep.LastSeq = max(rep.LastSeq, seq)
		rep.Events++
		md := &jetstream.MsgMetadata{Sequence: jetstream.SequencePair{Stream: seq}, NumDelivered: 1}

		type answer struct {
			res outcome
			out []byte
		}
		stableC := make(chan answer, 1)
		go func() {
			res, _, _, out := w.deliver(ctx, r.StableURL, raw, md, true)
			stableC <- answer{res, out}
		}()
		cRes, _, _, cOut := w.deliver(ctx, r.CandidateURL, raw, md, true)
		st := <-stableC
		result, sw, cw := compareDryRuns(st.res, st.out, cRes, cOut)
		rep.Results[result]++
		if result != comparisonMatch && len(rep.Examples) < maxEx {
			rep.Examples = append(rep.Examples, ReplayDifference{
				Seq: seq, EventID: ev.ID, Type: ev.Type, Subject: ev.Subject,
				Result: result, Stable: sw, Candidate: cw,
			})
		}
		return rep.Events < limit
	}
	for k, pt := range parts {
		taken := 0
		// eachIn takes one shard's events, as API versions when sharded.
		eachIn := func(seq uint64, raw []byte) bool {
			if len(parts) > 1 {
				seq = seq*uint64(len(parts)) + uint64(k)
			}
			before := rep.Events
			more := each(seq, raw)
			if rep.Events > before {
				taken++
			}
			return more && taken < perPart
		}
		if r.Archive != nil {
			err = r.fromArchive(ctx, pt, eachIn)
		} else {
			err = r.fromStream(ctx, pt, eachIn)
		}
		if err != nil || rep.Events >= limit {
			break
		}
	}
	return rep, err
}

// parts is the triggers to read: the trigger itself, or one per shard for a
// document trigger on a sharded database, in shard order.
func (r Replay) parts(t Trigger) ([]Trigger, error) {
	if r.Shards <= 1 {
		return []Trigger{t}, nil
	}
	tok := strings.Split(t.Filter, ".")
	if len(tok) < 3 {
		return []Trigger{t}, nil
	}
	ts, err := WithShards(tok[1], tok[2], r.Shards, []Trigger{t})
	if err != nil {
		return nil, fmt.Errorf("replay: %w", err)
	}
	if len(ts) > 1 && r.FromSeq > 0 {
		return nil, errors.New("replay: a sharded database has one sequence per shard; start the slice with FromTime")
	}
	return ts, nil
}

// fromStream reads the slice from JetStream, up to the last event present
// when it starts.
func (r Replay) fromStream(ctx context.Context, t Trigger, each func(uint64, []byte) bool) error {
	stream, err := r.JS.Stream(ctx, t.Stream)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	sinfo, err := stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	last := sinfo.State.LastSeq

	cfg := jetstream.OrderedConsumerConfig{FilterSubjects: []string{t.Filter}, DeliverPolicy: jetstream.DeliverAllPolicy}
	switch {
	case r.FromSeq > 0:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, r.FromSeq
	case !r.FromTime.IsZero():
		ts := r.FromTime
		cfg.DeliverPolicy, cfg.OptStartTime = jetstream.DeliverByStartTimePolicy, &ts
	}
	c, err := r.JS.OrderedConsumer(ctx, t.Stream, cfg)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	for pending := info.NumPending; pending > 0; {
		m, err := c.Next(jetstream.FetchMaxWait(10 * time.Second))
		// In a cluster, the first pull can reach a server that hasn't yet
		// heard of the new consumer's subscription and get no responders;
		// interest spreads within moments, so retry a few times.
		for try := 1; errors.Is(err, nats.ErrNoResponders) && try <= 5 && ctx.Err() == nil; try++ {
			time.Sleep(time.Duration(try) * 200 * time.Millisecond)
			m, err = c.Next(jetstream.FetchMaxWait(10 * time.Second))
		}
		if err != nil {
			return fmt.Errorf("replay: read: %w", err)
		}
		md, err := m.Metadata()
		if err != nil {
			return fmt.Errorf("replay: %w", err)
		}
		pending = md.NumPending
		raw := schedule.Stamp(m.Headers(), m.Data(), md.Sequence.Stream, md.Timestamp)
		if md.Sequence.Stream > last || !each(md.Sequence.Stream, raw) {
			return nil
		}
	}
	return nil
}

// fromArchive reads the slice from the log archive's Parquet segments.
func (r Replay) fromArchive(ctx context.Context, t Trigger, each func(uint64, []byte) bool) error {
	from := max(r.FromSeq, 1)
	err := archive.ReadFrom(ctx, r.Archive, r.ArchivePrefix, t.Stream, from, func(rec archive.Record) error {
		if !subject.Matches(t.Filter, rec.Subject) || (!r.FromTime.IsZero() && rec.Time.Before(r.FromTime)) {
			return nil
		}
		if !each(uint64(rec.Seq), []byte(rec.Event)) {
			return archive.ErrStop
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("replay: archive: %w", err)
	}
	return nil
}

// ReplayCommentMarker starts the PR comment a preview posts, so a workflow
// can find and update its own comment.
const ReplayCommentMarker = "<!-- flyerbase-preview-replay -->"

// WriteMarkdown renders the report for a pull request comment.
func (r *ReplayReport) WriteMarkdown(w io.Writer, title string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### %s\n\n", ReplayCommentMarker, title)
	if r.Events == 0 {
		b.WriteString("No recorded events matched the trigger, so nothing was compared.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}
	span := fmt.Sprintf("log sequences %d to %d", r.FirstSeq, r.LastSeq)
	if r.FirstSeq == r.LastSeq {
		span = fmt.Sprintf("log sequence %d", r.FirstSeq)
	}
	events := "events"
	if r.Events == 1 {
		events = "event"
	}
	fmt.Fprintf(&b, "Replayed %d %s of trigger `%s` (%s) against stable and the candidate as dry runs.\n\n",
		r.Events, events, r.Trigger, span)
	b.WriteString("| Result | Events |\n|---|---|\n")
	for _, k := range []string{comparisonMatch, comparisonDiffer, comparisonUnsupported, comparisonFailed} {
		fmt.Fprintf(&b, "| %s | %d |\n", k, r.Results[k])
	}
	if len(r.Examples) > 0 {
		b.WriteString("\n")
		for _, d := range r.Examples {
			fmt.Fprintf(&b, "<details><summary>%s: <code>%s</code> %s (seq %d)</summary>\n\n",
				d.Result, d.Type, d.Subject, d.Seq)
			switch d.Result {
			case comparisonDiffer:
				b.WriteString("Stable would write:\n\n```json\n" + strings.Join(d.Stable, "\n") +
					"\n```\n\nThe candidate would write:\n\n```json\n" + strings.Join(d.Candidate, "\n") + "\n```\n")
			case comparisonUnsupported:
				b.WriteString("An answer was not a dry-run result; the function may predate SDK dry-run support.\n")
			default:
				b.WriteString("A dry run was not delivered (error, timeout or rejection).\n")
			}
			b.WriteString("\n</details>\n")
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// Each reads the whole slice, without dry runs, and calls each with every
// event and its API version (seq*shards+shard for a sharded database, as
// commitlog.Version encodes it). Shards are read one after another, so the
// order is per shard. Limit, when set, caps the events read; false from
// each stops the read.
func (r Replay) Each(ctx context.Context, each func(version uint64, raw []byte) bool) error {
	t := r.Trigger.withDefaults()
	if t.Stream == "" || t.Filter == "" {
		return errors.New("replay: trigger stream and filter are required")
	}
	parts, err := r.parts(t)
	if err != nil {
		return err
	}
	n, stop := 0, false
	for k, pt := range parts {
		eachIn := func(seq uint64, raw []byte) bool {
			if len(parts) > 1 {
				seq = seq*uint64(len(parts)) + uint64(k)
			}
			n++
			if !each(seq, raw) || (r.Limit > 0 && n >= r.Limit) {
				stop = true
			}
			return !stop
		}
		if r.Archive != nil {
			err = r.fromArchive(ctx, pt, eachIn)
		} else {
			err = r.fromStream(ctx, pt, eachIn)
		}
		if err != nil || stop {
			break
		}
	}
	return err
}

// DryRun sends one recorded event to url as a dry run and returns the
// writes it answered with, in the dry-run answer's {"writes": [...]} form.
func DryRun(ctx context.Context, client *http.Client, url string, raw []byte, timeout time.Duration) (json.RawMessage, error) {
	if client == nil {
		client = &http.Client{}
	}
	t := Trigger{Name: "repair", Timeout: timeout}.withDefaults()
	w := &worker{t: t, client: client, log: slog.New(slog.DiscardHandler)}
	md := &jetstream.MsgMetadata{NumDelivered: 1}
	res, status, _, out := w.deliver(ctx, url, raw, md, true)
	if res != delivered {
		return nil, fmt.Errorf("dry run: %s (status %d)", res, status)
	}
	var ans struct {
		Writes json.RawMessage `json:"writes"`
	}
	if err := json.Unmarshal(out, &ans); err != nil || ans.Writes == nil {
		return nil, errors.New("dry run: the answer has no writes; the function may not support dry runs")
	}
	return ans.Writes, nil
}
