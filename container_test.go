package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
	"github.com/hirokazumiyaji/container-go/internal/integrationtest"
)

func TestMain(m *testing.M) {
	// The developer's shell must not redirect fixture-backed tests to
	// another backend; tests opting in use t.Setenv.
	//
	// Record the value before clearing it: a preflight still has to honor an
	// explicit selection, and a typo must be reported rather than silently
	// ignored. REQUIRE_BACKEND is left alone, because it is CI's signal that
	// a missing backend must fail rather than skip.
	//
	// Everything that decides which backend to run must read the recorded
	// value (integrationtest.SelectedBackend), not the environment: the
	// unset below runs before any test, so an os.Getenv in a skip guard
	// would always see "" and never skip. That is what made
	// `make integration CONTAINERGO_BACKEND=docker` run the Apple
	// scenarios too. The unit tests that depend on the library's own
	// detection pin the engine explicitly instead of relying on the
	// environment being absent.
	integrationtest.SetSelectedBackend(os.Getenv("CONTAINERGO_BACKEND"))
	os.Unsetenv("CONTAINERGO_BACKEND")
	os.Unsetenv(defaultPlatformEnv)
	os.Unsetenv("CONTAINERGO_KEEP")
	os.Unsetenv("CONTAINERGO_REAPER_BUDGET_SECONDS")
	os.Unsetenv("CONTAINERGO_REAPER_PARALLEL")
	// Keep the name lock out of the developer's cache directory so unit
	// tests cannot depend on (or disturb) the host's cache permissions. A
	// test that isolates its own lock directory passes the override on to
	// its helper processes, so do not replace a value that is already set.
	// The directory is left for the OS to clean up: a reaper drains its
	// entries after this process exits, and it needs the directory then.
	if os.Getenv("CONTAINERGO_LOCK_DIR") == "" {
		lockDir, err := os.MkdirTemp("", "container-go-test-locks-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Setenv("CONTAINERGO_LOCK_DIR", lockDir)
	}
	// Keep reaper diagnostics out of the developer's cache directory too. A
	// test that checks the default destination clears the override and
	// isolates os.UserCacheDir itself.
	if os.Getenv("CONTAINERGO_REAPER_LOG") == "" {
		reaperLogDir, err := os.MkdirTemp("", "container-go-test-reaper-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Setenv("CONTAINERGO_REAPER_LOG", filepath.Join(reaperLogDir, "reaper.log"))
	}
	os.Exit(m.Run())
}

// fakeRunner records CLI calls and replays canned results.
type fakeRunner struct {
	mu                    sync.Mutex
	calls                 [][]string
	binary                string
	envFiles              []string // contents of --env-file captured at call time
	inspectJSON           string
	contextJSON           string
	inspectResponses      []string // sequential inspect bodies for refresh tests
	inspectCalls          int
	failPrefix            string // fail calls whose first arg matches
	failStderr            string
	failInspectAfter      int // allow this many matching calls before failing (0 fails all)
	containerInspectCalls int
	systemUp              bool

	imagePresent bool // image in the local store (image inspect/pull)
	pullCalls    int
	runPlatform  string
	creations    map[string]string // container name -> creation generation from run args
	env          []string
}

func (f *fakeRunner) ExternalEnv() []string {
	return f.env
}

func (f *fakeRunner) binaryName() string {
	if f.binary == "" {
		return "container"
	}
	return f.binary
}

func (f *fakeRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	for i, a := range args {
		if a == "--env-file" && i+1 < len(args) {
			data, err := os.ReadFile(args[i+1])
			if err != nil {
				return nil, nil, fmt.Errorf("read env-file: %w", err)
			}
			f.envFiles = append(f.envFiles, string(data))
		}
	}
	if args[0] == "system" {
		if f.systemUp {
			return []byte("running"), nil, nil
		}
		return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: "XPC connection error"}
	}
	if args[0] == "version" || args[0] == "info" {
		if f.systemUp {
			if len(args) > 2 && args[1] == "--format" {
				switch args[2] {
				case "{{json .}}":
					return []byte(defaultTestDockerVersion), nil, nil
				case "{{.Server.Os}}":
					return []byte("linux\n"), nil, nil
				}
			}
			return []byte("ok"), nil, nil
		}
		return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: "Cannot connect to the Docker daemon"}
	}
	if args[0] == "context" {
		if f.failPrefix == "context" {
			return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: f.failStderr}
		}
		if f.contextJSON != "" {
			return []byte(f.contextJSON), nil, nil
		}
		name := "default"
		if len(args) > 2 {
			// `context inspect [--] <context>`: the name is the last
			// positional argument; a separator or option is not a name.
			if last := args[len(args)-1]; last != "--" && !strings.HasPrefix(last, "-") {
				name = last
			}
		}
		if name == "nonexistent" {
			return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: fmt.Sprintf("context %q: context not found", name)}
		}
		return []byte(fmt.Sprintf(`[{"Name":%q,"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`, name)), nil, nil
	}
	// Image handling for both backends: docker inspects via
	// `image inspect` and pulls via `pull`; apple uses
	// `image inspect` / `image pull`.
	if args[0] == "image" && len(args) > 1 && args[1] == "inspect" {
		if !f.systemUp {
			return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: "XPC connection error"}
		}
		if f.imagePresent {
			target := args[len(args)-1]
			digest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			if d := domain.ImageDigest(target); d != "" {
				digest = d
			}
			repo := domain.StripImageDigest(target)
			return []byte(fmt.Sprintf(`[{"Id":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","RepoDigests":[%q],"reference":%q,"descriptor":{"digest":%q},"variants":[{"platform":{"os":"linux","architecture":"amd64"},"digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},{"platform":{"os":"linux","architecture":"arm64","variant":"v8"},"digest":"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}]}]`, repo+"@"+digest, repo, digest)), nil, nil
		}
		// The message carries both backends' verified not-found lines
		// so one fake serves the Docker and Apple classifiers.
		return nil, nil, &cli.CLIError{
			Binary:   f.binaryName(),
			Args:     args,
			ExitCode: 1,
			Stderr:   "image not found: redis:7-alpine\nError response from daemon: No such image: redis:7-alpine",
		}
	}
	if (args[0] == "image" && len(args) > 1 && args[1] == "pull") || args[0] == "pull" {
		if !f.systemUp {
			return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: "XPC connection error"}
		}
		f.imagePresent = true
		f.pullCalls++
		return nil, nil, nil
	}
	if f.failPrefix != "" && args[0] == f.failPrefix &&
		(args[0] != "inspect" || f.failInspectAfter == 0 || f.containerInspectCalls >= f.failInspectAfter) {
		stderr := f.failStderr
		if stderr == "" {
			stderr = "injected failure"
		}
		return nil, nil, &cli.CLIError{Binary: f.binaryName(), Args: args, ExitCode: 1, Stderr: stderr}
	}
	if args[0] == "inspect" {
		f.containerInspectCalls++
	}
	switch args[0] {
	case "run":
		f.runPlatform = ""
		for i, a := range args {
			if a == "--platform" && i+1 < len(args) {
				f.runPlatform = args[i+1]
			}
			if a == "--label" && i+1 < len(args) {
				if v, ok := strings.CutPrefix(args[i+1], creationLabel+"="); ok {
					name := ""
					for j, b := range args {
						if b == "--name" && j+1 < len(args) {
							name = args[j+1]
						}
					}
					if name != "" {
						if f.creations == nil {
							f.creations = map[string]string{}
						}
						f.creations[name] = v
					}
				}
			}
		}
		return []byte(strings.Repeat("a", 64) + "\n"), nil, nil
	case "inspect":
		if len(f.inspectResponses) > 0 {
			n := f.inspectCalls
			f.inspectCalls++
			if n >= len(f.inspectResponses) {
				n = len(f.inspectResponses) - 1
			}
			return []byte(f.inspectResponses[n]), nil, nil
		}
		json := f.inspectJSON
		if json == "" {
			// Answer for whatever id was asked, echoing back the
			// creation generation captured at run time so
			// generation-verified deletes succeed.
			name := args[len(args)-1]
			platform := f.runPlatform
			if platform == "" {
				platform = appleHostPlatform()
			}
			platformParts := strings.Split(platform, "/")
			platformJSON := fmt.Sprintf(`{"os": %q, "architecture": %q}`, platformParts[0], platformParts[1])
			variantDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
			if strings.Contains(platformParts[1], "arm") || platformParts[1] == "aarch64" {
				variantDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
			}
			if len(platformParts) == 3 {
				platformJSON = fmt.Sprintf(`{"os": %q, "architecture": %q, "variant": %q}`, platformParts[0], platformParts[1], platformParts[2])
			}
			json = fmt.Sprintf(`[
  {
    "id": %q,
    "configuration": {
      "id": %q,
      "image": {"reference": "docker.io/library/redis:7-alpine", "descriptor": {"digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, "variantDigest": %q},
      "platform": %s,
      "publishedPorts": [],
      "labels": {"com.github.hirokazumiyaji.container-go": "true", "com.github.hirokazumiyaji.container-go.session": %q, "com.github.hirokazumiyaji.container-go.creation": %q, "com.github.hirokazumiyaji.container-go.reuse": "true", "com.github.hirokazumiyaji.container-go.reuse-config": "`+defaultReuseFingerprint+`"}
    },
    "status": {
      "state": "running",
      "networks": [{"ipv4Address": "192.168.64.3/24", "network": "default"}]
    }
  }
]`, name, name, variantDigest, platformJSON, sessionID(), f.creations[name])
		}
		return []byte(json), nil, nil
	case "rm":
		return []byte(args[len(args)-1] + "\n"), nil, nil
	default:
		return nil, nil, nil
	}
}

