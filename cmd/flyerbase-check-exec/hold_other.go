//go:build !linux

package main

import "errors"

// hold is for Linux, where the pods run.
func hold(uint64, uint64) error { return errors.New("only Linux has such limits") }
