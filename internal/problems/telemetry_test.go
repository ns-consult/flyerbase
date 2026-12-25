package problems

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A go command in a new home starts a process that can put the home back
// after the check removed it, so the homes that checks make turn that off.
func TestChecksTurnGoTelemetryOff(t *testing.T) {
	env, err := Checker{}.testEnv(goEnvVars{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "env", "GOTELEMETRY")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go env: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "off" {
		t.Errorf("telemetry in a check's home is %q, want off", got)
	}
}
