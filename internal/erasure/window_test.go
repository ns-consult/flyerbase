package erasure

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/dispatch"
)

// Streams that keep copies of personal data the erasure job does not
// scrub must age out within the window (ADR-0014, section 3).
func TestStreamsAgeOutWithinTheWindow(t *testing.T) {
	for name, maxAge := range map[string]int64{
		"AGENTS": int64(agent.StreamConfig("acme", "dev", 1).MaxAge),
		"DLQ":    int64(dispatch.DeadLetterConfig("FB_ACME_DEV_DLQ", "fb.acme.dev.dlq", 1).MaxAge),
	} {
		if maxAge <= 0 || maxAge > int64(Window) {
			t.Errorf("%s keeps events for %v, want at most the %v window", name, maxAge, Window)
		}
	}
}
