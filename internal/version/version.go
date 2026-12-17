// Package version reports the build version of Flyerbase binaries.
package version

import "runtime/debug"

// Version is set at build time with
//
//	-ldflags "-X github.com/ns-consult/flyerbase/internal/version.Version=v0.1.0"
//
// and falls back to the module version recorded by the Go toolchain.
var Version = ""

// String returns the version, or "dev" when none was recorded.
func String() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
