// Package golden is the flyer extractor's golden set: ten flyers with the
// event a careful reader would record from each, and a scorer that compares
// an extraction with the expected one field by field. The prompt replay
// (#38) uses the same scorer for its diff report.
package golden

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Fields are what the extractor records.
type Fields struct {
	Title         *string  `json:"title"`
	Start         *string  `json:"start"`
	End           *string  `json:"end"`
	Venue         *string  `json:"venue"`
	LowConfidence []string `json:"lowConfidence"`
	// AltTitles are other titles a careful reader could give, such as the
	// main title with the line printed above it. Expected values only.
	AltTitles []string `json:"altTitles,omitempty"`
}

// Answer is the expected fields as the extractor would write them,
// without the scoring-only AltTitles.
func (f Fields) Answer() Fields {
	f.AltTitles = nil
	return f
}

// Case is one flyer.
type Case struct {
	ID     string `json:"id"`
	Expect Fields `json:"expect"`
	// Image is the flyer's path.
	Image string `json:"-"`
}

//go:embed cases.json
var embedded []byte

// Flyers holds the golden flyer images, as flyers/{id}.png. The hosted demo
// (cmd/flyer-demo) offers them to visitors.
//
//go:embed flyers/*.png
var Flyers embed.FS

// Cases are the golden cases built into the binary, without image paths.
func Cases() []Case {
	var cs []Case
	_ = json.Unmarshal(embedded, &cs)
	return cs
}

// Load reads cases.json in dir.
func Load(dir string) ([]Case, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cases.json"))
	if err != nil {
		return nil, err
	}
	var cs []Case
	if err := json.Unmarshal(b, &cs); err != nil {
		return nil, err
	}
	for i := range cs {
		cs[i].Image = filepath.Join(dir, "flyers", cs[i].ID+".png")
	}
	return cs, nil
}

// FromDoc reads Fields out of an event document.
func FromDoc(doc map[string]any) Fields {
	b, _ := json.Marshal(doc)
	var f Fields
	_ = json.Unmarshal(b, &f)
	return f
}

// Diff is one field that differs.
type Diff struct {
	Field string `json:"field"`
	Want  string `json:"want"`
	Got   string `json:"got"`
}

func (d Diff) String() string { return fmt.Sprintf("%s: want %s, got %s", d.Field, d.Want, d.Got) }

func show(s *string) string {
	if s == nil {
		return "null"
	}
	return fmt.Sprintf("%q", *s)
}

func norm(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

// Score compares an extraction with the expected fields. Titles compare
// ignoring case and spacing, against the title or any of AltTitles; a venue matches if it starts with the expected
// name (an address after it is tolerated); dates must match exactly; every
// field expected to be low confidence must be flagged.
func Score(want, got Fields) []Diff {
	var out []Diff
	cmp := func(field string, w, g *string, ok func(w, g string) bool) {
		switch {
		case w == nil && g == nil:
		case w == nil || g == nil || !ok(*w, *g):
			out = append(out, Diff{field, show(w), show(g)})
		}
	}
	eq := func(w, g string) bool { return norm(w) == norm(g) }
	cmp("title", want.Title, got.Title, func(w, g string) bool {
		if eq(w, g) {
			return true
		}
		for _, alt := range want.AltTitles {
			if eq(alt, g) {
				return true
			}
		}
		return false
	})
	cmp("start", want.Start, got.Start, func(w, g string) bool { return w == g })
	cmp("end", want.End, got.End, func(w, g string) bool { return w == g })
	cmp("venue", want.Venue, got.Venue, func(w, g string) bool { return strings.HasPrefix(norm(g), norm(w)) })
	for _, f := range want.LowConfidence {
		if !slices.Contains(got.LowConfidence, f) {
			out = append(out, Diff{"lowConfidence", f + " flagged", fmt.Sprint(got.LowConfidence)})
		}
	}
	return out
}
