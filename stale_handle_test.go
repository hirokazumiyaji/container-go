package container

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

const staleHandleUID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type staleHandleRunner struct {
	calls               [][]string
	replacementRunning  bool
	replacementFileData string
}

func (r *staleHandleRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, args)
	if args[0] == "version" {
		for _, a := range args {
			if strings.Contains(a, "json .") {
				return []byte(`{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0","Os":"linux"}}`), nil, nil
			}
		}
		return []byte("29.8.0"), nil, nil
	}
	if hasImmutableTarget(args, staleHandleUID) {
		return nil, nil, notFoundError(args)
	}

	switch args[0] {
	case "inspect":
		status := "running"
		if !r.replacementRunning {
			status = "exited"
		}
		return []byte(`[{"Id":"` + staleHandleUID + `","Name":"/replacement","State":{"Status":"` + status + `"},"Config":{"Image":"alpine"},"NetworkSettings":{"IPAddress":"172.17.0.2"}}]`), nil, nil
	case "exec":
		return []byte("replacement exec output"), nil, nil
	case "cp":
		// A name-targeted copy would operate on the replacement. This
		// makes the pre-fix behavior observable while the UID path fails.
		if len(args) == 3 && strings.Contains(args[1], ":") {
			if err := os.WriteFile(args[2], []byte(r.replacementFileData), 0o600); err != nil {
				return nil, nil, err
			}
		}
		return nil, nil, nil
	case "logs":
		return []byte("replacement logs"), nil, nil
	case "stop":
		r.replacementRunning = false
		return nil, nil, nil
	default:
		return nil, nil, nil
	}
}

func (r *staleHandleRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	out, errOut, err := r.Run(ctx, args...)
	return writeTestRunnerOutput(stdout, stderr, out, errOut, err)
}

func notFoundError(args []string) error {
	return &cli.CLIError{
		Binary:   "docker",
		Args:     args,
		ExitCode: 1,
		Stderr:   "Error response from daemon: No such container: " + staleHandleUID,
	}
}

func hasImmutableTarget(args []string, uid string) bool {
	for _, arg := range args {
		if arg == uid || strings.HasPrefix(arg, uid+":") {
			return true
		}
	}
	return false
}

func TestDockerHandleOperationsUseImmutableID(t *testing.T) {
	t.Parallel()
	r := &staleHandleRunner{
		replacementRunning:  true,
		replacementFileData: "replacement data",
	}
	ctr := &Container{
		id:     "replacement",
		runner: r,
		eng:    dockerEngine{},
		sync:   &lockPack{uid: staleHandleUID},
	}
	ctx := context.Background()

	if ctr.ID() != "replacement" {
		t.Fatalf("ID() = %q, want logical name", ctr.ID())
	}
	if _, err := ctr.State(ctx); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("State error = %v, want ErrContainerNotFound", err)
	}
	if _, _, err := ctr.Exec(ctx, []string{"true"}); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("Exec error = %v, want ErrContainerNotFound", err)
	}
	src := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(src, []byte("stale input"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ctr.CopyToContainer(ctx, src, "/tmp/stale-copy.txt"); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("CopyToContainer error = %v, want ErrContainerNotFound", err)
	}
	if _, err := ctr.CopyFileFromContainer(ctx, "/tmp/replacement.txt"); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("CopyFileFromContainer error = %v, want ErrContainerNotFound", err)
	}
	if _, err := ctr.Logs(ctx); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("Logs error = %v, want ErrContainerNotFound", err)
	}
	if _, err := ctr.LogsWithOptions(ctx, LogsOptions{Tail: 10}); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("LogsWithOptions error = %v, want ErrContainerNotFound", err)
	}
	if err := ctr.Stop(ctx, nil); !isNotFound(err) {
		t.Errorf("Stop error = %v, want backend not-found", err)
	}
	if _, err := ctr.ContainerIP(ctx); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("ContainerIP error = %v, want ErrContainerNotFound", err)
	}
	ctr.exposed = []portSpec{{Port: 80, Proto: "tcp"}}
	if _, err := ctr.Endpoint(ctx, "80/tcp"); !errors.Is(err, ErrContainerNotFound) {
		t.Errorf("Endpoint error = %v, want ErrContainerNotFound", err)
	}
	if tail, err := ctr.logTailWithError(ctx); tail != "" {
		t.Errorf("logTailWithError = %q, want empty for missing immutable target", tail)
	} else if err == nil {
		t.Error("logTailWithError = nil error for missing immutable target")
	}
	if err := ctr.Terminate(ctx); err != nil {
		t.Errorf("Terminate on missing immutable target = %v, want idempotent success", err)
	}
	if !r.replacementRunning {
		t.Error("stale handle changed the replacement state")
	}
	assertUIDTargets(t, r.calls, staleHandleUID)
}

