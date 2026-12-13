//go:build !unix

package parsedocker

import "os/exec"

// configureGroup is a no-op where process groups are unavailable; WaitDelay still bounds Wait.
func configureGroup(*exec.Cmd) {}
