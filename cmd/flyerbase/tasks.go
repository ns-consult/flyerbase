package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

const tasksUsage = `usage: flyerbase tasks [flags] list [queue]
       flyerbase tasks [flags] show <queue> <id>
       flyerbase tasks [flags] delete <queue> <id>
       flyerbase tasks [flags] delete <queue> -all

  list               print each queue that has tasks: how many wait and since when,
                     how many are in progress and how many are planned, when the
                     next of those is due, and the function that takes them
  list <queue>       print its tasks, the oldest first: the id, when it was added,
                     and when it is due if it is planned. What is in them isn't shown
  show <queue> <id>  print one task with what is in it. Put -- before an id that
                     begins with -
  delete <queue> <id>  take a task out of the queue, wherever it is on its way. An
                     attempt that runs isn't stopped, but the function doesn't get
                     the task again
  delete <queue> -all  take all tasks out that are in the queue now

Looking changes nothing: no task is delivered, delayed or taken away by it.
Flags: -nats URL -project P -env E -json
       -limit N with list <queue>, how many tasks it prints at most (100)`

type queueJSON struct {
	Name       string `json:"name"`
	Waiting    int    `json:"waiting"`
	Oldest     string `json:"oldest,omitempty"`
	InProgress int    `json:"inProgress"`
	Planned    int    `json:"planned"`
	NextDue    string `json:"nextDue,omitempty"`
	Function   string `json:"function,omitempty"`
}

type taskJSON struct {
	ID    string          `json:"id"`
	State tasks.State     `json:"state"`
	Added string          `json:"added"`
	Due   string          `json:"due,omitempty"`
	Event json.RawMessage `json:"event,omitempty"`
}

// tasksAsked is what somebody wants to see.
type tasksAsked struct {
	env       tasks.Env
	command   string
	queue, id string
	limit     int
	asJSON    bool
	all       bool // delete all that are in the queue
}

// tasksCmd shows an environment's task queues, and takes tasks out of them.
func tasksCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tasks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, tasksUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	asJSON := fs.Bool("json", false, "print JSON")
	limit := fs.Int("limit", 100, "how many tasks list prints at most")
	all := fs.Bool("all", false, "delete all tasks of the queue")
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if n := len(args) - fs.NArg(); n > 0 && args[n-1] == "--" { // all that follows is no flag
			pos = append(pos, fs.Args()...)
			break
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	limited := false
	fs.Visit(func(f *flag.Flag) { limited = limited || f.Name == "limit" })
	command := ""
	if len(pos) > 0 {
		command = pos[0]
	}
	fits := false
	switch command {
	case "list":
		fits = len(pos) <= 2
	case "show":
		fits = len(pos) == 3
	case "delete":
		if len(pos) == 3 && *all {
			return errors.New("delete takes an id or -all, not both")
		}
		fits = len(pos) == 3 || len(pos) == 2 && *all
	}
	if !fits {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	a := tasksAsked{command: command, limit: *limit, asJSON: *asJSON, all: *all}
	if len(pos) > 1 {
		a.queue = pos[1]
		if err := tasks.ValidQueue(a.queue); err != nil {
			return err
		}
	}
	if len(pos) > 2 {
		if a.id = pos[2]; a.id == "" {
			return errors.New("the id is empty")
		}
	}
	switch {
	case limited && (command != "list" || a.queue == ""):
		return errors.New("-limit is for list with a queue")
	case *all && command != "delete":
		return errors.New("-all is for delete")
	case *limit < 1:
		return fmt.Errorf("-limit %d: want 1 or more", *limit)
	}
	for _, n := range []struct{ flag, name string }{{"project", *project}, {"env", *env}} {
		if n.name == "" || strings.ContainsAny(n.name, ".*> \t\r\n") {
			return fmt.Errorf("-%s %q isn't a name", n.flag, n.name)
		}
	}
	a.env = tasks.Env{Project: *project, Env: *env}
	return a.look(*natsURL, stdout, stderr)
}

// look connects, does what was asked for and prints it.
func (a tasksAsked) look(natsURL string, stdout, stderr io.Writer) error {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	nc, err := natsconn.Connect(natsURL, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		// Nobody answers a request that the server refuses: this is all that is heard of it.
		// delete can do without the advisories.
		if errors.Is(err, nats.ErrPermissionViolation) && !strings.Contains(err.Error(), tasks.Advisories) {
			cancel(err)
		}
	}))
	if e := (*url.Error)(nil); errors.As(err, &e) {
		// That error has the whole address in it, with the password.
		return errors.New("nats: the address isn't one like nats://localhost:4222")
	}
	if err != nil {
		return natsError(err)
	}
	defer nc.Close()
	if a.env.JS, err = jetstream.New(nc); err != nil {
		return natsError(err)
	}
	var out, notes bytes.Buffer
	l, err := a.env.Look(ctx)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("project %s, environment %s has no task queues: there is no stream %s (-project and -env say which)",
			onOneLine(a.env.Project), onOneLine(a.env.Env), onOneLine(a.env.Stream()))
	}
	if errors.Is(err, tasks.ErrOtherStream) {
		return fmt.Errorf("project %s, environment %s has no task queues: the stream %s is another environment's (-project and -env say which)",
			onOneLine(a.env.Project), onOneLine(a.env.Env), onOneLine(a.env.Stream()))
	}
	if err == nil {
		switch {
		case a.command == "show":
			err = a.show(ctx, l, &out)
		case a.command == "delete":
			err = a.delete(ctx, l, &out, &notes)
		case a.queue != "":
			err = a.tasks(ctx, l, &out, &notes)
		default:
			err = a.queues(ctx, l, &out)
		}
	}
	if gone := (*notThereError)(nil); errors.As(err, &gone) {
		return err
	}
	if err != nil {
		if refused := context.Cause(ctx); refused != nil {
			err = refused
		}
		if part := (*partlyError)(nil); errors.As(err, &part) {
			return fmt.Errorf("%w. %d of the tasks are deleted all the same", natsError(part.err), part.deleted)
		}
		return natsError(err)
	}
	if !a.asJSON && notes.Len() > 0 { // first, so that nothing is printed if this fails
		if _, err := stderr.Write(notes.Bytes()); err != nil {
			return err
		}
	}
	_, err = stdout.Write(out.Bytes())
	return err
}

