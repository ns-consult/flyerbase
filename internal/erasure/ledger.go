package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Window is how long erasure takes to finish everywhere, W in ADR-0014:
// copies the job cannot rewrite (backups, soft-deleted objects) expire
// within it.
const Window = 30 * 24 * time.Hour

// Requested is the data of erasure.v1.requested.
type Requested struct {
	Request     string `json:"request"`
	RequestedBy string `json:"requestedBy"`
	Scope       Scope  `json:"scope"`
}

// Scope is what a request erases: document paths, for now (a uid comes
// with the personal data map, #292).
type Scope struct {
	Paths []string `json:"paths,omitempty"`
}

// Planned is the data of erasure.v1.planned: the frozen list of what the
// job erases.
type Planned struct {
	Request   string   `json:"request"`
	Documents []string `json:"documents"`
}

// Completed is the data of erasure.v1.completed. It names no document or
// person, so it can stay in the ledger for good.
type Completed struct {
	Request    string    `json:"request"`
	Documents  int       `json:"documents"`
	Events     int       `json:"events"`
	Residuals  []string  `json:"residuals"`
	CompleteBy time.Time `json:"completeBy"`
}

// Ledger is a project environment's erasure ledger: the stream
// FB_{P}_{E}_ERASURE, one subject per request. It has no MaxAge and is never
// compacted.
type Ledger struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
}

// Stream is the ledger's stream name.
func (l Ledger) Stream() string { return subject.EnvStream(l.Project, l.Env, "ERASURE") }

// Subject is where request id's events go.
func (l Ledger) Subject(id string) string {
	return fmt.Sprintf("%s.%s.%s.erasure.%s", subject.Root, l.Project, l.Env, id)
}

// Ensure creates or updates the ledger stream.
func (l Ledger) Ensure(ctx context.Context) error {
	_, err := l.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:     l.Stream(),
		Subjects: []string{l.Subject("*")},
		Storage:  jetstream.FileStorage,
		Replicas: max(l.Replicas, 1),
	})
	return err
}

// RequestPaths records a request to erase documents and returns its id.
// by names the operator who asked.
func (l Ledger) RequestPaths(ctx context.Context, by string, paths []string) (string, error) {
	if len(paths) == 0 {
		return "", errors.New("erasure: no paths")
	}
	for _, p := range paths {
		if p = strings.Trim(p, "/"); p == "" || len(strings.Split(p, "/"))%2 != 0 {
			return "", fmt.Errorf("erasure: %q is not a document path", p)
		}
	}
	id := event.NewID()
	o := event.Origin{Source: "//flyerbase/erasure", AuthType: event.AuthOperator, AuthID: by, Sensitivity: event.Confidential}
	_, err := l.append(ctx, id, 0, event.ErasureRequested, o, Requested{Request: id, RequestedBy: by, Scope: Scope{Paths: paths}})
	return id, err
}

// append publishes an event on request id's subject, only if the subject's
// last sequence is last (0: the request is new), so two workers never both
// move a request on.
func (l Ledger) append(ctx context.Context, id string, last uint64, typ string, o event.Origin, data any) (uint64, error) {
	ev, err := event.New(typ, "erasure/"+id, o, data)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	m := nats.NewMsg(l.Subject(id))
	m.Data = body
	m.Header.Set(nats.MsgIdHdr, ev.ID)
	m.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(last, 10))
	ack, err := l.JS.PublishMsg(ctx, m)
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

// State is where a request is: the type and data of its last event.
type State struct {
	Request string
	Type    string
	Seq     uint64
	Data    json.RawMessage
}

// State reads request id's last event.
func (l Ledger) State(ctx context.Context, id string) (State, error) {
	s, err := l.JS.Stream(ctx, l.Stream())
	if err != nil {
		return State{}, err
	}
	m, err := s.GetLastMsgForSubject(ctx, l.Subject(id))
	if err != nil {
		return State{}, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return State{}, err
	}
	return State{Request: id, Type: ev.Type, Seq: m.Sequence, Data: ev.Data}, nil
}

// plan resolves a request's scope into the documents to erase: the paths,
// cleaned and without repeats, in order.
func plan(r Requested) Planned {
	docs := make([]string, 0, len(r.Scope.Paths))
	for _, p := range r.Scope.Paths {
		docs = append(docs, strings.Trim(p, "/"))
	}
	slices.Sort(docs)
	return Planned{Request: r.Request, Documents: slices.Compact(docs)}
}

// Create creates the ledger stream if it is missing and leaves an existing
// one as it is, so a tool does not change the replicas the services chose.
func (l Ledger) Create(ctx context.Context) error {
	_, err := l.JS.CreateStream(ctx, jetstream.StreamConfig{
		Name:     l.Stream(),
		Subjects: []string{l.Subject("*")},
		Storage:  jetstream.FileStorage,
		Replicas: max(l.Replicas, 1),
	})
	if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return nil
	}
	return err
}
