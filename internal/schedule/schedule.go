// Package schedule runs schedules for one project env on JetStream message
// schedules (issue #137). Each schedule is one definition message on
// fb.{p}.{e}.schedule.def.{name}; the server publishes a copy of it to
// fb.{p}.{e}.schedule.fired.{name} every time the schedule comes due, and a
// dispatcher trigger on that subject delivers it to a function like any
// other event. The copies all carry the definition's body, so Stamp gives
// each one its own id and time before delivery.
package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Headers of JetStream message schedules (nats-server 2.14+).
const (
	headerSchedule  = "Nats-Schedule"
	headerTarget    = "Nats-Schedule-Target"
	headerTimeZone  = "Nats-Schedule-Time-Zone"
	headerScheduler = "Nats-Scheduler"     // on each fired copy: the definition's subject
	headerNext      = "Nats-Schedule-Next" // on each fired copy: next time, or "purge" for a one-shot
)

// Retention keeps fired events this long, for replay and debugging.
const Retention = 7 * 24 * time.Hour

// Spec is one schedule. Set Cron or Every.
type Spec struct {
	Name string `json:"name"`
	// Cron has six fields (seconds first) or is a shorthand such as @daily
	// or @hourly.
	Cron string `json:"cron,omitempty"`
	// Every is an interval of at least a second, such as "15m".
	Every string `json:"every,omitempty"`
	// TimeZone is an IANA zone for Cron, such as America/New_York. Default UTC.
	TimeZone string `json:"timeZone,omitempty"`
}

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)

// Validate checks a spec without the server.
func (s Spec) Validate() error {
	switch {
	case !namePattern.MatchString(s.Name):
		return fmt.Errorf("schedule name %q: use lower case letters, digits, - and _", s.Name)
	case (s.Cron == "") == (s.Every == ""):
		return fmt.Errorf("schedule %s: set exactly one of cron and every", s.Name)
	case s.Every != "":
		d, err := time.ParseDuration(s.Every)
		if err != nil || d < time.Second {
			return fmt.Errorf("schedule %s: every %q must be a duration of at least 1s", s.Name, s.Every)
		}
		if s.TimeZone != "" {
			return fmt.Errorf("schedule %s: a time zone only applies to cron", s.Name)
		}
	case !strings.HasPrefix(s.Cron, "@") && len(strings.Fields(s.Cron)) != 6:
		return fmt.Errorf("schedule %s: cron %q needs six fields, seconds first, or a shorthand such as @daily", s.Name, s.Cron)
	}
	if s.TimeZone != "" {
		if _, err := time.LoadLocation(s.TimeZone); err != nil {
			return fmt.Errorf("schedule %s: time zone %q: %w", s.Name, s.TimeZone, err)
		}
	}
	return nil
}

// pattern is the Nats-Schedule value.
func (s Spec) pattern() string {
	if s.Every != "" {
		d, _ := time.ParseDuration(s.Every)
		return "@every " + d.String()
	}
	return s.Cron
}

// OperatorHeader names who started a schedule by hand.
const OperatorHeader = "Flyerbase-Operator"

// Env is one project env's schedules.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
	// Operator starts a schedule by hand (Run). The message says so in
	// OperatorHeader: its event is the same as one of the timetable's.
	Operator string
}

func (e Env) prefix() string {
	return fmt.Sprintf("%s.%s.%s.schedule", subject.Root, e.Project, e.Env)
}

// Stream is the stream name.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "SCHEDULES") }

// FiredSubject is where a schedule's events land; a trigger filters on it.
func (e Env) FiredSubject(name string) string { return e.prefix() + ".fired." + name }

func (e Env) defSubject(name string) string { return e.prefix() + ".def." + name }

// StreamConfig is the schedules stream: definitions (one per subject, by
// rollup) and fired events, kept for Retention.
func (e Env) StreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:              e.Stream(),
		Subjects:          []string{e.prefix() + ".>"},
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		AllowMsgSchedules: true,
		AllowRollup:       true,
		Duplicates:        2 * time.Minute,
	}
}

// Ensure creates or updates the stream.
func (e Env) Ensure(ctx context.Context) error {
	_, err := e.JS.CreateOrUpdateStream(ctx, e.StreamConfig())
	return err
}

