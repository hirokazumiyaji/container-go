//go:build !windows && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !illumos

package container

import "os/exec"

// These targets have no process-group and stopped-state primitives in
// internal/cli. The reaper still runs, but teardown kills only the direct
// child, matching the direct-child fallback other Unix targets use.
func configureReaperProcess(*exec.Cmd) {}

type reaperJob struct{}

func attachReaperJob(*exec.Cmd) reaperJob { return reaperJob{} }

func (j *reaperJob) terminate() {}

func (j *reaperJob) close() {}

func killReaperProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
