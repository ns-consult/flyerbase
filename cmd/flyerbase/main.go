// Command flyerbase is the Flyerbase CLI.
package main

import (
	"fmt"
	"os"

	"github.com/ns-consult/flyerbase/internal/version"
)

const usage = `usage: flyerbase <command>

  version     print the version
  rollout     start, watch, resume and abort rollouts (flyerbase rollout -h)
  projection  rebuild, compare, switch and drop projection generations (flyerbase projection -h)`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Println(version.String())
	case "rollout":
		if err := rolloutCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase rollout:", err)
			os.Exit(1)
		}
	case "projection":
		if err := projectionCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase projection:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
}