// notThereError says that a queue or a task isn't there.
type notThereError struct{ what string }

func (e *notThereError) Error() string { return e.what + " isn't there" }

// partlyError says that something failed when some tasks were gone already.
type partlyError struct {
	err     error
	deleted int
}

func (e *partlyError) Error() string { return e.err.Error() }

func (e *partlyError) Unwrap() error { return e.err }

// taskTime is how a time is printed, with "" for none.
func taskTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (a tasksAsked) queues(ctx context.Context, l *tasks.Look, w io.Writer) error {
	all, err := l.Queues(ctx)
	if err != nil {
		return err
	}
	if a.asJSON {
		out := make([]queueJSON, len(all))
		for i, q := range all {
			out[i] = queueJSON{q.Name, q.Waiting, taskTime(q.Oldest), q.InProgress, q.Planned, taskTime(q.NextDue), q.Function}
		}
		return dataPrint(w, map[string]any{"queues": out}, "")
	}
	if len(all) == 0 {
		_, err := fmt.Fprintln(w, "no tasks")
		return err
	}
	or := func(s, none string) string {
		if s == "" {
			return none
		}
		return onOneLine(s)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "QUEUE\tWAITING\tOLDEST\tIN PROGRESS\tPLANNED\tNEXT DUE\tFUNCTION")
	for _, q := range all {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%d\t%s\t%s\n", onOneLine(q.Name), q.Waiting, or(taskTime(q.Oldest), "-"),
			q.InProgress, q.Planned, or(taskTime(q.NextDue), "-"), or(q.Function, "no function"))
	}
	return tw.Flush()
}

func (a tasksAsked) tasks(ctx context.Context, l *tasks.Look, w, notes io.Writer) error {
	q, list, err := l.Tasks(ctx, a.queue, a.limit)
	if err != nil {
		return err
	}
	if len(list) == 0 && q.Function == "" {
		return &notThereError{"the queue " + a.queue}
	}
	if a.asJSON {
		out := make([]taskJSON, len(list))
		for i, t := range list {
			out[i] = asTaskJSON(t)
		}
		return dataPrint(w, struct {
			Queue    string     `json:"queue"`
			Function string     `json:"function,omitempty"`
			Total    int        `json:"total"`
			Tasks    []taskJSON `json:"tasks"`
		}{a.queue, q.Function, q.Total(), out}, "")
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintln(w, "no tasks")
	}
	for _, t := range list {
		_, _ = fmt.Fprintln(w, taskLine(t))
	}
	if q.Total() > len(list) {
		_, _ = fmt.Fprintf(notes, "flyerbase tasks: these are the %d oldest of %d tasks (-limit shows more)\n", len(list), q.Total())
	}
	if len(list) > 0 && q.Function == "" {
		_, _ = fmt.Fprintf(notes, "flyerbase tasks: no function takes the tasks of %s\n", a.queue)
	}
	return nil
}

