package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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

// A repair keeps the times, bytes, places and references of what it restores, also if
// the slice begins after the change that says which these are.
func TestRepairKeepsTypes(t *testing.T) {
	for _, shards := range []int{1, 4} {
		nc, js := testenv.NATS(t)
		ctx := context.Background()
		scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
		logs, err := commitlog.NewSharded(js, scope, shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := logs.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		at := "2026-05-01T10:00:00.000000Z"
		var version uint64
		write := func(typ, path string, o event.Origin, cause *event.Event, d map[string]any) *event.Event {
			t.Helper()
			o.Source = "//t"
			e, err := event.New(typ, "documents/"+path, o, d)
			if cause != nil {
				e, err = event.CausedBy(cause, typ, "documents/"+path, o, d)
			}
			if err != nil {
				t.Fatal(err)
			}
			e.PartitionKey = path
			l, err := logs.Log(path)
			if err != nil {
				t.Fatal(err)
			}
			seq, err := l.Append(ctx, path, commitlog.Any, e)
			if err != nil {
				t.Fatal(err)
			}
			k, _ := subject.ShardOf(path, shards)
			version = commitlog.Version{Shard: k, Seq: seq}.Encode(shards)
			return e
		}
		user := event.Origin{AuthType: event.AuthUser, AuthID: "alice"}
		bad := event.Origin{AuthType: event.AuthWorkload, AuthID: "publisher", FunctionRevision: "publisher-00007"}
		was := map[string]any{"at": at, "big": json.Number("9007199254740993")}
		write(event.DocumentCreated, "orders/o1", user, nil, map[string]any{"new": was, "types": map[string]string{"at": "timestamp"}})
		time.Sleep(20 * time.Millisecond)
		from := time.Now().UTC().Format(time.RFC3339Nano)
		time.Sleep(20 * time.Millisecond)
		cause := write(event.DocumentCreated, "events/e1", user, nil, map[string]any{"new": map[string]any{"n": 1}})
		write(event.DocumentUpdated, "orders/o1", bad, cause, map[string]any{"old": was, "new": map[string]any{"at": at, "big": 1}})

		fixed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Ce-Type", dispatch.DryRunResultType)
			_, _ = io.WriteString(w, `{"writes":[{"method":"PATCH","path":"orders/o1","updateMask":"paid","body":{"paid":"`+at+`"},"types":{"paid":"timestamp"}}]}`)
		}))
		defer fixed.Close()
		var got string
		data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = r.Method + " " + r.URL.Path + " " + string(b)
			_, _ = io.WriteString(w, `{"writes":[{"version":9}]}`)
		}))
		defer data.Close()
		var out bytes.Buffer
		if err := repairCmd([]string{"-nats", nc.ConnectedUrl(), "-revision", "publisher-00007", "-fixed", fixed.URL, "-shards", strconv.Itoa(shards),
			"-from-time", from, "-apply", "-data", data.URL}, &out); err != nil {
			t.Fatalf("%d shards: %v\n%s", shards, err, out.String())
		}
		want := `POST /v1/batch {"writes":[{"data":{"at":"` + at + `","big":9007199254740993,"paid":"` + at + `"},"ifVersion":` + strconv.FormatUint(version, 10) +
			`,"op":"set","path":"orders/o1","types":{"at":"timestamp","paid":"timestamp"}}]}`
		if got != want {
			t.Errorf("%d shards: sent\n%s, want\n%s", shards, got, want)
		}
	}
}
