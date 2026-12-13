//go:build !unix

package main

import "os/exec"

// configureGroup is a no-op where process groups are unavailable.
func configureGroup(*exec.Cmd) {}

// killGroup kills the child process itself where groups are unavailable.
func killGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
