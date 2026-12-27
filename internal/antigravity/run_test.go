package antigravity

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// What version 1.6.4 printed on 2026-12-26, with a script for its model. The list of its
// tools and all times are cut out.
const (
	// The first command stays in the sandbox. The second one was to run outside of it,
	// which nobody was there to allow.
	runBegins = `{"event":"init","conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","init":{"cwd":"/tmp/w","permission_mode":"auto"}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":0,"state":"DONE","step_type":"user_input"}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":1,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":900,"output_tokens":20,"thinking_tokens":0,"cache_read_tokens":100,"total_tokens":920}}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo in the box"}}}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"echo in the box"},"output":"Command exited with code 0.\n\nCommand output:\nin the box\r\n"}}}
`
	runAsks = `{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":4,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"curl https://example.com"}}}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"curl https://example.com"}}}}
`
	runStops = `{"event":"result","result":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","status":"SUCCESS","response":"","num_turns":1,"usage":{"input_tokens":1800,"output_tokens":40,"thinking_tokens":0,"cache_read_tokens":200,"total_tokens":1840},"denied_actions":[{"action":"unsandboxed","display_name":"Bash"}]}}
`
	runAnswers = `{"event":"result","result":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","status":"SUCCESS","response":"After the resume.\n","num_turns":2,"usage":{"input_tokens":2700,"output_tokens":60,"thinking_tokens":0,"cache_read_tokens":300,"total_tokens":2760}}}
`
	// A rule of the person's keeps the agent from this one, which goes on.
	runDenied = `{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git push"}}}}
{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":2,"state":"ERROR","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"git push"},"error":{"type":"TOOL_ERROR","message":"permission check failed for command \"git push\": Permission denied for command(git push). Matches user-configured deny rule."}}}}
`
	// This one just doesn't work.
	runFails = `{"event":"step_update","step_update":{"conversation_id":"5592fbce-a0f8-4304-8fb0-14944276ff20","step_index":9,"state":"ERROR","step_type":"tool","tool_name":"view_file","tool_info":{"name":"view_file","parameters":{},"error":{"type":"TOOL_ERROR","message":"no such file"}}}}
`
	runNoModel = `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"invalid model selection (--model \"no-such-model\" --effort \"\"): model no-such-model is not recognized as a known model or custom model in settings\nAvailable models:\n  Gemini 4 Neon (High)","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"finished_reason":"error"}}
`
)

func TestRead(t *testing.T) {
	const id = "5592fbce-a0f8-4304-8fb0-14944276ff20"
	curl, push := Step{Tool: "run_command", Command: "curl https://example.com"}, Step{Tool: "run_command", Command: "git push"}
	for name, c := range map[string]struct {
		printed string
		want    Run
	}{
		"nothing yet":               {"", Run{}},
		"at work":                   {runBegins + runAsks, Run{Conversation: id}},
		"it needed somebody's yes":  {runBegins + runAsks + runStops, Run{Conversation: id, Refused: []Step{curl}, Stopped: true}},
		"with a line half written":  {runBegins + runAsks + runStops[:len(runStops)-9], Run{Conversation: id}},
		"without a line's end":      {runBegins + runAsks + strings.TrimSpace(runStops), Run{Conversation: id, Refused: []Step{curl}, Stopped: true}},
		"it answered":               {runBegins + runAnswers, Run{Conversation: id, Said: "After the resume.\n"}},
		"a rule denied it":          {runBegins + runDenied + runAnswers, Run{Conversation: id, Said: "After the resume.\n", Refused: []Step{push}}},
		"both":                      {runBegins + runDenied + runAsks + runStops, Run{Conversation: id, Refused: []Step{push, curl}, Stopped: true}},
		"a step failed":             {runBegins + runFails + runAnswers, Run{Conversation: id, Said: "After the resume.\n"}},
		"the step isn't told":       {strings.SplitAfter(runBegins, "\n")[0] + runStops, Run{Conversation: id, Refused: []Step{{Tool: "Bash"}}, Stopped: true}},
		"it couldn't begin":         {runNoModel, Run{Failed: "invalid model selection (--model \"no-such-model\" --effort \"\"): model no-such-model is not recognized as a known model or custom model in settings\nAvailable models:\n  Gemini 4 Neon (High)"}},
		"in words":                  {"After the resume.\n", Run{}},
		"with something else in it": {"Warning\n" + runBegins + "[1]\n\n" + runAnswers, Run{Conversation: id, Said: "After the resume.\n"}},
	} {
		if got, err := Read(strings.NewReader(c.printed)); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %v\nwant %+v", name, got, err, c.want)
		}
	}
	broken := errors.New("broken")
	if _, err := Read(iotest.ErrReader(broken)); !errors.Is(err, broken) {
		t.Errorf("what can't be read: %v", err)
	}
}
