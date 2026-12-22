package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestEraseCLI(t *testing.T) {
	nc, _ := testenv.NATS(t)
	var out bytes.Buffer
	if err := eraseCmd([]string{"paths", "posts/a", "users/u1", "-nats", nc.ConnectedUrl(), "-by", "ops"}, &out); err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(out.String())
	if id == "" {
		t.Fatal("no request id")
	}
	out.Reset()
	if err := eraseCmd([]string{"status", id, "-nats", nc.ConnectedUrl()}, &out); err != nil {
		t.Fatal(err)
	}
	var st struct {
		State string `json:"state"`
		Data  struct {
			RequestedBy string `json:"requestedBy"`
			Scope       struct {
				Paths []string `json:"paths"`
			} `json:"scope"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.State != "requested" || st.Data.RequestedBy != "ops" || len(st.Data.Scope.Paths) != 2 {
		t.Fatalf("status %s: %v", out.String(), err)
	}
	for _, bad := range [][]string{{"paths", "posts"}, {"status"}, {"status", "nope"}, {"other", "x"}} {
		if err := eraseCmd(append(bad, "-nats", nc.ConnectedUrl()), &out); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
