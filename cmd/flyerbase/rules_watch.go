package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rules"
)

type watchDecisionData struct {
	Subject  rules.Ref      `json:"subject"`
	Action   string         `json:"action"`
	Resource rules.Ref      `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`
	Decision bool           `json:"decision"`
	Reasons  []string       `json:"reasons,omitempty"`
	Errors   []string       `json:"errors,omitempty"`
}

type watchJSONOutput struct {
	Time            string         `json:"time"`
	Subject         rules.Ref      `json:"subject"`
	Action          string         `json:"action"`
	Resource        rules.Ref      `json:"resource"`
	Context         map[string]any `json:"context,omitempty"`
	Decision        bool           `json:"decision"`
	Reasons         []string       `json:"reasons,omitempty"`
	Errors          []string       `json:"errors,omitempty"`
	RulesetRevision string         `json:"rulesetRevision,omitempty"`
}

func rulesWatch(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	onlyNo := fs.Bool("no", false, "show only refused decisions")
	who := fs.String("who", "", "only decisions for this subject (Type::id)")
	action := fs.String("action", "", "only decisions for this exact action")
	on := fs.String("on", "", "only decisions on this resource (Type::id)")
	limit := fs.Int("limit", 0, "stop after this many matching lines (0: no limit)")
	forDur := fs.Duration("for", 0, "stop after this duration (0: no limit)")
	asJSON := fs.Bool("json", false, "print one JSON object per line")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errors.New("watch takes no positional arguments")
	}
	if !validSubjectToken(*project) || !validSubjectToken(*env) {
		return fmt.Errorf("invalid project %q or env %q", *project, *env)
	}
	if *limit < 0 {
		return fmt.Errorf("-limit must not be negative: %d", *limit)
	}
	if *forDur < 0 {
		return fmt.Errorf("-for must not be negative: %v", *forDur)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *forDur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *forDur)
		defer cancel()
	}

	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return fmt.Errorf("connect NATS: %w", err)
	}
	defer nc.Close()

	topic := "fb." + *project + "." + *env + ".decisions"
	msgs := make(chan []byte, 256)
	var chanDropped atomic.Int64
	sub, err := nc.Subscribe(topic, func(m *nats.Msg) {
		select {
		case msgs <- m.Data:
		default:
			chanDropped.Add(1)
		}
	})
	if err != nil {
		return fmt.Errorf("subscribe %s: %w", topic, err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	_ = sub.SetPendingLimits(1024, 4<<20)

	if err := nc.Flush(); err != nil {
		return fmt.Errorf("flush NATS: %w", err)
	}
	_, _ = fmt.Fprintf(stderr, "watching live decisions on %s (only new decisions from now on)\n", topic)

	var reportedDrops int64
	reportDrops := func() {
		subDrops, _ := sub.Dropped()
		total := chanDropped.Load() + int64(subDrops)
		if delta := total - reportedDrops; delta > 0 {
			reportedDrops = total
			_, _ = fmt.Fprintf(stderr, "warning: %d decisions dropped because output fell behind\n", delta)
		}
	}

	printed := 0
	for {
		reportDrops()
		select {
		case <-ctx.Done():
			reportDrops()
			return nil
		case raw := <-msgs:
			if ctx.Err() != nil {
				reportDrops()
				return nil
			}
			line, ok := formatWatchDecision(raw, *onlyNo, *who, *action, *on, *asJSON)
			if !ok {
				continue
			}
			if _, err := io.WriteString(stdout, line+"\n"); err != nil {
				return err
			}
			printed++
			if *limit > 0 && printed >= *limit {
				reportDrops()
				return nil
			}
		}
	}
}

func validSubjectToken(s string) bool {
	if s == "" {
		return false
	}
	return !strings.ContainsAny(s, " \t\r\n.*>")
}

func formatWatchDecision(raw []byte, onlyNo bool, who, action, on string, asJSON bool) (string, bool) {
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil || ev.Type != rules.DecisionMade {
		return "", false
	}
	var d watchDecisionData
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return "", false
	}
	subj := rules.Ref{Type: d.Subject.Type, ID: d.Subject.ID}
	res := rules.Ref{Type: d.Resource.Type, ID: d.Resource.ID}
	whoRef := subj.Type + "::" + subj.ID
	onRef := res.Type + "::" + res.ID

	if onlyNo && d.Decision {
		return "", false
	}
	if who != "" && whoRef != who {
		return "", false
	}
	if action != "" && d.Action != action {
		return "", false
	}
	if on != "" && onRef != on {
		return "", false
	}

	utc := ev.Time.UTC()
	if asJSON {
		out := watchJSONOutput{
			Time:            utc.Format(time.RFC3339Nano),
			Subject:         subj,
			Action:          d.Action,
			Resource:        res,
			Context:         d.Context,
			Decision:        d.Decision,
			Reasons:         d.Reasons,
			Errors:          d.Errors,
			RulesetRevision: ev.RulesetRevision,
		}
		b, err := json.Marshal(out)
		if err != nil {
			return "", false
		}
		return string(b), true
	}

	verdict := "no"
	if d.Decision {
		verdict = "yes"
	}
	var detail []string
	if len(d.Reasons) > 0 {
		escaped := make([]string, len(d.Reasons))
		for i, r := range d.Reasons {
			escaped[i] = escapeWatchText(r)
		}
		detail = append(detail, strings.Join(escaped, ", "))
	} else if !d.Decision {
		detail = append(detail, "no policy allows it")
	}
	if len(d.Errors) > 0 {
		escaped := make([]string, len(d.Errors))
		for i, e := range d.Errors {
			escaped[i] = escapeWatchText(e)
		}
		detail = append(detail, "errors: "+strings.Join(escaped, ", "))
	}

	line := fmt.Sprintf("%s %s %s %s %s",
		utc.Format("15:04:05"),
		verdict,
		escapeWatchText(whoRef),
		escapeWatchText(d.Action),
		escapeWatchText(onRef),
	)
	if len(detail) > 0 {
		line += " (" + strings.Join(detail, "; ") + ")"
	}
	return line, true
}

// escapeWatchText escapes control characters so values stay on one line and
// cannot inject terminal escapes, while keeping control characters distinct
// from spaces or deletion.
func escapeWatchText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r):
			if r < 0x100 {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
