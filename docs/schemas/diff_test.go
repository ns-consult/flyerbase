package schemas

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// copyFS copies the embedded schemas into a MapFS the test can edit.
func copyFS(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		m[p] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// edit changes one schema file through its decoded JSON.
func edit(t *testing.T, m fstest.MapFS, name string, f func(s map[string]any)) {
	t.Helper()
	var s map[string]any
	if err := json.Unmarshal(m[name].Data, &s); err != nil {
		t.Fatal(err)
	}
	f(s)
	b, _ := json.Marshal(s)
	m[name] = &fstest.MapFile{Data: b}
}

func props(s map[string]any) map[string]any { return s["properties"].(map[string]any) }

func TestDiffOfTheSameSetIsEmpty(t *testing.T) {
	ch, err := Diff(files, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) != 0 {
		t.Fatalf("changes: %v", ch)
	}
}

func TestDiff(t *testing.T) {
	const obj = "events/object.v1.finalized.schema.json"
	const send = "events/messaging.v1.sendRequested.schema.json"
	for name, c := range map[string]struct {
		change   func(m fstest.MapFS)
		breaking bool
		want     string // in one change's String()
	}{
		"docs only": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) { s["description"] = "reworded" })
		}},
		"optional property added": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) { props(s)["checksum"] = map[string]any{"type": "string"} })
		}, want: "/properties/checksum: property added"},
		"required property added": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) {
				props(s)["checksum"] = map[string]any{"type": "string"}
				s["required"] = append(s["required"].([]any), "checksum")
			})
		}, breaking: true, want: "/required: required changed"},
		"property removed": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) { delete(props(s), "size") })
		}, breaking: true, want: "/properties/size: property removed"},
		"type widened": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) { props(s)["size"].(map[string]any)["type"] = []any{"integer", "string"} })
		}, breaking: true, want: "/properties/size/type: changed"},
		"enum value added": {change: func(m fstest.MapFS) {
			edit(t, m, send, func(s map[string]any) {
				props(s)["priority"].(map[string]any)["enum"] = []any{"high", "normal", "low"}
			})
		}, breaking: true, want: "/properties/priority/enum"},
		"bound added in a nested schema": {change: func(m fstest.MapFS) {
			edit(t, m, send, func(s map[string]any) {
				props(props(s)["notification"].(map[string]any))["title"].(map[string]any)["maxLength"] = 100.0
			})
		}, breaking: true, want: "/properties/notification/properties/title/maxLength: keyword added"},
		"oneOf branch added": {change: func(m fstest.MapFS) {
			edit(t, m, send, func(s map[string]any) {
				s["oneOf"] = append(s["oneOf"].([]any), map[string]any{"required": []any{"segment"}})
			})
		}, breaking: true, want: "/oneOf: 4 branches, was 3"},
		"additionalProperties opened": {change: func(m fstest.MapFS) {
			edit(t, m, obj, func(s map[string]any) { s["additionalProperties"] = true })
		}, breaking: true, want: "/additionalProperties: changed from false to true"},
		"envelope attribute removed": {change: func(m fstest.MapFS) {
			edit(t, m, "event-v1.schema.json", func(s map[string]any) { delete(props(s), "approvalid") })
		}, breaking: true, want: "envelope /properties/approvalid: property removed"},
		"answer field made required": {change: func(m fstest.MapFS) {
			edit(t, m, "answers/function.v1.dryrun.schema.json", func(s map[string]any) {
				w := props(s)["writes"].(map[string]any)["items"].(map[string]any)
				w["required"] = append(w["required"].([]any), "body")
			})
		}, breaking: true, want: "dev.flyerbase.function.v1.dryrun /properties/writes/items/required"},
		"type removed from the index": {change: func(m fstest.MapFS) {
			var idx map[string]map[string]string
			_ = json.Unmarshal(m["events/index.json"].Data, &idx)
			delete(idx["types"], "dev.flyerbase.hosting.v1.released")
			b, _ := json.Marshal(idx)
			m["events/index.json"] = &fstest.MapFile{Data: b}
		}, breaking: true, want: "dev.flyerbase.hosting.v1.released /: schema removed"},
	} {
		t.Run(name, func(t *testing.T) {
			m := copyFS(t)
			c.change(m)
			ch, err := Diff(files, m)
			if err != nil {
				t.Fatal(err)
			}
			if Breaking(ch) != c.breaking {
				t.Fatalf("breaking %v, want %v: %v", Breaking(ch), c.breaking, ch)
			}
			if c.want == "" {
				if len(ch) != 0 {
					t.Fatalf("changes: %v", ch)
				}
				return
			}
			for _, x := range ch {
				if strings.Contains(x.String(), c.want) {
					return
				}
			}
			t.Fatalf("changes %v, want one with %q", ch, c.want)
		})
	}
}

func goldenFS(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	dir := os.DirFS("../../internal/event/testdata")
	names, _ := fs.Glob(dir, "*.json")
	for _, n := range names {
		b, err := fs.ReadFile(dir, n)
		if err != nil {
			t.Fatal(err)
		}
		m[n] = &fstest.MapFile{Data: b}
	}
	return m
}

func TestCheckGoldens(t *testing.T) {
	set, err := Load(files)
	if err != nil {
		t.Fatal(err)
	}
	old := goldenFS(t)
	if errs := CheckGoldens(set, old, old); len(errs) != 0 {
		t.Fatal(errs)
	}
	changed := goldenFS(t)
	delete(changed, "hosting-released.json")
	changed["config-updated.json"] = &fstest.MapFile{Data: append([]byte(" "), changed["config-updated.json"].Data...)}
	errs := CheckGoldens(set, old, changed)
	got := ""
	for _, e := range errs {
		got += e.Error() + "\n"
	}
	for _, want := range []string{"golden hosting-released.json was removed", "golden config-updated.json was changed"} {
		if !strings.Contains(got, want) {
			t.Errorf("errors %q, want %q", got, want)
		}
	}

	// A schema change that old goldens no longer pass is caught by replay.
	m := copyFS(t)
	edit(t, m, "events/object.v1.finalized.schema.json", func(s map[string]any) {
		props(s)["size"].(map[string]any)["maximum"] = 1.0
	})
	strict, err := Load(m)
	if err != nil {
		t.Fatal(err)
	}
	if errs := CheckGoldens(strict, old, old); len(errs) == 0 {
		t.Fatal("a golden that no longer validates passed")
	}
}
