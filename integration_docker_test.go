//go:build integration

package container_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	container "github.com/hirokazumiyaji/container-go"
	"github.com/hirokazumiyaji/container-go/internal/integrationtest"
	"github.com/hirokazumiyaji/container-go/wait"
)

// TestIntegrationDockerNonNativePlatformImageAbsence covers #448. Docker 29
// reports "image with reference ... was found but does not provide the
// specified platform (...)" when the local store only holds another platform
// variant. PullMissing must treat that as absence and issue the
// platform-specific pull, while PullNever must return ErrImageNotFound.
func TestIntegrationDockerNonNativePlatformImageAbsence(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()

	out, err := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker version: %v", err)
	}
	native := strings.TrimSpace(string(out))
	if !strings.HasPrefix(native, "linux/") {
		t.Skipf("Docker daemon platform %q is not Linux", native)
	}
	nonNative := "linux/amd64"
	if native == "linux/amd64" {
		nonNative = "linux/arm64"
	}

	rootfs := writeDockerImportTarball(t)
	token := fmt.Sprintf("containergo-platform-%d", os.Getpid())
	nativeRef := token + ":native"
	nonNativeRef := token + ":non-native"
	for _, image := range []struct {
		platform string
		ref      string
	}{
		{platform: native, ref: nativeRef},
		{platform: nonNative, ref: nonNativeRef},
	} {
		if out, err := exec.CommandContext(ctx, "docker", "import", "--platform", image.platform, rootfs, image.ref).CombinedOutput(); err != nil {
			t.Fatalf("docker import --platform %s %s: %v: %s", image.platform, image.ref, err, out)
		}
	}
	names := []string{token + "-never-native", token + "-never-non-native", token + "-missing"}
	t.Cleanup(func() {
		for _, name := range names {
			_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", name).Run()
		}
		for _, ref := range []string{nativeRef, nonNativeRef} {
			_ = exec.CommandContext(context.Background(), "docker", "image", "rm", "--force", ref).Run()
		}
	})

	// The native image is local; the requested non-native variant is not.
	_, err = container.Run(ctx, nativeRef,
		container.WithName(names[0]),
		container.WithPlatform(nonNative),
		container.WithPullPolicy(container.PullNever),
	)
	if !errors.Is(err, container.ErrImageNotFound) {
		t.Fatalf("PullNever with non-native platform error = %v, want ErrImageNotFound", err)
	}

	// The non-native image is local; the requested native variant is not.
	_, err = container.Run(ctx, nonNativeRef,
		container.WithName(names[1]),
		container.WithPlatform(native),
		container.WithPullPolicy(container.PullNever),
	)
	if !errors.Is(err, container.ErrImageNotFound) {
		t.Fatalf("PullNever with native platform error = %v, want ErrImageNotFound", err)
	}

	// PullMissing must attempt the platform-specific pull instead of
	// returning the inspect failure. Stop at the pull so the test does not
	// depend on registry availability.
	runner := &platformPullRunner{ExecRunner: &container.ExecRunner{Binary: "docker"}}
	_, err = container.Run(ctx, nativeRef,
		container.WithName(names[2]),
		container.WithPlatform(nonNative),
		container.WithPullPolicy(container.PullMissing),
		container.WithRunner(runner),
	)
	if err == nil {
		t.Fatal("PullMissing succeeded even though the stopped pull failed")
	}
	if errors.Is(err, container.ErrImageNotFound) {
		t.Fatalf("PullMissing error = %v, want the pull failure rather than ErrImageNotFound", err)
	}
	pulls := runner.pullCalls()
	want := []string{"pull", "--platform", nonNative, nativeRef}
	if len(pulls) != 1 || !slices.Equal(pulls[0], want) {
		t.Fatalf("pull calls = %v, want [%v]", pulls, want)
	}
	if runner.runCalls() != 0 {
		t.Fatalf("run calls = %d, want 0 after the failed pull", runner.runCalls())
	}
}

func writeDockerImportTarball(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("container-go integration fixture\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "fixture.txt",
		Mode: 0o644,
		Size: int64(len(content)),
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("write tar content: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	path := filepath.Join(t.TempDir(), "rootfs.tar")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write rootfs tar: %v", err)
	}
	return path
}

type platformPullRunner struct {
	*container.ExecRunner
	mu    sync.Mutex
	pulls [][]string
	runs  int
}

func (r *platformPullRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && (args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull")) {
		r.mu.Lock()
		r.pulls = append(r.pulls, append([]string(nil), args...))
		r.mu.Unlock()
		return nil, []byte("pull stopped by test runner"), errors.New("pull stopped by test runner")
	}
	if len(args) > 0 && args[0] == "run" {
		r.mu.Lock()
		r.runs++
		r.mu.Unlock()
	}
	return r.ExecRunner.Run(ctx, args...)
}

func (r *platformPullRunner) pullCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.pulls...)
}

func (r *platformPullRunner) runCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs
}

