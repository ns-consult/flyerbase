package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// The spec file that a writer starts from says which task it is for, and holds
// together once what is in capitals is filled in. Nobody can publish it before.
func TestSpecToFill(t *testing.T) {
	const title = `Bills say "how many": Gäste & <b>more</b>`
	body := SpecToFill("shop", "count-items", title)
	source := "package shop\n"
	files := map[string]string{"testdata/count_test.go": source}
	if _, err := CheckVersion(body, files); !errors.Is(err, ErrSpec) {
		t.Errorf("publishing it as it is says %v", err)
	}
	sum := sha256.Sum256([]byte(source))
	body = strings.NewReplacer("AREA", "bills", "WHAT PEOPLE NOTICE", "Bills count the items.", "WHAT IS TRUE THEN", "Bills count the items.",
		"id: ID", "id: count", "WHAT THE TESTS SHOW", "Two items make 2.", "TestNAME", "TestCount", "COMMIT", strings.Repeat("a", 40),
		"DIRECTORY", "internal/shop", "NAME_test.go", "count_test.go", "SHA256", hex.EncodeToString(sum[:]), "  # demo:", "  demo:",
		"  #   watch: WHAT TO LOOK AT", "    watch: The last line counts them.", "  #   package:", "    package:", "  #   test:", "    test:").Replace(body)
	l, err := CheckVersion(body, files)
	if err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	if l.Metadata.Name != "count-items" || l.Spec.Problem != "shop" || l.Spec.Title != title || l.Spec.Demo == nil || l.Spec.Demo.Test != "TestCount" ||
		l.Spec.Says == "" || len(l.Spec.Brief.DoneWhen) != 1 || len(l.Spec.Tests.KeepPassing) != 1 || l.Spec.Timeout != "5m" {
		t.Errorf("filled in, it is %+v", l.Spec)
	}
}
