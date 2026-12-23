package messaging

import (
	"context"
	"errors"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
)

// EraseUser secure-deletes a user's device tokens from the registry, for
// erasure (ADR-0014): the token registration and topic memberships of each
// token the user holds, and every user link, tombstones included, since
// they name the uid. The registry keeps one message per subject, so an
// erased token reads as never registered. It returns how many messages it
// removed; a project without messaging removes none.
//
// Sends and receipts on the messages stream age out after 7 days, inside
// the erasure window, and are not touched.
func (e Env) EraseUser(ctx context.Context, uid string) (int, error) {
	if uid == "" {
		return 0, ErrInvalid
	}
	st, err := e.JS.Stream(ctx, e.RegistryStream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	links, err := e.subjects(ctx, st, e.userSubject(uid, "*"))
	if err != nil {
		return 0, err
	}
	subjs := links
	for _, link := range links {
		id := link[strings.LastIndexByte(link, '.')+1:]
		// Only a token still registered to this user goes; a token that
		// moved to another user stays theirs.
		if r, err := e.Token(ctx, id); err == nil && r.UID == uid {
			topics, err := e.subjects(ctx, st, e.topicSubject("*", id))
			if err != nil {
				return 0, err
			}
			subjs = append(subjs, e.tokenSubject(id))
			subjs = append(subjs, topics...)
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return 0, err
		}
	}
	n := 0
	for _, s := range subjs {
		m, err := st.GetLastMsgForSubject(ctx, s)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return n, err
		}
		if err := st.SecureDeleteMsg(ctx, m.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return n, err
		}
		n++
	}
	return n, nil
}

// subjects lists the registry subjects matching filter.
func (e Env) subjects(ctx context.Context, st jetstream.Stream, filter string) ([]string, error) {
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(filter))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(info.State.Subjects))
	for s := range info.State.Subjects {
		out = append(out, s)
	}
	return out, nil
}
