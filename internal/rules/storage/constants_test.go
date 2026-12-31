package storage

import "testing"

// A number in split()[ ] and the text of a pattern can be worked out from others.
func TestConstantsInConditions(t *testing.T) {
	for _, tc := range []struct{ name, expr string }{
		{"written out", "file.split('[.]')[1] == 'png'"},
		{"a difference", "file.split('[.]')[2 - 1] == 'png'"},
		{"a product and a rest", "file.split('[.]')[(3 * 3) % 2] == 'png'"},
		{"a negative taken away", "file.split('[.]')[0 - -1] == 'png'"},
		{"a joined pattern", "file.matches('photo[.]' + 'png')"},
		{"three pieces", "file.matches('photo' + '[.]' + 'png')"},
		{"a joined separator", "file.split('[' + '.]')[1] == 'png'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := multiplyAndAddImport(t, "match /b/{bucket}/o/{file} { allow get: if "+tc.expr+"; }")
			if e.report.Translated != 1 {
				t.Fatalf("expected one translated rule: %s", e.report.Markdown())
			}
			for _, name := range []string{"photo.png", "photo.jpg", "png", "png.photo"} {
				if got := e.allow("get", Request{Bucket: "album", Name: name}); got != (name == "photo.png") {
					t.Errorf("%s: allowed = %v", name, got)
				}
			}
		})
	}
	for _, expr := range []string{
		"file.split('[.]')[file.size()] == 'png'",
		"file.split('[.]')[0.5 + 0.5] == 'png'",
		"file.split('[.]')['a' + 'b'] == 'png'",
		"file.split('[.]')[1 % 0] == 'png'",
		"file.matches('photo' + file)",
		"file.matches(2 + 3)",
		"file.matches('(' + 'png')",
	} {
		if e := multiplyAndAddImport(t, "match /b/{bucket}/o/{file} { allow get: if "+expr+"; }"); e.report.Translated != 0 {
			t.Errorf("%s was translated", expr)
		}
	}
}
