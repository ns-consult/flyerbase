package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const changesUsage = `usage: flyerbase changes [flags]

Lists what was changed with this environment's own keys, oldest first: when, by
whom, what kind of change and to what. That is what the commands users, config,
hosting, storage import, schedules run and erase wrote. Changes that came through
the APIs, with a token, are not in it.

Each of these commands records who ran it: FLYERBASE_OPERATOR if that is set, in a
GitHub Actions job who started it and its run, and otherwise the account and the
machine. It is what that machine says. Whoever has the keys could say something
else, so give them to nobody whom you wouldn't trust with that.

Flags:
  -since WHEN  how far back: 12h, 30d or a time as in 2026-12-30T08:00:00Z (default 30d)
  -by TEXT     only changes by somebody whose name has this in it
  -json        print one event per line, as it is in the log
  -nats URL -project P -env E`

// cliName is the authid of what the CLI writes with an environment's keys.
const cliName = "flyerbase-cli"

// changeFamilies are the streams that such commands write to. A document's own
// changes come through the Data API, so the document logs aren't among them.
var changeFamilies = []string{"AUTH", "CONFIG", "HOSTING", "STORAGE", "SCHEDULES", "ERASURE"}

// maxOperator is how much of a name is kept.
const maxOperator = 200

// operatorName says who runs this command, as far as this machine knows.
func operatorName() string {
	name := os.Getenv("FLYERBASE_OPERATOR")
	if actor := os.Getenv("GITHUB_ACTOR"); name == "" && os.Getenv("GITHUB_ACTIONS") == "true" && actor != "" {
		name = "github:" + actor + "@" + os.Getenv("GITHUB_REPOSITORY") + "/actions/runs/" + os.Getenv("GITHUB_RUN_ID")
	}
	if name == "" {
		account := os.Getenv("USER")
		if u, err := user.Current(); err == nil && u.Username != "" {
			account = u.Username
		}
		host, _ := os.Hostname()
		name = strings.Trim(account+"@"+host, "@")
	}
	name = strings.ToValidUTF8(name, "")
	if r := []rune(name); len(r) > maxOperator {
		name = string(r[:maxOperator])
	}
	return name
}

// changedBy is who made a change with an environment's keys, or "" for any other event.
func changedBy(ev *event.Event) string {
	switch {
	case ev.Operator != "":
		return ev.Operator
	case ev.AuthType == event.AuthOperator, ev.AuthID == cliName:
		return ev.AuthID // before commands said who ran them, or an erasure's -by
	}
	return ""
}

// sinceTime reads 12h, 30d or a time.
func sinceTime(s string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	d, err := time.ParseDuration(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		if n > 36500 {
			err = errors.New("too long")
		}
		d = time.Duration(n) * 24 * time.Hour
	}
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("-since %q: want something like 12h, 30d or 2026-12-30T08:00:00Z", s)
	}
	return now.Add(-d), nil
}

func changesCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("changes", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, changesUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	since := fs.String("since", "30d", "how far back")
	by := fs.String("by", "", "only changes by somebody whose name has this in it")
	asJSON := fs.Bool("json", false, "print the events as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	from, err := sinceTime(*since, time.Now())
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	var found []*event.Event
	streams := 0
	for _, family := range changeFamilies {
		name := subject.EnvStream(*project, *env, family)
		evs, err := changesIn(ctx, js, name, from)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stream %s: %w", name, err)
		}
		streams++
		for _, ev := range evs {
			if strings.Contains(strings.ToLower(changedBy(ev)), strings.ToLower(*by)) {
				found = append(found, ev)
			}
		}
	}
	if streams == 0 {
		return fmt.Errorf("project %s has no environment %s here (-project and -env say which)", *project, *env)
	}
	slices.SortStableFunc(found, func(a, b *event.Event) int { return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.ID, b.ID)) })
	if *asJSON {
		enc := json.NewEncoder(stdout)
		for _, ev := range found {
			if err := enc.Encode(ev); err != nil {
				return err
			}
		}
		return nil
	}
	if len(found) == 0 {
		_, err := fmt.Fprintln(stdout, "no changes since", from.UTC().Format(time.RFC3339))
		return err
	}
	for _, ev := range found {
		if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", ev.Time.UTC().Format(time.RFC3339), plain(changedBy(ev)),
			plain(strings.TrimPrefix(ev.Type, event.TypePrefix)), plain(ev.Subject)); err != nil {
			return err
		}
	}
	return nil
}

// changesIn reads a stream's changes that were made with the environment's keys,
// up to what is in it now.
func changesIn(ctx context.Context, js jetstream.JetStream, stream string, from time.Time) ([]*event.Event, error) {
	st, err := js.Stream(ctx, stream)
	if err != nil {
		return nil, err
	}
	last := st.CachedInfo().State.LastSeq
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &from,
	})
	if err != nil {
		return nil, err
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info.NumPending == 0 {
		return nil, nil
	}
	msgs, err := cons.Messages()
	if err != nil {
		return nil, err
	}
	defer msgs.Stop()
	defer context.AfterFunc(ctx, msgs.Stop)()
	var out []*event.Event
	for {
		m, err := msgs.Next()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		var ev event.Event
		// What isn't an event was not written by one of these commands.
		err = json.Unmarshal(m.Data(), &ev)
		if by, uerr := url.PathUnescape(m.Headers().Get(schedule.OperatorHeader)); uerr == nil && by != "" {
			ev.Operator = by
		}
		if err == nil && changedBy(&ev) != "" {
			ev.Sequence = strconv.FormatUint(md.Sequence.Stream, 10)
			out = append(out, &ev)
		}
		if md.NumPending == 0 || md.Sequence.Stream >= last {
			return out, nil
		}
	}
}
