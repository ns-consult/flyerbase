package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestRepairEndToEnd(t *testing.T) {
	nc, js := testenv.NATS(t)
	ctx := context.Background()
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	write := func(typ, path string, o event.Origin, cause *event.Event, before, after map[string]any) *event.Event {
		t.Helper()
		o.Source = "//t"
		var e *event.Event
		var err error
		d := map[string]any{"old": before, "new": after}
		if cause != nil {
			e, err = event.CausedBy(cause, typ, "documents/"+path, o, d)
		} else {
			e, err = event.New(typ, "documents/"+path, o, d)
		}
		if err != nil {
			t.Fatal(err)
		}
		e.PartitionKey = path
		if _, err := l.Append(ctx, path, commitlog.Any, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	user := event.Origin{AuthType: event.AuthUser, AuthID: "alice"}
	bad := event.Origin{AuthType: event.AuthWorkload, AuthID: "publisher", FunctionRevision: "publisher-00007"}
	e1 := write(event.DocumentCreated, "events/e1", user, nil, nil, map[string]any{"title": "Jazz night"})
	write(event.DocumentCreated, "summaries/e1", bad, e1, nil, map[string]any{"title": "JAZZ NIGHT"})

	// The fixed revision answers dry runs with the right summary.
	fixed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(dispatch.DryRunHeader) != "true" || r.Header.Get("Ce-Id") != e1.ID {
			http.Error(w, "unexpected", 400)
			return
		}
		w.Header().Set("Ce-Type", dispatch.DryRunResultType)
		_, _ = io.WriteString(w, `{"writes":[{"method":"PATCH","path":"summaries/e1","updateMask":"title","body":{"title":"Jazz night"}}]}`)
	}))
	defer fixed.Close()
	var mu sync.Mutex
	var got []string
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("If-Match")+" "+string(bytes.TrimSpace(b)))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"version": 3})
	}))
	defer data.Close()

	var out bytes.Buffer
	args := []string{"-nats", nc.ConnectedUrl(), "-revision", "publisher-00007", "-function", "publisher", "-fixed", fixed.URL}
	if err := repairCmd(args, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "PUT summaries/e1 if-match 2") || !strings.Contains(out.String(), "Nothing was written") {
		t.Fatalf("plan:\n%s", out.String())
	}
	out.Reset()
	if err := repairCmd(append(args, "-apply", "-data", data.URL, "-json"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(got) != 1 || got[0] != `PUT /v1/documents/summaries/e1 "2" {"title":"Jazz night"}` {
		t.Fatalf("data API saw %q", got)
	}
	var res struct {
		Results []struct{ Status string }
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || len(res.Results) != 1 || res.Results[0].Status != "applied" {
		t.Fatalf("%s %v", out.String(), err)
	}

	// Someone edits the summary afterwards: the repair hands it to a human.
	sum, _ := event.New(event.DocumentUpdated, "documents/summaries/e1", event.Origin{Source: "//t", AuthType: event.AuthUser, AuthID: "bob"},
		map[string]any{"old": map[string]any{"title": "JAZZ NIGHT"}, "new": map[string]any{"title": "Jazz!"}})
	sum.PartitionKey = "summaries/e1"
	if _, err := l.Append(ctx, "summaries/e1", commitlog.Any, sum); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := repairCmd(args, &out); !errors.Is(err, errNeedsHuman) || !strings.Contains(out.String(), "changed by user bob") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}