func (f *fakeRunner) callWith(subcommand string) []string {
	for _, c := range f.calls {
		if c[0] == subcommand {
			return c
		}
	}
	return nil
}

// recordCall appends a call under the runner lock so a background attach
// stream cannot race the test's assertions.
func (f *fakeRunner) recordCall(args []string) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
}

// lockedCallWith returns the first call for subcommand under the runner lock,
// for assertions that run while a background stream may still be recording.
func (f *fakeRunner) lockedCallWith(subcommand string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callWith(subcommand)
}

func newTestRunner() *fakeRunner {
	return &fakeRunner{systemUp: true, binary: "container"}
}

func newDockerTestRunner() *fakeRunner {
	f := newTestRunner()
	f.binary = "docker"
	return f
}

func runTestContainer(t *testing.T, f cli.Runner, opts ...Option) *Container {
	t.Helper()
	// Pin the apple engine so a CONTAINERGO_BACKEND in the developer's
	// environment cannot redirect the apple-shaped fixtures.
	opts = append([]Option{WithName("myctr"), withRunner(f), withEngine(appleEngine{})}, opts...)
	ctr, err := Run(context.Background(), "redis:7-alpine", opts...)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return ctr
}

func TestRunInvokesRunDetachedWithImage(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	runCall := f.callWith("run")
	if runCall == nil {
		t.Fatal("no `run` call recorded")
	}
	if !slices.Contains(runCall, "--detach") {
		t.Errorf("run call missing --detach: %v", runCall)
	}
	if !strings.HasPrefix(runCall[len(runCall)-1], "redis:7-alpine@") {
		t.Errorf("run image is not digest-pinned: %v", runCall)
	}
	if ctr.ID() != "myctr" {
		t.Errorf("ID = %q", ctr.ID())
	}
}

