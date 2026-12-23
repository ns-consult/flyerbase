package flyertriage

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
)

var eventBlock = regexp.MustCompile(`(?s)<event>\n(.*)\n</event>`)

// guideModel answers as the weekend-guide prompts ask. The reviewer sends
// the first try at blurb-1 back once.
func guideModel(name string) *modelgw.Script {
	return &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		first := r.Messages[0].Content
		m := eventBlock.FindStringSubmatch(first[0].Text)
		if m == nil {
			return modelgw.Response{}, errors.New("no event in the first message")
		}
		var e struct {
			Subject string
			Data    struct{ New map[string]any }
		}
		if err := json.Unmarshal([]byte(m[1]), &e); err != nil {
			return modelgw.Response{}, err
		}
		id := e.Subject[strings.LastIndex(e.Subject, "/")+1:]
		note := ""
		if len(first) > 1 {
			note = first[1].Text
		}
		type call struct {
			tool string
			in   map[string]any
		}
		var calls []call
		switch name {
		case "guide-lead":
			if note != "" {
				calls = []call{{"swarm_complete", map[string]any{"id": e.Data.New["parent"], "result": map[string]any{"guide": "done"}}}}
				break
			}
			out := map[string]any{"type": "object", "required": []string{"blurb"}, "properties": map[string]any{"blurb": map[string]any{"type": "string"}}}
			var tasks []any
			var ids []string
			for i, ev := range e.Data.New["data"].(map[string]any)["input"].(map[string]any)["events"].([]any) {
				ids = append(ids, "blurb-"+strconv.Itoa(i+1))
				tasks = append(tasks, map[string]any{"id": ids[i], "role": "write", "objective": "Write a blurb", "data": ev, "output": out})
			}
			tasks = append(tasks, map[string]any{"id": "intro", "role": "write", "objective": "Write an intro", "dependsOn": ids, "output": out})
			calls = []call{{"swarm_claim", map[string]any{"id": id}}, {"swarm_plan", map[string]any{"goal": id, "tasks": tasks}}}
		case "guide-writer":
			if note != "" {
				id = "intro"
			}
			calls = []call{{"data_get", map[string]any{"path": "boards/" + id}}, {"swarm_claim", map[string]any{"id": id}},
				{"swarm_complete", map[string]any{"id": id, "result": map[string]any{"blurb": "Come along."}}}}
			if id == "intro" { // one read at a time, as a live model may
				var reads []call
				for _, dep := range []string{"blurb-1", "blurb-2", "blurb-3"} {
					reads = append(reads, call{"data_get", map[string]any{"path": "boards/" + dep}})
				}
				calls = append(reads, calls...)
			}
		case "guide-reviewer":
			verdict := "verified"
			if id == "blurb-1" && e.Data.New["attempts"] == nil {
				verdict = "rejected"
			}
			calls = []call{{"swarm_verify", map[string]any{"id": id, "verdict": verdict, "findings": "Checked the facts."}}}
		}
		turn := len(r.Messages) / 2
		if turn >= len(calls) {
			return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: "Done."}}}, nil
		}
		in, _ := json.Marshal(calls[turn].in)
		return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 100, OutputTokens: 10},
			Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: "call-" + strconv.Itoa(turn), Name: calls[turn].tool, Input: in}}}, nil
	}}
}

