package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const replayUsage = `usage: flyerbase replay -stable URL -candidate URL <events> [flags]

Sends a recorded slice of a trigger's events to two revisions of a function
as dry runs and compares the writes each would make. Nothing is written.

Pick the events with one of:
  -triggers FILE -trigger NAME   a trigger from a dispatcher config ({"triggers": [...]})
  -document PATTERN              a document trigger, such as events/{id}
                                 (with -project, -env, -database)
  -stream S -filter F            a raw stream and subject filter

Flags:
  -types a,b          only these event types
  -from-seq N | -from-time T     where the slice starts (default: the first event)
  -limit 100          the most events to replay
  -timeout 30s        per dry run
  -markdown           print a pull request comment instead of a summary
  -title T            the comment's heading
  -json               print the report as JSON
  -fail-on-diff       exit 3 when any event got a different or no comparable answer
  -nats URL           default $FLYERBASE_NATS_URL`

// errDiffers is returned for -fail-on-diff; main exits 3 for it.
var errDiffers = errors.New("the candidate's writes differ from stable's")

func replayCmd(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, replayUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	stableURL := fs.String("stable", "", "stable revision URL")
	candURL := fs.String("candidate", "", "candidate revision URL")
	triggersFile := fs.String("triggers", "", "dispatcher trigger config")
	triggerName := fs.String("trigger", "", "trigger name in -triggers")
	document := fs.String("document", "", "document path pattern")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	db := fs.String("database", "default", "database")
	stream := fs.String("stream", "", "stream")
	filter := fs.String("filter", "", "subject filter")
	types := fs.String("types", "", "comma-separated event types")
	fromSeq := fs.Uint64("from-seq", 0, "first stream sequence")
	fromTime := fs.String("from-time", "", "first event time, RFC 3339")
	limit := fs.Int("limit", 100, "most events")
	timeout := fs.Duration("timeout", 30*time.Second, "per dry run")
	markdown := fs.Bool("markdown", false, "print a PR comment")
	title := fs.String("title", "", "comment heading")
	asJSON := fs.Bool("json", false, "print JSON")
	failOnDiff := fs.Bool("fail-on-diff", false, "exit 3 on any difference")
	if err := fs.Parse(args); err != nil {
		return err
	}

	tr, err := replayTrigger(*triggersFile, *triggerName, *document, subject.Scope{Project: *project, Env: *env, Database: *db}, *stream, *filter)
	if err != nil {
		return err
	}
	if *types != "" {
		tr.Types = strings.Split(*types, ",")
	}
	tr.Timeout = *timeout
	r := dispatch.Replay{Trigger: tr, StableURL: *stableURL, CandidateURL: *candURL, FromSeq: *fromSeq, Limit: *limit,
		Client: &http.Client{}}
	if *fromTime != "" {
		if r.FromTime, err = time.Parse(time.RFC3339, *fromTime); err != nil {
			return fmt.Errorf("-from-time: %w", err)
		}
	}

	nc, err := nats.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	if r.JS, err = jetstream.New(nc); err != nil {
		return err
	}
	rep, err := r.Run(context.Background())
	if err != nil {
		return err
	}

	switch {
	case *asJSON:
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(rep)
	case *markdown:
		t := *title
		if t == "" {
			t = "Preview replay: " + rep.Trigger
		}
		err = rep.WriteMarkdown(os.Stdout, t)
	default:
		fmt.Printf("%d events, %d match, %d differ, %d unsupported, %d failed\n", rep.Events,
			rep.Results["match"], rep.Results["differ"], rep.Results["unsupported"], rep.Results["failed"])
		for _, d := range rep.Examples {
			fmt.Printf("  seq %d %s %s: %s\n", d.Seq, d.Type, d.Subject, d.Result)
		}
	}
	if err != nil {
		return err
	}
	if *failOnDiff && rep.Differs() {
		return errDiffers
	}
	return nil
}

// replayTrigger builds the trigger from whichever way of naming events was given.
func replayTrigger(file, name, document string, scope subject.Scope, stream, filter string) (dispatch.Trigger, error) {
	switch {
	case file != "":
		raw, err := os.ReadFile(file)
		if err != nil {
			return dispatch.Trigger{}, err
		}
		ts, err := dispatch.ParseConfig(raw)
		if err != nil {
			return dispatch.Trigger{}, err
		}
		for _, t := range ts {
			if t.Name == name {
				return t, nil
			}
		}
		return dispatch.Trigger{}, fmt.Errorf("no trigger %q in %s", name, file)
	case document != "":
		f, err := scope.DocumentPattern(document)
		if err != nil {
			return dispatch.Trigger{}, err
		}
		return dispatch.Trigger{Name: document, Stream: scope.Stream(), Filter: f}, nil
	case stream != "" && filter != "":
		return dispatch.Trigger{Name: filter, Stream: stream, Filter: filter}, nil
	}
	return dispatch.Trigger{}, errors.New("name the events with -triggers and -trigger, -document, or -stream and -filter")
}
