package dispatch

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ackGrace is how much longer than the function's time limit the server waits
// before it takes a dispatcher for dead.
const ackGrace = 10 * time.Second

// Status is how far a function is with the events that it listens to.
type Status struct {
	// Name is its trigger's.
	Name string
	// ListensTo says it for people, such as documents orders/*.
	ListensTo string
	// Waiting are the events that nobody has given to it yet, and Oldest is
	// when the first of them was written, or zero.
	Waiting int
	Oldest  time.Time
	// Working are those that it was given and hasn't finished, also while they
	// wait for the next attempt. Retried of them are not in their first one.
	Working, Retried int
	// LastFinished is when it last took an event or was given up on with one.
	// It is zero if it never did, or not since the NATS server started.
	LastFinished time.Time
	// Failed is how many are on the list of failed events.
	Failed int
	// Dispatched says whether a dispatcher runs that hands events to it.
	Dispatched bool
	// Timeout is per attempt, Attempts how often an event is tried, and AtOnce
	// how many it gets at the same time.
	Timeout          time.Duration
	Attempts, AtOnce int
}

// shardName is the end that WithShards gives a trigger's name.
var shardName = regexp.MustCompile(`_s[0-9]+$`)

// functionOf is the name of the function that a consumer is of, or false if it is of
// something else that reads the same stream. triggers are those with a consumer of
// what is sent again.
func functionOf(info *jetstream.ConsumerInfo, triggers map[string]bool) (string, bool) {
	name := info.Name
	if shard := shardName.FindString(name); shard != "" && !triggers[name] && strings.Contains(info.Config.FilterSubject, ".shard."+shard[2:]+".") {
		name = strings.TrimSuffix(name, shard)
	}
	// The controller calls them fn-{name}.
	return name, triggers[name] || strings.HasPrefix(name, "fn-")
}

// Statuses returns how far the functions of a project env are, by name. It only
// reads what NATS knows of their consumers, so no event is given to anybody.
func Statuses(ctx context.Context, js jetstream.JetStream, project, env string) ([]Status, error) {
	dlq, prefix := DeadLetterNames(project, env)
	root := strings.TrimSuffix(prefix, "dlq")
	type source struct {
		stream jetstream.Stream
		info   *jetstream.ConsumerInfo
	}
	var found []source
	triggers := map[string]bool{} // those with a consumer of what is sent again
	failed := map[string]int{}
	names := js.StreamNames(ctx, jetstream.WithStreamListSubject(root+">"))
	for name := range names.Name() {
		stream, err := js.Stream(ctx, name)
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		list := stream.ListConsumers(ctx)
		for info := range list.Info() {
			switch {
			case info.Config.Durable == "":
			case name != dlq:
				if strings.HasPrefix(info.Config.FilterSubject, root) {
					found = append(found, source{stream, info})
				}
			case info.Config.Metadata[resendMetadata] != "":
				triggers[info.Name] = true
			}
		}
		if err := list.Err(); err != nil {
			return nil, err
		}
		if name == dlq {
			failures, err := (Failures{JS: js, Stream: dlq, Prefix: prefix}).List(ctx, "")
			if err != nil {
				return nil, err
			}
			for _, f := range failures {
				failed[f.Trigger]++
			}
		}
	}
	if err := names.Err(); err != nil {
		return nil, err
	}
	schedules := map[string]schedule.Spec{}
	byName := map[string]*Status{}
	for _, s := range found {
		c := s.info.Config
		name, ok := functionOf(s.info, triggers)
		if !ok {
			continue
		}
		st := byName[name]
		if st == nil {
			if strings.HasPrefix(c.FilterSubject, root+"schedule.") && len(schedules) == 0 {
				all, err := (schedule.Env{JS: js, Project: project, Env: env}).List(ctx)
				if err != nil {
					return nil, err
				}
				for _, x := range all {
					schedules[x.Name] = x.Spec
				}
			}
			st = &Status{Name: name, ListensTo: listensTo(strings.TrimPrefix(c.FilterSubject, root), schedules),
				Timeout: c.AckWait - ackGrace, Attempts: c.MaxDeliver, Failed: failed[name]}
			byName[name] = st
			dispatched, err := delivers(ctx, js, prefix, name)
			if err != nil {
				return nil, err
			}
			st.Dispatched = dispatched
		}
		st.Dispatched = st.Dispatched || s.info.NumWaiting > 0 // one that keeps no list of failed events
		st.AtOnce += c.MaxAckPending
		st.Working += s.info.NumAckPending
		st.Retried += min(s.info.NumRedelivered, s.info.NumAckPending)
		if at := s.info.AckFloor.Last; at != nil && at.After(st.LastFinished) {
			st.LastFinished = *at
		}
		if s.info.NumPending == 0 {
			continue
		}
		st.Waiting += int(s.info.NumPending) //nolint:gosec // a count of messages
		m, err := s.stream.GetMsg(ctx, s.info.Delivered.Stream+1, jetstream.WithGetMsgSubject(c.FilterSubject))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue // gone since they were counted
		} else if err != nil {
			return nil, err
		}
		if st.Oldest.IsZero() || m.Time.Before(st.Oldest) {
			st.Oldest = m.Time
		}
	}
	out := make([]Status, 0, len(byName))
	for _, st := range byName {
		out = append(out, *st)
	}
	slices.SortFunc(out, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// delivers asks whether a running dispatcher has the trigger.
func delivers(ctx context.Context, js jetstream.JetStream, prefix, trigger string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := js.Conn().RequestWithContext(ctx, deliversSubject(prefix, trigger), nil)
	if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) {
		return false, nil
	}
	return err == nil, err
}

// listensTo says what the events of a filter are about. The filter is without
// the beginning that all subjects of its environment have.
func listensTo(filter string, schedules map[string]schedule.Spec) string {
	tok := strings.Split(filter, ".")
	path := func(tok []string) string {
		out := make([]string, len(tok))
		for i, t := range tok {
			switch s, err := subject.Unescape(t); {
			case t == ">":
				out[i] = "**"
			case err != nil:
				out[i] = t
			default:
				out[i] = s
			}
		}
		return strings.Join(out, "/")
	}
	if len(tok) > 4 && tok[0] == "db" && tok[2] == "shard" {
		tok = slices.Delete(tok, 2, 4)
	}
	switch {
	case len(tok) > 3 && tok[0] == "db" && tok[2] == "doc":
		s := "documents " + path(tok[3:])
		if tok[1] != "default" {
			s += " in the database " + tok[1]
		}
		return s
	case len(tok) > 3 && tok[0] == "bucket" && tok[2] == "obj":
		return "files " + path(tok[3:]) + " in the bucket " + tok[1]
	case len(tok) == 3 && tok[0] == "schedule" && tok[1] == "fired":
		s, ok := schedules[tok[2]]
		switch {
		case !ok:
			return "the schedule " + tok[2]
		case s.Every != "":
			return "the schedule every " + s.Every
		case s.TimeZone != "":
			return "the schedule " + s.Cron + " in " + s.TimeZone
		}
		return "the schedule " + s.Cron + " in UTC"
	case len(tok) == 3 && tok[0] == "task" && tok[1] == "q":
		return "the task queue " + tok[2]
	case len(tok) == 2 && tok[0] == "config" && tok[1] == "*":
		return "all flag sets"
	case len(tok) == 2 && tok[0] == "config":
		return "the flag set " + tok[1]
	}
	return "events on " + filter
}
