//go:build aix

package container

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

func TestKillReaperProcessKillsDirectChild(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	killReaperProcess(cmd)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("reaper process did not exit after direct kill")
	}
}
