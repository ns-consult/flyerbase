package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

// functionStatusJSON is how far a function is, as -json prints it.
type functionStatusJSON struct {
	Name          string `json:"name"`
	ListensTo     string `json:"listensTo"`
	Waiting       int    `json:"waiting"`
	OldestWaiting string `json:"oldestWaiting,omitempty"`
	Working       int    `json:"working"`
	Retried       int    `json:"retried"`
	LastFinished  string `json:"lastFinished,omitempty"`
	Failed        int    `json:"failed"`
	Dispatcher    bool   `json:"dispatcher"`
	TimeLimit     string `json:"timeLimit"`
	Attempts      int    `json:"attempts"`
	AtOnce        int    `json:"atOnce"`
}

// functionsStatusCmd is flyerbase functions status.
func functionsStatusCmd(args []string, usage func(), stdout io.Writer) error {
	fs := flag.NewFlagSet("functions status", flag.ContinueOnError)
	fs.Usage = usage
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	asJSON := fs.Bool("json", false, "print JSON")
	failOver := -1
	fs.Func("fail-over", "end with an error if more events than this wait for a function", func(s string) error {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return errors.New("give a whole number of events, 0 or more")
		}
		failOver = n
		return nil
	})
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(names) > 1 || len(names) == 1 && names[0] == "" {
		return errors.New("give the whole name of one function's trigger, or none for all functions")
	}

	all, err := functionStatuses(*natsURL, *project, *env)
	if err != nil {
		return err
	}
	where := fmt.Sprintf("project %s, environment %s", onOneLine(*project), onOneLine(*env))
	var b strings.Builder
	now := time.Now()
	if len(names) == 1 {
		if all, err = onlyFunction(all, names[0], where); err != nil {
			return err
		}
	}
	switch {
	case len(names) == 1 && *asJSON:
		err = dataPrint(&b, functionJSON(all[0]), "  ")
	case len(names) == 1:
		err = oneFunction(&b, all[0], now)
	case *asJSON:
		out := make([]functionStatusJSON, len(all))
		for i, st := range all {
			out[i] = functionJSON(st)
		}
		err = dataPrint(&b, out, "  ")
	case len(all) == 0:
		_, err = fmt.Fprintf(&b, "%s has no functions that listen to anything\n", where)
	default:
		err = allFunctions(&b, all, now)
	}
	if err != nil {
		return err
	}
	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return err
	}
	var behind []string
	for _, st := range all {
		if failOver >= 0 && st.Waiting > failOver {
			behind = append(behind, fmt.Sprintf("%s (%d)", onOneLine(st.Name), st.Waiting))
		}
	}
	if len(behind) > 0 {
		return fmt.Errorf("more than %s wait for %s", events(failOver), strings.Join(behind, ", "))
	}
	return nil
}

// onlyFunction is the one with this name, or an error that says which there are.
func onlyFunction(all []dispatch.Status, name, where string) ([]dispatch.Status, error) {
	there := make([]string, len(all))
	for i, st := range all {
		if st.Name == name {
			return all[i : i+1], nil
		}
		there[i] = onOneLine(st.Name)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("there is no function %s: %s has none that listens to anything", onOneLine(name), where)
	}
	return nil, fmt.Errorf("there is no function %s in %s, only %s", onOneLine(name), where, strings.Join(there, ", "))
}

// functionStatuses connects and asks how far the functions are.
func functionStatuses(natsURL, project, env string) ([]dispatch.Status, error) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	nc, err := natsconn.Connect(natsURL, nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
		// Nobody answers a request that the server refuses: this is all that is heard of it.
		if errors.Is(err, nats.ErrPermissionViolation) {
			cancel(err)
		}
	}))
	if e := (*url.Error)(nil); errors.As(err, &e) {
		// That error has the whole address in it, with the password.
		return nil, errors.New("nats: the address isn't one like nats://localhost:4222")
	}
	if err != nil {
		return nil, natsError(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, natsError(err)
	}
	all, err := dispatch.Statuses(ctx, js, project, env)
	if err != nil {
		if refused := context.Cause(ctx); refused != nil {
			err = refused
		}
		return nil, natsError(err)
	}
	return all, nil
}

func functionJSON(st dispatch.Status) functionStatusJSON {
	return functionStatusJSON{Name: st.Name, ListensTo: st.ListensTo,
		Waiting: st.Waiting, OldestWaiting: taskTime(st.Oldest), Working: st.Working, Retried: st.Retried,
		LastFinished: taskTime(st.LastFinished), Failed: st.Failed, Dispatcher: st.Dispatched,
		TimeLimit: st.Timeout.String(), Attempts: st.Attempts, AtOnce: st.AtOnce}
}

// age is how long ago something was, in whole seconds.
func age(at, now time.Time) string {
	return max(0, now.Sub(at)).Truncate(time.Second).String()
}

func events(n int) string {
	if n == 1 {
		return "1 event"
	}
	return strconv.Itoa(n) + " events"
}

const notDispatched = "no dispatcher runs, so nobody hands it its events"

// functionTimes are the oldest event's time with its age, and when the function
// last finished one.
func functionTimes(st dispatch.Status, now time.Time) (oldest, finished string) {
	oldest, finished = "-", "-"
	if !st.Oldest.IsZero() {
		oldest = taskTime(st.Oldest) + " (" + age(st.Oldest, now) + " ago)"
	}
	if !st.LastFinished.IsZero() {
		finished = taskTime(st.LastFinished)
	}
	return oldest, finished
}

func allFunctions(w io.Writer, all []dispatch.Status, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "FUNCTION\tWAITING\tOLDEST\tWORKING\tTRIED BEFORE\tLAST FINISHED\tFAILED\tDISPATCHER")
	for _, st := range all {
		oldest, finished := functionTimes(st, now)
		dispatcher := "runs"
		if !st.Dispatched {
			dispatcher = notDispatched
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%d\t%s\t%d\t%s\n", onOneLine(st.Name), st.Waiting, oldest,
			st.Working, st.Retried, finished, st.Failed, dispatcher)
	}
	return tw.Flush()
}

func oneFunction(w io.Writer, st dispatch.Status, now time.Time) error {
	oldest, finished := functionTimes(st, now)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	line := func(what string, v any) { _, _ = fmt.Fprintf(tw, "%s\t%v\n", what, v) }
	line("function", onOneLine(st.Name))
	line("listens to", onOneLine(st.ListensTo))
	line("time limit", st.Timeout)
	line("attempts", st.Attempts)
	line("at once", st.AtOnce)
	line("waiting", st.Waiting)
	line("oldest", oldest)
	line("working on", st.Working)
	line("tried before", st.Retried)
	line("last finished", finished)
	line("failed", st.Failed)
	if !st.Dispatched {
		line("dispatcher", notDispatched)
	} else {
		line("dispatcher", "runs")
	}
	return tw.Flush()
}
