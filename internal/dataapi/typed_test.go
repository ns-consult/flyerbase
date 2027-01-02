package dataapi

import (
	"encoding/json"
	"testing"
)

func TestTypedWrite(t *testing.T) {
	data := map[string]any{"at": "2026-05-01T12:00:00+02:00", "m.at": "2026-05-01T10:00:00Z", "text": "2026-05-01T10:00:00Z",
		"log": []any{map[string]any{"at": "2026-05-01T10:00:00.5Z"}}, "when": "tomorrow"}
	types := map[string]string{"at": "timestamp", "m.at": "timestamp", "log.0.at": "timestamp", "when": "timestamp", "gone": "timestamp"}
	got, _ := json.Marshal(TypedWrite("update", "a/1", data, types, []string{"at"}))
	want := `{"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z","log":[{"at":"2026-05-01T10:00:00.500000Z"}],"m.at":"2026-05-01T10:00:00.000000Z",` +
		`"text":"2026-05-01T10:00:00Z","when":"tomorrow"},"op":"update","path":"a/1",` +
		`"types":{"at":"timestamp","gone":"timestamp","log.0.at":"timestamp","m.at":"timestamp","when":"timestamp"},"updateMask":["at"]}]}`
	if string(got) != want {
		t.Errorf("got\n%s, want\n%s", got, want)
	}
	if data["at"] != "2026-05-01T12:00:00+02:00" || data["log"].([]any)[0].(map[string]any)["at"] != "2026-05-01T10:00:00.5Z" {
		t.Errorf("the data has changed: %v", data)
	}
}
