package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// Cedar actions the Messaging API asks for. A ruleset that does not declare
// one denies it, so messaging is closed until rules open it.
const (
	// RegisterAction: register a device, on Device::"{id}".
	RegisterAction = "registerDevice"
	// ManageAction: read, unregister, subscribe or unsubscribe a device the
	// caller does not own, on Device::"{id}" with optional property owner (a User).
	ManageAction = "manageDevice"
	// SubscribeAction: join a topic, on Topic::"{topic}".
	SubscribeAction = "subscribe"
	// SendAction: send, on Topic::"{topic}", Recipient::"{uid}" (property
	// user, a User) or Device::"{id}".
	SendAction = "send"
	// ReceiptsAction: read a message's receipts, on Message::"{id}".
	ReceiptsAction = "readReceipts"
)

// API is the Messaging HTTP API:
//
//	POST   /v1/messaging/devices                          {"provider", "token"} -> Registration (without the token)
//	GET    /v1/messaging/devices[?uid=]                   -> {"devices": [Device]}
//	GET    /v1/messaging/devices/{id}                     -> Device
//	DELETE /v1/messaging/devices/{id}
//	PUT    /v1/messaging/topics/{topic}/devices/{id}
//	DELETE /v1/messaging/topics/{topic}/devices/{id}
//	POST   /v1/messaging/messages                         Message -> {"id"}
//	GET    /v1/messaging/messages/{id}/receipts           -> {"receipts", "finished", "devices"}
//
// A device registered by a signed-in user belongs to that user. Its owner
// may read and unregister it and move it between topics; anyone else needs
// manageDevice. A device registered without a user (a guest) is managed by
// whoever holds its id, which only the registering client was told.
type API struct {
	Env   Env
	Rules caller.Authorizer
	// Source is the CloudEvents source of the events this API writes.
	Source             string
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
	// Live gives users' current roles and disabled flag (internal/liveauth).
	Live caller.LiveDirectory
	// AppCheck and RequireAppCheck check Firebase App Check tokens (see
	// caller.Authenticator).
	AppCheck        caller.AppCheckVerifier
	RequireAppCheck bool
}

// Register adds the endpoints to mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/messaging/devices", a.register)
	mux.HandleFunc("GET /v1/messaging/devices", a.devices)
	mux.HandleFunc("GET /v1/messaging/devices/{id}", a.oneDevice)
	mux.HandleFunc("DELETE /v1/messaging/devices/{id}", a.unregister)
	mux.HandleFunc("PUT /v1/messaging/topics/{topic}/devices/{id}", a.subscribe)
	mux.HandleFunc("DELETE /v1/messaging/topics/{topic}/devices/{id}", a.unsubscribe)
	mux.HandleFunc("POST /v1/messaging/messages", a.send)
	mux.HandleFunc("GET /v1/messaging/messages/{id}/receipts", a.receipts)
}

var errDenied = errors.New("permission denied")

// caller authenticates the request, answering it on failure.
func (a *API) caller(w http.ResponseWriter, r *http.Request) (caller.Principal, event.Origin, bool) {
	p, err := caller.Authenticator{Verifier: a.Verifier, TrustPayloadHeader: a.TrustPayloadHeader, Live: a.Live,
		AppCheck: a.AppCheck, RequireAppCheck: a.RequireAppCheck}.Principal(r)
	if err != nil {
		if errors.Is(err, caller.ErrUnauthenticated) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		} else {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return p, event.Origin{}, false
	}
	return p, event.Origin{Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: r.Header.Get("Traceparent"),
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal}, true
}

func (a *API) allow(ctx context.Context, p caller.Principal, action string, res rules.Ref) error {
	if res.Properties == nil {
		res.Properties = map[string]any{}
	}
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{Action: action, Resource: res})
	if rules.IsBadInput(err) {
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

// fail answers an error from the registry, the rules or a check.
func fail(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, errDenied):
		reply(w, http.StatusForbidden, map[string]string{"error": "permission denied"})
	case errors.Is(err, ErrInvalid):
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not found"})
	case errors.Is(err, rules.ErrUnavailable):
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "the rules can't decide right now; try again"})
	default:
		slog.Error("messaging: "+what, "err", err)
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
}

// userID is the uid a device registered by p belongs to. Anonymous
// sign-ins are users too, as they are to the rules.
func userID(p caller.Principal) string {
	if p.AuthType == event.AuthUser || p.AuthType == event.AuthAnonymous {
		return p.ID
	}
	return ""
}

