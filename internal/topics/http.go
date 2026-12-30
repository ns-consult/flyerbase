package topics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// PublishAction is the Cedar action a publish asks for, on resource
// EventTopic::"{topic}". (Topic is a topic for push messages.) A ruleset that
// does not declare it denies every publish, so topics are closed until a rule
// opens them.
const PublishAction = "publish"

// maxBody is the largest request body.
const maxBody = 1 << 20

// API is the publish endpoint:
//
//	POST /v1/topics/{topic}/messages
//	{"json": ..., "attributes": {"kind": "signup"}}
//
// It answers 201 {"id": "..."} once the message is stored, whether or not
// anybody subscribes to the topic.
type API struct {
	Env   Env
	Rules caller.Authorizer
	// Source is the CloudEvents source of the events this API writes.
	Source string
	// Verifier and TrustPayloadHeader configure caller.Authenticator.
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
	// Live gives users' current roles; see dataapi.API.Live.
	Live caller.LiveDirectory
}

// Register adds the endpoint to mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/topics/{topic}/messages", a.serve)
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	topic := r.PathValue("topic")
	p, err := caller.Authenticator{Verifier: a.Verifier, TrustPayloadHeader: a.TrustPayloadHeader, Live: a.Live}.Principal(r)
	if errors.Is(err, caller.ErrUnauthenticated) {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		fail(w, http.StatusUnauthorized, "invalid token")
		return
	} else if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	m, err := read(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		fail(w, http.StatusRequestEntityTooLarge, "the message is too large")
		return
	}
	if err == nil {
		err = ValidName(topic)
	}
	if err == nil {
		err = m.validate()
	}
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	err = a.authorize(r.Context(), p, topic)
	var id string
	if err == nil {
		id, err = a.Env.Publish(r.Context(), topic, m, event.Origin{
			Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: r.Header.Get("Traceparent"),
			OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal,
		})
	}
	switch {
	case err == nil:
		reply(w, http.StatusCreated, map[string]string{"id": id})
	case errors.Is(err, errDenied):
		fail(w, http.StatusForbidden, "permission denied")
	case errors.Is(err, rules.ErrUnavailable):
		fail(w, http.StatusServiceUnavailable, "the rules can't decide right now; try again")
	case errors.Is(err, nats.ErrMaxPayload):
		fail(w, http.StatusRequestEntityTooLarge, "the message is too large")
	default:
		slog.ErrorContext(r.Context(), "publish", "topic", topic, "err", err)
		fail(w, http.StatusInternalServerError, "internal error")
	}
}

// read refuses a field it doesn't know, such as Pub/Sub's orderingKey, which
// a publisher would otherwise believe to be kept.
func read(r io.Reader) (Message, error) {
	var m Message
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("body: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("body: something follows the message")
	}
	return m, nil
}

var errDenied = errors.New("permission denied")

func (a *API) authorize(ctx context.Context, p caller.Principal, topic string) error {
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{
		Action:   PublishAction,
		Resource: rules.Ref{Type: "EventTopic", ID: topic, Properties: map[string]any{}},
	})
	if rules.IsBadInput(err) {
		// A ruleset without EventTopic or publish has every topic closed.
		return errDenied
	}
	if err != nil {
		return err
	}
	if !d.Allow {
		return errDenied
	}
	return nil
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"error": msg})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
