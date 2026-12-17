// Command flyerbase is the placeholder entry point for the Flyerbase CLI.
// Services get their own directories under cmd/ as phase 1 lands.
package main

import (
	"fmt"
	"os"

	"github.com/ns-consult/flyerbase/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println(version.String())
		return
	}
	fmt.Fprintln(os.Stderr, "usage: flyerbase version")
	os.Exit(2)
}
