// Package conformance checks that an event function speaks the protocol
// the dispatcher expects (docs/functions.md): it sends binary-mode
// CloudEvents the way the dispatcher does and checks each answer. It runs
// against a function's URL, so it works for any language.
package conformance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
)

// DryRunType is the type of a function's answer to a dry run.
const DryRunType = dispatch.DryRunResultType

// Result is the outcome of one check.
type Result struct {
	Name string
	OK   bool
	// Detail says what was seen when the check failed.
	Detail string
}

// Check is one conformance check.
type Check struct {
	Name string
	// Doc says what the function must do, for reports.
	Doc string
	Run func(ctx context.Context, k *Kit) error
}

// Kit sends checks' requests to one function.
type Kit struct {
	URL    string
	Client *http.Client
	// Event is the trigger the checks send; Trigger builds the default.
	Event *event.Event
	// Ledger is where the function posts to. With it, Run runs OutsideChecks too.
	Ledger *Ledger

	raw []byte // Event as ReadEvent found it
}

// Trigger is the event the checks send by default: a document created by a
// signed-in user, as the Data API commits it.
func Trigger() (*event.Event, error) {
	return event.New(event.DocumentCreated, "documents/conformance/c1", event.Origin{
		Source: "//flyerbase/projects/conformance/envs/test/databases/default", AuthType: event.AuthUser,
		AuthID: "conformance", Sensitivity: event.Internal,
	}, event.DocumentData{New: map[string]any{"title": "Conformance", "n": 1}})
}

// Checks are the checks Run runs, in order.
var Checks = []Check{
	{"accepts", "a valid event is acknowledged with a 2xx", func(ctx context.Context, k *Kit) error {
		res, err := k.send(ctx, k.Event, nil)
		if err != nil {
			return err
		}
		return want2xx(res)
	}},
	{"redelivery", "the same event delivered again (at least once) is acknowledged again", func(ctx context.Context, k *Kit) error {
		for range 2 {
			res, err := k.send(ctx, k.Event, nil)
			if err != nil {
				return err
			}
			if err := want2xx(res); err != nil {
				return err
			}
		}
		return nil
	}},
	{"dry-run", "a dry run is answered 200 with a " + DryRunType + " event: the trigger's id, source and subject, and the writes it would make",
		func(ctx context.Context, k *Kit) error {
			res, err := k.send(ctx, k.Event, map[string]string{dispatch.DryRunHeader: "true"})
			if err != nil {
				return err
			}
			if res.status != http.StatusOK {
				return fmt.Errorf("status %d, want 200", res.status)
			}
			for h, want := range map[string]string{"ce-specversion": "1.0", "ce-type": DryRunType, "ce-id": k.Event.ID,
				"ce-source": k.Event.Source, "ce-subject": k.Event.Subject} {
				if got := res.header.Get(h); got != want {
					return fmt.Errorf("%s %q, want %q", h, got, want)
				}
			}
			if ct := res.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				return fmt.Errorf("Content-Type %q, want application/json", ct)
			}
			return schemas.ValidateAnswer(DryRunType, res.body)
		}},
	{"not-a-cloudevent", "a request that is not a CloudEvent gets a 4xx, so it is dead-lettered rather than retried",
		func(ctx context.Context, k *Kit) error {
			res, err := k.post(ctx, map[string]string{"Content-Type": "application/json"}, []byte(`{"hello":"world"}`))
			if err != nil {
				return err
			}
			if res.status < 400 || res.status > 499 {
				return fmt.Errorf("status %d, want 4xx", res.status)
			}
			return nil
		}},
	{"bad-data", "an event whose JSON data does not parse never gets a 5xx (it would be retried forever)",
		func(ctx context.Context, k *Kit) error {
			e := *k.Event
			e.ID = k.Event.ID + "-bad"
			res, err := k.send(ctx, &e, nil, []byte(`{"new":`))
			if err != nil {
				return err
			}
			if res.status >= 500 {
				return fmt.Errorf("status %d, want 2xx or 4xx", res.status)
			}
			return nil
		}},
}

// Run runs every check, with a Ledger also those of OutsideChecks, against the function and returns their results.
func (k *Kit) Run(ctx context.Context) ([]Result, error) {
	if k.Client == nil {
		k.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if k.Event == nil {
		e, err := Trigger()
		if err != nil {
			return nil, err
		}
		k.Event = e
	}
	checks := Checks
	if k.Ledger != nil {
		checks = slices.Concat(Checks, OutsideChecks)
	}
	out := make([]Result, 0, len(checks))
	for _, c := range checks {
		r := Result{Name: c.Name, OK: true}
		if err := c.Run(ctx, k); err != nil {
			r.OK, r.Detail = false, err.Error()
		}
		out = append(out, r)
	}
	return out, nil
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func want2xx(r response) error {
	if r.status < 200 || r.status > 299 {
		return fmt.Errorf("status %d, want 2xx (body %q)", r.status, trim(r.body))
	}
	return nil
}

func trim(b []byte) string {
	if len(b) > 200 {
		return string(b[:200]) + "..."
	}
	return string(b)
}

// send posts e in binary mode with the dispatcher's own request builder.
// body, when set, replaces the data.
func (k *Kit) send(ctx context.Context, e *event.Event, extra map[string]string, body ...[]byte) (response, error) {
	req, err := k.request(ctx, e)
	if err != nil {
		return response{}, err
	}
	for h, v := range extra {
		req.Header.Set(h, v)
	}
	if len(body) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(body[0]))
		req.ContentLength = int64(len(body[0]))
	}
	return k.do(req)
}

func (k *Kit) post(ctx context.Context, headers map[string]string, body []byte) (response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.URL, bytes.NewReader(body))
	if err != nil {
		return response{}, err
	}
	for h, v := range headers {
		req.Header.Set(h, v)
	}
	return k.do(req)
}

func (k *Kit) do(req *http.Request) (response, error) {
	res, err := k.Client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return response{}, err
	}
	return response{status: res.StatusCode, header: res.Header, body: b}, nil
}