// Apply makes the env's schedules exactly specs: it publishes a definition
// for each new or changed spec and purges the definitions of the rest. An
// unchanged definition is left alone, so calling Apply again (from every
// dispatcher replica, after every config reload) neither resets an interval
// nor fires twice.
func (e Env) Apply(ctx context.Context, specs []Spec) error {
	stream, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return err
	}
	want := map[string]Spec{}
	for _, s := range specs {
		if err := s.Validate(); err != nil {
			return err
		}
		if _, dup := want[s.Name]; dup {
			return fmt.Errorf("schedule %s defined twice", s.Name)
		}
		want[s.Name] = s
	}
	var errs []error
	for _, s := range want {
		msg, err := e.definition(s)
		if err != nil {
			return err
		}
		cur, err := stream.GetLastMsgForSubject(ctx, msg.Subject)
		if err == nil && bytes.Equal(cur.Data, msg.Data) && cur.Header.Get(headerSchedule) == msg.Header.Get(headerSchedule) &&
			cur.Header.Get(headerTimeZone) == msg.Header.Get(headerTimeZone) {
			continue
		}
		if err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			errs = append(errs, fmt.Errorf("schedule %s: %w", s.Name, err))
			continue
		}
		if _, err := e.JS.PublishMsg(ctx, msg); err != nil {
			errs = append(errs, fmt.Errorf("schedule %s: %w", s.Name, err))
		}
	}
	// Purge definitions no spec names.
	info, err := stream.Info(ctx, jetstream.WithSubjectFilter(e.prefix()+".def.>"))
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for subj := range info.State.Subjects {
		name := strings.TrimPrefix(subj, e.prefix()+".def.")
		if _, ok := want[name]; ok {
			continue
		}
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(subj)); err != nil {
			errs = append(errs, fmt.Errorf("remove schedule %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// definition is the schedule message: the fired event's template as body.
func (e Env) definition(s Spec) (*nats.Msg, error) {
	ev := event.Event{
		SpecVersion: event.SpecVersion, ID: "schedule-" + s.Name, Type: event.ScheduleFired,
		Source: "//flyerbase/schedules", Subject: "schedules/" + s.Name, DataContentType: "application/json",
		AuthType: event.AuthSystem, AuthID: "scheduler", CorrelationID: "schedule-" + s.Name,
		DataSchema: schemas.DataSchema(event.ScheduleFired),
	}
	data, err := json.Marshal(map[string]string{"schedule": s.Name, "cron": s.Cron, "every": s.Every, "timeZone": s.TimeZone})
	if err != nil {
		return nil, err
	}
	ev.Data = data
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	m := nats.NewMsg(e.defSubject(s.Name))
	m.Data = body
	m.Header.Set(headerSchedule, s.pattern())
	m.Header.Set(headerTarget, e.FiredSubject(s.Name))
	if s.TimeZone != "" {
		m.Header.Set(headerTimeZone, s.TimeZone)
	}
	m.Header.Set(nats.MsgRollup, nats.MsgRollupSubject)
	return m, nil
}

// Stamp gives a fired copy of a repeating schedule its own id and time:
// "{definition id}-{stream sequence}", so retries of one firing share an id
// and different firings never do. Other messages, including the single
// copy of a one-shot (@at) schedule, are returned unchanged.
func Stamp(h nats.Header, raw []byte, seq uint64, at time.Time) []byte {
	if h.Get(headerScheduler) == "" || h.Get(headerNext) == "purge" {
		return raw
	}
	var def struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return raw
	}
	out, err := restamp(raw, def.ID+"-"+strconv.FormatUint(seq, 10), at)
	if err != nil {
		return raw
	}
	return out
}

// restamp makes an event of a definition's body: with its own id and time,
// and at the start of its own chain.
func restamp(def []byte, id string, at time.Time) ([]byte, error) {
	var ev map[string]json.RawMessage
	if err := json.Unmarshal(def, &ev); err != nil {
		return nil, err
	}
	ev["id"], _ = json.Marshal(id)
	ev["correlationid"] = ev["id"]
	ev["time"], _ = json.Marshal(at.UTC().Format(time.RFC3339Nano))
	return json.Marshal(ev)
}