// requireDocker routes this test to the Docker backend, or skips/fails per
// backendPreflight.
func requireDocker(t *testing.T) {
	t.Helper()
	// Integration tests own their teardown; never inherit a developer's
	// diagnostic retention switch.
	t.Setenv("CONTAINERGO_KEEP", "0")
	integrationtest.Preflight(t, "docker", integrationtest.DockerUnavailable)
}

func dockerMountVolumeName(t *testing.T, containerName, destination string) string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", "inspect", "--format",
		fmt.Sprintf(`{{range .Mounts}}{{if eq .Destination %q}}{{.Name}}{{end}}{{end}}`, destination),
		containerName,
	).Output()
	if err != nil {
		t.Fatalf("inspect mounts for %s: %v", containerName, err)
	}
	return strings.TrimSpace(string(out))
}

func dockerContainerID(t *testing.T, containerName string) string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", "inspect", "--format", "{{.Id}}", containerName).Output()
	if err != nil {
		t.Fatalf("inspect ID for %s: %v", containerName, err)
	}
	return strings.TrimSpace(string(out))
}

const (
	dockerVolumeWaitTimeout  = 10 * time.Second
	dockerVolumeProbeTimeout = 2 * time.Second
)

func inspectDockerVolumeWith(ctx context.Context, run func(context.Context, ...string) ([]byte, error), name string) (bool, error) {
	out, err := run(ctx, "volume", "inspect", name)
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("inspect Docker volume %q: %w: %s", name, ctxErr, strings.TrimSpace(string(out)))
	}
	if strings.Contains(strings.ToLower(string(out)), "no such volume") {
		return false, nil
	}
	return false, fmt.Errorf("inspect Docker volume %q: %w: %s", name, err, strings.TrimSpace(string(out)))
}

func dockerVolumeExists(ctx context.Context, name string) (bool, error) {
	return inspectDockerVolumeWith(ctx, func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	}, name)
}

func waitForDockerVolume(t *testing.T, name string, wantExists bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), dockerVolumeWaitTimeout)
	defer cancel()
	var lastExists bool
	for {
		probeCtx, probeCancel := context.WithTimeout(ctx, dockerVolumeProbeTimeout)
		exists, err := dockerVolumeExists(probeCtx, name)
		probeCancel()
		if err != nil {
			t.Fatalf("inspect volume %s: %v", name, err)
		}
		lastExists = exists
		if exists == wantExists {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("volume %s existence remained %v, want %v after %s", name, lastExists, wantExists, dockerVolumeWaitTimeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type captureVolumeThenFail struct {
	t      *testing.T
	name   string
	volume string
}

func (s *captureVolumeThenFail) WaitUntilReady(ctx context.Context, target wait.Target) error {
	// Force the same lazy inspect path as the HTTP strategy, then record the
	// image-defined volume while the container still exists.
	_, _ = target.Endpoint(ctx, "80/tcp")
	s.volume = dockerMountVolumeName(s.t, s.name, "/data")
	if s.volume == "" {
		return errors.New("image-defined /data volume not found")
	}
	waitForDockerVolume(s.t, s.volume, true)
	return errors.New("forced readiness failure")
}

func TestDockerVolumeInspectClassifiesOnlyNoSuchVolumeAsAbsent(t *testing.T) {
	exitErr := errors.New("exit status 1")
	for _, tc := range []struct {
		name        string
		out         string
		err         error
		wantExists  bool
		wantErrText string
	}{
		{name: "present", out: "[]", wantExists: true},
		{name: "absent", out: "Error response from daemon: get missing: no such volume\n", err: exitErr},
		{name: "daemon error", out: "Cannot connect to the Docker daemon\n", err: exitErr, wantErrText: "Cannot connect"},
		{name: "permission error", out: "permission denied while trying to connect to the Docker daemon socket\n", err: exitErr, wantErrText: "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotArgs []string
			exists, err := inspectDockerVolumeWith(context.Background(), func(_ context.Context, args ...string) ([]byte, error) {
				gotArgs = append([]string(nil), args...)
				return []byte(tc.out), tc.err
			}, "volume-under-test")
			if exists != tc.wantExists {
				t.Errorf("exists = %v, want %v", exists, tc.wantExists)
			}
			if tc.wantErrText == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrText)) {
				t.Fatalf("error = %v, want text %q", err, tc.wantErrText)
			}
			if want := []string{"volume", "inspect", "volume-under-test"}; !slices.Equal(gotArgs, want) {
				t.Errorf("args = %v, want %v", gotArgs, want)
			}
		})
	}

	t.Run("context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		exists, err := inspectDockerVolumeWith(ctx, func(ctx context.Context, _ ...string) ([]byte, error) {
			return []byte("no such volume"), ctx.Err()
		}, "volume-under-test")
		if exists {
			t.Error("exists = true, want false")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
}

type countOnlyWriter struct {
	bytes int64
}

func (w *countOnlyWriter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return len(p), nil
}

