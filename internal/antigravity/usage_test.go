package antigravity

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"
)

// What the CLI's own page shows (https://antigravity.google/docs/cli/headless, read on
// 2026-12-25), with the answers cut short.
const (
	whole = `{"conversation_id":"055a398f-db14-4c5f-abbb-1bf03f8120a7","status":"SUCCESS","response":"A git rebase …\n","duration_seconds":7.16,"num_turns":1,"usage":{"input_tokens":10415,"output_tokens":657,"thinking_tokens":616,"cache_read_tokens":8113,"total_tokens":11072}}
`
	begins = `{"event":"init","conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","init":{"cwd":"/home/user/project","tools":["ask_permission","run_command"],"permission_mode":"request-review"}}
{"event":"step_update","step_update":{"conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","step_index":0,"state":"DONE","step_type":"user_input"}}
`
	answers = `{"event":"step_update","step_update":{"conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Git rebase …\n","duration_seconds":6.28,"usage":{"input_tokens":10302,"output_tokens":582,"thinking_tokens":551,"cache_read_tokens":8113,"total_tokens":10884}}}
`
	saves = `{"event":"step_update","step_update":{"conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","step_index":4,"state":"DONE","step_type":"checkpoint","duration_seconds":0.53,"usage":{"input_tokens":116,"output_tokens":7,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":123}}}
`
	// The second answer of a session, which reads the first one's again.
	goesOn = `{"event":"step_update","step_update":{"conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","step_index":5,"state":"DONE","step_type":"agent_response","text_delta":"apple\n","duration_seconds":0.895679386,"usage":{"input_tokens":278,"output_tokens":4,"thinking_tokens":0,"cache_read_tokens":30214,"total_tokens":282}}}
`
	ends = `{"event":"result","result":{"conversation_id":"c3b66b04-872b-4fbe-a3a4-058a026ef20a","status":"SUCCESS","response":"Git rebase …\n","duration_seconds":6.88,"num_turns":1,"usage":{"input_tokens":10418,"output_tokens":589,"thinking_tokens":551,"cache_read_tokens":8113,"total_tokens":11007}}}
`
)

func TestSpent(t *testing.T) {
	active := strings.Replace(answers, `"DONE"`, `"ACTIVE"`, 1)
	for name, c := range map[string]struct {
		printed string
		want    int64
	}{
		"at the end, as JSON":             {whole, 11072},
		"nothing yet":                     {"", 0},
		"before the first answer":         {begins, 0},
		"while it answers":                {begins + active, 0},
		"after an answer":                 {begins + active + answers, 10884},
		"after two":                       {begins + answers + saves, 11007},
		"an answer that is there twice":   {begins + answers + answers + saves, 11007},
		"at the end of a stream":          {begins + answers + saves + ends, 11007},
		"a stream that lacks a step":      {begins + saves + ends, 11007},
		"with a line half written":        {begins + answers + saves[:len(saves)/2], 10884},
		"without a line's end":            {strings.TrimSuffix(whole, "\n"), 11072},
		"with other lines":                {"Warning: \"usage\"\n\n" + begins + "{}\n[1]\n" + answers, 10884},
		"in another conversation":         {answers + strings.ReplaceAll(answers, "c3b66b04", "00000000"), 21768},
		"after one that reads much again": {begins + answers + saves + goesOn, 11289},
		"with less than nothing":          {`{"usage":{"total_tokens":-3}}`, 0},
		"in words":                        {"A git rebase takes tokens.\n", 0},
	} {
		if got, err := Spent(strings.NewReader(c.printed)); err != nil || got != c.want {
			t.Errorf("%s: %d, %v, want %d", name, got, err, c.want)
		}
	}
	broken := errors.New("broken")
	if _, err := Spent(iotest.ErrReader(broken)); !errors.Is(err, broken) {
		t.Errorf("what can't be read: %v", err)
	}
}
