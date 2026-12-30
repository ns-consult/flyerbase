package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// The spec file that a writer starts from says which task it is for, and holds
// together once what is in capitals is filled in. Nobody can publish it before. It
// explains itself: another document would cost its reader more than the task.
func TestSpecToFill(t *testing.T) {
	const title = `Bills say "how many": Gäste & <b>more</b>`
	body := SpecToFill("shop", "count-items", title)
	source := "package shop\n"
	files := map[string]string{"testdata/count_test.go": source}
	if _, err := CheckVersion(body, files); !errors.Is(err, ErrSpec) {
		t.Errorf("publishing it as it is says %v", err)
	}
	if s := regexp.MustCompile(`\S*(docs/|\.md|https?:)\S*`).FindString(body); s != "" {
		t.Errorf("it sends its reader to %s", s)
	}
	sum := sha256.Sum256([]byte(source))
	body = strings.NewReplacer("AREA", "bills", "id: ID", "id: count", "TestNAME", "TestCount", "COMMIT", strings.Repeat("a", 40),
		"DIRECTORY", "internal/shop", "NAME_test.go", "count_test.go", "SHA256", hex.EncodeToString(sum[:]), "  # demo:", "  demo:",
		"  #   watch:", "    watch:", "  #   package:", "    package:", "  #   test:", "    test:",
		"  # labels:", "  labels:", "  #   story:", "    story:", "  #     ", "      ").Replace(body)
	// It would hold together with these too, but says nothing yet.
	for i, s := range toFill {
		if strings.Count(body, s) != 1 {
			t.Fatalf("it has %q %d times", s, strings.Count(body, s))
		}
		if _, err := CheckVersion(body, files); !errors.Is(err, ErrSpec) || !strings.HasSuffix(err.Error(), fmt.Sprintf("it says %q, which is still to fill in", s)) {
			t.Errorf("with %q, publishing it says %v", s, err)
		}
		body = strings.Replace(body, s, fmt.Sprintf("Bills count the items (%d).", i), 1)
	}
	if s := regexp.MustCompile(`[A-Z]{2,}( [A-Z]{2,})+`).FindString(body); s != "" {
		t.Errorf("nobody asks for %q to be filled in", s)
	}
	l, err := CheckVersion(body, files)
	if err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	if l.Metadata.Name != "count-items" || l.Spec.Problem != "shop" || l.Spec.Title != title || l.Spec.Demo == nil || l.Spec.Demo.Test != "TestCount" ||
		l.Spec.Says == "" || l.Story == nil || len(l.Story.After) != 1 || len(l.Spec.Brief.DoneWhen) != 1 || len(l.Spec.Tests.KeepPassing) != 1 || l.Spec.Timeout != "10m" {
		t.Errorf("filled in, it is %+v", l.Spec)
	}
}