func (a *API) register(w http.ResponseWriter, r *http.Request) {
	p, o, ok := a.caller(w, r)
	if !ok {
		return
	}
	var req struct {
		Provider string `json:"provider"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*MaxToken)).Decode(&req); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "body: " + err.Error()})
		return
	}
	id := TokenID(req.Provider, req.Token)
	if req.Provider == WebPush {
		if sub, _, _, err := ParseSubscription(req.Token); err == nil {
			raw, _ := json.Marshal(sub)
			id = TokenID(req.Provider, string(raw))
		}
	}
	uid := userID(p)
	if err := a.allow(r.Context(), p, RegisterAction, deviceRef(&Registration{ID: id, UID: uid})); err != nil {
		fail(w, "register", err)
		return
	}
	// Taking over a device registered to someone else needs manageDevice.
	if prev, err := a.Env.Token(r.Context(), id); err == nil && prev.UID != "" && prev.UID != uid {
		if err := a.allow(r.Context(), p, ManageAction, deviceRef(prev)); err != nil {
			fail(w, "register", err)
			return
		}
	}
	reg, err := a.Env.Register(r.Context(), req.Provider, req.Token, uid, o)
	if err != nil {
		fail(w, "register", err)
		return
	}
	reply(w, http.StatusCreated, map[string]string{"id": reg.ID, "provider": reg.Provider, "uid": reg.UID})
}

// deviceRef is a device as a rules resource; owner, a User, is set only
// for a device that belongs to one.
func deviceRef(reg *Registration) rules.Ref {
	props := map[string]any{}
	if reg.UID != "" {
		props["owner"] = reg.UID
	}
	return rules.Ref{Type: "Device", ID: reg.ID, Properties: props}
}

// device loads a device the caller may manage: its own, a guest device by
// id, or any with manageDevice.
func (a *API) device(ctx context.Context, p caller.Principal, id string) (*Registration, error) {
	reg, err := a.Env.Token(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := a.mayManage(ctx, p, reg); err != nil {
		return nil, err
	}
	return reg, nil
}

func (a *API) mayManage(ctx context.Context, p caller.Principal, reg *Registration) error {
	if reg.UID == "" || reg.UID == userID(p) {
		return nil
	}
	return a.allow(ctx, p, ManageAction, deviceRef(reg))
}

func (a *API) unregister(w http.ResponseWriter, r *http.Request) {
	p, o, ok := a.caller(w, r)
	if !ok {
		return
	}
	reg, err := a.device(r.Context(), p, r.PathValue("id"))
	if err == nil {
		err = a.Env.Unregister(r.Context(), reg.ID, o)
	}
	if err != nil {
		fail(w, "unregister", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) subscribe(w http.ResponseWriter, r *http.Request) {
	p, o, ok := a.caller(w, r)
	if !ok {
		return
	}
	topic := r.PathValue("topic")
	err := ValidTopic(topic)
	var reg *Registration
	if err == nil {
		reg, err = a.device(r.Context(), p, r.PathValue("id"))
	}
	if err == nil {
		err = a.allow(r.Context(), p, SubscribeAction, rules.Ref{Type: "Topic", ID: topic})
	}
	if err == nil {
		err = a.Env.Subscribe(r.Context(), topic, reg.ID, o)
	}
	if err != nil {
		fail(w, "subscribe", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) unsubscribe(w http.ResponseWriter, r *http.Request) {
	p, o, ok := a.caller(w, r)
	if !ok {
		return
	}
	topic := r.PathValue("topic")
	err := ValidTopic(topic)
	var reg *Registration
	if err == nil {
		reg, err = a.device(r.Context(), p, r.PathValue("id"))
	}
	if err == nil {
		err = a.Env.Unsubscribe(r.Context(), topic, reg.ID, o)
	}
	if err != nil {
		fail(w, "unsubscribe", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) send(w http.ResponseWriter, r *http.Request) {
	p, o, ok := a.caller(w, r)
	if !ok {
		return
	}
	var m Message
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "body: " + err.Error()})
		return
	}
	if err := m.Check(); err != nil {
		fail(w, "send", err)
		return
	}
	var res rules.Ref
	switch {
	case m.Topic != "":
		res = rules.Ref{Type: "Topic", ID: m.Topic}
	case m.UID != "":
		res = rules.Ref{Type: "Recipient", ID: m.UID, Properties: map[string]any{"user": m.UID}}
	default:
		reg, err := a.Env.Token(r.Context(), m.TokenID)
		if err != nil {
			fail(w, "send", err)
			return
		}
		res = deviceRef(reg)
	}
	if err := a.allow(r.Context(), p, SendAction, res); err != nil {
		fail(w, "send", err)
		return
	}
	id, err := a.Env.Send(r.Context(), m, o)
	if err != nil {
		fail(w, "send", err)
		return
	}
	reply(w, http.StatusAccepted, map[string]string{"id": id})
}

func (a *API) receipts(w http.ResponseWriter, r *http.Request) {
	p, _, ok := a.caller(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := a.allow(r.Context(), p, ReceiptsAction, rules.Ref{Type: "Message", ID: id}); err != nil {
		fail(w, "receipts", err)
		return
	}
	progress, rcs, err := a.Env.Status(r.Context(), id)
	if err != nil {
		fail(w, "receipts", err)
		return
	}
	if rcs == nil {
		rcs = []Receipt{}
	}
	answer := struct {
		Receipts []Receipt `json:"receipts"`
		Finished *bool     `json:"finished,omitempty"` // left out if nobody knows
		Devices  *int      `json:"devices,omitempty"`
	}{Receipts: rcs}
	if progress != nil {
		answer.Finished, answer.Devices = &progress.Finished, progress.Devices
	}
	reply(w, http.StatusOK, answer)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
