package container

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// cleanupErrRunner makes the failed-create cleanup fail in a chosen way, so
// the returned error can be inspected. sequence names the subcommand that
// fails; empty means every delete succeeds.
type cleanupErrRunner struct {
	*fakeRunner
	failDelete   bool
	failInspect  bool
	inspectErr   error
	deleteErr    error
	deletedCalls int
}

func (r *cleanupErrRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "run":
		// Record the creation label the way the shared fake does, so the
		// inspect below echoes a generation the ownership check accepts.
		recordCreation(r.fakeRunner, args)
		// A failed create: the container exists but never started.
		return nil, nil, &cli.CLIError{Binary: "container", Args: args, ExitCode: 125, Stderr: "start failed"}
	case "inspect":
		r.mu.Lock()
		r.calls = append(r.calls, args)
		inspectErr := r.inspectErr
		failInspect := r.failInspect
		creation := r.creations[args[len(args)-1]]
		r.mu.Unlock()
		if failInspect {
			if inspectErr != nil {
				return nil, nil, inspectErr
			}
			return nil, nil, &cli.CLIError{Binary: "container", Args: args, ExitCode: 1, Stderr: "inspect failed"}
		}
		// Failed creates leave a created/stopped generation. A running
		// fixture would make identity-safe cleanup refuse deletion.
		name := args[len(args)-1]
		return []byte(`[{"id":` + quote(name) + `,"configuration":{"id":` + quote(name) +
			`,"image":{"reference":"redis:7-alpine"},"publishedPorts":[],"labels":{"com.github.hirokazumiyaji.container-go.reuse-config":"` + defaultReuseFingerprint + `",` +
			quote(managedLabel) + `:"true",` + quote(sessionLabel) + `:` + quote(sessionID()) + `,` +
			quote(creationLabel) + `:` + quote(creation) + `}},` +
			`"status":{"state":"created","networks":[]}}]`), nil, nil
	case "rm", "delete":
		r.mu.Lock()
		r.deletedCalls++
		deleteErr := r.deleteErr
		failDelete := r.failDelete
		r.mu.Unlock()
		if failDelete {
			if deleteErr != nil {
				return nil, nil, deleteErr
			}
			return nil, nil, &cli.CLIError{Binary: "container", Args: args, ExitCode: 1, Stderr: "daemon down"}
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}

// A cleanup failure must reach the caller. Before, the delete error was
// discarded and Run returned only the classified run error, so a leftover
// container was undetectable.
func TestFailedCreateCleanupErrorReachesCaller(t *testing.T) {
	deleteErr := &cli.CLIError{Binary: "container", Args: []string{"delete", "--force", "myctr"}, ExitCode: 1, Stderr: "daemon down"}
	r := &cleanupErrRunner{fakeRunner: newTestRunner(), failDelete: true, deleteErr: deleteErr}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run returned nil")
	}

	// The original operation error is still recoverable.
	if !strings.Contains(err.Error(), "start failed") {
		t.Errorf("err = %v, want the original run error", err)
	}
	// The cleanup failure is recoverable as a *CleanupError.
	var cleanupErr *CleanupError
	if !errors.As(err, &cleanupErr) {
		t.Fatalf("err = %v (%T), want a *CleanupError", err, err)
	}
	if cleanupErr.Container != "myctr" {
		t.Errorf("Container = %q, want the left-behind container name", cleanupErr.Container)
	}
	// Both causes stay individually recoverable with errors.As.
	var runErr *cli.CLIError
	if !errors.As(err, &runErr) {
		t.Errorf("the original CLIError is no longer in the chain: %v", err)
	}
	var cleanupCLI *cli.CLIError
	if !errors.As(cleanupErr.Err, &cleanupCLI) {
		t.Errorf("the cleanup CLIError is no longer in the chain: %v", cleanupErr.Err)
	}
}

// An already-absent container is an idempotent success, not a failure: there
// is nothing left to clean up.
func TestFailedCreateCleanupNotFoundIsSuccess(t *testing.T) {
	r := &cleanupErrRunner{
		fakeRunner:  newTestRunner(),
		failInspect: true,
		inspectErr: &cli.CLIError{
			Binary:   "container",
			Args:     []string{"inspect", "myctr"},
			ExitCode: 1,
			Stderr:   `Error: container not found: "myctr"`,
		},
	}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run returned nil")
	}
	var cleanupErr *CleanupError
	if errors.As(err, &cleanupErr) {
		t.Errorf("an absent container was reported as a cleanup failure: %v", err)
	}
}

