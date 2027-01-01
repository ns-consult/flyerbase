package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Person is what a list of an environment's people has of somebody.
type Person struct {
	UID   string `json:"uid"`
	Email string `json:"email"`
	// Roles are sorted, each once.
	Roles    []string `json:"roles"`
	Disabled bool     `json:"disabled"`
}

const (
	// listPause is how long People waits for the next event before it asks
	// whether there is one.
	listPause = 2 * time.Second
	// listPauses is how many such pauses in a row it bears.
	listPauses = 15
)

// soon has a read ask again at once when its request got lost. In a cluster the first one can
// reach a server that hasn't heard of the new consumer yet, and then nothing comes. That is
// noticed after two missed heartbeats, which by default are 15 seconds apart.
var soon = []jetstream.PullMessagesOpt{jetstream.PullExpiry(5 * time.Second), jetstream.PullHeartbeat(500 * time.Millisecond)}

// People returns those whom want wants, in the order of their ids, byte by
// byte. There is no table of users, so it reads everybody's newest event, and
// fails if it can't read one. Somebody who changes meanwhile is returned as
// they were before or after that, and once at most.
func (d *Directory) People(ctx context.Context, want func(Person) bool) ([]Person, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return nil, fmt.Errorf("stream %s: %w", d.Stream(), err)
	}
	people := map[string]Person{} // by subject, as is what can't be read
	unread := map[string]error{}
	if err := newestOn(ctx, st, subject.AuthUsers(d.Project, d.Env), func(subj string, seq uint64, data []byte) {
		// A later event takes the place of an earlier one.
		delete(people, subj)
		delete(unread, subj)
		p, err := person(data)
		switch {
		case err != nil:
			unread[subj] = fmt.Errorf("read event %d of stream %s: %w", seq, d.Stream(), err)
		case p != nil && want(*p):
			people[subj] = *p
		}
	}); err != nil {
		return nil, fmt.Errorf("read the users: %w", err)
	}
	for _, subj := range slices.Sorted(maps.Keys(unread)) {
		return nil, unread[subj]
	}
	list := make([]Person, 0, len(people))
	for _, p := range people {
		list = append(list, p)
	}
	slices.SortFunc(list, func(a, b Person) int { return cmp.Compare(a.UID, b.UID) })
	return list, nil
}

// person reads an identity event. It returns nil for somebody who was deleted.
func person(data []byte) (*Person, error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	if ev.Type == event.UserDeleted {
		return nil, nil
	}
	var p Person
	if err := json.Unmarshal(ev.Data, &p); err != nil {
		return nil, err
	}
	if p.UID == "" {
		return nil, errors.New("the user has no id")
	}
	p.Roles = distinct(p.Roles)
	return &p, nil
}

// newestOn calls each for the newest message on every subject that filter
// matches, in the stream's order. A subject that is written to meanwhile can
// come again, and its later message is the newer one.
func newestOn(ctx context.Context, st jetstream.Stream, filter string, each func(subj string, seq uint64, data []byte)) error {
	if _, err := st.GetLastMsgForSubject(ctx, filter); errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter},
		DeliverPolicy:  jetstream.DeliverLastPerSubjectPolicy,
	})
	if err != nil {
		return err
	}
	msgs, err := cons.Messages(soon...)
	if err != nil {
		return err
	}
	defer msgs.Stop()
	// The end is the stream's last message once the first has come: all that
	// the consumer has set out to deliver lies before it. The consumer's own
	// count of what is left won't do. The server takes one off for each older
	// message that is erased meanwhile, though it never counted those.
	var seen, end uint64
	for pauses := 0; end == 0 || seen < end; {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := msgs.Next(jetstream.NextMaxWait(listPause))
		if errors.Is(err, nats.ErrTimeout) {
			// The last messages may have been erased since.
			_, gone := st.GetMsg(ctx, seen+1, jetstream.WithGetMsgSubject(filter))
			if errors.Is(gone, jetstream.ErrMsgNotFound) {
				return nil
			}
			if pauses++; gone == nil && pauses < listPauses {
				continue
			}
			return cmp.Or(gone, err)
		}
		if err != nil {
			return err
		}
		md, err := m.Metadata()
		if err != nil {
			return err
		}
		pauses, seen = 0, md.Sequence.Stream
		each(m.Subject(), seen, m.Data())
		if end == 0 {
			last, err := st.GetLastMsgForSubject(ctx, filter)
			if errors.Is(err, jetstream.ErrMsgNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			end = last.Sequence
		}
	}
	return nil
}