func TestRunAppendsCmdAfterImage(t *testing.T) {
	f := newTestRunner()
	runTestContainer(t, f, WithCmd("redis-server", "--appendonly", "yes"))

	runCall := f.callWith("run")
	i := -1
	for j, arg := range runCall {
		if strings.HasPrefix(arg, "redis:7-alpine@") {
			i = j
			break
		}
	}
	if i < 0 || !slices.Equal(runCall[i+1:], []string{"redis-server", "--appendonly", "yes"}) {
		t.Errorf("cmd not after pinned image: %v", runCall)
	}
}

func TestRunGeneratesNameWhenUnset(t *testing.T) {
	f := newTestRunner()
	f.inspectJSON = "" // ignored; we only check the arg
	ctr, err := Run(context.Background(), "redis:7-alpine", withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.HasPrefix(ctr.ID(), "containergo-") {
		t.Errorf("generated name = %q, want containergo- prefix", ctr.ID())
	}
	ctr2, err := Run(context.Background(), "redis:7-alpine", withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctr.ID() == ctr2.ID() {
		t.Error("two generated names are identical")
	}
}

func TestRunRejectsInvalidNameBeforeCLICall(t *testing.T) {
	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine", WithName("bad name; rm -rf /"), withRunner(f))
	if err == nil {
		t.Fatal("want error for invalid name")
	}
	if len(f.calls) != 0 {
		t.Errorf("CLI was called despite invalid name: %v", f.calls)
	}
}

func TestRunAddsSessionLabels(t *testing.T) {
	f := newTestRunner()
	runTestContainer(t, f)

	runCall := f.callWith("run")
	joined := strings.Join(runCall, " ")
	if !strings.Contains(joined, "--label com.github.hirokazumiyaji.container-go=true") {
		t.Errorf("missing managed label: %v", runCall)
	}
	if !strings.Contains(joined, "--label com.github.hirokazumiyaji.container-go.session=") {
		t.Errorf("missing session label: %v", runCall)
	}
}

func TestRunRejectsInvalidLabelKey(t *testing.T) {
	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithLabels(map[string]string{"Invalid_Key": "v"}), withRunner(f))
	if err == nil {
		t.Fatal("want error for invalid label key")
	}
	if len(f.calls) != 0 {
		t.Errorf("CLI was called despite invalid label: %v", f.calls)
	}
}

func TestRunPassesEnvViaEnvFileNotArgv(t *testing.T) {
	isolateEnvFileRoot(t)
	f := newTestRunner()
	runTestContainer(t, f, WithEnv(map[string]string{"PASSWORD": "s3cret"}))

	runCall := f.callWith("run")
	if slices.Contains(runCall, "--env") {
		t.Errorf("env passed via argv: %v", runCall)
	}
	if len(f.envFiles) != 1 {
		t.Fatalf("env file captures = %d, want 1", len(f.envFiles))
	}
	if !strings.Contains(f.envFiles[0], "PASSWORD=s3cret\n") {
		t.Errorf("env-file content = %q", f.envFiles[0])
	}
}

func TestRunRemovesEnvFileAfterStart(t *testing.T) {
	isolateEnvFileRoot(t)
	f := newTestRunner()
	runTestContainer(t, f, WithEnv(map[string]string{"A": "1"}))

	runCall := f.callWith("run")
	i := slices.Index(runCall, "--env-file")
	if i < 0 {
		t.Fatal("--env-file not passed")
	}
	if _, err := os.Stat(runCall[i+1]); !os.IsNotExist(err) {
		t.Errorf("env-file still exists after Run: %v", err)
	}
}

func TestRunRejectsInvalidEnvKey(t *testing.T) {
	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithEnv(map[string]string{"A=B": "v"}), withRunner(f))
	if err == nil {
		t.Fatal("want error for env key containing '='")
	}
	_, err = Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithEnv(map[string]string{"A": "line1\nline2"}), withRunner(f))
	if err == nil {
		t.Fatal("want error for env value containing newline")
	}
}

