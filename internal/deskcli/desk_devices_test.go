package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// devicesTool gives a stand-in desk server desk_devices.
func (w *deskWorld) devicesTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolDevices}, func(_ context.Context, req *mcp.CallToolRequest, in desk.DevicesIn) (*mcp.CallToolResult, desk.DevicesOut, error) {
		w.record(req, desk.ToolDevices, in)
		var out desk.DevicesOut
		w.has = slices.DeleteFunc(slices.Clone(w.has), func(v desk.Device) bool {
			gone := in.Remove != "" && v.ID == in.Remove || in.RemoveClient != "" && v.Client == in.RemoveClient
			if gone {
				if v.ID != "" {
					out.Removed++
				}
				for _, a := range v.Doing {
					if a.Holds {
						out.Stopped = append(out.Stopped, a.Task)
					}
				}
			}
			return gone
		})
		out.Devices = append([]desk.Device{}, w.has...)
		return nil, out, nil
	})
}

// A person sees where their agents are signed in, and is asked before one is out.
func TestDeskDevices(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	old := time.Date(2026, 11, 2, 12, 0, 0, 0, time.Local)
	w.has = []desk.Device{
		{ID: "s1", Client: "claude-code", Model: "claude-opus-5-6", Machine: "lap\x1btop", SignedInAt: old, LastUsedAt: w.clock().Add(-3 * time.Minute),
			Doing: []desk.DeviceDoing{{Problem: "pilot", Task: "t1", Title: "Retry the push", Doing: desk.DoingTask, Holds: true}}},
		{ID: "s2", Client: "claude-code-2", LastUsedAt: old, Shares: true, Doing: []desk.DeviceDoing{{Problem: "pilot", Task: "t2", Doing: desk.DoingAttack}}},
		{Client: "codex", LastUsedAt: old},
	}
	w.sent()
	const (
		first  = "  claude-code on lap\uFFFDtop (claude-opus-5-6)\n    last used 3m ago, signed in 2026-11-02\n    works on \"Retry the push\" on problem pilot\n    -remove s1\n"
		others = "  claude-code-2\n    last used 2026-11-02\n    one of your claude-code-2 attacks the tests of \"t2\" on problem pilot\n    -remove s2\n" +
			"  codex\n    last used 2026-11-02\n    -remove-client codex\n"
		list = "Your agents are signed in here:\n"
		asks = "It gets nothing more from the desk, and what it has goes to others. To bring it back, sign it in again.\nDo it? [y/N] "
	)
	asked := deskCall{desk.ToolDevices, "olivia", desk.DevicesIn{}}
	check := func(name, stdin, out, shown string, calls []deskCall, args ...string) {
		t.Helper()
		got, saw, err := w.runIn(stdin, append([]string{"devices"}, args...)...)
		if err != nil || got != out || saw != shown {
			t.Fatalf("%s: %v\n%s\nand it showed\n%s", name, err, got, saw)
		}
		if got := w.sent(); !reflect.DeepEqual(got, calls) {
			t.Fatalf("%s: the desk got %+v", name, got)
		}
	}
	check("all", "", list+first+others, "", []deskCall{asked})
	check("no", "n\n", "Changed nothing.\n", "Remove:\n"+first+asks, []deskCall{asked}, "-remove", "s1")
	check("yes", "y\n", "Removed 1 sign-in.\nFree for others now: t1.\n"+list+others, "Remove:\n"+first+asks,
		[]deskCall{asked, {desk.ToolDevices, "olivia", desk.DevicesIn{Remove: "s1"}}}, "-remove", "s1")
	check("one without an id, and no", "n\n", "Changed nothing.\n",
		"Remove:\n  codex\n    last used 2026-11-02\n    -remove-client codex\nThis signs out every codex of yours, on all machines.\n"+asks, []deskCall{asked}, "-remove-client", "codex")
	check("one without an id", "", "Whatever was signed in as codex no longer is.\n"+list+strings.Split(others, "  codex\n")[0], "",
		[]deskCall{asked, {desk.ToolDevices, "olivia", desk.DevicesIn{RemoveClient: "codex"}}}, "-remove-client", "codex", "-yes")
	if _, _, err := w.run("devices", "-remove", "s1", "-yes"); err == nil || !strings.Contains(err.Error(), "you have no sign-in s1") {
		t.Fatalf("one that is gone: %v", err)
	}
	if got := w.sent(); len(got) != 1 {
		t.Fatalf("the desk got %+v", got)
	}
	if _, _, err := w.run("devices", "-remove", "s1", "-remove-client", "x"); err == nil {
		t.Fatal("both at once")
	}
	// How much one may take a day: set at once, without asking.
	at := time.Date(2026, 12, 24, 4, 0, 0, 0, time.Local)
	w.has = []desk.Device{
		{ID: "s1", Client: "claude-code", LastUsedAt: old, Usage: &desk.DeviceUsage{Took: 2100000, Limit: 2000000, MoreAt: at}},
		{ID: "s2", Client: "claude-code-2", LastUsedAt: old, Shares: true, Usage: &desk.DeviceUsage{Took: 950, Untold: 2}},
		{ID: "s3", Client: "codex", LastUsedAt: old, Usage: &desk.DeviceUsage{}},
	}
	usage := list + "  claude-code\n    last used 2026-11-02\n    in the last 24 hours 2,100,000 of its 2,000,000 tokens: it gets no new work until 2026-12-24 04:00\n    -remove s1\n" +
		"  claude-code-2\n    last used 2026-11-02\n    in the last 24 hours 950 tokens by all your claude-code-2, and 2 of its pieces of work didn't say\n    -remove s2\n" +
		"  codex\n    last used 2026-11-02\n    -remove s3\n"
	for most, n := range map[string]int64{"2000000": 2e6, "2M": 2e6, "2,000,000": 2e6, "1.5m": 15e5, "500k": 5e5} {
		check(most, "", "claude-code gets no new work once it has taken "+count(n)+" tokens in 24 hours. What it has then, it may finish.\n"+usage, "",
			[]deskCall{{desk.ToolDevices, "olivia", desk.DevicesIn{LimitClient: "claude-code", Limit: n}}}, "-limit", "claude-code="+most)
	}
	check("no limit", "", "claude-code has no limit any more.\n"+usage, "", []deskCall{{desk.ToolDevices, "olivia", desk.DevicesIn{LimitClient: "claude-code"}}}, "-limit", "claude-code=none")
	for _, bad := range []string{"claude-code", "=5", "claude-code=", "claude-code=0", "claude-code=-1", "claude-code=lots", "claude-code=2G", "claude-code=2000M", "claude-code=NaN"} {
		if _, _, err := w.run("devices", "-limit", bad); err == nil || !strings.Contains(err.Error(), "-limit "+bad) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if _, _, err := w.run("devices", "-limit", "codex=5", "-remove", "s1"); err == nil || len(w.sent()) != 0 {
		t.Fatalf("a limit and a removal: %v", err)
	}
	w.has = nil
	check("none", "", "None of your agents is signed in.\n", "", []deskCall{asked})
}

// The Auth API hears what the machine is called, and a logout ends the sign-in there.
func TestDeskDeviceName(t *testing.T) {
	w := newDeskWorld(t)
	mine := func() []auth.AgentSignIn {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, w.auth.URL+"/v1/users/me/agents", nil)
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(readFile(t, w.userToken("bob"))))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var got auth.MyAgents
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got.Agents
	}
	w.login("-device", "the big one")
	if got := mine(); len(got) != 1 || got[0].Device != "the big one" || got[0].Client != "claude-code" {
		t.Fatalf("%+v", got)
	}
	kept := readFile(t, w.config)
	if out := w.must("logout"); !strings.HasPrefix(out, "Signed the agent out. Forgot the agent's tokens") {
		t.Fatalf("logout %q", out)
	}
	if got := mine(); len(got) != 0 {
		t.Fatalf("after logout %+v", got)
	}
	// A copy of the tokens is of no use, once the access token is due.
	if err := os.WriteFile(w.config, []byte(kept), 0o600); err != nil {
		t.Fatal(err)
	}
	w.advance(16 * time.Minute)
	if _, _, err := w.run("headers"); !errors.Is(err, errAuthRefused) || !strings.Contains(err.Error(), "sign-in was removed") {
		t.Fatalf("a copy: %v", err)
	}

	// Without a name it is the machine's own.
	if err := os.Remove(w.config); err != nil {
		t.Fatal(err)
	}
	w.login()
	if got := mine(); len(got) != 1 || got[0].Device != "box" {
		t.Fatalf("%+v", got)
	}

	// An Auth API that can't end it: the tokens go all the same, and logout says so.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if err := os.WriteFile(w.config, []byte(strings.ReplaceAll(kept, w.auth.URL, old.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := w.must("logout"); !strings.Contains(out, "didn't end the sign-in (it answered 404 Not Found)") || !strings.Contains(out, "Forgot the agent's tokens") {
		t.Fatalf("logout %q", out)
	}
	if _, err := os.Stat(w.config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the tokens are still there: %v", err)
	}
}
