//go:build !linux

package pgconnect

import "syscall"

// endWhenSilent does nothing: the services run on Linux, and only the CLI elsewhere.
func endWhenSilent(string, string, syscall.RawConn) error { return nil }
