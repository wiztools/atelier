//go:build unix

package main

// How the app starts the external tools it shells out to, on the platforms
// that have process groups: local ffmpeg, ffprobe, whisper, sips, and
// ImageMagick, EPUBCheck, and run_command. (command_other.go is the
// fallback where none exist.)

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// commandContext is exec.CommandContext for a tool that may start processes of
// its own — a launcher script, a shell wrapper, a build tool — and whose
// output the caller reads through pipes.
//
// exec's default cancellation kills the one process it started and then
// keeps reading those pipes until they close, which is not until every
// process that inherited them has exited: the orphan keeps the caller
// waiting for as long as it runs. A composition preview replaced mid-render
// stayed "running" for the length of a fake ffmpeg's sleep
// (TestCompositionRenderReplace), and epubcheck's launcher starting a JVM
// would hold a cancelled export the same way.
//
// So the tool gets a process group of its own, and a cancel or a timeout
// kills the group: the tool and everything it started, and the caller with
// them. SIGKILL is what exec's default sends, so nothing changes for a tool
// that is one process.
func commandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			// The group is already gone: the tool finished in the instant
			// the context ended, which is exec's own "already done" answer.
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}