func TestIntegrationDockerRedisLifecycle(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()

	ctr, err := container.Run(ctx, integrationRedis,
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForAll(
			wait.ForLog("Ready to accept connections"),
			wait.ForListeningPort("6379/tcp"),
		)),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Endpoints resolve to a daemon-assigned loopback port.
	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatalf("Host: %v", err)
	}
	if host != "127.0.0.1" {
		t.Errorf("Host = %q, want 127.0.0.1", host)
	}
	endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(context.Background(), "tcp", endpoint)
	if err != nil {
		t.Fatalf("dial %s: %v", endpoint, err)
	}
	conn.Close()

	code, out, err := ctr.Exec(ctx, []string{"redis-cli", "ping"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	data, _ := io.ReadAll(out)
	if code != 0 || !strings.Contains(string(data), "PONG") {
		t.Errorf("redis-cli ping: code=%d out=%q", code, data)
	}

	src := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(src, []byte("hello docker"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ctr.CopyToContainer(ctx, src, "/tmp/hello.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	rc, err := ctr.CopyFileFromContainer(ctx, "/tmp/hello.txt")
	if errors.Is(err, container.ErrCopyFileFromContainerUnsupported) {
		// Hosted runners may still ship Docker <29.7.0; copy-out is gated
		// on that floor. CopyToContainer above already exercised the write path.
		t.Logf("skipping copy-from round-trip: %v", err)
	} else {
		if err != nil {
			t.Fatalf("CopyFileFromContainer: %v", err)
		}
		defer rc.Close()
		round, _ := io.ReadAll(rc)
		if string(round) != "hello docker" {
			t.Errorf("round-tripped content = %q", round)
		}
		assertIntegrationCopyOutRejectsSpecialFiles(t, ctx, ctr)
		assertIntegrationCopyOutRejectsOversizedFile(t, ctx, ctr)
	}

	logs, err := ctr.Logs(ctx)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	defer logs.Close()
	logData, _ := io.ReadAll(logs)
	if !strings.Contains(string(logData), "Ready to accept connections") {
		t.Errorf("logs missing readiness line: %q", logData)
	}

	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if _, err := ctr.State(ctx); err == nil {
		t.Error("State after Terminate: want error, got nil")
	}
}

func TestIntegrationDockerExecReportsDaemonProcessMaySurviveTimeout(t *testing.T) {
	requireDocker(t)

	ctr, err := container.Run(context.Background(), integrationAlpine,
		container.WithCmd("sleep", "60"),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	code, out, err := ctr.Exec(context.Background(), []string{"sh", "-c", "printf partial-output; sleep 30"}, container.WithExecTimeout(time.Second))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Exec error = %v, want context.DeadlineExceeded", err)
	}
	var terminationErr *container.ExecTerminationError
	if !errors.As(err, &terminationErr) || !errors.Is(err, container.ErrExecTerminationUnsupported) {
		t.Fatalf("Exec error = %v, want typed unsupported termination error", err)
	}
	if wantCode := expectedKilledExitCode(); code != wantCode {
		t.Errorf("exit code = %d, want %d on infrastructure timeout", code, wantCode)
	}
	if out == nil {
		t.Fatal("Exec returned nil output on timeout")
	}
	data, readErr := io.ReadAll(out)
	if readErr != nil {
		t.Fatalf("read output: %v", readErr)
	}
	if !strings.Contains(string(data), "partial-output") {
		t.Fatalf("output = %q, want partial command output", data)
	}

	// Docker has no CLI operation that kills an exec instance by ID. The
	// local CLI is stopped, but the container-side command can continue;
	// the public error must make that limitation explicit. Cleanup below
	// terminates the container so this regression does not leak the process.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, psOut, psErr := ctr.Exec(context.Background(), []string{"ps", "-eo", "pid,args"})
		if psErr != nil {
			t.Fatalf("inspect daemon process: %v", psErr)
		}
		psData, readErr := io.ReadAll(psOut)
		if readErr != nil {
			t.Fatalf("read process list: %v", readErr)
		}
		if strings.Contains(string(psData), "sleep 30") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon-side exec process disappeared without a termination capability: %q", psData)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("cleanup timed-out exec container: %v", err)
	}
}

// The Redis image declares VOLUME /data, so this exercises a volume
// created by the image rather than an explicit anonymous mount.
func TestIntegrationDockerCleanupVolumePolicy(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	name := fmt.Sprintf("containergo-volume-%d", os.Getpid())

	ctr, err := container.Run(ctx, integrationRedis,
		container.WithName(name),
		container.WithEntrypoint("/bin/sh"),
		container.WithCmd("-c", "sleep 60"),
	)
	if err != nil {
		t.Fatalf("Run with image-defined volume: %v", err)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
	}()

	anonymous := dockerMountVolumeName(t, name, "/data")
	if anonymous == "" {
		t.Fatal("image-defined /data volume not found")
	}
	waitForDockerVolume(t, anonymous, true)
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	waitForDockerVolume(t, anonymous, false)

	named := name + "-named"
	if out, err := exec.CommandContext(context.Background(), "docker", "volume", "create", named).CombinedOutput(); err != nil {
		t.Fatalf("create named volume: %v: %s", err, out)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "volume", "rm", named).Run()
	}()

	namedContainer := name + "-named-ctr"
	namedCtr, err := container.Run(ctx, integrationRedis,
		container.WithName(namedContainer),
		container.WithEntrypoint("/bin/sh"),
		container.WithCmd("-c", "sleep 60"),
		container.WithMounts(container.Mount{
			Type:   container.MountVolume,
			Source: named,
			Target: "/data",
		}),
	)
	if err != nil {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", namedContainer).Run()
		t.Fatalf("Run with named volume: %v", err)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", namedContainer).Run()
	}()

	if mounted := dockerMountVolumeName(t, namedContainer, "/data"); mounted != named {
		t.Fatalf("mounted volume = %q, want %q", mounted, named)
	}
	if err := namedCtr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate with named volume: %v", err)
	}
	waitForDockerVolume(t, named, true)
}

// TestIntegrationDockerNamedCustomDriverVolumePolicy is opt-in because
// Docker does not ship a third-party volume plugin. Set
// CONTAINERGO_DOCKER_VOLUME_DRIVER to an installed plugin alias to run it.
func TestIntegrationDockerNamedCustomDriverVolumePolicy(t *testing.T) {
	requireDocker(t)
	driver := os.Getenv("CONTAINERGO_DOCKER_VOLUME_DRIVER")
	if driver == "" {
		t.Skip("set CONTAINERGO_DOCKER_VOLUME_DRIVER to an installed Docker volume plugin")
	}
	ctx := context.Background()
	name := fmt.Sprintf("containergo-custom-volume-%d-%d", os.Getpid(), time.Now().UnixNano())
	named := name + "-named"
	if out, err := exec.CommandContext(context.Background(), "docker", "volume", "create", "--driver", driver, named).CombinedOutput(); err != nil {
		t.Skipf("custom volume driver %q is unavailable: %v: %s", driver, err, out)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
		_ = exec.CommandContext(context.Background(), "docker", "volume", "rm", "--force", named).Run()
	}()

	ctr, err := container.Run(ctx, integrationRedis,
		container.WithName(name),
		container.WithEntrypoint("sleep"),
		container.WithCmd("60"),
		container.WithMounts(container.Mount{
			Type:   container.MountVolume,
			Source: named,
			Target: "/custom",
		}),
	)
	if err != nil {
		t.Fatalf("Run with custom-driver volume: %v", err)
	}
	if mounted := dockerMountVolumeName(t, name, "/custom"); mounted != named {
		t.Fatalf("custom volume mount = %q, want %q", mounted, named)
	}
	anonymous := dockerMountVolumeName(t, name, "/data")
	if anonymous == "" {
		t.Fatal("image-defined /data volume not found")
	}
	waitForDockerVolume(t, anonymous, true)
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate custom-driver volume: %v", err)
	}
	waitForDockerVolume(t, anonymous, false)
	waitForDockerVolume(t, named, true)
}

