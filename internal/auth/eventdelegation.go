package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// TokenTypeEvent is the subject token type for event delegation: the
// subject token names a committed event as "{sequence}:{id}".
const TokenTypeEvent = "urn:flyerbase:params:oauth:token-type:event"

// EventTokenTTL is how long an event-delegated token lives.
const EventTokenTTL = 5 * time.Minute

// EventLookup finds a committed event by stream sequence.
type EventLookup interface {
	Event(ctx context.Context, seq uint64, id string) (*event.Event, error)
}

// ErrNoEvent means no configured stream holds that event.
var ErrNoEvent = errors.New("no such event")

// JetStreamEvents looks events up in a fixed list of streams.
type JetStreamEvents struct {
	JS      jetstream.JetStream
	Streams []string
}

// Event implements EventLookup. The id must match: a sequence alone could
// name another stream's event.
func (j JetStreamEvents) Event(ctx context.Context, seq uint64, id string) (*event.Event, error) {
	for _, name := range j.Streams {
		st, err := j.JS.Stream(ctx, name)
		if err != nil {
			continue
		}
		m, err := st.GetMsg(ctx, seq)
		if err != nil {
			continue
		}
		var e event.Event
		if json.Unmarshal(m.Data, &e) == nil && e.ID == id {
			return &e, nil
		}
	}
	return nil, ErrNoEvent
}

// EventSubjectToken is the subject token for an event.
func EventSubjectToken(seq uint64, id string) string {
	return strconv.FormatUint(seq, 10) + ":" + id
}

// DelegateForEvent issues an on-behalf-of token for an agent reacting to
// a committed event. An event-driven agent has no user token to exchange:
// the authority it may borrow is that of whoever caused the event, as the
// log recorded it, never what the event's content says.
//
//   - the event must exist in a configured stream with that id, and be of
//     a type the agent is registered to react to;
//   - obo is the person who caused it: its author, or the user an agent
//     author was acting for. System and workload events delegate nothing;
//   - roles are that person's current roles from the directory;
//   - scope is the agent's own grant; hops is the event's hops plus one;
//   - the token lives for EventTokenTTL.
func (s *Service) DelegateForEvent(ctx context.Context, subjectToken, actorToken string) (*Token, error) {
	if s.Events == nil {
		return nil, fmt.Errorf("%w: event delegation is not configured", ErrBadRequest)
	}
	seqStr, id, ok := strings.Cut(subjectToken, ":")
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if !ok || err != nil || id == "" {
		return nil, fmt.Errorf("%w: subject token must be {sequence}:{event id}", ErrBadRequest)
	}
	_, ac, err := s.Upstream.Verify(ctx, actorToken, KindWorkload)
	if err != nil {
		return nil, err
	}
	agent := s.Config.agentFor(ac.Subject)
	if agent == nil {
		return nil, fmt.Errorf("%w: %s is not a registered agent", ErrForbidden, ac.Subject)
	}
	ev, err := s.Events.Event(ctx, seq, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	if !slices.Contains(agent.Triggers, ev.Type) {
		return nil, fmt.Errorf("%w: agent %s does not react to %s", ErrForbidden, agent.Name, ev.Type)
	}
	if age := time.Since(ev.Time); age > s.maxEventAge() {
		return nil, fmt.Errorf("%w: event is %s old", ErrForbidden, age.Round(time.Second))
	}

	var uid string
	switch ev.AuthType {
	case event.AuthUser, event.AuthAnonymous:
		uid = ev.AuthID
	case event.AuthAgent:
		uid = ev.OnBehalfOf
	}
	if uid == "" {
		return nil, fmt.Errorf("%w: %s events carry no user to act for", ErrForbidden, ev.AuthType)
	}
	var roles []string
	var verified *bool
	if s.Dir != nil {
		u, err := s.Dir.Get(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("%w: user %s: %w", ErrForbidden, uid, err)
		}
		roles = u.Roles
		v := u.EmailVerified && !u.Anonymous
		verified = &v
	}
	hops := ev.Hops + 1
	if hops > s.maxHops() {
		return nil, fmt.Errorf("%w: delegation chain longer than %d", ErrForbidden, s.maxHops())
	}
	if len(agent.Scopes) == 0 {
		return nil, fmt.Errorf("%w: no scope left to delegate", ErrForbidden)
	}
	c := Claims{
		Claims: jwt.Claims{Subject: agent.Name, Expiry: jwt.NewNumericDate(time.Now().Add(EventTokenTTL))},
		Kind:   KindAgent, Roles: agent.Roles, AgentRevision: agent.Revision,
		OnBehalfOf: uid, OnBehalfRoles: roles, OnBehalfVerified: verified, Hops: hops, Scope: strings.Join(agent.Scopes, " "),
	}
	// No sign-in is behind it: what counts is that the user hadn't been signed out
	// everywhere since they lent their authority, which is now.
	c.signedInAt(s.Issuer.now())
	tok, exp, err := s.Issuer.Mint(c)
	if err != nil {
		return nil, err
	}
	return s.response(tok, exp, "", c.Scope, agent.Name), nil
}

func (s *Service) maxEventAge() time.Duration {
	if d, err := time.ParseDuration(s.Config.MaxEventAge); err == nil && d > 0 {
		return d
	}
	return 7 * 24 * time.Hour
}
