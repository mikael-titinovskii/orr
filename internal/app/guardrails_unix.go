//go:build !windows

package app

import (
	"os/exec"
	"syscall"
)

// configureGuardrailsChild puts the sidecar in its own process group so a stop
// reaches any worker the Python process spawned, not only the parent.
func configureGuardrailsChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateGuardrailsChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
}

func killGuardrailsChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// stopGuardrailsProcess stops a sidecar this process did not start — a leftover
// from an earlier run that still holds the port. The sidecar runs in its own
// process group, so the signal reaches any worker it spawned; a pid that is not
// a group leader falls back to the process itself.
func stopGuardrailsProcess(pid int, force bool) {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	if err := syscall.Kill(-pid, signal); err != nil {
		_ = syscall.Kill(pid, signal)
	}
}
