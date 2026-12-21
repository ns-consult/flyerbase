package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// approvalsData is a Data API holding some approvals; it records writes.
type approvalsData struct {
	mu     sync.Mutex
	docs   map[string]map[string]any
	writes []string
	reads  []string
}

func newApprovalsData(t *testing.T, docs map[string]map[string]any) (*approvalsData, string) {
	d := &approvalsData{docs: docs}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
		if r.Method != http.MethodGet {
			d.writes = append(d.writes, path)
			_, _ = w.Write([]byte(`{"path":"` + path + `","version":1}`))
			return
		}
		d.reads = append(d.reads, path)
		doc, ok := d.docs[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": path, "data": doc, "version": 1})
	}))
	t.Cleanup(srv.Close)
	return d, srv.URL
}

func (d *approvalsData) wrote() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.writes...)
}

// requests returns the approval.v1.requested events of a session.
func requests(t *testing.T, rt *Runtime, session string) []ApprovalRequest {
	t.Helper()
	ctx := context.Background()
	st, err := rt.JS.Stream(ctx, StreamConfig("demo", "dev", 1).Name)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := st.Info(ctx)
	var out []ApprovalRequest
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil || m.Subject != rt.sessionSubject(session) {
			continue
		}
		out = append(out, decodeRequest(t, m)...)
	}
	return out
}

func decodeRequest(t *testing.T, m *jetstream.RawStreamMsg) []ApprovalRequest {
	var e event.Event
	if err := json.Unmarshal(m.Data, &e); err != nil {
		t.Fatal(err)
	}
	if e.Type != event.ApprovalRequested {
		return nil
	}
	var r ApprovalRequest
	if err := json.Unmarshal(e.Data, &r); err != nil {
		t.Fatal(err)
	}
	return []ApprovalRequest{r}
}

const noteInput = `{"collection":"notes","data":{"text":"hi"}}`

// approvalSetup is the writer agent with its data.create grant marked
// risk: high, also woken by granted approvals.
func approvalSetup(t *testing.T, docs map[string]map[string]any) (*Runtime, *approvalsData) {
	t.Helper()
	rt, _, _ := setup(t, nil)
	rt.Agent.Spec.Tools[0].Risk = v1alpha1.RiskHigh
	rt.Agent.Spec.Triggers = append(rt.Agent.Spec.Triggers, v1alpha1.Trigger{Type: event.ApprovalGranted, Subject: "documents/approvals/*"})
	if err := rt.Agent.Validate(); err != nil {
		t.Fatal(err)
	}
	var err error
	if rt.Tools, err = BuildTools(rt.Agent, nil); err != nil {
		t.Fatal(err)
	}
	if !rt.Tools[0].NeedsApproval {
		t.Fatal("risk: high did not mark the tool")
	}
	d, url := newApprovalsData(t, docs)
	rt.DataURL = url
	return rt, d
}

func granted(id string, doc map[string]any) *event.Event {
	e, _ := event.New(event.ApprovalGranted, "documents/approvals/"+id,
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "carol"}, event.DocumentData{New: doc})
	e.ApprovalID = id
	return e
}

func TestHighRiskToolWaitsForApproval(t *testing.T) {
	rt, d := approvalSetup(t, nil)
	ctx := context.Background()
	trg := trigger(t, 0)
	ended, err := rt.Handle(ctx, trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	if w := d.wrote(); len(w) != 0 {
		t.Fatalf("an unapproved call ran: %v", w)
	}
	s, _ := rt.load(ctx, trg)
	if r := s.Steps[0].Results[0]; !r.IsError || !strings.Contains(r.Text, "needs a person's approval (no approval for this session)") {
		t.Fatalf("the model was not told: %+v", r)
	}
	reqs := requests(t, rt, trg.ID)
	if len(reqs) != 1 || reqs[0].Tool != "data_create" || reqs[0].Agent != "writer" || reqs[0].CallID != "call-1" ||
		reqs[0].Session != trg.ID || string(reqs[0].Input) != noteInput {
		t.Fatalf("approval requests: %+v", reqs)
	}

	// A shadow revision asks nobody.
	sh := *rt
	sh.Shadow = true
	trg2 := trigger(t, 0)
	if _, err := sh.Handle(ctx, trg2); err != nil {
		t.Fatal(err)
	}
	if reqs := requests(t, rt, trg2.ID); len(reqs) != 0 {
		t.Fatalf("shadow requested an approval: %+v", reqs)
	}
}

func TestHighRiskToolRunsUnderItsApproval(t *testing.T) {
	ok := map[string]any{"decision": "granted", "agent": "writer", "tool": "data_create",
		"input": map[string]any{"data": map[string]any{"text": "hi"}, "collection": "notes"}}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for k, v := range ok {
			m[k] = v
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	docs := map[string]map[string]any{
		"approvals/ok":      ok,
		"approvals/any":     with("input", nil),
		"approvals/denied":  with("decision", "denied"),
		"approvals/other":   with("agent", "someone-else"),
		"approvals/tool":    with("tool", "data_update"),
		"approvals/input":   with("input", map[string]any{"collection": "notes", "data": map[string]any{"text": "bye"}}),
		"approvals/missing": nil,
	}
	delete(docs, "approvals/missing")
	for id, want := range map[string]string{
		"ok": "", "any": "", "denied": "is not granted", "other": `is for agent "someone-else"`,
		"tool": `is for tool "data_update"`, "input": "is for other input", "missing": "was not found",
		"bad id!": "malformed",
	} {
		t.Run(id, func(t *testing.T) {
			rt, d := approvalSetup(t, docs)
			trg := granted(id, docs["approvals/"+id])
			ended, err := rt.Handle(context.Background(), trg)
			if err != nil || ended.Outcome != Done {
				t.Fatalf("%+v %v", ended, err)
			}
			s, _ := rt.load(context.Background(), trg)
			r := s.Steps[0].Results[0]
			reqs := requests(t, rt, trg.ID)
			if want == "" {
				if r.IsError || len(d.wrote()) != 1 || len(reqs) != 0 {
					t.Fatalf("approved call: %+v, writes %v, requests %+v", r, d.wrote(), reqs)
				}
				return
			}
			if !r.IsError || !strings.Contains(r.Text, want) || len(d.wrote()) != 0 || len(reqs) != 1 {
				t.Fatalf("want %q: %+v, writes %v, requests %+v", want, r, d.wrote(), reqs)
			}
		})
	}
}

// The approval rides to the tool proxy as Ce-Approvalid, so the rules can
// check it too.
func TestMCPCallCarriesTheApproval(t *testing.T) {
	var got string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Ce-Approvalid")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}]}`))
	}))
	t.Cleanup(proxy.Close)
	p := &proxied{base: proxy.URL, server: "https://crm.example/mcp"}
	s := &Session{ID: "s1", Trigger: granted("ap-1", nil)}
	// A call the runtime did not gate sends no approval, even when the
	// session has one.
	if _, err := p.Call(context.Background(), Env{Session: s, Creds: Bearer("t")}, "lookup", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("ungated call sent Ce-Approvalid %q", got)
	}
	if _, err := p.Call(context.Background(), Env{Session: s, Creds: Bearer("t"), Approval: "ap-1"}, "refund", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got != "ap-1" {
		t.Fatalf("Ce-Approvalid %q", got)
	}
}
