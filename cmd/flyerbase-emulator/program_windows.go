package main

import (
	"os/exec"
	"strconv"
)

func shell(command string) *exec.Cmd {
	return exec.Command("cmd", "/C", command)
}

// askToEnd does nothing: Windows has no signal for it that every program knows.
func askToEnd(*exec.Cmd) {}

func end(cmd *exec.Cmd) {
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
}
