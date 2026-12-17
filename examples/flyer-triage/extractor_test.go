package flyertriage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/examples/flyer-triage/golden"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The whole path against the real Data API and the demo rules: upload
// event in, event document out, owned by the uploader, caused by the upload.
func TestExtractorWritesEvent(t *testing.T) {
	s := dataStack(t)
	_, js := testenv.NATS(t)
	sc := oracle(t, nil)
	rt := extractorRuntime(t, js, s.srv.URL, storage(t).URL, sc)
	up := upload(t, "alice", "01-jazz-night")

	ended, err := rt.Handle(context.Background(), up)
	if err != nil || ended.Outcome != agent.Done {
		t.Fatalf("%+v %v", ended, err)
	}
	// The model saw the flyer itself.
	if img := sc.Calls[0].Messages[0].Content[1]; img.Type != modelgw.Image || img.MediaType != "image/png" || len(img.Data) < 1000 {
		t.Fatalf("no image attached: %+v", sc.Calls[0].Messages[0].Content[1].Type)
	}

	path := "events/" + agent.DocID(up.ID, "call-ok")
	ev, _, found, err := s.log.Current(context.Background(), path)
	if err != nil || !found {
		t.Fatalf("%s not written: %v", path, err)
	}
	var dd event.DocumentData
	_ = json.Unmarshal(ev.Data, &dd)
	doc := dd.New
	if doc["owner"] != "alice" || doc["status"] != "pending" || doc["source"] != "uploads/flyers/alice/01-jazz-night.png" {
		t.Errorf("platform fields: %v", doc)
	}
	cases, _ := golden.Load("golden")
	if d := golden.Score(cases[0].Expect, golden.FromDoc(doc)); len(d) > 0 {
		t.Errorf("fields: %v", d)
	}
	if ev.AuthType != event.AuthAgent || ev.AuthID != "flyer-extractor" || ev.OnBehalfOf != "alice" ||
		ev.CausationID != up.ID || ev.CorrelationID != up.CorrelationID || ev.Hops != 1 ||
		ev.AgentRevision != rt.Agent.Revision() || !strings.Contains(ev.Taint, "untrusted-content") {
		t.Errorf("envelope: %+v", ev)
	}
}

// A write that does not match the schema never reaches the Data API; the
// model is told why and corrects itself.
func TestExtractorSchemaRejectsBadOutput(t *testing.T) {
	_, js := testenv.NATS(t)
	data := newCapture(t)
	rt := extractorRuntime(t, js, data.srv.URL, storage(t).URL, oracle(t, map[string]any{
		"title": "Book Swap", "start": "next Friday", "end": nil, "venue": "Corner Café", "lowConfidence": []string{},
		"owner": "mallory",
	}))
	up := upload(t, "alice", "05-ambiguous-date")
	ended, err := rt.Handle(context.Background(), up)
	if err != nil || ended.Outcome != agent.Done || ended.Turns != 3 {
		t.Fatalf("%+v %v", ended, err)
	}
	doc := data.only(t)
	if doc["start"] != nil || doc["owner"] != "alice" {
		t.Fatalf("written: %v", doc)
	}
}

// The golden set against the real model. Skipped without credentials.
func TestGoldenSetLive(t *testing.T) {
	liveKey(t)
	cases, err := golden.Load("golden")
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	st := storage(t)
	perfect := 0
	for _, c := range cases {
		data := newCapture(t)
		rt := extractorRuntime(t, js, data.srv.URL, st.URL, modelgw.NewAnthropic())
		ended, err := rt.Handle(context.Background(), upload(t, "alice", c.ID))
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		d := golden.Score(c.Expect, golden.FromDoc(data.only(t)))
		t.Logf("%s: %s, %d turns, %d tokens, diffs %v", c.ID, ended.Outcome, ended.Turns, ended.Tokens, d)
		if len(d) == 0 {
			perfect++
		}
	}
	t.Logf("%d of %d flyers extracted exactly", perfect, len(cases))
	if perfect < 8 {
		t.Fatalf("only %d of %d flyers exact; want at least 8", perfect, len(cases))
	}
}