// TestDockerFollowLogsUsesImmutableIDForTerminalError exercises the
// built-in asynchronous stream contract: Start returns before the CLI
// exits, and a terminal failure arrives as merged stderr followed by EOF.
func TestDockerFollowLogsUsesImmutableIDForTerminalError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stream regression uses a POSIX stub")
	}

	ctr := &Container{
		id:     "replacement",
		eng:    dockerEngine{},
		runner: &cli.ExecRunner{Binary: writeStaleFollowLogsStub(t)},
		sync:   &lockPack{uid: staleHandleUID},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := ctr.FollowLogs(ctx)
	if err != nil {
		t.Fatalf("FollowLogs start: %v", err)
	}
	defer stream.Close()
	_, readErr := io.ReadAll(stream)
	if !errors.Is(readErr, ErrContainerNotFound) {
		t.Fatalf("FollowLogs terminal read error = %v, want ErrContainerNotFound", readErr)
	}
	var cliErr *CLIError
	if !errors.As(readErr, &cliErr) {
		t.Fatalf("FollowLogs terminal read error = %v, want *CLIError", readErr)
	}
	if !strings.Contains(cliErr.Stderr, "No such container: "+staleHandleUID) {
		t.Errorf("terminal stream = %q, want immutable-ID command", cliErr.Stderr)
	}
	if !slices.Equal(cliErr.Args, []string{"logs", "--follow", staleHandleUID}) {
		t.Errorf("terminal args = %v, want logs --follow %s", cliErr.Args, staleHandleUID)
	}
	if strings.Contains(cliErr.Stderr, "replacement") {
		t.Errorf("terminal stream = %q, must not target the logical name", cliErr.Stderr)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("FollowLogs close: %v", err)
	}
}

func writeStaleFollowLogsStub(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
if [ "$1" = "version" ]; then
  printf '29.7\n'
  exit 0
fi
printf 'Error response from daemon: No such container: %s\n' "$3" >&2
exit 1
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertUIDTargets(t *testing.T, calls [][]string, uid string) {
	t.Helper()
	for _, call := range calls {
		if call[0] == "version" {
			continue
		}
		if !hasImmutableTarget(call, uid) {
			t.Errorf("operation args = %v, want target %s", call, uid)
		}
	}
}

func TestAppleHandleKeepsLogicalNameTarget(t *testing.T) {
	t.Parallel()
	runner := newTestRunner()
	ctr := &Container{
		id:       "apple-handle",
		creation: strings.Repeat("c", 16),
		eng:      appleEngine{},
		runner:   runner,
	}
	if got, err := ctr.verifiedOperationTarget(context.Background()); err != nil || got != "apple-handle" {
		t.Fatalf("verifiedOperationTarget() = %q, %v, want logical name", got, err)
	}
	if got := ctr.ID(); got != "apple-handle" {
		t.Fatalf("ID() = %q, want logical name", got)
	}
	if err := ctr.Stop(context.Background(), nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if call := runner.callWith("stop"); !slices.Equal(call, []string{"stop", "apple-handle"}) {
		t.Fatalf("stop args = %v, want logical name", call)
	}
}