func asTaskJSON(t tasks.Stored) taskJSON {
	return taskJSON{ID: t.ID, State: t.State, Added: taskTime(t.Added), Due: taskTime(t.Due)}
}

// taskLine is what a list has of a task.
func taskLine(t tasks.Stored) string {
	s := onOneLine(t.ID) + "\t" + taskTime(t.Added)
	if t.State == tasks.Planned {
		s += "\tdue " + taskTime(t.Due)
	}
	return s
}

func (a tasksAsked) show(ctx context.Context, l *tasks.Look, w io.Writer) error {
	q, found, err := l.Find(ctx, a.queue, a.id)
	switch {
	case err != nil:
		return err
	case len(found) == 0 && q.Total() == 0 && q.Function == "":
		return &notThereError{"the queue " + a.queue}
	case len(found) == 0:
		return &notThereError{"the task " + onOneLine(a.id) + " in the queue " + a.queue}
	}
	if a.asJSON {
		out := make([]taskJSON, len(found))
		for i, t := range found {
			out[i] = asTaskJSON(t)
			if out[i].Event = t.Event; !json.Valid(t.Event) {
				if out[i].Event, err = json.Marshal(string(t.Event)); err != nil {
					return err
				}
			}
		}
		return dataPrint(w, struct {
			Queue string     `json:"queue"`
			Tasks []taskJSON `json:"tasks"`
		}{a.queue, out}, "")
	}
	for _, t := range found {
		_, _ = fmt.Fprintln(w, taskLine(t))
		var ev struct {
			Data any `json:"data"`
		}
		if dataDecode(t.Event, &ev) != nil {
			_, _ = fmt.Fprintln(w, onOneLine(string(t.Event)))
			continue
		}
		if err := dataPrint(w, ev.Data, "  "); err != nil {
			return err
		}
	}
	return nil
}

func (a tasksAsked) delete(ctx context.Context, l *tasks.Look, w, notes io.Writer) error {
	var q tasks.Queue
	var gone []tasks.Stored
	var err error
	if a.all {
		q, gone, err = l.DeleteAll(ctx, a.queue)
	} else {
		q, gone, err = l.Delete(ctx, a.queue, a.id)
	}
	switch {
	case err != nil && len(gone) > 0:
		if refused := context.Cause(ctx); refused != nil {
			err = refused
		}
		return &partlyError{err, len(gone)}
	case err != nil:
		return err
	case len(gone) == 0 && q.Total() == 0 && q.Function == "":
		return &notThereError{"the queue " + a.queue}
	case len(gone) == 0 && !a.all:
		return &notThereError{"the task " + onOneLine(a.id) + " in the queue " + a.queue}
	}
	if a.asJSON {
		type deletedJSON struct {
			ID    string      `json:"id"`
			State tasks.State `json:"state"`
		}
		out := make([]deletedJSON, len(gone))
		for i, t := range gone {
			out[i] = deletedJSON{t.ID, t.State}
		}
		return dataPrint(w, struct {
			Queue   string        `json:"queue"`
			Deleted []deletedJSON `json:"deleted"`
		}{a.queue, out}, "")
	}
	for _, t := range gone {
		if !a.all {
			_, _ = fmt.Fprintf(w, "%s\tdeleted\n", onOneLine(t.ID))
		}
		if t.State == tasks.InProgress {
			_, _ = fmt.Fprintf(notes, "flyerbase tasks: %s was given to %s before, which may still be working on it\n", onOneLine(t.ID), onOneLine(q.Function))
		}
	}
	if a.all {
		_, _ = fmt.Fprintf(w, "%s\t%d deleted\n", a.queue, len(gone))
	}
	return nil
}
