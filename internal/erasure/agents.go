package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// EraseAgentSessions secure-deletes every agent session that ran on behalf
// of uid (ADR-0014, section 2): each session subject on the agents stream
// with an event whose onbehalfof is uid loses all its events. Usage
// events, which hold token counts, stay. It returns how many sessions it
// erased; a project without agents erases none.
//
// The scan reads every session event, so it costs one pass over the
// agents stream. A session still running for uid can append after the
// scan; `flyerbase erase reapply` erases it again.
func (e *Eraser) EraseAgentSessions(ctx context.Context, uid string) (int, error) {
	if uid == "" {
		return 0, errors.New("erasure: empty uid")
	}
	name := subject.EnvStream(e.Scope.Project, e.Scope.Env, "AGENTS")
	s, err := e.JS.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	// fb.{p}.{e}.agent.{agent}.session.{id}; AgentSession escapes "*".
	filter := fmt.Sprintf("%s.%s.%s.agent.*.session.*", subject.Root, e.Scope.Project, e.Scope.Env)
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(filter))
	if err != nil {
		return 0, err
	}
	if len(info.State.Subjects) == 0 {
		return 0, nil
	}
	sessions, err := e.sessionsFor(ctx, name, filter, uid)
	if err != nil {
		return 0, err
	}
	for _, subj := range sessions {
		for from := uint64(1); ; {
			m, err := s.GetMsg(ctx, from, jetstream.WithGetMsgSubject(subj))
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				break
			}
			if err != nil {
				return 0, err
			}
			if err := s.SecureDeleteMsg(ctx, m.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
				return 0, err
			}
			from = m.Sequence + 1
		}
	}
	return len(sessions), nil
}

// sessionsFor lists the session subjects with an event on behalf of uid.
func (e *Eraser) sessionsFor(ctx context.Context, stream, filter, uid string) ([]string, error) {
	c, err := e.JS.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter}, DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		return nil, err
	}
	var out []string
	for {
		m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			return nil, err
		}
		var ev struct {
			OnBehalfOf string `json:"onbehalfof"`
		}
		if json.Unmarshal(m.Data(), &ev) == nil && ev.OnBehalfOf == uid && !slices.Contains(out, m.Subject()) {
			out = append(out, m.Subject())
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		if md.NumPending == 0 {
			return out, nil
		}
	}
}
