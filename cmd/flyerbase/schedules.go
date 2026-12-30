package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/schedule"
)

const schedulesUsage = `usage: flyerbase schedules [flags] list
       flyerbase schedules [flags] run <name>

  list        print each scheduled function's timetable, when that last fired it
              and when it is due next, in the schedule's own time zone
  run <name>  start one now, and print the event's id. The name is the schedule's
              or its Function's. The timetable goes on as it was

Flags: -nats URL -project P -env E`

// schedulesCmd lists an environment's schedules, or starts one by hand.
func schedulesCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("schedules", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, schedulesUsage) }
	natsURL := fs.String("nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "NATS URL")
	project := fs.String("project", "demo", "project")
	env := fs.String("env", "dev", "environment")
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	list := len(pos) == 1 && pos[0] == "list"
	if !list && (len(pos) != 2 || pos[0] != "run" || pos[1] == "") {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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
	e := schedule.Env{JS: js, Project: *project, Env: *env, Operator: operatorName()}
	if list {
		err = listSchedules(ctx, e, stdout)
	} else {
		err = runSchedule(ctx, e, pos[1], stdout)
	}
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("stream %s: %w (the dispatcher of this environment makes it)", e.Stream(), err)
	}
	return err
}

func listSchedules(ctx context.Context, e schedule.Env, w io.Writer) error {
	all, err := e.List(ctx)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		_, err := fmt.Fprintln(w, "no schedules")
		return err
	}
	lines := []string{"NAME\tTIMETABLE\tTIME ZONE\tLAST FIRED\tNEXT"}
	for _, s := range all {
		timetable, zone := s.Cron, s.TimeZone
		if s.Every != "" {
			timetable = "every " + s.Every
		}
		if zone == "" {
			zone = "UTC"
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return fmt.Errorf("schedule %s: %w", s.Name, err)
		}
		at := func(t time.Time, unknown string) string {
			if t.IsZero() {
				return unknown
			}
			return t.In(loc).Format(time.RFC3339)
		}
		lines = append(lines, strings.Join([]string{s.Name, timetable, zone,
			at(s.LastFired, "not yet, or no longer kept"), at(s.Next, "not known yet")}, "\t"))
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(lines, "\n"))
	return tw.Flush()
}

func runSchedule(ctx context.Context, e schedule.Env, name string, w io.Writer) error {
	id, err := e.Run(ctx, name)
	if errors.Is(err, schedule.ErrNoSchedule) {
		// The controller names a Function's trigger, and so its schedule, fn-{name}.
		id, err = e.Run(ctx, "fn-"+name)
	}
	if errors.Is(err, schedule.ErrNoSchedule) {
		all, err := e.List(ctx)
		if err != nil {
			return err
		}
		if len(all) == 0 {
			return fmt.Errorf("there is no %q: this environment has no schedules", name)
		}
		names := make([]string, len(all))
		for i, s := range all {
			names[i] = s.Name
		}
		return fmt.Errorf("there is no schedule %q, only %s", name, strings.Join(names, ", "))
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, id)
	return err
}
