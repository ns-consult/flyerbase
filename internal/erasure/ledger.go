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

// Scope is what a request erases: document paths, or a user's personal
// data, found through the governance config's personal map (Map).
type Scope struct {
	Paths []string `json:"paths,omitempty"`
	User  string   `json:"user,omitempty"`
}

// Planned is the data of erasure.v1.planned: the frozen list of what the
// job erases.
type Planned struct {
	Request   string   `json:"request"`
	Documents []string `json:"documents"`
	// User is the uid of a user request, for the stores erased by uid.
	User string `json:"user,omitempty"`
	// Objects and Unmapped come from the personal data map, for a user.
	Objects  []string `json:"objects,omitempty"`
	Unmapped []string `json:"unmapped,omitempty"`
}

// Completed is the data of erasure.v1.completed. It names no document or
// person, so it can stay in the ledger for good.
type Completed struct {
	Request   string `json:"request"`
	Documents int    `json:"documents"`
	Events    int    `json:"events"`
	// Archived is how many archived events were rewritten out of the log
	// archive's segments (and its Iceberg table).
	Archived int `json:"archived,omitempty"`
	// Messaging is how many device token registry messages were removed.
	Messaging int `json:"messaging,omitempty"`
	// Identity is how many identity events (the user's earlier events and
	// provider links) were secure-deleted.
	Identity int `json:"identity,omitempty"`
	// UpstreamUsers is how many users were deleted from upstream identity
	// providers (Keycloak).
	UpstreamUsers int `json:"upstreamUsers,omitempty"`
	// Objects is how many storage objects were deleted.
	Objects int `json:"objects,omitempty"`
	// AgentSessions is how many agent sessions on the user's behalf were
	// erased.
	AgentSessions int       `json:"agentSessions,omitempty"`
	Residuals     []string  `json:"residuals"`
	CompleteBy    time.Time `json:"completeBy"`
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
	return l.request(ctx, by, Scope{Paths: paths})
}

// RequestUser asks to erase uid's personal data and returns the request id.
func (l Ledger) RequestUser(ctx context.Context, by, uid string) (string, error) {
	if uid == "" || strings.Contains(uid, "/") {
		return "", fmt.Errorf("erasure: %q is not a uid", uid)
	}
	return l.request(ctx, by, Scope{User: uid})
}

// RequestSelf records uid's own request to erase their personal data
// (DELETE /v1/users/me on the Auth API) and returns the request id.
func (l Ledger) RequestSelf(ctx context.Context, uid string) (string, error) {
	if uid == "" || strings.Contains(uid, "/") {
		return "", fmt.Errorf("erasure: %q is not a uid", uid)
	}
	id := event.NewID()
	o := event.Origin{Source: "//flyerbase/erasure", AuthType: event.AuthUser, AuthID: uid, Sensitivity: event.Confidential}
	_, err := l.append(ctx, id, 0, event.ErasureRequested, o, Requested{Request: id, RequestedBy: "user:" + uid, Scope: Scope{User: uid}})
	return id, err
}

func (l Ledger) request(ctx context.Context, by string, sc Scope) (string, error) {
	id := event.NewID()
	o := event.Origin{Source: "//flyerbase/erasure", AuthType: event.AuthOperator, AuthID: by, Sensitivity: event.Confidential}
	_, err := l.append(ctx, id, 0, event.ErasureRequested, o, Requested{Request: id, RequestedBy: by, Scope: sc})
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

// requests lists the ledger's request ids with how many events each has.
func (l Ledger) requests(ctx context.Context) (map[string]uint64, error) {
	s, err := l.JS.Stream(ctx, l.Stream())
	if err != nil {
		return nil, err
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(l.Subject("*")))
	if err != nil {
		return nil, err
	}
	out := make(map[string]uint64, len(info.State.Subjects))
	for subj, n := range info.State.Subjects {
		out[subj[strings.LastIndexByte(subj, '.')+1:]] = n
	}
	return out, nil
}

// events reads request id's events, oldest first.
func (l Ledger) events(ctx context.Context, id string) ([]ledgerEvent, error) {
	s, err := l.JS.Stream(ctx, l.Stream())
	if err != nil {
		return nil, err
	}
	var out []ledgerEvent
	for from := uint64(1); ; {
		m, err := s.GetMsg(ctx, from, jetstream.WithGetMsgSubject(l.Subject(id)))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			return nil, err
		}
		out = append(out, ledgerEvent{Seq: m.Sequence, Event: ev})
		from = m.Sequence + 1
	}
}

type ledgerEvent struct {
	Seq uint64
	event.Event
}

// Sweep secure-deletes the requested and planned events of every request
// whose completeBy has passed, so the ledger keeps only the completed
// record, which names no document or person (ADR-0014, section 1). It
// returns how many events it removed.
func (l Ledger) Sweep(ctx context.Context, now time.Time) (int, error) {
	reqs, err := l.requests(ctx)
	if err != nil {
		return 0, err
	}
	s, err := l.JS.Stream(ctx, l.Stream())
	if err != nil {
		return 0, err
	}
	n := 0
	for id, count := range reqs {
		if count < 2 {
			continue // only the completed record, or not yet planned
		}
		evs, err := l.events(ctx, id)
		if err != nil {
			return n, err
		}
		last := evs[len(evs)-1]
		if last.Type != event.ErasureCompleted {
			continue
		}
		var c Completed
		if err := json.Unmarshal(last.Data, &c); err != nil {
			return n, err
		}
		if now.Before(c.CompleteBy) {
			continue
		}
		for _, e := range evs[:len(evs)-1] {
			if err := s.SecureDeleteMsg(ctx, e.Seq); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// Reapply asks again for every request first made at or after since, as
// new requests by by. Run it after restoring Postgres, a JetStream volume or
// Keycloak from a backup taken at since, so what was erased after the
// backup is erased again (ADR-0014, section 5). It returns the new ids.
// Requests whose details were already swept are older than any backup
// still kept, because backups are kept for less than the window.
func (l Ledger) Reapply(ctx context.Context, by string, since time.Time) ([]string, error) {
	reqs, err := l.requests(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id := range reqs {
		ids = append(ids, id)
	}
	slices.Sort(ids) // request ids are time ordered
	var out []string
	for _, id := range ids {
		evs, err := l.events(ctx, id)
		if err != nil {
			return out, err
		}
		if len(evs) == 0 || evs[0].Type != event.ErasureRequested || evs[0].Time.Before(since) {
			continue
		}
		var r Requested
		if err := json.Unmarshal(evs[0].Data, &r); err != nil {
			return out, err
		}
		nid, err := l.request(ctx, by+" (reapply "+id+")", r.Scope)
		if err != nil {
			return out, err
		}
		out = append(out, nid)
	}
	return out, nil
}
