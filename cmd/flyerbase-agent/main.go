// Command flyerbase-agent runs one agent revision with the platform tools.
// See docs/agents.md.
//
//	flyerbase-agent -agent /etc/flyerbase/agent/agent.yaml ...
//	flyerbase-agent revision agent.yaml   prints the agent's revision
package main

import "github.com/ns-consult/flyerbase/internal/agent"

func main() { agent.Main(nil) }
