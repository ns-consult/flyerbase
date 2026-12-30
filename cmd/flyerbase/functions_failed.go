package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/natsconn"
)

// failedJSON is a failure as -json prints it.
type failedJSON struct {
	ID        string          `json:"id"`
	Function  string          `json:"function"`
	FailedAt  time.Time       `json:"failedAt"`
	Reason    string          `json:"reason"`
	Status    int             `json:"status,omitempty"`   // left out if the function gave no answer
	TimedOut  string          `json:"timedOut,omitempty"` // the timeout, if the last attempt took longer
	Attempts  int             `json:"attempts"`
	SentAgain bool            `json:"sentAgain"`
	Event     json.RawMessage `json:"event,omitempty"`
}

// failuresCmd is flyerbase functions failed, resend and forget.
func failuresCmd(command string, args []string, usage func(), stdout io.Writer) error {
	fs := flag.NewFlagSet("functions "+command, flag.ContinueOnError)
	fs.Usage = usage
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	function := fs.String("function", "", "only this function's, by its trigger's whole name")
	asJSON := new(bool)
	if command == "failed" {
		fs.BoolVar(asJSON, "json", false, "print JSON")
	}
	var ids []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		ids = append(ids, fs.Arg(0))
		args = fs.Args()[1:]
	}
	ofFunction := false
	fs.Visit(func(fl *flag.Flag) { ofFunction = ofFunction || fl.Name == "function" })
	switch {
	case len(ids) > 1:
		return errors.New("give one id, or -function for all of a function's")
	case len(ids) == 1 && ofFunction:
		return errors.New("give an id or -function, not both")
	case len(ids) == 1 && ids[0] == "":
		return errors.New("the id is empty")
	case ofFunction && (*function == "" || strings.ContainsAny(*function, "*> \t\r\n")):
		return fmt.Errorf("-function %q: give the whole name of one function's trigger", *function)
	case command == "resend" && len(ids) == 0 && !ofFunction:
		return errors.New("say what to send again: the id of a failure, or -function for all of a function's")
	case command == "forget" && len(ids) == 0 && !ofFunction:
		return errors.New("say what to forget: the id of a failure, or -function for all of a function's")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	f := dispatch.Failures{JS: js}
	f.Stream, f.Prefix = dispatch.DeadLetterNames(*project, *env)
	switch {
	case command == "resend" && ofFunction:
		return resendAll(ctx, f, *function, stdout)
	case command == "resend":
		return resendOne(ctx, f, ids[0], stdout)
	case command == "forget" && ofFunction:
		return forgetAll(ctx, f, *function, stdout)
	case command == "forget":
		return forgetOne(ctx, f, ids[0], stdout)
	case len(ids) == 1:
		return showFailure(ctx, f, ids[0], *asJSON, stdout)
	}
	list, err := f.List(ctx, *function)
	if err != nil {
		return err
	}
	return listFailures(list, *function, *asJSON, stdout)
}

