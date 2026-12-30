package auth

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// lookupLimit is the most user IDs one lookup may ask for.
const lookupLimit = 100

// lookupProfile is the public record a lookup returns. Every field is
// always present, including false and empty values. Claims stay as stored
// so large numbers are not rounded.
type lookupProfile struct {
	UID           string          `json:"uid"`
	Email         string          `json:"email"`
	EmailVerified bool            `json:"emailVerified"`
	DisplayName   string          `json:"displayName"`
	Providers     []ProviderLink  `json:"providers"`
	Roles         []string        `json:"roles"`
	Claims        json.RawMessage `json:"claims"`
	Disabled      bool            `json:"disabled"`
	Anonymous     bool            `json:"anonymous"`
	CreatedAt     string          `json:"createdAt"`
}

// lookupRequest is the one selector a lookup body may name.
type lookupRequest struct {
	uid   string
	email string
	uids  []string
	batch bool
}

// lookup finds people by id, by address or by a list of ids. Only an
// admin workload may ask. The directory is never written.
func (s *Service) lookup(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	if !isAdmin(caller) {
		s.write(w, nil, fmt.Errorf("%w: looking up accounts needs a workload with the %s role", ErrForbidden, AdminRole))
		return
	}
	req, err := parseLookup(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	users, err := s.Dir.lookup(r.Context(), req)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	if users == nil {
		users = []lookupProfile{}
	}
	reply(w, http.StatusOK, map[string]any{"users": users})
}

func parseLookup(body io.Reader) (lookupRequest, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return lookupRequest{}, errors.New("unreadable lookup")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return lookupRequest{}, errors.New("lookup body must be a JSON object")
	}
	var fields map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&fields); err != nil || fields == nil {
		return lookupRequest{}, errors.New("lookup body must be a JSON object")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return lookupRequest{}, errors.New("lookup body must be a JSON object")
	}

	var req lookupRequest
	seen := 0
	for key, val := range fields {
		switch key {
		case "uid":
			seen++
			uid, err := lookupString(val)
			if err != nil {
				return lookupRequest{}, errors.New("uid must be a nonempty string")
			}
			if uid == "" {
				return lookupRequest{}, errors.New("uid must be a nonempty string")
			}
			req.uid = uid
		case "email":
			seen++
			email, err := lookupString(val)
			if err != nil {
				return lookupRequest{}, errors.New("email must be a nonempty string")
			}
			if email == "" {
				return lookupRequest{}, errors.New("email must be a nonempty string")
			}
			req.email = email
		case "uids":
			seen++
			uids, err := lookupIDs(val)
			if err != nil {
				return lookupRequest{}, err
			}
			req.uids = uids
			req.batch = true
		default:
			return lookupRequest{}, fmt.Errorf("unknown lookup field %q", key)
		}
	}
	if seen != 1 {
		return lookupRequest{}, errors.New("lookup needs exactly one of uid, email or uids")
	}
	return req, nil
}

func lookupString(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", errors.New("not a string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

func lookupIDs(raw json.RawMessage) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("uids must be a list of user IDs")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("uids must be a list of user IDs")
	}
	if len(items) > lookupLimit {
		return nil, errors.New("uids may name at most 100 user IDs")
	}
	uids := make([]string, 0, len(items))
	for _, item := range items {
		id, err := lookupString(item)
		if err != nil {
			return nil, errors.New("uids must be a list of user IDs")
		}
		uids = append(uids, id)
	}
	return uids, nil
}

func (d *Directory) lookup(ctx context.Context, req lookupRequest) ([]lookupProfile, error) {
	switch {
	case req.batch:
		return d.lookupUIDs(ctx, req.uids)
	case req.email != "":
		return d.lookupEmail(ctx, req.email)
	default:
		p, err := d.lookupUID(ctx, req.uid)
		if err != nil || p == nil {
			return nil, err
		}
		return []lookupProfile{*p}, nil
	}
}

func (d *Directory) lookupUID(ctx context.Context, uid string) (*lookupProfile, error) {
	ev, _, err := d.last(ctx, subject.AuthUser(d.Project, d.Env, uid))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return profileOf(ev)
}

func (d *Directory) lookupUIDs(ctx context.Context, uids []string) ([]lookupProfile, error) {
	users := make([]lookupProfile, 0, len(uids))
	seen := map[string]bool{}
	for _, uid := range uids {
		if seen[uid] {
			continue
		}
		seen[uid] = true
		p, err := d.lookupUID(ctx, uid)
		if err != nil {
			return nil, err
		}
		if p != nil {
			users = append(users, *p)
		}
	}
	return users, nil
}

func (d *Directory) lookupEmail(ctx context.Context, email string) ([]lookupProfile, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return nil, fmt.Errorf("stream %s: %w", d.Stream(), err)
	}
	found := map[string]lookupProfile{}
	unread := map[string]error{}
	if err := newestOn(ctx, st, subject.AuthUsers(d.Project, d.Env), func(subj string, seq uint64, data []byte) {
		delete(found, subj)
		delete(unread, subj)
		p, err := profileFromEvent(data)
		switch {
		case err != nil:
			unread[subj] = fmt.Errorf("read event %d of stream %s: %w", seq, d.Stream(), err)
		case p != nil && strings.EqualFold(p.Email, email):
			found[subj] = *p
		}
	}); err != nil {
		return nil, fmt.Errorf("read the users: %w", err)
	}
	for _, subj := range slices.Sorted(maps.Keys(unread)) {
		return nil, unread[subj]
	}
	users := make([]lookupProfile, 0, len(found))
	for _, p := range found {
		users = append(users, p)
	}
	slices.SortFunc(users, func(a, b lookupProfile) int { return cmp.Compare(a.UID, b.UID) })
	return users, nil
}

func profileOf(ev *event.Event) (*lookupProfile, error) {
	if ev.Type == event.UserDeleted {
		return nil, nil
	}
	return profileFromData(ev.Data)
}

func profileFromEvent(data []byte) (*lookupProfile, error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	return profileOf(&ev)
}

func profileFromData(data json.RawMessage) (*lookupProfile, error) {
	var raw struct {
		UID           string          `json:"uid"`
		Email         string          `json:"email"`
		EmailVerified bool            `json:"emailVerified"`
		DisplayName   string          `json:"displayName"`
		Providers     []ProviderLink  `json:"providers"`
		Roles         []string        `json:"roles"`
		Claims        json.RawMessage `json:"claims"`
		Disabled      bool            `json:"disabled"`
		Anonymous     bool            `json:"anonymous"`
		CreatedAt     time.Time       `json:"createdAt"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw.UID == "" {
		return nil, errors.New("the user has no id")
	}
	claims := raw.Claims
	if len(bytes.TrimSpace(claims)) == 0 {
		claims = json.RawMessage("null")
	}
	return &lookupProfile{
		UID:           raw.UID,
		Email:         raw.Email,
		EmailVerified: raw.EmailVerified,
		DisplayName:   raw.DisplayName,
		Providers:     raw.Providers,
		Roles:         raw.Roles,
		Claims:        claims,
		Disabled:      raw.Disabled,
		Anonymous:     raw.Anonymous,
		CreatedAt:     raw.CreatedAt.UTC().Format(time.RFC3339Nano),
	}, nil
}
