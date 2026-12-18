package container

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

type reusePostCreateInspectFailureRunner struct {
	*fakeRunner
	inspectCalls int
	deleted      []string
}

func (r *reusePostCreateInspectFailureRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "inspect":
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.inspectCalls++
		n := r.inspectCalls
		r.mu.Unlock()
		if n == 1 {
			return nil, nil, &cli.CLIError{
				Binary: "docker", Args: args, ExitCode: 1,
				Stderr: `Error response from daemon: No such object: myctr`,
			}
		}
		return nil, nil, &cli.CLIError{
			Binary: "docker", Args: args, ExitCode: 1,
			Stderr: "inspect schema failure",
		}
	case "rm", "delete":
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.deleted = append(r.deleted, args[len(args)-1])
		r.mu.Unlock()
		return nil, nil, nil
	default:
		return r.fakeRunner.Run(ctx, args...)
	}
}

func TestReuseCreateInspectFailureDiscardsGeneration(t *testing.T) {
	base := newDockerTestRunner()
	base.imagePresent = true
	r := &reusePostCreateInspectFailureRunner{fakeRunner: base}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), withRunner(r), withEngine(dockerEngine{}))
	if err == nil || !strings.Contains(err.Error(), "inspect schema failure") {
		t.Fatalf("Run error = %v, want post-create inspect failure", err)
	}
	var cleanupErr *CleanupError
	if errors.As(err, &cleanupErr) {
		t.Fatalf("creation-side inspect failure reported a cleanup failure: %v", err)
	}
	uid := strings.Repeat("a", 64)
	if len(r.deleted) != 1 || r.deleted[0] != uid {
		t.Fatalf("deleted = %v, want generation discarded by immutable ID %s", r.deleted, uid)
	}
}