// An inspect that succeeds but reports no container is proof of absence, so
// it must be an idempotent success. Reporting it as a leak is worse than the
// original silence: the caller is told about a container that is gone.
func TestFailedCreateEmptyInspectOutputIsNotAReport(t *testing.T) {
	r := &emptyInspectRunner{fakeRunner: newTestRunner()}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run returned nil")
	}
	var cleanupErr *CleanupError
	if errors.As(err, &cleanupErr) {
		t.Errorf("a provably absent container was reported as a leak: %v", err)
	}
	if r.deletedCalls != 0 {
		t.Errorf("deletedCalls = %d, want 0 for a container that is already gone", r.deletedCalls)
	}
}

// A container that cannot be inspected may still be running, so that is a
// failure rather than an assumption that it is gone.
func TestFailedCreateUninspectableIsReported(t *testing.T) {
	r := &cleanupErrRunner{fakeRunner: newTestRunner(), failInspect: true}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	var cleanupErr *CleanupError
	if !errors.As(err, &cleanupErr) {
		t.Fatalf("err = %v, want a *CleanupError for an uninspectable container", err)
	}
	if !strings.Contains(cleanupErr.Error(), "inspect") {
		t.Errorf("err = %v, want the inspect failure named", err)
	}
}

// A name conflict means a pre-existing container, not ours, so nothing is
// removed and nothing is reported.
func TestFailedCreateNameConflictIsNotACleanupFailure(t *testing.T) {
	r := &conflictRunner{fakeRunner: newTestRunner()}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run returned nil")
	}
	var cleanupErr *CleanupError
	if errors.As(err, &cleanupErr) {
		t.Errorf("a name conflict was reported as a cleanup failure: %v", err)
	}
	if r.deletedCalls != 0 {
		t.Errorf("deletedCalls = %d, want 0 for a pre-existing container", r.deletedCalls)
	}
}

// The reuse inspect/copy rollback must keep both errors recoverable, and must
// no longer discard the Terminate result.
func TestReuseRollbackPreservesBothErrors(t *testing.T) {
	copyErr := &cli.CLIError{Binary: "container", Args: []string{"cp"}, ExitCode: 1, Stderr: "reuse copy failed"}
	cleanupErr := &cli.CLIError{Binary: "container", Args: []string{"delete", "--force", "reuse-rollback"}, ExitCode: 1, Stderr: "daemon down"}
	r := &reuseRollbackCleanupRunner{
		fakeRunner: newTestRunner(),
		copyErr:    copyErr,
		deleteErr:  cleanupErr,
	}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("reuse-rollback"), WithReuse(), withRunner(r), withEngine(appleEngine{}),
		WithFiles(File{HostPath: writeTempFile(t), ContainerPath: "/tmp/in.txt"}))
	if err == nil {
		t.Fatal("Run returned nil")
	}
	if !strings.Contains(err.Error(), "reuse copy failed") {
		t.Errorf("err = %v, want the original copy error", err)
	}
	var got *CleanupError
	if !errors.As(err, &got) {
		t.Fatalf("err = %v, want a *CleanupError; the rollback discarded it", err)
	}
	if got.Container != "reuse-rollback" {
		t.Errorf("Container = %q, want the left-behind container name", got.Container)
	}
}

// StrictCleanup must report a teardown failure as a test failure rather than
// logging it, so a leak cannot hide behind a green run.
func TestStrictCleanupFailsOnTeardownError(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	ctr.runner = &cleanupErrRunner{fakeRunner: f, failDelete: true}

	rec := &fakeTB{TB: t}
	StrictCleanup(rec, ctr)
	rec.run()

	if !rec.errored {
		t.Error("StrictCleanup did not report the teardown failure")
	}
}

// Cleanup keeps its existing lenient behavior, so an unrelated backend
// problem does not turn an unrelated test red.
func TestCleanupStaysLenient(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	ctr.runner = &cleanupErrRunner{fakeRunner: f, failDelete: true}

	rec := &fakeTB{TB: t}
	Cleanup(rec, ctr)
	rec.run()

	if rec.errored {
		t.Error("Cleanup must not fail the test; use StrictCleanup for that")
	}
	if rec.logs == 0 {
		t.Error("Cleanup must still log the failure")
	}
}

// fakeTB records whether a cleanup called Errorf and how often it logged.
type fakeTB struct {
	testing.TB
	errored bool
	logs    int
	fns     []func()
}

