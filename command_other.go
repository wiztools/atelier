//go:build !unix

package main

// How the app starts the external tools it shells out to, where there are no
// process groups to put them in. (command_unix.go is the real one.)

import (
	"context"
	"os/exec"
)

// commandContext has no process group to offer here, so a cancelled or
// timed-out command stops the process it started and nothing else: a tool
// that leaves a process behind holds the caller until that one exits.
func commandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, arg...)
}
