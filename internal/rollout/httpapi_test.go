package rollout

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPAPI(t *testing.T) {
	c, rt, _, _, _ := newRig(t)
	srv := httptest.NewServer(Handler(NewManager(c)))
	defer srv.Close()
	post := func(path, body string) (int, map[string]any) {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	spec := `{"id":"ro-1","kind":"function","target":"fns/p","stable":"p-1","candidate":"p-2",
	  "strategy":{"interval":"10s","steps":[{"weight":0,"pause":true},{"weight":20,"hold":"5m"}],
	  "checks":[{"name":"errors","query":"x","max":0.01}]}}`
	code, out := post("/v1/rollouts", spec)
	if code != http.StatusCreated || out["status"].(map[string]any)["phase"] != "Progressing" {
		t.Fatalf("%d %v", code, out)
	}
	if code, _ := post("/v1/rollouts", strings.Replace(spec, `"ro-1"`, `"ro-2"`, 1)); code != http.StatusConflict {
		t.Fatalf("busy target: %d", code)
	}
	if code, _ := post("/v1/rollouts", `{"id":"x","strategy":{"steps":[{"hold":"soon"}]}}`); code != http.StatusBadRequest {
		t.Fatalf("bad duration: %d", code)
	}
	if code, out = post("/v1/rollouts/ro-1/resume", ""); code != http.StatusOK || out["status"].(map[string]any)["weight"].(float64) != 20 {
		t.Fatalf("resume %d %v", code, out)
	}
	if code, out = post("/v1/rollouts/ro-1/abort", `{"reason":"manual"}`); code != http.StatusOK || out["status"].(map[string]any)["phase"] != "RolledBack" {
		t.Fatalf("abort %d %v", code, out)
	}
	if rt.last().Weight != 0 {
		t.Fatal("abort must route back")
	}
	if code, _ := post("/v1/rollouts/nope/abort", ""); code != http.StatusNotFound {
		t.Fatalf("missing: %d", code)
	}
	resp, _ := http.Get(srv.URL + "/v1/rollouts")
	var list struct{ Rollouts []view }
	_ = json.NewDecoder(resp.Body).Decode(&list)
	_ = resp.Body.Close()
	if len(list.Rollouts) != 1 || list.Rollouts[0].Checks[0] != "errors" {
		t.Fatalf("%+v", list)
	}
}