func TestRunPassesResourceAndProcessFlags(t *testing.T) {
	f := newTestRunner()
	runTestContainer(t, f,
		WithCPUs(2), WithMemory("512M"), WithUser("nobody"),
		WithWorkDir("/work"), WithNetwork("mynet"), WithPlatform("linux/amd64"),
		WithEntrypoint("/entry.sh"))

	joined := strings.Join(f.callWith("run"), " ")
	for _, want := range []string{
		"--cpus 2", "--memory 512M", "--user nobody",
		"--workdir /work", "--network mynet", "--platform linux/amd64",
		"--entrypoint /entry.sh",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("run args missing %q: %s", want, joined)
		}
	}
}

func TestRunPassesMounts(t *testing.T) {
	f := newTestRunner()
	source := filepath.Join(t.TempDir(), "host", "data")
	runTestContainer(t, f,
		WithMounts(
			Mount{Type: MountBind, Source: source, Target: "/data", ReadOnly: true},
			Mount{Type: MountTmpfs, Target: "/scratch"},
		))

	runCall := f.callWith("run")
	wantBind := "type=bind,source=" + source + ",target=/data,readonly"
	if !slices.Contains(runCall, wantBind) {
		t.Errorf("bind mount argv missing %q: %v", wantBind, runCall)
	}
	joined := strings.Join(runCall, " ")
	if !strings.Contains(joined, "--mount type=tmpfs,target=/scratch") {
		t.Errorf("tmpfs mount missing: %s", joined)
	}
}

