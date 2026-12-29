// Command drillstate puts a schedule and two tasks into an environment, and
// looks for them again. hack/drills.sh runs it before and after it deletes
// every NATS volume; flyerbase has commands for the rest that it checks.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "drillstate:", err)
		os.Exit(1)
	}
}

func run() error {
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "copies of a stream that has to be made")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	nc, err := natsconn.Connect(*natsURL)
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	plans := schedule.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	queue := tasks.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	switch flag.Arg(0) {
	case "put":
		if err := errors.Join(plans.Ensure(ctx), queue.Ensure(ctx)); err != nil {
			return err
		}
		if err := plans.Apply(ctx, []schedule.Spec{{Name: "drill", Cron: "0 0 3 1 1 *"}}); err != nil {
			return err
		}
		by := event.Origin{Source: "//flyerbase/drill", AuthType: event.AuthSystem, AuthID: "drill"}
		if _, err := queue.Enqueue(ctx, "drill", tasks.Task{ID: "waiting", Data: "one"}, by); err != nil {
			return err
		}
		if _, err := queue.Enqueue(ctx, "drill", tasks.Task{ID: "planned", Data: "two", Delay: 24 * time.Hour}, by); err != nil {
			return err
		}
	case "last": // where each stream ends that the drill has written to
		last := map[string]uint64{}
		for _, family := range []string{"AUTH", "CONFIG", "HOSTING", "SCHEDULES", "TASKS", "TASKIDS"} {
			s, err := js.Stream(ctx, subject.EnvStream(*project, *env, family))
			if err != nil {
				return fmt.Errorf("%s: %w", family, err)
			}
			last[s.CachedInfo().Config.Name] = s.CachedInfo().State.LastSeq
		}
		return json.NewEncoder(os.Stdout).Encode(last)
	case "check":
		s, err := js.Stream(ctx, plans.Stream())
		if err != nil {
			return err
		}
		if _, err := s.GetLastMsgForSubject(ctx, subject.Root+"."+*project+"."+*env+".schedule.def.drill"); err != nil {
			return fmt.Errorf("the schedule: %w", err)
		}
		look, err := queue.Look(ctx)
		if err != nil {
			return err
		}
		qs, err := look.Queues(ctx)
		if err != nil {
			return err
		}
		for _, q := range qs {
			if q.Name == "drill" && q.Waiting == 1 && q.Planned == 1 {
				return nil
			}
		}
		return fmt.Errorf("want a waiting and a planned task in the queue drill, not %+v", qs)
	default:
		return errors.New("the command is put, last or check")
	}
	return nil
}
