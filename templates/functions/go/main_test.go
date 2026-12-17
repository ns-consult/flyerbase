package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

// post sends a binary-mode CloudEvent, as the dispatcher does.
func post(t *testing.T, srv *httptest.Server, body string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	for k, v := range map[string]string{
		"ce-specversion": "1.0", "ce-id": "01MA26QH58CQ8NBNTF9KGEM51Z", "ce-source": "//flyerbase/projects/demo/envs/dev/databases/default",
		"ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/events/e1",
		"ce-authtype": "user", "ce-authid": "alice", "ce-hops": "0", "Content-Type": "application/json",
	} {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestHandle(t *testing.T) {
	p, err := cloudevents.NewHTTP()
	if err != nil {
		t.Fatal(err)
	}
	h, err := cloudevents.NewHTTPReceiveHandler(context.Background(), p, handle)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	if code := post(t, srv, `{"new": {"title": "Jazz night"}}`); code/100 != 2 {
		t.Fatalf("status %d", code)
	}
	if code := post(t, srv, `not json`); code != http.StatusBadRequest {
		t.Fatalf("bad data: status %d, want 400 (dead letter)", code)
	}
}