func TestRunRejectsMountWithComma(t *testing.T) {
	f := newTestRunner()
	source := filepath.Join(t.TempDir(), "a,b")
	_, err := Run(context.Background(), "redis:7-alpine", WithName("myctr"),
		WithMounts(Mount{Type: MountBind, Source: source, Target: "/data"}), withRunner(f))
	if err == nil {
		t.Fatal("want error for comma in mount source")
	}
}

func TestRunRejectsRelativeBindMountSource(t *testing.T) {
	f := newTestRunner()
	source := filepath.Join("relative", "data")
	_, err := Run(context.Background(), "redis:7-alpine", WithName("myctr"),
		WithMounts(Mount{Type: MountBind, Source: source, Target: "/data"}), withRunner(f))
	if err == nil {
		t.Fatal("want error for relative bind mount source")
	}
	if !strings.Contains(err.Error(), "absolute host path") {
		t.Errorf("error = %q, want absolute host path error", err)
	}
	if f.callWith("run") != nil {
		t.Errorf("run must not be issued: %v", f.callWith("run"))
	}
}

func TestRunSucceedsWithoutInitialInspect(t *testing.T) {
	f := newTestRunner()
	f.failPrefix = "inspect"
	f.failInspectAfter = 1
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.containerInspectCalls != 1 {
		t.Errorf("container inspect calls during Run = %d, want one post-create verification: %v", f.containerInspectCalls, f.calls)
	}
	if f.callWith("delete") != nil {
		t.Errorf("unexpected delete during Run: %v", f.calls)
	}
	if _, err := ctr.State(context.Background()); err == nil {
		t.Fatal("want error when first inspect fails after Run")
	}
}

func TestRunReportsSystemNotRunning(t *testing.T) {
	f := &fakeRunner{systemUp: false, failPrefix: "run"}
	_, err := Run(context.Background(), "redis:7-alpine", WithName("myctr"), withRunner(f), withEngine(appleEngine{}))
	if !errors.Is(err, ErrSystemNotRunning) {
		t.Fatalf("error = %v, want ErrSystemNotRunning", err)
	}
}

func TestStopPassesTimeout(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	d := 10 * time.Second
	if err := ctr.Stop(context.Background(), &d); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stop := f.callWith("stop")
	joined := strings.Join(stop, " ")
	if !strings.Contains(joined, "--time 10") || !slices.Contains(stop, "myctr") {
		t.Errorf("stop call = %v", stop)
	}
}

