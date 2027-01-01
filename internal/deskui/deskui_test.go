package deskui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	b, _ := io.ReadAll(rec.Result().Body)
	return rec.Result(), string(b)
}

// The page, its script and its style are served under /locks/ with a
// policy that lets the page call only the desk and the Auth API.
func TestPage(t *testing.T) {
	h := Handler(Config{AuthURL: "https://auth.example.com/", GoogleClientID: "g-123"})
	for path, want := range map[string]string{"/locks/": `src="locks.js"`, "/locks/locks.js": "accepted: gaps.map", "/shared/desk.css": ".card",
		"/shared/common.js": "readingRow", "/problems/": `src="problem.js"`, "/problems/problem.js": "desk_reject", "/problems/agents.js": "desk_say", "/problems/angles.js": "anglesBox", "/problems/matters.js": "mattersBox", "/problems/file.js": "desk_open", "/problems/add.js": "desk_add", "/problems/members.js": "desk_members", "/problems/close.js": "desk_close", "/problems/uphold.js": "desk_uphold", "/problems/writers.js": "writersBox", "/problems/parts.js": "partsBox", "/problems/budget.js": "budgetBar", "/problems/graph.js": "graphBox", "/problems/epics.js": "epicGroups", "/problems/story.js": "desk_history", "/shared/live.js": "text/event-stream", "/shared/change.js": "desk_diff",
		"/progress/": `src="progress.js"`, "/progress/progress.js": "epicsCard", "/progress/numbers.js": "function median", "/progress/people.js": "function peopleOf", "/progress/product.js": "function newsCard", "/progress/progress.css": ".stagebar",
		"/mine/": `src="mine.js"`, "/mine/mine.js": "anglesBox", "/mine/gaps.js": "function waitsForAttack", "/mine/mine.css": ".track", "/mine/alerts.js": "desk_alerts", "/mine/sw.js": "showNotification", "/mine/app.json": `"standalone"`,
		"/ideas/": `src="ideas.js"`, "/ideas/ideas.js": "desk_idea_back", "/ideas/idea.js": "desk_idea_decide", "/ideas/ideas.css": ".idearow",
		"/release/": `src="release.js"`, "/release/release.js": "desk_changes", "/release/approve.js": "desk_approve", "/release/admit.js": "desk_admit", "/release/project.js": "config.project.releases",
		"/demo/": `src="demo.js"`, "/demo/demo.js": "desk_demo_answer", "/demo/player.js": "function newPlayer", "/demo/demo.css": ".player",
		"/join/": `src="join.js"`, "/join/join.js": "flyerbase desk open",
		"/allow/": `src="allow.js"`, "/allow/allow.js": "AES-GCM", "/allow/allow.css": ".allowcode",
		"/devices/": `src="devices.js"`, "/devices/devices.js": "desk_devices",
		"/functions/": `src="functions.js"`, "/functions/functions.js": "config.project.functions", "/functions/functions.css": ".fnlog"} {
		res, body := get(t, h, path)
		if res.StatusCode != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("%s: %d, %q not in it", path, res.StatusCode, want)
		}
		csp := res.Header.Get("Content-Security-Policy")
		// Only the problem page reads the problem's file from GitHub.
		const github = " https://raw.githubusercontent.com"
		if strings.Contains(csp, github) != strings.HasPrefix(path, "/problems/") {
			t.Fatalf("%s: policy %q", path, csp)
		}
		csp = strings.Replace(csp, github, "", 1)
		if !strings.Contains(csp, "connect-src 'self' https://auth.example.com https://accounts.google.com/gsi/") ||
			!strings.Contains(csp, "script-src 'self' https://accounts.google.com/gsi/client;") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Fatalf("%s: policy %q", path, csp)
		}
	}
	_, body := get(t, h, "/shared/config.json")
	var c clientConfig
	if err := json.Unmarshal([]byte(body), &c); err != nil || c.AuthURL != "https://auth.example.com" || c.GoogleClientID != "g-123" {
		t.Fatalf("config %s", body)
	}
}

// Behind a site with its own sign-in, the pages are told where it is.
func TestPageSiteAuth(t *testing.T) {
	h := Handler(Config{AuthURL: "https://auth.example.com", SiteAuth: "/auth/"})
	if _, body := get(t, h, "/shared/config.json"); !strings.Contains(body, `"siteAuth":"/auth"`) {
		t.Fatalf("config %s", body)
	}
}

// A desk that can send alerts tells the pages the key to ask a browser with.
func TestPagePushKey(t *testing.T) {
	h := Handler(Config{PushKey: "BPublic"})
	if _, body := get(t, h, "/shared/config.json"); !strings.Contains(body, `"pushKey":"BPublic"`) {
		t.Fatalf("config %s", body)
	}
}

// With no Auth API there is no Google button: the policy loads nothing
// from Google, and the page offers only a pasted token.
func TestPageWithoutGoogle(t *testing.T) {
	for _, c := range []Config{{}, {GoogleClientID: "g-123"}} {
		h := Handler(c)
		res, _ := get(t, h, "/locks/")
		if csp := res.Header.Get("Content-Security-Policy"); strings.Contains(csp, "google") || !strings.Contains(csp, "connect-src 'self';") {
			t.Fatalf("%+v: policy %q", c, csp)
		}
		if _, body := get(t, h, "/shared/config.json"); strings.TrimSpace(body) != "{}" {
			t.Fatalf("%+v: config %s", c, body)
		}
	}
}

// The map on flyer-base.com calls an agent what the board calls it. It is built apart
// from the board, so it has its own copy of how a name comes about.
func TestSameNames(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	board, site := read("ui/shared/common.js"), read("../../website/assets/js/fb-roadmap.js")
	for from, to := range map[string]string{"const FLOCKS = [\n": "\n];\n", "function agentParts(id) {\n": "\n}\n"} {
		_, rest, ok := strings.Cut(board, from)
		piece, _, ends := strings.Cut(rest, to)
		if !ok || !ends {
			t.Fatalf("the board has no %q", from)
		}
		if !strings.Contains(site, from+piece+to) {
			t.Errorf("website/assets/js/fb-roadmap.js has another %q than the board: copy it from ui/shared/common.js", strings.TrimSpace(from))
		}
	}
}