func runDockerCommand(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

func dockerContainerState(t *testing.T, name string) (string, bool) {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", "inspect", "--format", "{{.State.Status}}", name).CombinedOutput()
	if err == nil {
		state := strings.TrimSpace(string(out))
		if state == "" {
			t.Fatalf("docker inspect %s returned an empty state", name)
		}
		return state, true
	}
	message := strings.ToLower(string(out))
	if strings.Contains(message, "no such object") || strings.Contains(message, "no such container") {
		return "", false
	}
	t.Fatalf("docker inspect %s: %v: %s", name, err, out)
	return "", false
}

func waitDockerContainerState(t *testing.T, name, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		state, found := dockerContainerState(t, name)
		if found && state == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	state, found := dockerContainerState(t, name)
	t.Fatalf("state of %s = %q (found=%t), want %q", name, state, found, want)
}

func TestIntegrationDockerPruneKeepsCreatedAndRunning(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	if err := container.Pull(ctx, integrationAlpine); err != nil {
		if integrationtest.DockerPullRateLimited(err) {
			if _, inspectErr := exec.CommandContext(context.Background(), "docker", "image", "inspect", integrationAlpine).Output(); inspectErr != nil {
				t.Skipf("docker pull rate-limited and image not locally available: %v", err)
			}
		} else {
			t.Fatalf("Pull: %v", err)
		}
	}
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	createdName := "containergo-prune-created-" + suffix
	exitedName := "containergo-prune-exited-" + suffix
	runningName := "containergo-prune-running-" + suffix
	names := []string{createdName, exitedName, runningName}
	t.Cleanup(func() {
		for _, name := range names {
			_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
		}
	})
	const managedLabel = "com.github.hirokazumiyaji.container-go=true"
	const creationLabel = "com.github.hirokazumiyaji.container-go.creation=0123456789abcdef"

	runDockerCommand(t, "create", "--label", managedLabel, "--label", creationLabel, "--name", createdName, integrationAlpine)
	runDockerCommand(t, "create", "--label", managedLabel, "--label", creationLabel, "--name", exitedName, integrationAlpine, "true")
	runDockerCommand(t, "start", exitedName)
	runDockerCommand(t, "run", "--detach", "--label", managedLabel, "--label", creationLabel, "--name", runningName,
		integrationAlpine, "sh", "-c", "while :; do sleep 3600; done")
	waitDockerContainerState(t, createdName, "created")
	waitDockerContainerState(t, exitedName, "exited")
	waitDockerContainerState(t, runningName, "running")

	if _, err := container.Prune(ctx); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if state, found := dockerContainerState(t, exitedName); found {
		t.Fatalf("exited container %s survived Prune (state=%q)", exitedName, state)
	}
	for name, want := range map[string]string{createdName: "created", runningName: "running"} {
		state, found := dockerContainerState(t, name)
		if !found {
			t.Errorf("Prune removed preserved container %s", name)
			continue
		}
		if state != want {
			t.Errorf("state of %s = %q, want %q", name, state, want)
		}
	}
}

func TestIntegrationDockerPruneAcceptsDeadStatus(t *testing.T) {
	requireDocker(t)
	out, err := exec.CommandContext(context.Background(), "docker", "ps", "--all", "--quiet", "--filter", "status=dead").CombinedOutput()
	if err != nil {
		t.Fatalf("Docker rejected status=dead: %v: %s", err, out)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		t.Skip("Docker accepts status=dead, but no dead container is available to inspect")
	}
	for _, id := range ids {
		out, err := exec.CommandContext(context.Background(), "docker", "inspect", "--format", "{{.State.Status}}", id).CombinedOutput()
		if err != nil {
			if strings.Contains(strings.ToLower(string(out)), "no such") {
				continue
			}
			t.Fatalf("inspect %s: %v: %s", id, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "dead" {
			t.Errorf("status=dead returned %s with state %q", id, got)
		}
	}
}

func TestIntegrationDockerPruneVolumePolicies(t *testing.T) {
	// These checks use Docker's built-in named-volume driver. A custom
	// driver is not assumed when no plugin is installed.
	requireDocker(t)
	ctx := context.Background()
	cases := []struct {
		name  string
		reuse bool
	}{
		{name: "prune"},
		{name: "prune-reuse-group", reuse: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("containergo-%s-%d", tc.name, os.Getpid())
			named := name + "-named"
			if out, err := exec.CommandContext(context.Background(), "docker", "volume", "create", named).CombinedOutput(); err != nil {
				t.Fatalf("create named volume: %v: %s", err, out)
			}
			defer func() {
				_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
				_ = exec.CommandContext(context.Background(), "docker", "volume", "rm", named).Run()
			}()

			opts := []container.Option{
				container.WithName(name),
				container.WithEntrypoint("sleep"),
				container.WithCmd("60"),
				container.WithMounts(container.Mount{
					Type:   container.MountVolume,
					Source: named,
					Target: "/named",
				}),
			}
			group := ""
			if tc.reuse {
				group = fmt.Sprintf("volume-policy-%d", os.Getpid())
				opts = append(opts, container.WithReuse(), container.WithReuseGroup(group))
			}
			ctr, err := container.Run(ctx, integrationRedis, opts...)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if mounted := dockerMountVolumeName(t, name, "/named"); mounted != named {
				t.Fatalf("named mount = %q, want %q", mounted, named)
			}
			containerID := dockerContainerID(t, name)
			anonymous := dockerMountVolumeName(t, name, "/data")
			if anonymous == "" {
				t.Fatal("image-defined /data volume not found")
			}
			waitForDockerVolume(t, anonymous, true)
			waitForDockerVolume(t, named, true)

			stopper := ctr
			if tc.reuse {
				// WithReuse refuses Stop unless the caller opts into
				// Shared(); prune still needs a stopped container.
				stopper = ctr.Shared()
			}
			if err := stopper.Stop(ctx, nil); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			var removed []string
			if tc.reuse {
				removed, err = container.PruneReuseGroup(ctx, group)
			} else {
				removed, err = container.Prune(ctx)
			}
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			found := slices.ContainsFunc(removed, func(id string) bool {
				return id == containerID || strings.HasPrefix(containerID, id) || strings.HasPrefix(id, containerID)
			})
			if !found {
				t.Fatalf("removed = %v, want container %s", removed, containerID)
			}
			waitForDockerVolume(t, anonymous, false)
			waitForDockerVolume(t, named, true)
		})
	}
}

func TestIntegrationDockerParallelStarts(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	const n = 5

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctr, err := container.Run(ctx, integrationAlpine,
				container.WithCmd("sleep", "60"))
			container.Cleanup(t, ctr)
			if err != nil {
				errs[i] = err
			}
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("container %d: %v", i, err)
		}
	}
}

