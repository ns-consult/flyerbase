package event

import (
	"encoding/json"
	"testing"
)

// An event leaves out the data of an empty document and of a removed one;
// only the removed one reads as nil.
func TestDocument(t *testing.T) {
	for _, c := range []struct {
		typ, data string
		fields    int // -1 for nil
	}{
		{DocumentCreated, `{}`, 0},
		{DocumentUpdated, `{"old":{"a":1}}`, 0},
		{DocumentCreated, ``, 0},
		{DocumentCreated, `{"new":{"a":1}}`, 1},
		{DocumentDeleted, `{"old":{"a":1}}`, -1},
		{DocumentErased, ``, -1},
	} {
		d, err := Event{Type: c.typ, Data: json.RawMessage(c.data)}.Document()
		if err != nil {
			t.Fatal(err)
		}
		if (d.New == nil) != (c.fields < 0) || (c.fields >= 0 && len(d.New) != c.fields) {
			t.Errorf("%s %s: %#v", c.typ, c.data, d.New)
		}
	}
	if _, err := (Event{Type: DocumentCreated, Data: json.RawMessage(`{"new":3}`)}).Document(); err == nil {
		t.Error("bad data was read")
	}
}