func TestTerminateIsIdempotent(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}

	// Second terminate: CLI reports not found; still success.
	f.failPrefix = "delete"
	f.calls = nil
	ferr := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"delete", "--force", "myctr"},
		ExitCode: 1,
		Stderr:   `Error: internalError: "failed to delete container" (cause: "notFound: "container with ID myctr not found"")`,
	}
	f2 := &notFoundRunner{inner: f, err: ferr}
	ctr.runner = f2
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Errorf("Terminate on missing container = %v, want nil", err)
	}
}

type notFoundRunner struct {
	inner *fakeRunner
	err   error
}

func (n *notFoundRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "delete" {
		return nil, nil, n.err
	}
	return n.inner.Run(ctx, args...)
}

func TestStateReturnsFreshState(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	st, err := ctr.State(context.Background())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st != StateRunning {
		t.Errorf("State = %q, want %q", st, StateRunning)
	}
}

// --- Phase 5: connection info ---

func TestHostAndMappedPortDefaultToContainerIP(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f, WithExposedPorts("6379/tcp"))

	host, err := ctr.Host(context.Background())
	if err != nil {
		t.Fatalf("Host: %v", err)
	}
	if host != "192.168.64.3" {
		t.Errorf("Host = %q, want container IP", host)
	}
	port, err := ctr.MappedPort(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("MappedPort: %v", err)
	}
	if port != 6379 {
		t.Errorf("MappedPort = %d, want 6379", port)
	}
	ep, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if ep != "192.168.64.3:6379" {
		t.Errorf("Endpoint = %q", ep)
	}
}

func TestMappedPortRejectsUndeclaredPort(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f, WithExposedPorts("6379/tcp"))

	_, err := ctr.MappedPort(context.Background(), "5432/tcp")
	if !errors.Is(err, ErrPortNotExposed) {
		t.Errorf("error = %v, want ErrPortNotExposed", err)
	}
}

func TestPublishedPortSwitchesToHostEndpoint(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f,
		WithExposedPorts("6379/tcp"),
		WithPublishedPort("127.0.0.1:16379:6379/tcp"))

	runCall := f.callWith("run")
	joined := strings.Join(runCall, " ")
	if !strings.Contains(joined, "--publish 127.0.0.1:16379:6379/tcp") {
		t.Errorf("publish flag missing: %s", joined)
	}

	host, err := ctr.Host(context.Background())
	if err != nil {
		t.Fatalf("Host: %v", err)
	}
	if host != "127.0.0.1" {
		t.Errorf("Host = %q, want 127.0.0.1", host)
	}
	port, err := ctr.MappedPort(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("MappedPort: %v", err)
	}
	if port != 16379 {
		t.Errorf("MappedPort = %d, want 16379", port)
	}
}

func TestPublishedPortWithUnspecifiedHostReturnsLoopback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spec     string
		wantHost string
		wantEnd  string
	}{
		{
			name:     "empty host",
			spec:     "16379:6379",
			wantHost: "127.0.0.1",
			wantEnd:  "127.0.0.1:16379",
		},
		{
			name:     "ipv4 0.0.0.0",
			spec:     "0.0.0.0:16379:6379",
			wantHost: "127.0.0.1",
			wantEnd:  "127.0.0.1:16379",
		},
		{
			name:     "ipv6 ::",
			spec:     "[::]:16379:6379",
			wantHost: "::1",
			wantEnd:  "[::1]:16379",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f,
				WithExposedPorts("6379/tcp"),
				WithPublishedPort(tc.spec))

			if got := argvValues(f.callWith("run"), "--publish"); !slices.Equal(got, []string{tc.spec}) {
				t.Errorf("publish args = %v, want [%s]: omitted host-ip must reach the runtime unchanged", got, tc.spec)
			}
			host, err := ctr.Host(context.Background())
			if err != nil {
				t.Fatalf("Host: %v", err)
			}
			if host != tc.wantHost {
				t.Errorf("Host = %q, want %q", host, tc.wantHost)
			}
			endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
			if err != nil {
				t.Fatalf("Endpoint: %v", err)
			}
			if endpoint != tc.wantEnd {
				t.Errorf("Endpoint = %q, want %q", endpoint, tc.wantEnd)
			}
		})
	}
}

