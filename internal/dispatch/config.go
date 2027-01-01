package dispatch

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ns-consult/flyerbase/internal/schedule"
)

// FileTrigger is a Trigger as written in a config file, with durations as
// strings such as "30s".
type FileTrigger struct {
	Name   string   `json:"name"`
	Stream string   `json:"stream"`
	Filter string   `json:"filter"`
	Types  []string `json:"types,omitempty"`
	// Fields delivers a document's event only if one of these is different
	// after it.
	Fields []string `json:"fields,omitempty"`
	// Path is what a document's path has to fit besides the filter, such as
	// users/a* or **/comments/*.
	Path          string   `json:"path,omitempty"`
	URL           string   `json:"url"`
	MaxDeliver    int      `json:"maxDeliver,omitempty"`
	Backoff       []string `json:"backoff,omitempty"`
	Timeout       string   `json:"timeout,omitempty"`
	RetryAfterMax string   `json:"retryAfterMax,omitempty"`
	Concurrency   int      `json:"concurrency,omitempty"`
	MaxAckPending int      `json:"maxAckPending,omitempty"`
	Ordered       bool     `json:"ordered,omitempty"`
	// StartAt is where a new consumer starts; empty means new events only.
	StartAt *time.Time `json:"startAt,omitempty"`
	// Schedule makes a scheduled trigger; stream and filter are then
	// derived (WithSchedules). Its name is the trigger's.
	Schedule *schedule.Spec `json:"schedule,omitempty"`
	// Queue makes a task queue trigger; stream and filter are then derived
	// (WithQueues).
	Queue string `json:"queue,omitempty"`
	// RateLimit is deliveries per second per dispatcher replica.
	RateLimit float64 `json:"rateLimit,omitempty"`
}

// ParseConfig reads {"triggers": [...]}.
func ParseConfig(raw []byte) ([]Trigger, error) {
	var cfg struct {
		Triggers []FileTrigger `json:"triggers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	out := make([]Trigger, 0, len(cfg.Triggers))
	for _, ft := range cfg.Triggers {
		t := Trigger{Name: ft.Name, Stream: ft.Stream, Filter: ft.Filter, Types: ft.Types, Fields: ft.Fields, Path: ft.Path, URL: ft.URL,
			MaxDeliver: ft.MaxDeliver, Concurrency: ft.Concurrency, MaxAckPending: ft.MaxAckPending, Ordered: ft.Ordered,
			Schedule: ft.Schedule, Queue: ft.Queue, RateLimit: ft.RateLimit}
		if ft.StartAt != nil {
			t.StartAt = *ft.StartAt
		}
		err := t.validateFields()
		if err != nil {
			return nil, err
		}
		for _, b := range ft.Backoff {
			d, perr := time.ParseDuration(b)
			if perr != nil {
				return nil, fmt.Errorf("trigger %s: backoff %q: %w", ft.Name, b, perr)
			}
			t.Backoff = append(t.Backoff, d)
		}
		if t.Timeout, err = optDuration(ft.Timeout); err != nil {
			return nil, fmt.Errorf("trigger %s: timeout: %w", ft.Name, err)
		}
		if t.RetryAfterMax, err = optDuration(ft.RetryAfterMax); err != nil {
			return nil, fmt.Errorf("trigger %s: retryAfterMax: %w", ft.Name, err)
		}
		out = append(out, t)
	}
	return out, nil
}

func optDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}
