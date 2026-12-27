package problems

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseItem(t *testing.T) {
	want := Item{Title: "Lists keep empty entries", Wants: "When I save a list with an empty entry,\nI get it back with the empty entry.\n\n- also in a map"}
	for name, file := range map[string]string{
		"a heading":            "# Lists keep empty entries\n\nWhen I save a list with an empty entry,\nI get it back with the empty entry.\n\n- also in a map\n",
		"a deeper heading":     "\n\n###   Lists keep empty entries  \nWhen I save a list with an empty entry,\nI get it back with the empty entry.\n\n- also in a map\n\n\n",
		"no heading":           "Lists keep empty entries\nWhen I save a list with an empty entry,\nI get it back with the empty entry.\n\n- also in a map",
		"written on a Windows": "\uFEFF# Lists keep empty entries\r\n\r\nWhen I save a list with an empty entry,\r\nI get it back with the empty entry.\r\n\r\n- also in a map\r\n",
	} {
		if it, err := ParseItem("item.md", []byte(file)); err != nil || it != want {
			t.Errorf("%s: %+v, %v; want %+v", name, it, err, want)
		}
	}
	// Only the marks of a heading go.
	if it, err := ParseItem("item.md", []byte("#42 comes back\nIt did so twice.")); err != nil || it.Title != "#42 comes back" {
		t.Errorf("a title that begins with a number sign: %+v, %v", it, err)
	}
}

func TestItemMistakes(t *testing.T) {
	long := strings.Repeat("é", MaxWants)
	if it, err := NewItem(strings.Repeat("é", MaxTitle), long+"\n"); err != nil || it.Wants != long {
		t.Errorf("as long as an item gets: %v", err)
	}
	if it, err := NewItem(" A title ", "\tone\n\ttwo\r\n"); err != nil || it != (Item{Title: "A title", Wants: "one\n\ttwo"}) {
		t.Errorf("spaces around it: %+v, %v", it, err)
	}
	for _, c := range []struct{ title, wants, want string }{
		{"", "All of it.", "item: it has no title: say in a few words what you want"},
		{" \n", "All of it.", "item: it has no title"},
		{"A title", " \n\t", "item: it is only a title: say what should be true once it is done"},
		{"A title", long + "é", "item: it is 4001 characters: keep it to 4000, or make several items of it"},
		{strings.Repeat("é", MaxTitle+1), "All of it.", "item: its title is 121 characters"},
		{"Two\nlines", "All of it.", "item: its title"},
		{"A \x1b[2Jtitle", "All of it.", "item: its title"},
		{"A title", "All\x1b[2J of it.", "item: it has a control character or an invisible one, which nobody would see"},
		{"A title", "All\rof it.", "item: it has a control character"},
		{"A title", "All \xff of it.", "item: "},
		{"A \x00 title", "All of it.", "item: "},
	} {
		it, err := NewItem(c.title, c.wants)
		if !errors.Is(err, ErrItem) || !strings.HasPrefix(err.Error(), c.want) || it != (Item{}) {
			t.Errorf("%.20q, %.20q: %+v, %v, want an error saying %q", c.title, c.wants, it, err, c.want)
		}
	}
	if _, err := ParseItem("problems/p/x/item.md", []byte("# Only this\n")); err == nil || !strings.HasPrefix(err.Error(), "problems/p/x/item.md: item: it is only a title") {
		t.Errorf("a file with only a title: %v", err)
	}
}

