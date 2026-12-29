package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Task is work for the function behind a task queue. Only Data is required.
type Task struct {
	// ID makes it safe to enqueue the task again: the queue doesn't take a
	// second task with the same ID while the first is waiting, planned or in
	// progress, and for 10 minutes after it finished, failed for good or was
	// deleted. The API makes one up for a task that has none.
	ID string
	// Data is what the function gets, as encoding/json writes it.
	Data any
	// At is when the task is due, at most 30 days ahead. One that has passed
	// is due at once.
	At time.Time
	// Delay is how long the task waits, at most 30 days. A task has At or
	// Delay, not both, and with neither it is due at once.
	Delay time.Duration
}

// Enqueued is the API's answer to a task.
type Enqueued struct {
	ID string `json:"id"`
	// At is when the task is due, and the zero time if it doesn't wait. For a
	// duplicate it is when the task that is Pending was planned for.
	At time.Time `json:"at"`
	// Duplicate is whether the queue had a task with this id already, so that
	// this one wasn't added.
	Duplicate bool `json:"duplicate"`
	// Pending is, for a duplicate, whether that task is still waiting, planned
	// or in progress. If not, it finished in the last 10 minutes.
	Pending bool `json:"pending"`
}

// maxTaskDelay is how far ahead the API plans a task.
const maxTaskDelay = 30 * 24 * time.Hour

type wireTask struct {
	Data                 json.RawMessage `json:"data"`
	ID                   string          `json:"id,omitempty"`
	ScheduleTime         time.Time       `json:"scheduleTime,omitzero"`
	ScheduleDelaySeconds float64         `json:"scheduleDelaySeconds,omitempty"`
}

// body returns the request's body, or why the task makes no sense.
func (t Task) body(now time.Time) (json.RawMessage, error) {
	switch {
	case t.Data == nil:
		return nil, errors.New("flyerbase: a task needs Data")
	case !utf8.ValidString(t.ID):
		return nil, fmt.Errorf("flyerbase: a task's ID has to be valid UTF-8, and %q isn't", t.ID)
	case !t.At.IsZero() && t.Delay != 0:
		return nil, errors.New("flyerbase: a task has At or Delay, not both")
	case t.Delay < 0:
		return nil, errors.New("flyerbase: a task's Delay can't be negative")
	// Round takes the monotonic clock off, since At is sent without it.
	case t.Delay > maxTaskDelay, t.At.Sub(now.Round(0)) > maxTaskDelay:
		return nil, errors.New("flyerbase: a task can wait at most 30 days")
	}
	data, err := json.Marshal(t.Data)
	if err != nil {
		return nil, fmt.Errorf("flyerbase: a task's Data doesn't become JSON: %w", err)
	}
	// In UTC, because RFC 3339 has no room for the seconds of an old zone.
	b, err := json.Marshal(wireTask{Data: data, ID: t.ID, ScheduleTime: t.At.UTC(), ScheduleDelaySeconds: t.Delay.Seconds()})
	if err != nil {
		return nil, fmt.Errorf("flyerbase: a task doesn't become JSON: %w", err)
	}
	return b, nil
}

// Enqueue puts a task into a task queue (docs/functions.md), whose function
// gets it once it is due. A task that makes no sense is refused before
// anything is sent. The task is sent once, whatever becomes of the answer: if
// that gets lost, the program can enqueue the task again safely if it has an
// ID.
func (c *Client) Enqueue(ctx context.Context, queue string, t Task) (*Enqueued, error) {
	if queue == "" {
		return nil, errors.New("flyerbase: a task needs the name of its queue")
	}
	// These could lead to another path on the way, even escaped.
	if queue == "." || queue == ".." || strings.ContainsAny(queue, `/\`) {
		return nil, fmt.Errorf("flyerbase: %q can't be the name of a task queue", queue)
	}
	body, err := t.body(time.Now())
	if err != nil {
		return nil, err
	}
	var out Enqueued
	if err := c.once().do(ctx, http.MethodPost, "/v1/queues/"+url.PathEscape(queue)+"/tasks", body, nil, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		return nil, errors.New("flyerbase: the Data API's answer has no id for the task")
	}
	return &out, nil
}
