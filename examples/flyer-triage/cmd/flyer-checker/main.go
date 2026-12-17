// Command flyer-checker runs the flyer triage checker agent: the platform
// runtime plus the demo's calendar.conflicts tool. See ../../README.md.
package main

import (
	flyertriage "github.com/ns-consult/flyerbase/examples/flyer-triage"
	"github.com/ns-consult/flyerbase/internal/agent"
)

func main() {
	agent.Main(agent.Custom{"calendar.conflicts": flyertriage.ConflictsTool()})
}