func TestPublishedPortParseErrors(t *testing.T) {
	f := newTestRunner()
	for _, spec := range []string{"", "abc", "70000:80", "8080:99999", "1:2:3:4:5"} {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithPublishedPort(spec), withRunner(f))
		if err == nil {
			t.Errorf("spec %q: want parse error", spec)
		}
	}
}

// The domain parser owns the syntax, but the root package owns the public
// ValidationError contract: option field, legacy message, and empty Value.
func TestPublishedPortParseErrorContract(t *testing.T) {
	t.Parallel()
	cases := []struct {
		spec    string
		option  string
		message string
	}{
		{"8080:80/sctp", "published port", "protocol must be tcp or udp"},
		{"[::1:8080:80", "published port", "bracketed IPv6 form is malformed"},
		{"invalid", "published port", "want [host-ip:]host-port:container-port[/proto]"},
		{"70000:80", "port", "must be 1-65535"},
		{"8080:99999", "port", "must be 1-65535"},
	}
	for _, tc := range cases {
		err := WithPublishedPort(tc.spec)(newConfig())
		if err == nil {
			t.Errorf("spec %q: want validation error", tc.spec)
			continue
		}
		if !errors.Is(err, ErrInvalidOption) {
			t.Errorf("spec %q: error = %v, want ErrInvalidOption", tc.spec, err)
		}
		var validation *ValidationError
		if !errors.As(err, &validation) {
			t.Errorf("spec %q: error = %T %v, want *ValidationError", tc.spec, err, err)
			continue
		}
		if validation.Option != tc.option || validation.Field != tc.option {
			t.Errorf("spec %q: option/field = %q/%q, want %q", tc.spec, validation.Option, validation.Field, tc.option)
		}
		if validation.Message != tc.message || err.Error() != tc.message {
			t.Errorf("spec %q: message = %q (error %q), want %q", tc.spec, validation.Message, err, tc.message)
		}
		if validation.Value != nil {
			t.Errorf("spec %q: value = %#v, want nil", tc.spec, validation.Value)
		}
	}

	// A malformed host address stays a plain parse error; the option
	// wrapper then records the full spec as the redaction value.
	const spec = "badhost:8080:80"
	err := WithPublishedPort(spec)(newConfig())
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("host address error = %T %v, want *ValidationError", err, err)
	}
	if validation.Option != "WithPublishedPort" || validation.Value != spec {
		t.Errorf("host address option/value = %q/%#v, want WithPublishedPort/%q", validation.Option, validation.Value, spec)
	}
}

func TestContainerIP(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	ip, err := ctr.ContainerIP(context.Background())
	if err != nil {
		t.Fatalf("ContainerIP: %v", err)
	}
	if ip != "192.168.64.3" {
		t.Errorf("ContainerIP = %q", ip)
	}
}

func TestExposedPortParseErrors(t *testing.T) {
	f := newTestRunner()
	for _, spec := range []string{"", "0/tcp", "6379/sctp", "abc/tcp"} {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithExposedPorts(spec), withRunner(f))
		if err == nil {
			t.Errorf("spec %q: want parse error", spec)
		}
	}
}

func TestIsNotFoundRecognizesDockerWording(t *testing.T) {
	t.Parallel()
	err := &cli.CLIError{Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1, Stderr: "Error: No such object: myctr"}
	if !isNotFound(err) {
		t.Fatal("want isNotFound for docker 'No such object'")
	}
	// Matchers read Stderr, not Error(); Binary in the message must not matter.
	if !strings.Contains(err.Error(), "docker") {
		t.Fatalf("Error() = %q, want docker binary", err.Error())
	}
}
