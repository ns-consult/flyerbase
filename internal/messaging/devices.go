package messaging

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Device is a registered device as the API shows it: without its push token.
type Device struct {
	ID       string   `json:"id"`
	Provider string   `json:"provider"`
	Topics   []string `json:"topics"`
}

// devices answers GET /v1/messaging/devices: the caller's own devices, or
// with ?uid= those of somebody else that the rules let the caller manage.
func (a *API) devices(w http.ResponseWriter, r *http.Request) {
	p, _, ok := a.caller(w, r)
	if !ok {
		return
	}
	if p.AuthType == event.AuthUnauthenticated {
		w.Header().Set("WWW-Authenticate", "Bearer")
		reply(w, http.StatusUnauthorized, map[string]string{"error": "sign in to list devices"})
		return
	}
	uid, err := uidParam(r, userID(p))
	list := []Device{}
	if err == nil && uid != "" {
		list, err = a.devicesOf(r.Context(), p, uid)
	}
	if err != nil {
		fail(w, "list devices", err)
		return
	}
	reply(w, http.StatusOK, map[string][]Device{"devices": list})
}

// uidParam is the query's uid, or own if the query has none.
func uidParam(r *http.Request, own string) (string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", fmt.Errorf("%w: query: %w", ErrInvalid, err)
	}
	if !q.Has("uid") {
		return own, nil
	}
	if len(q["uid"]) != 1 || q["uid"][0] == "" {
		return "", fmt.Errorf("%w: uid: give one user id", ErrInvalid)
	}
	return q["uid"][0], nil
}

// devicesOf lists the devices of uid that p may see, sorted by id.
func (a *API) devicesOf(ctx context.Context, p caller.Principal, uid string) ([]Device, error) {
	st, err := a.Env.JS.Stream(ctx, a.Env.RegistryStream())
	if err != nil {
		return nil, err
	}
	links, err := a.Env.subjects(ctx, st, a.Env.userSubject(uid, "*"))
	if err != nil {
		return nil, err
	}
	slices.Sort(links)
	list := []Device{}
	for _, link := range links {
		// The registration says whose device it is; a link can be a
		// tombstone or out of date.
		id := link[strings.LastIndexByte(link, '.')+1:]
		reg, err := a.Env.Token(ctx, id)
		if errors.Is(err, ErrNotFound) || err == nil && reg.UID != uid {
			continue
		}
		if err == nil {
			err = a.mayManage(ctx, p, reg)
		}
		if errors.Is(err, errDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		topics, err := a.Env.topicsOf(ctx, st, id)
		if err != nil {
			return nil, err
		}
		list = append(list, Device{ID: id, Provider: reg.Provider, Topics: topics})
	}
	// Whatever was taken off or changed hands meanwhile isn't theirs to show.
	still := []Device{}
	for _, d := range list {
		reg, err := a.Env.Token(ctx, d.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if err == nil && reg.UID == uid {
			still = append(still, d)
		}
	}
	return still, nil
}

// oneDevice answers GET /v1/messaging/devices/{id}.
func (a *API) oneDevice(w http.ResponseWriter, r *http.Request) {
	p, _, ok := a.caller(w, r)
	if !ok {
		return
	}
	d, err := a.showDevice(r.Context(), p, r.PathValue("id"))
	if err != nil {
		fail(w, "read device", err)
		return
	}
	reply(w, http.StatusOK, d)
}

// showDevice reads a device that p may manage. If it changes hands while its
// topics are read, whoever asks has to be allowed to see it as it is now.
func (a *API) showDevice(ctx context.Context, p caller.Principal, id string) (*Device, error) {
	for {
		reg, err := a.device(ctx, p, id)
		if err != nil {
			return nil, err
		}
		st, err := a.Env.JS.Stream(ctx, a.Env.RegistryStream())
		if err != nil {
			return nil, err
		}
		topics, err := a.Env.topicsOf(ctx, st, id)
		if err != nil {
			return nil, err
		}
		now, err := a.Env.Token(ctx, id)
		if err != nil {
			return nil, err
		}
		if now.UID == reg.UID {
			return &Device{ID: id, Provider: reg.Provider, Topics: topics}, nil
		}
	}
}

// topicsOf lists the topics a device is in now, sorted.
func (e Env) topicsOf(ctx context.Context, st jetstream.Stream, id string) ([]string, error) {
	subjs, err := e.subjects(ctx, st, e.topicSubject("*", id))
	if err != nil {
		return nil, err
	}
	topics := []string{}
	for _, subj := range subjs {
		m, err := lastOf[Membership](ctx, st, subj)
		if errors.Is(err, ErrNotFound) {
			continue // erased meanwhile
		}
		if err != nil {
			return nil, err
		}
		if !m.Removed {
			topics = append(topics, m.Topic)
		}
	}
	slices.Sort(topics)
	return topics, nil
}
