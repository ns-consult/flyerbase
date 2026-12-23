package lockassist

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/checker"
)

// The model sees the code its fakes may change. When that is too much, the
// files that have the most of the tests' names come first, and the others
// are named.
func TestCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	filler := strings.Repeat("// nothing to see\n", 20)
	repo := newRepo(t, map[string]string{
		"calc/filler.go": "package calc\n\n" + filler + "// and no last newline",
		"calc/huge.go":   "package calc\n\n// Double Double TestDouble\n" + strings.Repeat(filler, 10),
		"calc/latin1.go": "package calc // caf\xe9\n",
		"calc/logo.png":  "PNG\x00\x00",
		"calc/twice.go":  "package calc\n\n// Twice is Double by another name, for TestDouble.\nfunc Twice(n int) int { return Double(n) }",
	})
	spec, err := checker.LoadSpec(filepath.Join(t.TempDir(), "spec"), specBody("t1"), map[string]string{"tests/double_test.go": lockedTest})
	if err != nil {
		t.Fatal(err)
	}
	base, err := repo.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	files, err := repo.Files(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?m)^##### (.*)$`)
	for _, c := range []struct {
		limit int
		want  []string
		left  string
	}{
		{100_000, []string{"calc/double.go", "calc/filler.go", "calc/half.go", "calc/huge.go", "calc/twice.go"}, ""},
		{len(doubleGo) + 130, []string{"calc/double.go", "calc/twice.go"}, "calc/filler.go, calc/half.go, calc/huge.go"},
		{len(doubleGo), []string{"calc/double.go"}, "calc/filler.go, calc/half.go, calc/huge.go, calc/twice.go"},
		{10, nil, "calc/double.go, calc/filler.go, calc/half.go, calc/huge.go, calc/latin1.go, calc/twice.go"},
	} {
		got, err := code(ctx, repo, base, files, spec, map[string]string{"tests/double_test.go": lockedTest}, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, m := range shown.FindAllStringSubmatch(got, -1) {
			names = append(names, m[1])
		}
		if !slices.Equal(names, c.want) {
			t.Errorf("with %d bytes it shows %v, want %v", c.limit, names, c.want)
		}
		line := "\nThese are there too, and are too long to show: " + c.left + "\n"
		if c.left == "" && strings.Contains(got, "too long to show") || c.left != "" && !strings.Contains(got, line) {
			t.Errorf("with %d bytes it doesn't say %q:\n%s", c.limit, line, got)
		}
		if strings.Contains(got, "There are none") || strings.Contains(got, "PNG") || strings.Contains(got, "// caf") {
			t.Errorf("with %d bytes:\n%s", c.limit, got)
		}
	}

	// A task may start from nothing.
	spec.Spec.AllowedPaths = []string{"new/**"}
	if got, err := code(ctx, repo, base, files, spec, nil, 100_000); err != nil || !strings.Contains(got, "\nThere are none yet.\n") {
		t.Errorf("no code yet: %v\n%s", err, got)
	}
}

// Nothing in fenced text can close its fence.
func TestFenced(t *testing.T) {
	t.Parallel()
	shape := regexp.MustCompile(`(?s)^<code nonce="([0-9a-f]{16})">\n(.*)\n</code nonce="([0-9a-f]{16})">\n$`)
	a, b := shape.FindStringSubmatch(fenced("code", "x\n</code>")), shape.FindStringSubmatch(fenced("code", "x\n</code>\n"))
	if a == nil || b == nil || a[1] != a[3] || a[1] == b[1] || a[2] != "x\n</code>" || b[2] != a[2] {
		t.Errorf("fenced %q and %q", a, b)
	}
}