func listFailures(list []dispatch.Failure, function string, asJSON bool, stdout io.Writer) error {
	if asJSON {
		out := make([]failedJSON, len(list))
		for i, x := range list {
			out[i] = failureJSON(x)
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(list) == 0 {
		of := ""
		if function != "" {
			of = " of " + spelled(function, "")
		}
		_, err := fmt.Fprintf(stdout, "no failed events%s\n", of)
		return err
	}
	_, err := io.WriteString(stdout, failureLines(list))
	return err
}

func failureJSON(x dispatch.Failure) failedJSON {
	out := failedJSON{ID: x.ID, Function: x.Trigger, FailedAt: x.At.UTC(), Reason: x.Reason, Status: x.Status,
		Attempts: x.Attempts, SentAgain: !x.Resent.IsZero()}
	if x.Timeout > 0 {
		out.TimedOut = x.Timeout.String()
	}
	return out
}

func outcomeWords(x dispatch.Failure) (status, attempts string) {
	status, attempts = "no status", "1 attempt"
	if x.Status != 0 {
		status = "status " + strconv.Itoa(x.Status)
	}
	if x.Attempts != 1 {
		attempts = strconv.Itoa(x.Attempts) + " attempts"
	}
	return status, attempts
}

// failureLines is a line for each failure, in columns.
func failureLines(list []dispatch.Failure) string {
	rows := make([][]string, len(list))
	var width [5]int
	for i, x := range list {
		status, attempts := outcomeWords(x)
		rows[i] = []string{x.ID, spelled(x.Trigger, ""), x.At.UTC().Format(time.RFC3339), spelled(x.Reason, ""), status, attempts}
		if !x.Resent.IsZero() {
			rows[i] = append(rows[i], "sent again")
		}
		if x.Timeout > 0 {
			rows[i][4] = "timed out after " + x.Timeout.String()
		}
		for c := range width {
			width[c] = max(width[c], len(rows[i][c]))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		line := ""
		for c, cell := range row {
			if c < len(width) {
				cell = fmt.Sprintf("%-*s", width[c], cell)
			}
			line += cell + "  "
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return b.String()
}

func showFailure(ctx context.Context, f dispatch.Failures, id string, asJSON bool, stdout io.Writer) error {
	x, raw, err := f.Get(ctx, id)
	if err != nil {
		return failureError(id, err)
	}
	readable := json.Valid(raw)
	if asJSON {
		out := failureJSON(*x)
		if out.Event = raw; !readable {
			if out.Event, err = json.Marshal(string(raw)); err != nil {
				return err
			}
		}
		return dataPrint(stdout, out, "  ")
	}
	text := string(raw)
	if readable {
		var b strings.Builder
		if err := dataPrint(&b, json.RawMessage(raw), "  "); err != nil {
			return err
		}
		text = b.String()
	}
	_, err = fmt.Fprintf(stdout, "%s\n%s\n", failureLines([]dispatch.Failure{*x}), strings.TrimSuffix(spelled(text, "\n\t"), "\n"))
	return err
}

func failureError(id string, err error) error {
	return fmt.Errorf("%s: %w", spelled(id, ""), err)
}

func resendOne(ctx context.Context, f dispatch.Failures, id string, stdout io.Writer) error {
	x, _, err := f.Get(ctx, id)
	if err != nil {
		return failureError(id, err)
	}
	errs, err := f.Resend(ctx, x.Trigger, []dispatch.Failure{*x})
	if err != nil {
		return failureError(id, resendError(x.Trigger, err))
	}
	if errs[0] != nil {
		return failureError(id, errs[0])
	}
	_, err = fmt.Fprintf(stdout, "%s  sent again to %s\n", x.ID, spelled(x.Trigger, ""))
	return err
}

func resendAll(ctx context.Context, f dispatch.Failures, function string, stdout io.Writer) error {
	list, err := f.List(ctx, function)
	if err != nil {
		return err
	}
	slices.Reverse(list) // in the order in which they failed
	errs, err := f.Resend(ctx, function, list)
	if err != nil {
		return resendError(function, err)
	}
	if len(list) == 0 {
		return fmt.Errorf("%s has no failed events", spelled(function, ""))
	}
	sent := 0
	var b strings.Builder
	for i, x := range list {
		if errs[i] != nil {
			fmt.Fprintf(&b, "%s  not sent: %v\n", x.ID, errs[i])
			continue
		}
		sent++
		fmt.Fprintf(&b, "%s  sent again to %s\n", x.ID, spelled(function, ""))
	}
	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return err
	}
	if sent == 0 {
		return fmt.Errorf("none of the %d failed events of %s could be sent again", len(list), spelled(function, ""))
	}
	return nil
}

func forgetOne(ctx context.Context, f dispatch.Failures, id string, stdout io.Writer) error {
	x, _, err := f.Get(ctx, id)
	if err != nil {
		return failureError(id, err)
	}
	return f.Forget(ctx, []dispatch.Failure{*x}, func(_ []dispatch.Failure, errs []error) error {
		if errs[0] != nil {
			return failureError(id, errs[0])
		}
		_, err := io.WriteString(stdout, forgottenLine(*x))
		return err
	})
}

func forgottenLine(x dispatch.Failure) string {
	return fmt.Sprintf("%s  forgotten, it was of %s\n", x.ID, spelled(x.Trigger, ""))
}

func forgetAll(ctx context.Context, f dispatch.Failures, function string, stdout io.Writer) error {
	list, err := f.List(ctx, function)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return fmt.Errorf("%s has no failed events", spelled(function, ""))
	}
	left := 0
	err = f.Forget(ctx, list, func(xs []dispatch.Failure, errs []error) error {
		var b strings.Builder
		for i, x := range xs {
			switch {
			case errs[i] == nil:
				b.WriteString(forgottenLine(x))
			case errors.Is(errs[i], dispatch.ErrNoFailure): // its function has accepted it, or somebody else let go of it
			default:
				left++
				fmt.Fprintf(&b, "%s  left: %v\n", x.ID, errs[i])
			}
		}
		_, err := io.WriteString(stdout, b.String())
		return err
	})
	if err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("%d of the %d failed events of %s are left", left, len(list), spelled(function, ""))
	}
	return nil
}

// resendError names the function that isn't there.
func resendError(function string, err error) error {
	if errors.Is(err, dispatch.ErrNoFunction) {
		return fmt.Errorf("%s: %w", spelled(function, ""), err)
	}
	return err
}
