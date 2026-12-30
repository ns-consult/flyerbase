package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
)

// reachedJSON is how far a change got, as -json prints it.
type reachedJSON struct {
	Path      string      `json:"path"`
	Version   uint64      `json:"version"`
	Change    string      `json:"change"`
	Time      string      `json:"time"`
	Functions []reachJSON `json:"functions"`
}

type reachJSON struct {
	Name  string `json:"name"`
	State string `json:"state"`
	*reachFailureJSON
}

type reachFailureJSON struct {
	ID       string `json:"id"`
	Reason   string `json:"reason"`
	Status   int    `json:"status"` // 0 if the function gave no answer
	Attempts int    `json:"attempts"`
}

// functionsReachedCmd is flyerbase functions reached.
func functionsReachedCmd(args []string, usage func(), stdout io.Writer) error {
	fs := flag.NewFlagSet("functions reached", flag.ContinueOnError)
	fs.Usage = usage
	h := dataHistory{}
	fs.StringVar(&h.nats, "nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	fs.StringVar(&h.scope.Project, "project", "demo", "project")
	fs.StringVar(&h.scope.Env, "env", "dev", "environment")
	fs.StringVar(&h.scope.Database, "database", "default", "database")
	fs.IntVar(&h.shards, "shards", 1, "how many shards the database has")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Func("version", "the change with this version, not the newest one", func(s string) error {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return errors.New("want the number of a version, as flyerbase data history has it")
		}
		h.version = &v
		return nil
	})
	var paths []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		paths = append(paths, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(paths) != 1 {
		return errors.New("give the path of one document, such as orders/o1")
	}
	h.path = paths[0]

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var out reachedJSON
	if err := h.ask(ctx, func(ctx context.Context, h dataHistory, js jetstream.JetStream, logs *commitlog.Sharded) (err error) {
		out, err = h.reached(ctx, js, logs)
		return err
	}); err != nil {
		return err
	}
	var b strings.Builder
	if *asJSON {
		if err := dataPrint(&b, out, "  "); err != nil {
			return err
		}
	} else {
		out.lines(&b)
	}
	_, err := io.WriteString(stdout, b.String())
	return err
}

// reached asks how far the functions are with the change.
func (h dataHistory) reached(ctx context.Context, js jetstream.JetStream, logs *commitlog.Sharded) (out reachedJSON, err error) {
	ev, seq, err := h.change(ctx, logs)
	if err != nil {
		return out, err
	}
	shard, err := h.scope.ShardFor(h.path, h.shards)
	if err != nil {
		return out, err
	}
	all, err := dispatch.Reached(ctx, js, h.scope.Project, h.scope.Env, shard.Stream(), seq)
	if errors.Is(err, jetstream.ErrMsgNotFound) { // gone from the log just now
		return out, h.noVersion(h.encode(seq))
	} else if err != nil {
		return out, err
	}
	out = reachedJSON{Path: h.path, Version: h.encode(seq), Change: dataWhat(ev), Time: dataTime(ev), Functions: make([]reachJSON, len(all))}
	if ev.Type == event.DocumentUpdated {
		out.Change = "updated" // as in a function's events
	}
	for i, r := range all {
		out.Functions[i] = reachJSON{Name: r.Name, State: r.State}
		if f := r.Failure; f != nil {
			out.Functions[i].reachFailureJSON = &reachFailureJSON{ID: f.ID, Reason: f.Reason, Status: f.Status, Attempts: f.Attempts}
		}
	}
	return out, nil
}

// lines prints it for people.
func (r reachedJSON) lines(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s  version %d  %s  %s\n", onOneLine(r.Path), r.Version, r.Change, r.Time)
	if len(r.Functions) == 0 {
		_, _ = fmt.Fprintln(w, "no function listens to this document")
		return
	}
	name, state := 0, 0
	for _, f := range r.Functions {
		name, state = max(name, len(onOneLine(f.Name))), max(state, len(f.State))
	}
	for _, f := range r.Functions {
		line := fmt.Sprintf("%-*s  %-*s", name, onOneLine(f.Name), state, f.State)
		if x := f.reachFailureJSON; x != nil {
			status, attempts := outcomeWords(dispatch.Failure{Status: x.Status, Attempts: x.Attempts})
			line += "  " + strings.Join([]string{x.ID, onOneLine(x.Reason), status, attempts}, "  ")
		}
		_, _ = fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
}