func TestTaskName(t *testing.T) {
	for title, want := range map[string]string{
		"Lists keep empty entries":                                    "lists-keep-empty-entries",
		"  Don't lose a user’s words ":                                "dont-lose-a-users-words",
		"Café: naïve Ångström":                                        "cafe-naive-angstrom",
		"#42, HTTP/2 & v1.2":                                          "42-http-2-v1-2",
		"A stall pauses the task that caused it, not the whole swarm": "a-stall-pauses-the-task-that-caused-it-not-the",
		strings.Repeat("x", 60):                                       strings.Repeat("x", 48),
		"a " + strings.Repeat("x", 60):                                "a",
		"日本語":                                                         "item",
		"…":                                                           "item",
		"":                                                            "item",
	} {
		got := TaskName(title)
		if got != want {
			t.Errorf("TaskName(%q) = %q, want %q", title, got, want)
		}
		// Whatever the title, a number still fits behind the name.
		if err := CheckTaskName(got + "-50"); err != nil {
			t.Errorf("TaskName(%q): %v", title, err)
		}
	}
	for _, name := range []string{"", "-a", "a-", "A", "a b", "a/b", "a.b", "é", strings.Repeat("a", 64)} {
		if err := CheckTaskName(name); err == nil || !strings.Contains(err.Error(), "is not a task's name: want at most 63 lowercase letters, digits and dashes") {
			t.Errorf("CheckTaskName(%q): %v", name, err)
		}
	}
	if err := CheckTaskName(strings.Repeat("a", 63)); err != nil {
		t.Error(err)
	}
}

// A task directory has a spec, an item or both, and one with neither is a
// mistake.
func TestItemDirectories(t *testing.T) {
	repo := t.TempDir()
	put := func(name, content string) {
		t.Helper()
		file := filepath.Join(repo, "problems", "p", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("problem.yaml", "")
	put("both/item.md", "# Both\n\nAn item with its tests beside it.\n")
	put("both/task.yaml", "")
	put("item/item.md", "# An item\n\nOne that waits for its tests.\n")
	put("spec/task.yaml", "")
	dirs, err := TaskDirs(repo, "p")
	if want := []string{"problems/p/both", "problems/p/item", "problems/p/spec"}; err != nil || !reflect.DeepEqual(dirs, want) {
		t.Fatalf("directories %v, %v; want %v", dirs, err, want)
	}
	for i, want := range []struct {
		item *Item
		spec bool
	}{
		{&Item{Title: "Both", Wants: "An item with its tests beside it."}, true},
		{&Item{Title: "An item", Wants: "One that waits for its tests."}, false},
		{nil, true},
	} {
		it, err := LoadItem(repo, dirs[i])
		if err != nil || !reflect.DeepEqual(it, want.item) || HasSpec(repo, dirs[i]) != want.spec {
			t.Errorf("%s: item %+v, %v, spec %t; want %+v, %t", dirs[i], it, err, HasSpec(repo, dirs[i]), want.item, want.spec)
		}
	}

	put("typo/itme.md", "# A typo\n\nNobody would miss it.\n")
	if _, err := TaskDirs(repo, "p"); !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "problems/p/typo has no task.yaml and no item.md: ") {
		t.Errorf("a directory with neither: %v", err)
	}
	put("bad/item.md", "# Only a title\n")
	if it, err := LoadItem(repo, "problems/p/bad"); it != nil || !errors.Is(err, ErrItem) || !strings.HasPrefix(err.Error(), "problems/p/bad/item.md: ") {
		t.Errorf("a file the desk can't take: %+v, %v", it, err)
	}
	for _, dir := range []string{"../p/item", "problems/p", "problems/p/item/more"} {
		if it, err := LoadItem(repo, dir); it != nil || !errors.Is(err, ErrItem) || !strings.HasSuffix(err.Error(), "is not a task directory: want problems/<problem>/<task>") {
			t.Errorf("%s: %+v, %v", dir, it, err)
		}
	}
	name := strings.Repeat("a", 65)
	put(name+"/item.md", "# A long name\n\nThe desk has no room for its directory's.\n")
	if it, err := LoadItem(repo, "problems/p/"+name); it != nil || err == nil || !strings.Contains(err.Error(), name) {
		t.Errorf("a directory whose name no task can have: %+v, %v", it, err)
	}
	put("dir/item.md/x", "")
	if it, err := LoadItem(repo, "problems/p/dir"); it != nil || err == nil {
		t.Errorf("a file that can't be read: %+v, %v", it, err)
	}
}