// TestIntegrationDockerLazyInspectStateAndWaitRollback covers #20 for
// the Docker backend: deferred first inspect still exposes State, and a
// failing connection wait rolls the container back.
func TestIntegrationDockerLazyInspectStateAndWaitRollback(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()

	ctr, err := container.Run(ctx, integrationAlpine,
		container.WithCmd("sleep", "60"),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, err := ctr.State(ctx)
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st != container.StateRunning {
		t.Fatalf("State = %q, want %q", st, container.StateRunning)
	}
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}

	name := fmt.Sprintf("containergo-lazy-%d", os.Getpid())
	named := name + "-named"
	if out, err := exec.CommandContext(context.Background(), "docker", "volume", "create", named).CombinedOutput(); err != nil {
		t.Fatalf("create named volume: %v: %s", err, out)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
		_ = exec.CommandContext(context.Background(), "docker", "volume", "rm", named).Run()
	}()
	strategy := &captureVolumeThenFail{t: t, name: name}
	_, err = container.Run(ctx, integrationRedis,
		container.WithName(name),
		container.WithEntrypoint("sleep"),
		container.WithCmd("60"),
		container.WithExposedPorts("80/tcp"),
		container.WithMounts(container.Mount{
			Type:   container.MountVolume,
			Source: named,
			Target: "/named",
		}),
		container.WithWaitStrategy(strategy),
	)
	if err == nil {
		t.Fatal("want error when readiness wait fails")
	}
	if out, inspectErr := exec.CommandContext(context.Background(), "docker", "inspect", name).CombinedOutput(); inspectErr == nil {
		t.Fatalf("container still present after wait rollback: %s", out)
	}
	if strategy.volume == "" {
		t.Fatal("readiness strategy did not capture the anonymous volume")
	}
	waitForDockerVolume(t, strategy.volume, false)
	waitForDockerVolume(t, named, true)
}

