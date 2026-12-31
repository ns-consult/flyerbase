package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

func TestLogLine(t *testing.T) {
	t.Setenv("FLYERBASE_FUNCTION", "pay")
	t.Setenv("K_REVISION", "pay-00002")
	var out bytes.Buffer
	log := newLogger(&out)
	var ctx context.Context
	h := receiver(nil, func(c context.Context, _ cloudevents.Event, _ *Data) cloudevents.Result {
		ctx = c
		return cloudevents.ResultACK
	})
	e := cloudevents.NewEvent()
	e.SetExtension("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if _, res := h(context.Background(), e); !cloudevents.IsACK(res) {
		t.Fatal(res)
	}
	log.WarnContext(ctx, "card refused", "code", "E42")
	log.Info("start")

	dec := json.NewDecoder(&out)
	var with, without map[string]any
	if err := dec.Decode(&with); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&without); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"severity": "WARNING", "message": "card refused", "code": "E42",
		"function": "pay", "revision": "pay-00002", "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"} {
		if with[k] != want {
			t.Errorf("%s is %v, want %s", k, with[k], want)
		}
	}
	if _, ok := without["trace_id"]; ok || without["severity"] != "INFO" {
		t.Errorf("a line about no event: %v", without)
	}
}
