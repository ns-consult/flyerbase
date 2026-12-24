// Package quickstart holds the quickstart's rules, which the CLI gives a new
// project to start from.
package quickstart

import "embed"

// Rules holds the ruleset under rules/.
//
//go:embed rules
var Rules embed.FS