// TestIntegrationDockerReuseSharedAcrossProcesses starts two helper
// processes that WithReuse the same name and checks they share one
// container.
func TestIntegrationDockerReuseSharedAcrossProcesses(t *testing.T) {
	// Scoped per run so two concurrent runs of this suite cannot prune or
	// delete each other's containers.
	group := os.Getenv("CONTAINERGO_REUSE_GROUP")
	if group == "" {
		group = "integration-reuse-" + integrationtest.Nonce()
	}

	if os.Getenv("CONTAINERGO_REUSE_CHILD") == "1" {
		requireDocker(t)
		ctx := context.Background()
		ctr, err := container.Run(ctx, integrationRedis,
			container.WithName(os.Getenv("CONTAINERGO_REUSE_NAME")),
			container.WithReuse(),
			container.WithReuseGroup(group),
			container.WithExposedPorts("6379/tcp"),
			container.WithWaitStrategy(wait.ForListeningPort("6379/tcp").WithStartupTimeout(2*time.Minute)),
		)
		if err != nil {
			fmt.Println("CHILD-ERROR:", err)
			os.Exit(1)
		}
		st, err := ctr.State(ctx)
		if err != nil {
			fmt.Println("CHILD-ERROR:", err)
			os.Exit(1)
		}
		fmt.Println("READY:", ctr.ID(), st)
		select {}
	}

	requireDocker(t)
	name := fmt.Sprintf("containergo-reuse-%d-%s", os.Getpid(), integrationtest.Nonce())
	defer func() {
		// A teardown failure must not be discarded: a leaked container
		// otherwise survives a green run unnoticed.
		if _, err := container.PruneReuseGroup(context.Background(), group); err != nil {
			t.Errorf("prune reuse group %s: %v", group, err)
		}
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
	}()

	startChild := func() *exec.Cmd {
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run", "^TestIntegrationDockerReuseSharedAcrossProcesses$")
		cmd.Env = append(os.Environ(),
			"CONTAINERGO_BACKEND=docker",
			"CONTAINERGO_REUSE_CHILD=1",
			"CONTAINERGO_REUSE_GROUP="+group,
			"CONTAINERGO_REUSE_NAME="+name)
		return cmd
	}

	c1, c2 := startChild(), startChild()
	out1, err1 := c1.StdoutPipe()
	if err1 != nil {
		t.Fatal(err1)
	}
	out2, err2 := c2.StdoutPipe()
	if err2 != nil {
		t.Fatal(err2)
	}
	// Track each child as it starts, so a failure on the second start still
	// reaps the first.
	children := &integrationtest.ChildGroup{}
	defer children.Kill()
	if err := c1.Start(); err != nil {
		t.Fatal(err)
	}
	children.Track(c1)
	if err := c2.Start(); err != nil {
		t.Fatal(err)
	}
	children.Track(c2)

	// The partial output is reported with the error: a hang is exactly when
	// it is the only diagnostic available.
	o1, err := integrationtest.ReadReady(out1, integrationtest.ChildReadyTimeout)
	if err != nil {
		t.Fatalf("child1: %v (output so far: %q)", err, o1)
	}
	o2, err := integrationtest.ReadReady(out2, integrationtest.ChildReadyTimeout)
	if err != nil {
		t.Fatalf("child2: %v (output so far: %q)", err, o2)
	}
	if !strings.Contains(o1, "READY:") {
		t.Fatalf("child1: %q", o1)
	}
	if !strings.Contains(o2, "READY:") {
		t.Fatalf("child2: %q", o2)
	}
	if !strings.Contains(o1, name) || !strings.Contains(o2, name) {
		t.Fatalf("children did not share name %s: %q / %q", name, o1, o2)
	}

	out, err := exec.CommandContext(context.Background(), "docker", "ps", "--filter", "name=^/"+name+"$", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(out))
	if len(lines) != 1 {
		t.Fatalf("running containers named %s: %v, want 1", name, lines)
	}
}

