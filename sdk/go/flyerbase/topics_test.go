package flyerbase_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/internal/topics"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func TestPublish(t *testing.T) {
	rs, err := rules.LoadDir("../../../internal/topics/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	env := topics.Env{JS: js, Project: "demo", Env: "dev"}
	if err := env.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&topics.API{Env: env, Rules: rules.New(rs), Source: "//test/topics", TrustPayloadHeader: true}).Register(mux)
	claims, _ := json.Marshal(caller.Claims{Sub: "alice"})
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(claims))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	db := flyerbase.New(srv.URL, nil)
	last := func() (string, topics.Published) {
		s, err := js.Stream(t.Context(), env.Stream())
		if err != nil {
			t.Fatal(err)
		}
		m, err := s.GetLastMsgForSubject(t.Context(), env.Subject("feedback"))
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		var p topics.Published
		if err := errors.Join(json.Unmarshal(m.Data, &ev), json.Unmarshal(ev.Data, &p)); err != nil {
			t.Fatal(err)
		}
		return ev.ID, p
	}
	id, err := db.Publish(t.Context(), "feedback", flyerbase.TopicMessage{Data: map[string]any{"stars": 5}, Attributes: map[string]string{"from": "web"}})
	if got, p := last(); err != nil || id != got || string(p.Message.JSON) != `{"stars":5}` || p.Message.Attributes["from"] != "web" {
		t.Fatalf("%q, %v: %s %+v", id, err, got, p)
	}
	id, err = db.Publish(t.Context(), "feedback", flyerbase.TopicMessage{Bytes: []byte{0, 255}})
	if got, p := last(); err != nil || id != got || string(p.Message.Data) != "\x00\xff" || p.Message.JSON != nil {
		t.Fatalf("%q, %v: %s %+v", id, err, got, p)
	}
	_, err = db.Publish(t.Context(), "orders", flyerbase.TopicMessage{Data: 1})
	var refused *flyerbase.Error
	if !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
		t.Errorf("another topic: %v", err)
	}
	asked = 0
	for name, c := range map[string]struct {
		topic string
		m     flyerbase.TopicMessage
	}{
		"no topic":      {"", flyerbase.TopicMessage{Data: 1}},
		"another path":  {"../queues", flyerbase.TopicMessage{Data: 1}},
		"nothing in it": {"feedback", flyerbase.TopicMessage{}},
		"both payloads": {"feedback", flyerbase.TopicMessage{Data: 1, Bytes: []byte("x")}},
		"not JSON":      {"feedback", flyerbase.TopicMessage{Data: func() {}}},
	} {
		if _, err := db.Publish(t.Context(), c.topic, c.m); err == nil || asked != 0 {
			t.Errorf("%s: %v, %d requests", name, err, asked)
		}
	}
}