// TestGuideSwarmRun rehearses the hosted demo's run with a scripted model:
// the real manifests, rules, runtime and Data API, with every board write
// handed to every member at once, as the dispatcher does. The goal must get
// from open to done, through a rejection and a task that waits on others.
func TestGuideSwarmRun(t *testing.T) {
	s := dataStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	js := s.log.JS
	sw, err := v1alpha1.LoadSwarm("agents/guide/swarm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var members []*agent.Runtime
	for _, dir := range []string{"lead", "writer", "reviewer"} {
		a, err := v1alpha1.LoadAgent("agents/guide/" + dir + "/agent.yaml")
		if err != nil {
			t.Fatal(err)
		}
		name := a.Metadata.Name
		board, err := agent.SwarmTools(sw, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := agent.BuildTools(a, board)
		if err != nil {
			t.Fatal(err)
		}
		rt := &agent.Runtime{Agent: a, Tools: tools, JS: js, Project: "demo", Env: "dev", Source: "//test/agents/" + name,
			DataURL: s.srv.URL, Model: inProcess{gateway(guideModel(name)), name},
			Tokens: delegated{name, a.Revision(), "boards:write"}, Swarm: sw}
		if err := rt.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		members = append(members, rt)
	}

	// The dispatcher's part: every board write to every member, retried
	// while a member says so.
	var mu sync.Mutex
	sessions := map[string]int{}
	var wg sync.WaitGroup
	cons, err := js.OrderedConsumer(ctx, subject.Scope{Project: "demo", Env: "dev", Database: "default"}.Stream(), jetstream.OrderedConsumerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cc, err := cons.Consume(func(m jetstream.Msg) {
		var e event.Event
		if json.Unmarshal(m.Data(), &e) != nil {
			return
		}
		md, _ := m.Metadata()
		e.Sequence = strconv.FormatUint(md.Sequence.Stream, 10)
		for _, rt := range members {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					trg := e
					end, err := rt.Handle(ctx, &trg)
					if errors.Is(err, agent.ErrRetry) {
						time.Sleep(50 * time.Millisecond)
						continue
					}
					if err != nil && ctx.Err() == nil {
						t.Errorf("%s on %s: %v", rt.Agent.Metadata.Name, e.Subject, err)
					}
					if err == nil && end.Outcome != agent.Ignored {
						mu.Lock()
						sessions[rt.Agent.Metadata.Name+" "+end.Outcome]++
						mu.Unlock()
					}
					return
				}
			}()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Stop(); cancel(); wg.Wait() })

	// The goal as the console's run controller posts it.
	goal, err := event.New(event.DocumentCreated, "documents/boards/run-g", event.Origin{Source: "//test/console", AuthType: event.AuthOperator, AuthID: "swarmrun/x/g"},
		event.DocumentData{New: map[string]any{"topic": "Write a guide", "role": "lead", "status": "open", "author": "swarmrun/x/g", "run": "g",
			"data": map[string]any{"goal": "Write a guide", "input": map[string]any{"events": []any{
				map[string]any{"title": "Jazz Night"}, map[string]any{"title": "Bake Sale"}, map[string]any{"title": "Pub Quiz"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Append(ctx, "boards/run-g", 0, goal); err != nil {
		t.Fatal(err)
	}
	doc := func(id string) map[string]any {
		ev, _, ok, err := s.log.Current(ctx, "boards/"+id)
		if err != nil || !ok {
			return nil
		}
		var d event.DocumentData
		_ = json.Unmarshal(ev.Data, &d)
		return d.New
	}
	for doc("run-g")["status"] != agent.BoardDone {
		if ctx.Err() != nil {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("the run never finished: sessions %v, goal %v, blurb-1 %v, intro %v", sessions, doc("run-g")["status"], doc("blurb-1")["status"], doc("intro")["status"])
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, id := range []string{"blurb-1", "blurb-2", "blurb-3", "intro"} {
		if st := doc(id)["status"]; st != agent.BoardVerified {
			t.Errorf("%s is %v", id, st)
		}
	}
	if tries, _ := doc("blurb-1")["attempts"].([]any); len(tries) != 1 {
		t.Errorf("blurb-1 attempts = %v, want the rejected one kept", tries)
	}
	mu.Lock()
	defer mu.Unlock()
	// 5 tries at 4 tasks. A second session can wake when tasks settle
	// together, but never one per member per write.
	n := 0
	for _, c := range sessions {
		n += c
	}
	t.Logf("sessions: %v", sessions)
	if n > 20 {
		t.Errorf("%d sessions for 5 tries: members wake for writes that are not work", n)
	}
}
