package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/repair"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const repairUsage = `usage: flyerbase repair -revision BAD -fixed URL [flags]

Finds the document writes a bad function revision made (events stamped
functionrevision BAD), replays the events that caused them through the
fixed revision as dry runs, and plans correcting writes where the two
differ. Without -apply it only prints the plan. With -apply it sends each
correction to the Data API with If-Match on the version the bad revision
left, recorded as caused by the bad event; a document changed since is
reported, not overwritten. See docs/repair.md.

Flags:
  -revision R         the bad revision, as stamped on its events (required)
  -function NAME      also match the workload name (the events' authid)
  -fixed URL          the fixed revision's URL, for dry runs (required)
  -project, -env, -database   the database to read (default demo, dev, default)
  -shards N           the database's commit log shards (ADR-0013); use -from-time
  -from-seq N | -from-time T  where the slice starts (default: the first event)
  -limit 100000       the most events to read
  -cause-streams S,T  more streams to find causing events in, such as
                      FB_DEMO_DEV_STORAGE for storage-triggered functions
  -timeout 30s        per dry run
  -json               print the plan (and results) as JSON
  -apply              write the corrections
  -data URL           Data API, default $FLYERBASE_DATA_URL
  -token T            operator bearer token, default $FLYERBASE_TOKEN
  -nats URL           default $FLYERBASE_NATS_URL
  -from-archive       read the log archive instead (-s3-endpoint, -s3-bucket,
                      -s3-region, -archive-prefix as for flyerbase replay)

Exit status 3 means something is left for a human: a conflict, a cause that
could not be replayed, a side effect outside the database, or a correction
that failed.`

// errNeedsHuman is returned when the repair leaves work for a person.
var errNeedsHuman = errors.New("some documents or side effects need a human")

func repairCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("repair", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, repairUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	revision := fs.String("revision", "", "bad revision")
	function := fs.String("function", "", "workload name (authid)")
	fixedURL := fs.String("fixed", "", "fixed revision URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	db := fs.String("database", "default", "database")
	shards := fs.Int("shards", 1, "commit log shards")
	fromSeq := fs.Uint64("from-seq", 0, "first stream sequence")
	fromTime := fs.String("from-time", "", "first event time, RFC 3339")
	limit := fs.Int("limit", 100000, "most events")
	causeStreams := fs.String("cause-streams", "", "comma-separated streams to find causes in")
	timeout := fs.Duration("timeout", 30*time.Second, "per dry run")
	asJSON := fs.Bool("json", false, "print JSON")
	apply := fs.Bool("apply", false, "write the corrections")
	dataURL := fs.String("data", os.Getenv("FLYERBASE_DATA_URL"), "Data API URL")
	token := fs.String("token", os.Getenv("FLYERBASE_TOKEN"), "operator bearer token")
	fromArchive := fs.Bool("from-archive", false, "read the log archive instead of the stream")
	s3Endpoint := fs.String("s3-endpoint", "http://seaweedfs-s3:8333", "S3-compatible endpoint of the log archive")
	s3Bucket := fs.String("s3-bucket", "", "archive bucket (default fb-{project}-{env}-log)")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	archivePrefix := fs.String("archive-prefix", "log", "key prefix of the archive in the bucket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *revision == "" || *fixedURL == "" {
		fs.Usage()
		return errors.New("-revision and -fixed are required")
	}
	if *apply && *dataURL == "" {
		return errors.New("-apply needs -data or $FLYERBASE_DATA_URL")
	}
	ctx := context.Background()
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	r := dispatch.Replay{Trigger: dispatch.Trigger{Name: "repair", Stream: scope.Stream(), Filter: scope.Prefix() + ".>"},
		FromSeq: *fromSeq, Limit: *limit, Shards: *shards}
	if *fromTime != "" {
		t, err := time.Parse(time.RFC3339, *fromTime)
		if err != nil {
			return fmt.Errorf("-from-time: %w", err)
		}
		r.FromTime = t
	}
	if *fromArchive {
		bucket := *s3Bucket
		if bucket == "" {
			bucket = fmt.Sprintf("fb-%s-%s-log", *project, *env)
		}
		r.Archive = storage.NewS3(storage.S3Config{Endpoint: *s3Endpoint, Region: *s3Region, Bucket: bucket,
			AccessKey: os.Getenv("S3_ACCESS_KEY_ID"), SecretKey: os.Getenv("S3_SECRET_ACCESS_KEY")})
		r.ArchivePrefix = *archivePrefix
	} else {
		nc, err := natsconn.Connect(*natsURL)
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		defer nc.Close()
		if r.JS, err = jetstream.New(nc); err != nil {
			return err
		}
	}

	var slice []repair.Logged
	if err := r.Each(ctx, func(v uint64, raw []byte) bool {
		var ev event.Event
		if json.Unmarshal(raw, &ev) == nil && ev.ID != "" {
			slice = append(slice, repair.Logged{Version: v, Event: &ev})
		}
		return true
	}); err != nil {
		return err
	}
	causes := map[string]*event.Event{}
	for _, s := range splitList(*causeStreams) {
		cr := r
		cr.Trigger, cr.Shards, cr.Limit, cr.Archive = dispatch.Trigger{Name: s, Stream: s, Filter: ">"}, 1, 0, nil
		if r.JS == nil {
			return errors.New("-cause-streams reads streams; it cannot be used with -from-archive")
		}
		if err := cr.Each(ctx, func(_ uint64, raw []byte) bool {
			var ev event.Event
			if json.Unmarshal(raw, &ev) == nil && ev.ID != "" {
				causes[ev.ID] = &ev
			}
			return true
		}); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}

	client := &http.Client{}
	p := repair.Planner{Revision: *revision, Function: *function,
		Fixed: func(ctx context.Context, cause *event.Event) ([]repair.Write, error) {
			raw, err := json.Marshal(cause)
			if err != nil {
				return nil, err
			}
			ws, err := dispatch.DryRun(ctx, client, *fixedURL, raw, *timeout)
			if err != nil {
				return nil, err
			}
			var out []repair.Write
			dec := json.NewDecoder(bytes.NewReader(ws))
			dec.UseNumber()
			return out, dec.Decode(&out)
		},
		Before: func(ctx context.Context, versions map[string]uint64) (map[string]*event.Event, error) {
			return eventsBefore(ctx, r, scope, versions)
		},
		Causes: func(_ context.Context, id string) (*event.Event, error) { return causes[id], nil },
	}
	plan, err := p.Plan(ctx, slice)
	if err != nil {
		return err
	}
	var results []repair.Result
	if *apply {
		results = repair.Applier{DataURL: *dataURL, Token: *token}.Apply(ctx, plan.Corrections)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(struct {
			*repair.Plan
			Results []repair.Result `json:"results,omitempty"`
		}{plan, results})
	} else {
		err = writeRepairPlan(stdout, plan, results, *apply)
	}
	if err != nil {
		return err
	}
	if needsHuman(plan, results) {
		return errNeedsHuman
	}
	return nil
}

// eventsBefore finds the last event of each document before a version. It asks the
// stream document by document, and reads an archive once for all of them.
func eventsBefore(ctx context.Context, r dispatch.Replay, scope subject.Scope, versions map[string]uint64) (map[string]*event.Event, error) {
	out := map[string]*event.Event{}
	end := uint64(0)
	for _, v := range versions {
		end = max(end, v)
	}
	r.FromSeq, r.FromTime, r.Limit = 0, time.Time{}, 0
	keep := func(v uint64, raw []byte) bool {
		var ev event.Event
		if json.Unmarshal(raw, &ev) == nil && ev.ID != "" {
			if path := repair.DocPath(&ev); v < versions[path] {
				out[path] = &ev
			}
		}
		return r.Shards > 1 || v < end
	}
	if r.Archive != nil {
		return out, r.Each(ctx, keep)
	}
	for path, before := range versions {
		shard, err := scope.ShardFor(path, r.Shards)
		if err != nil {
			return nil, err
		}
		one := r
		one.Trigger.Stream, one.Shards = shard.Stream(), 1
		if one.Trigger.Filter, err = shard.Document(path); err != nil {
			return nil, err
		}
		if err := one.Each(ctx, func(seq uint64, raw []byte) bool {
			v := seq
			if r.Shards > 1 {
				k, _ := subject.ShardOf(path, r.Shards)
				v = commitlog.Version{Shard: k, Seq: seq}.Encode(r.Shards)
			}
			return keep(v, raw) && v < before
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func needsHuman(p *repair.Plan, rs []repair.Result) bool {
	if len(p.Conflicts) > 0 || len(p.NotReplayed) > 0 || len(p.SideEffects) > 0 {
		return true
	}
	for _, r := range rs {
		if r.Status != "applied" {
			return true
		}
	}
	return false
}

func writeRepairPlan(out io.Writer, p *repair.Plan, rs []repair.Result, applied bool) error {
	w := &strings.Builder{}
	fmt.Fprintf(w, "revision %s: %d events read, %d writes by it, %d causes replayed through the fixed revision\n",
		p.Revision, p.Events, p.BadWrites, p.Causes-len(p.NotReplayed))
	fmt.Fprintf(w, "%d corrections, %d documents unchanged, %d for a human, %d side effects outside the database\n",
		len(p.Corrections), len(p.Unchanged), len(p.Conflicts), len(p.SideEffects))
	status := map[string]string{}
	for _, r := range rs {
		status[r.Path] = r.Status
		if r.Error != "" {
			status[r.Path] += ": " + r.Error
		}
	}
	if len(p.Corrections) > 0 {
		fmt.Fprintln(w, "\nCorrections:")
	}
	for _, c := range p.Corrections {
		note := ""
		if c.Missed {
			note = " (a write the bad revision missed)"
		}
		fmt.Fprintf(w, "  %s %s if-match %d%s", c.Method, c.Path, c.IfMatch, note)
		if applied {
			fmt.Fprintf(w, ": %s", status[c.Path])
		}
		fmt.Fprintln(w)
	}
	if len(p.Conflicts) > 0 {
		fmt.Fprintln(w, "\nFor a human:")
	}
	for _, c := range p.Conflicts {
		fmt.Fprintf(w, "  %s: %s\n", c.Path, c.Reason)
	}
	if len(p.SideEffects) > 0 {
		fmt.Fprintln(w, "\nSide effects the tool cannot repair:")
	}
	for _, s := range p.SideEffects {
		fmt.Fprintf(w, "  %s %s (event %s)\n", strings.TrimPrefix(s.Type, event.TypePrefix), s.Subject, s.EventID)
	}
	if !applied && len(p.Corrections) > 0 {
		fmt.Fprintln(w, "\nNothing was written. Run again with -apply to write the corrections.")
	}
	fmt.Fprintln(w, "\nExternal calls the bad revision made (webhooks, mail, payments) are not in the log; check them by hand.")
	_, err := io.WriteString(out, w.String())
	return err
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