// TestIntegrationDockerRunFailureCleansUp covers #48: a failed start
// must not leave a created container behind.
func TestIntegrationDockerRunFailureCleansUp(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	name := fmt.Sprintf("containergo-failclean-%d", os.Getpid())
	_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
	named := name + "-named"
	if out, err := exec.CommandContext(context.Background(), "docker", "volume", "create", named).CombinedOutput(); err != nil {
		t.Fatalf("create named volume: %v: %s", err, out)
	}
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
		_ = exec.CommandContext(context.Background(), "docker", "volume", "rm", named).Run()
	}()

	_, err := container.Run(ctx, integrationRedis,
		container.WithName(name),
		container.WithPullPolicy(container.PullNever),
		container.WithEntrypoint("/does-not-exist-audit"),
		container.WithMounts(container.Mount{
			Type:   container.MountVolume,
			Source: named,
			Target: "/named",
		}),
	)
	if err == nil {
		t.Fatal("want error for bad entrypoint")
	}
	if out, inspectErr := exec.CommandContext(context.Background(), "docker", "inspect", name).CombinedOutput(); inspectErr == nil {
		t.Fatalf("container still present after failed Run: %s", out)
	}
	waitForDockerVolume(t, named, true)
}

// TestIntegrationDockerRunFailurePreservesConflict covers #48: a name
// conflict must not delete the pre-existing container.
func TestIntegrationDockerRunFailurePreservesConflict(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	name := fmt.Sprintf("containergo-failkeep-%d", os.Getpid())
	_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()

	ctr, err := container.Run(ctx, integrationAlpine,
		container.WithName(name),
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	defer func() {
		_ = ctr.Terminate(context.Background())
	}()

	_, err = container.Run(ctx, integrationAlpine,
		container.WithName(name),
		container.WithCmd("sleep", "60"),
	)
	if err == nil {
		t.Fatal("want conflict error for duplicate name")
	}
	if out, inspectErr := exec.CommandContext(context.Background(), "docker", "inspect", name).CombinedOutput(); inspectErr != nil {
		t.Fatalf("existing container missing after conflict: %s / %v", out, inspectErr)
	}
}

// TestIntegrationDockerStaleHandlePreservesReplacement covers #49: an
// old handle must not delete a same-name replacement.
func TestIntegrationDockerStaleHandlePreservesReplacement(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	name := fmt.Sprintf("containergo-stale-%d", os.Getpid())
	_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
	defer func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", "--volumes", name).Run()
	}()

	oldCtr, err := container.Run(ctx, integrationAlpine,
		container.WithName(name),
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if err := oldCtr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate old: %v", err)
	}
	newCtr, err := container.Run(ctx, integrationAlpine,
		container.WithName(name),
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	defer func() {
		_ = newCtr.Terminate(context.Background())
	}()
	// Docker's stale handle retains the old immutable ID. A second
	// termination is therefore an idempotent no-op, while the
	// same-name replacement must survive.
	if err := oldCtr.Terminate(ctx); err != nil {
		t.Fatalf("stale Docker Terminate = %v, want idempotent success", err)
	}
	if out, inspectErr := exec.CommandContext(context.Background(), "docker", "inspect", name).CombinedOutput(); inspectErr != nil {
		t.Fatalf("replacement missing after stale Terminate: %s / %v", out, inspectErr)
	}
}

// TestIntegrationDockerExecPreservesLargeStderr covers #52: success
// output must not be truncated at 64 KiB.
func TestIntegrationDockerExecPreservesLargeStderr(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	ctr, err := container.Run(ctx, integrationRedis,
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		_ = ctr.Terminate(context.Background())
	}()
	code, out, err := ctr.Exec(ctx, []string{"sh", "-c", "head -c 131072 /dev/zero >&2"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if n, _ := io.ReadAll(out); len(n) != 131072 {
		t.Fatalf("len(output) = %d, want 131072", len(n))
	}
}

// TestIntegrationDockerExecPreservesLargeFailureOutput covers #52 for
// non-zero exits.
func TestIntegrationDockerExecPreservesLargeFailureOutput(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	ctr, err := container.Run(ctx, integrationRedis,
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		_ = ctr.Terminate(context.Background())
	}()
	code, out, err := ctr.Exec(ctx, []string{"sh", "-c", "head -c 131072 /dev/zero >&2; exit 7"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if code != 7 {
		t.Fatalf("code = %d, want 7", code)
	}
	if n, _ := io.ReadAll(out); len(n) != 131072 {
		t.Fatalf("len(output) = %d, want 131072", len(n))
	}
}

// TestIntegrationDockerExecStreamsLargeOutputBounded exercises the
// direct RunTo path with at least 256 MiB of CLI output. The count-only
// sink retains no emitted bytes, while the child is fully drained. Cleanup
// is registered before the error check so a deadline failure also removes
// the container and any still-running exec process.
func TestIntegrationDockerExecStreamsLargeOutputBounded(t *testing.T) {
	requireDocker(t)
	runCtx, cancelRun := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRun()
	ctr, err := container.Run(runCtx, integrationAlpine,
		container.WithCmd("sleep", "300"),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var output countOnlyWriter
	const (
		maxBytes     = 1024
		emittedBytes = 256 * 1024 * 1024
	)
	execCtx, cancelExec := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelExec()
	code, stats, err := ctr.ExecTo(execCtx,
		[]string{"sh", "-c", fmt.Sprintf("head -c %d /dev/zero", emittedBytes)},
		&output,
		container.WithExecMaxBytes(maxBytes),
	)
	if err != nil {
		t.Fatalf("ExecTo: %v", err)
	}
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if output.bytes != maxBytes {
		t.Fatalf("forwarded bytes = %d, want %d", output.bytes, maxBytes)
	}
	if stats.Bytes < emittedBytes || !stats.Truncated {
		t.Fatalf("stats = %+v, want >=%d bytes observed and truncation", stats, emittedBytes)
	}
}

// TestIntegrationDockerExecStreamsLargeStderrBounded covers the stderr
// half of the same direct-streaming path.
func TestIntegrationDockerExecStreamsLargeStderrBounded(t *testing.T) {
	requireDocker(t)
	runCtx, cancelRun := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRun()
	ctr, err := container.Run(runCtx, integrationAlpine,
		container.WithCmd("sleep", "60"),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	var output bytes.Buffer
	const (
		maxBytes     = 1024
		emittedBytes = 8 * 1024 * 1024
	)
	execCtx, cancelExec := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelExec()
	code, stats, err := ctr.ExecTo(execCtx,
		[]string{"sh", "-c", fmt.Sprintf("head -c %d /dev/zero >&2", emittedBytes)},
		&output,
		container.WithExecMaxBytes(maxBytes),
	)
	if err != nil {
		t.Fatalf("ExecTo: %v", err)
	}
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if output.Len() != maxBytes {
		t.Fatalf("retained stderr bytes = %d, want %d", output.Len(), maxBytes)
	}
	if stats.Bytes < emittedBytes || !stats.Truncated {
		t.Fatalf("stats = %+v, want >=%d observed and truncation", stats, emittedBytes)
	}
}

// TestIntegrationDockerForExecDrainsLargeStderr verifies that the wait
// adapter's discard sink also drains stderr-heavy command output.
func TestIntegrationDockerForExecDrainsLargeStderr(t *testing.T) {
	requireDocker(t)
	runCtx, cancelRun := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelRun()
	ctr, err := container.Run(runCtx, integrationAlpine,
		container.WithCmd("sleep", "60"),
		container.WithWaitStrategy(wait.ForExec([]string{
			"sh", "-c", "head -c 4194304 /dev/zero >&2",
		}).WithStartupTimeout(30*time.Second)),
	)
	container.Cleanup(t, ctr)
	if err != nil {
		t.Fatalf("Run with ForExec: %v", err)
	}
}

// TestIntegrationDockerExecAppNotFoundIsResult covers #53: app stderr
// containing "not found" must not be mistaken for a missing container.
func TestIntegrationDockerExecAppNotFoundIsResult(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	ctr, err := container.Run(ctx, integrationAlpine,
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		_ = ctr.Terminate(context.Background())
	}()
	code, _, err := ctr.Exec(ctx, []string{"sh", "-c", "echo 'record not found' >&2; exit 7"})
	if err != nil {
		t.Fatalf("Exec: %v, want app result", err)
	}
	if code != 7 {
		t.Fatalf("code = %d, want 7", code)
	}
}

// TestIntegrationDockerExecMissingContainerIsError covers #53: exec on
// a removed container must fail.
func TestIntegrationDockerExecMissingContainerIsError(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	ctr, err := container.Run(ctx, integrationAlpine,
		container.WithCmd("sleep", "60"),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if _, _, err := ctr.Exec(ctx, []string{"true"}); err == nil {
		t.Fatal("want error for exec on missing container")
	}
}