func (f *fakeTB) Errorf(format string, args ...any) { f.errored = true }
func (f *fakeTB) Logf(format string, args ...any)   { f.logs++ }
func (f *fakeTB) Helper()                           {}
func (f *fakeTB) Cleanup(fn func())                 { f.fns = append(f.fns, fn) }

// run executes the registered cleanups, as testing would at test end.
func (f *fakeTB) run() {
	for _, fn := range f.fns {
		fn()
	}
}

// conflictRunner fails `run` with a name conflict.
type conflictRunner struct {
	*fakeRunner
	deletedCalls int
}

func (r *conflictRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "run":
		return nil, nil, &cli.CLIError{
			Args:     args,
			ExitCode: 125,
			Stderr:   `container with id myctr already exists`,
		}
	case "rm", "delete":
		r.deletedCalls++
	}
	return r.fakeRunner.Run(ctx, args...)
}

// reuseRollbackCleanupRunner fails the reuse copy and the subsequent delete,
// and reports a container that carries the reuse labels the adoption path
// requires.
type reuseRollbackCleanupRunner struct {
	*fakeRunner
	copyErr   error
	deleteErr error
	inspectNo int
}

func (r *reuseRollbackCleanupRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "inspect":
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.inspectNo++
		first := r.inspectNo == 1
		creation := r.creations[args[len(args)-1]]
		r.mu.Unlock()
		if first {
			// The adoption probe: not there yet, so a create follows.
			return nil, nil, &cli.CLIError{
				Binary: "container",
				Args:   args, ExitCode: 1,
				Stderr: `Error: container not found: "` + args[len(args)-1] + `"`,
			}
		}
		name := args[len(args)-1]
		// Stopped so identity-safe reuse rollback is allowed to delete.
		// Mirror the default fakeRunner inspect identity so post-create
		// image-identity checks (issue #115) succeed and the test can reach
		// the intended copy-failure path.
		platform := appleHostPlatform()
		platformParts := strings.Split(platform, "/")
		platformJSON := `{"os":` + quote(platformParts[0]) + `,"architecture":` + quote(platformParts[1]) + `}`
		variantDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		if strings.Contains(platformParts[1], "arm") {
			variantDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
		}
		if len(platformParts) == 3 {
			platformJSON = `{"os":` + quote(platformParts[0]) + `,"architecture":` + quote(platformParts[1]) + `,"variant":` + quote(platformParts[2]) + `}`
		}
		return []byte(`[{"id":` + quote(name) + `,"configuration":{"id":` + quote(name) +
			`,"image":{"reference":"docker.io/library/redis:7-alpine","descriptor":{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"variantDigest":` + quote(variantDigest) + `},` +
			`"platform":` + platformJSON + `,"publishedPorts":[],"labels":{"com.github.hirokazumiyaji.container-go.reuse-config":"` + defaultReuseFingerprint + `",` +
			quote(managedLabel) + `:"true",` + quote(sessionLabel) + `:` + quote(sessionID()) + `,` +
			quote(creationLabel) + `:` + quote(creation) + `,` + quote(reuseLabel) + `:"true"}},` +
			`"status":{"state":"stopped","networks":[]}}]`), nil, nil
	case "cp":
		if r.copyErr != nil {
			return nil, nil, r.copyErr
		}
	case "rm", "delete":
		if r.deleteErr != nil {
			return nil, nil, r.deleteErr
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}

func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// emptyInspectRunner fails the create and then answers a successful inspect
// with no containers, which is authoritative proof of absence.
type emptyInspectRunner struct {
	*fakeRunner
	deletedCalls int
}

func (r *emptyInspectRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "run":
		recordCreation(r.fakeRunner, args)
		return nil, nil, &cli.CLIError{Args: args, ExitCode: 125, Stderr: "start failed"}
	case "inspect":
		// Exit 0 with an empty result: the daemon answered, and the answer
		// does not contain the container.
		return []byte("[]"), nil, nil
	case "rm", "delete":
		r.deletedCalls++
	}
	return r.fakeRunner.Run(ctx, args...)
}

// recordCreation captures the creation generation from a run invocation, as
// the shared fake does, so a later inspect reports a matching label.
func recordCreation(f *fakeRunner, args []string) {
	name := ""
	creation := ""
	for i, a := range args {
		switch {
		case a == "--name" && i+1 < len(args):
			name = args[i+1]
		case a == "--label" && i+1 < len(args):
			key, value, ok := strings.Cut(args[i+1], "=")
			if ok && key == creationLabel {
				creation = value
			}
		}
	}
	if name == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creations == nil {
		f.creations = map[string]string{}
	}
	f.creations[name] = creation
}

func writeTempFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(path, []byte("in"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A cleanup failure without a recorded cause is still a valid value to render
// and classify. Before this, Error dereferenced the nil Err and panicked.
func TestCleanupErrorWithoutCause(t *testing.T) {
	t.Parallel()
	err := &CleanupError{Container: "myctr"}
	if got := err.Error(); !strings.Contains(got, "myctr") || !strings.Contains(got, ErrCleanupFailed.Error()) {
		t.Fatalf("Error() = %q, want container and cleanup-failure wording", got)
	}
	if !errors.Is(err, ErrCleanupFailed) {
		t.Fatalf("errors.Is(ErrCleanupFailed) = false for %v", err)
	}
	var got *CleanupError
	if !errors.As(err, &got) || got != err {
		t.Fatalf("errors.As(CleanupError) = %#v, want the original value", got)
	}
}

// ErrCleanupFailed classifies every CleanupError while the underlying removal
// failure and the operation error stay reachable.
func TestCleanupErrorMatchesSentinelAndCause(t *testing.T) {
	t.Parallel()
	cleanupErr := errors.New("delete failed")
	cleanup := &CleanupError{Container: "myctr", Err: cleanupErr}
	err := errors.Join(errors.New("operation failed"), cleanup)
	if !errors.Is(err, ErrCleanupFailed) {
		t.Fatalf("errors.Is(ErrCleanupFailed) = false for %v", err)
	}
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("errors.Is(cleanup cause) = false for %v", err)
	}
	// Is classifies the sentinel without changing the historical Unwrap
	// result that callers inspecting the chain directly may rely on.
	if got := errors.Unwrap(cleanup); got != cleanupErr { //nolint:errorlint // pins the exact Unwrap result, not errors.Is
		t.Fatalf("errors.Unwrap(cleanup) = %v, want the cleanup cause", got)
	}
}

func TestNilCleanupError(t *testing.T) {
	t.Parallel()
	var err *CleanupError
	if got := err.Error(); got != "<nil>" {
		t.Fatalf("nil CleanupError.Error() = %q, want <nil>", got)
	}
	if errors.Unwrap(err) != nil {
		t.Fatalf("nil CleanupError.Unwrap() = %v, want nil", errors.Unwrap(err))
	}
}

// reuseDeleteFailRunner fails only the reuse-generation teardown delete, so a
// post-ready failure reaches cleanupReuseCreate.
type reuseDeleteFailRunner struct {
	*reuseCreateRunner
	deleteErr error
}

func (r *reuseDeleteFailRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "delete" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return nil, nil, r.deleteErr
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

// A reuse generation whose creation could not be completed must follow the
// rollback contract: CONTAINERGO_KEEP=1 leaves it in place, and a failed
// removal is a *CleanupError instead of flattened text.
func TestReuseCreateCleanupHonorsKeepAndCleanupError(t *testing.T) {
	deleteErr := &cli.CLIError{Binary: "container", Args: []string{"delete", "--force", "myctr"}, ExitCode: 1, Stderr: "daemon down"}
	tests := []struct {
		name        string
		keep        string
		wantDelete  bool
		wantCleanup bool
	}{
		{name: "default reports a cleanup failure", keep: "", wantDelete: true, wantCleanup: true},
		{name: "keep leaves the generation", keep: "1", wantDelete: false, wantCleanup: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONTAINERGO_KEEP", tc.keep)
			base := newReuseCreateRunner()
			r := &reuseDeleteFailRunner{reuseCreateRunner: base, deleteErr: deleteErr}
			sentinel := errors.New("initialization failed")

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), WithReuse(), withRunner(r), withEngine(appleEngine{}),
				WithPostReadyHook(func(context.Context, *Container) error { return sentinel }))
			if ctr != nil {
				t.Fatalf("Run returned handle %v after hook failure", ctr)
			}
			if err == nil {
				t.Fatal("Run returned nil after hook failure")
			}
			if !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want the hook error", err)
			}
			if got := r.callWith("delete") != nil; got != tc.wantDelete {
				t.Fatalf("delete issued = %v, want %v", got, tc.wantDelete)
			}
			var cleanupErr *CleanupError
			if got := errors.As(err, &cleanupErr); got != tc.wantCleanup {
				t.Fatalf("errors.As(*CleanupError) = %v, want %v (err = %v)", got, tc.wantCleanup, err)
			}
			if tc.wantCleanup && !errors.Is(err, ErrCleanupFailed) {
				t.Fatalf("errors.Is(ErrCleanupFailed) = false for %v", err)
			}
		})
	}
}
