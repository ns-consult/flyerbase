package firestore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// All tests of the package run in a zone away from UTC. It is set before any of
// them starts a server, whose timers read time.Local for as long as they run.
func init() {
	time.Local = time.FixedZone("UTC+05:45", 5*3600+45*60)
}

func dateImportRules(t *testing.T, body string) (*Result, *rules.Engine) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func TestDateImportReport(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	coll := fmt.Sprintf("events_%d", sfx)
	cfgColl := fmt.Sprintf("cfg_%d", sfx)

	// 1. Non-list rules using timestamp.date() with split() and int() from all
	// three document sources, let bindings, helper functions, and +/- duration.value()
	// must translate cleanly with zero issues.
	cleanBody := fmt.Sprintf(`    function parseDay(day) {
      let parts = day.split('-');
      return timestamp.date(int(parts[0]), int(parts[1]), int(parts[2]));
    }
    match /%s/{id} {
      allow create: if request.time < timestamp.date(int(request.resource.data.day.split('-')[0]), int(request.resource.data.day.split('-')[1]), int(request.resource.data.day.split('-')[2])) + duration.value(8, 'd');
      allow get: if request.time >= parseDay(resource.data.day) - duration.value(2, 'd');
      allow update: if request.time < parseDay(get(/databases/$(database)/documents/%s/$(id)).data.day) + duration.value(1, 'w');
      allow delete: if request.time >= parseDay(resource.data.day) && request.time < parseDay(get(/databases/$(database)/documents/%s/win).data.day) + duration.value(3, 'd');
    }
    match /%s/{id} {
      allow get: if true;
    }`, coll, cfgColl, cfgColl, cfgColl)

	res, _ := dateImportRules(t, cleanBody)
	if r := res.Report; r.Allows != 5 || r.Translated != 5 || r.Partial != 0 || r.Dropped != 0 || len(r.Issues) != 0 {
		t.Fatalf("clean date rules should translate with zero issues, got %+v\n%s", r, r.Markdown())
	}

	// 2. List and read rules that work out a date from resource.data must be
	// reported on their exact lines, while unrelated and literal-date list rules
	// are not flagged.
	pad := rand.IntN(3)
	// Header has 3 lines; body begins at line 4.
	lines := []string{}
	for range pad {
		lines = append(lines, "    // spacer")
	}
	curLine := func() int { return 4 + len(lines) }

	lines = append(lines, fmt.Sprintf("    match /listonly_%d/{id} {", sfx))
	listLine := curLine()
	lines = append(lines, "      allow list: if request.time < timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])) + duration.value(8, 'd');")
	lines = append(lines, "    }")

	lines = append(lines, fmt.Sprintf("    match /readboth_%d/{id} {", sfx))
	readLine := curLine()
	lines = append(lines, "      allow read: if request.time < timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2]));")
	lines = append(lines, "    }")

	lines = append(lines, fmt.Sprintf("    match /plainlist_%d/{id} {", sfx))
	plainLine := curLine()
	lines = append(lines, "      allow list: if resource.data.open == true;")
	lines = append(lines, "    }")

	lines = append(lines, fmt.Sprintf("    match /litlist_%d/{id} {", sfx))
	litLine := curLine()
	lines = append(lines, "      allow list: if request.time < timestamp.date(2030, 1, 1) + duration.value(8, 'd');")
	lines = append(lines, "    }")

	lres, _ := dateImportRules(t, strings.Join(lines, "\n"))
	byLine := map[int][]Issue{}
	for _, is := range lres.Report.Issues {
		byLine[is.Line] = append(byLine[is.Line], is)
	}
	if len(byLine[listLine]) == 0 || byLine[listLine][0].Msg == "" {
		t.Errorf("expected report issue for allow list on line %d, got %+v\n%s", listLine, lres.Report.Issues, lres.Report.Markdown())
	}
	if len(byLine[readLine]) == 0 || byLine[readLine][0].Msg == "" {
		t.Errorf("expected report issue for allow read on line %d, got %+v\n%s", readLine, lres.Report.Issues, lres.Report.Markdown())
	}
	if len(byLine[plainLine]) != 0 {
		t.Errorf("unexpected issue on plain list line %d: %+v", plainLine, byLine[plainLine])
	}
	if len(byLine[litLine]) != 0 {
		t.Errorf("unexpected issue on literal timestamp.date list line %d: %+v", litLine, byLine[litLine])
	}
}

// TestDateComputedBoundaries checks decisions after a manifest round trip.
// The zone that init sets keeps a UTC build host from hiding local-midnight arithmetic.
func TestDateComputedBoundaries(t *testing.T) {
	if _, offset := time.Now().Zone(); offset == 0 {
		t.Fatal("the local zone is UTC, which hides local-midnight arithmetic")
	}
	midnight := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
	const parsed = "parse(resource.data.day)"
	for _, tc := range []struct {
		name, expression string
		fields           map[string]any
		boundary         time.Time
	}{
		{"midnight", parsed, map[string]any{"day": "2028-02-29"}, midnight},
		{"explicit positive year", parsed, map[string]any{"day": "+2028-02-29"}, midnight},
		{"dot separator", "dotted(resource.data.day)", map[string]any{"day": "2028.02.29"}, midnight},
		{"independent fields", "fromParts(resource.data.year, resource.data.monthDay)", map[string]any{"year": "fy-2028", "monthDay": "02/29"}, midnight},
		{"duration first", "duration.value(1, 'd') + " + parsed, map[string]any{"day": "2028-02-29"}, midnight.Add(24 * time.Hour)},
		{"stored hours", parsed + " + duration.value(resource.data.hours, 'h')", map[string]any{"day": "2028-02-29", "hours": int64(5)}, midnight.Add(5 * time.Hour)},
		{"stored hours next day", parsed + " + duration.value(resource.data.hours, 'h')", map[string]any{"day": "2028-02-29", "hours": int64(27)}, midnight.Add(27 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := dateImportRules(t, `
    function parse(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    function dotted(day) {
      let p = day.split('.');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    function fromParts(year, monthDay) {
      let md = monthDay.split('/');
      return timestamp.date(int(year.split('-')[1]), int(md[0]), int(md[1]));
    }
    match /dates/{id} {
      allow get: if request.time < `+tc.expression+`;
    }`)
			if r := res.Report; r.Translated != 1 || len(r.Issues) != 0 {
				t.Fatalf("computed rule did not translate: %s", r.Markdown())
			}
			resource, rctx, err := res.Manifest.Request(Op{Path: "dates/item", Old: tc.fields})
			if err != nil {
				t.Fatal(err)
			}
			for _, delta := range []time.Duration{-time.Second, 0, time.Second} {
				now := tc.boundary.Add(delta)
				eng.Now = func() time.Time { return now }
				decision, err := eng.Evaluate(t.Context(), rules.Request{Subject: guest, Action: "get", Resource: resource, Context: rctx})
				if err != nil {
					t.Fatal(err)
				}
				if decision.Allow != (delta < 0) {
					t.Errorf("at %s: allowed=%t, want %t (boundary %s)", now, decision.Allow, delta < 0, tc.boundary)
				}
			}
		})
	}
}
