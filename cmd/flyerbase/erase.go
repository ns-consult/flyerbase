package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/erasure"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

const eraseUsage = `usage: flyerbase erase [flags] <command>

  paths <path>...   ask to erase documents for good (ADR-0014): prints the request id
  user <uid>        ask to erase a user's personal data, found through the
                    governance config's personal map: prints the request id
  status <id>       print where a request is: requested, planned or completed
  reapply <since>   after restoring a backup taken at since (RFC 3339), ask
                    again for every request made since then: prints new ids

A request is an erasure.v1.requested event on FB_{P}_{E}_ERASURE. The
flyerbase-data -erasure worker erases each document, secure-deletes its
earlier commit log events and records erasure.v1.completed (docs/erasure.md).
Flags: -nats URL -project P -env E -replicas N -by NAME -wait DURATION`

func eraseCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("erase", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, eraseUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	replicas := fs.Int("replicas", 1, "ledger stream replicas, if this creates the stream")
	by := fs.String("by", envOr("FLYERBASE_OPERATOR", envOr("USER", "operator")), "who asked, recorded in the ledger")
	wait := fs.Duration("wait", 0, "with paths, wait this long for the request to complete")
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) < 2 || !slices.Contains([]string{"paths", "user", "status", "reapply"}, pos[0]) || (pos[0] != "paths" && len(pos) != 2) {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute+*wait)
	defer cancel()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := natsconn.JetStream(nc)
	if err != nil {
		return err
	}
	l := erasure.Ledger{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := l.Create(ctx); err != nil {
		return fmt.Errorf("erasure ledger: %w", err)
	}
	id := pos[1]
	if pos[0] == "reapply" {
		since, err := time.Parse(time.RFC3339, pos[1])
		if err != nil {
			return fmt.Errorf("reapply: since: %w", err)
		}
		ids, err := l.Reapply(ctx, *by, since)
		for _, id := range ids {
			_, _ = fmt.Fprintln(stdout, id)
		}
		return err
	}
	if pos[0] == "paths" || pos[0] == "user" {
		if pos[0] == "paths" {
			id, err = l.RequestPaths(ctx, *by, pos[1:])
		} else {
			id, err = l.RequestUser(ctx, *by, pos[1])
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(stdout, id)
		if *wait == 0 {
			return nil
		}
		deadline := time.Now().Add(*wait)
		for {
			st, err := l.State(ctx, id)
			if err != nil {
				return err
			}
			if st.Type == event.ErasureCompleted || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Second)
		}
	}
	st, err := l.State(ctx, id)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return fmt.Errorf("no erasure request %s", id)
	}
	if err != nil {
		return err
	}
	out := map[string]any{"request": id, "state": stateName(st.Type), "data": st.Data}
	b, _ := json.MarshalIndent(out, "", "  ")
	_, err = fmt.Fprintln(stdout, string(b))
	return err
}

func stateName(t string) string {
	switch t {
	case event.ErasureRequested:
		return "requested"
	case event.ErasurePlanned:
		return "planned"
	case event.ErasureCompleted:
		return "completed"
	}
	return t
}
