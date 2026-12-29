package firestore

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestTwiceDocsSayWhatToImport wants one paragraph that names toSet().size(),
// says what went wrong, and tells the reader to import the rules file again.
func TestTwiceDocsSayWhatToImport(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	again := regexp.MustCompile(`(?i)\bre-?import|\bimport\b[^.]{0,80}\bagain\b`)
	needless := regexp.MustCompile(`(?i)(no need to|need not|needn't|don't have to|do not have to|without)[^.]{0,30}import`)
	why := regexp.MustCompile(`(?i)\b(twice|repeat\w*|duplicate\w*|distinct|different|unique\w*)\b`)
	rulesFile := regexp.MustCompile(`(?i)\brules\b`)
	for _, para := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n\n") {
		p := strings.Join(strings.Fields(para), " ")
		if strings.Contains(p, "toSet().size()") && again.MatchString(p) && !needless.MatchString(p) && why.MatchString(p) && rulesFile.MatchString(p) {
			return
		}
	}
	t.Error("docs/rules-firestore.md has no paragraph that names toSet().size(), says that lists with something twice were let through, and tells the reader to import the rules again")
}
