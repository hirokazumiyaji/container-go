package container

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

func TestAppleManifestUnknownAllowsExplicitMutableFallback(t *testing.T) {
	exact := "redis:7-alpine@" + platformPinningRoot
	cases := []struct {
		name   string
		stderr string
	}{
		{
			name:   "manifest unknown code",
			stderr: `Error: registry returned {"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`,
		},
		{
			name:   "documented http 404",
			stderr: `Error: unknown: "HTTP request to https://registry.example/v2/manifests/latest failed with response: 404 Not Found. Reason: Unknown"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pullErr := &cli.CLIError{
				Binary:   "container",
				Args:     []string{"image", "pull", exact},
				ExitCode: 1,
				Stderr:   tc.stderr,
			}
			if !(appleEngine{}).imageMissing(pullErr) || !imageAddressMissing(appleEngine{}, pullErr) {
				t.Fatalf("direct Apple pull classifier rejected %q", tc.stderr)
			}
			r := &appleAddressRunner{
				fixture:      appleImageFixture(t),
				localMissing: true,
				exactPullErr: pullErr,
			}
			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), WithAllowMutableImageTag(), withRunner(r), withEngine(appleEngine{}))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if ctr.image.pinned {
				t.Fatal("manifest-unknown fallback was marked pinned")
			}
			runImage, _, pullTargets := r.state()
			if runImage != "redis:7-alpine" {
				t.Fatalf("run image = %q, want caller mutable reference", runImage)
			}
			if len(pullTargets) != 1 || pullTargets[0] != exact {
				t.Fatalf("pull targets = %v, want one exact-root attempt", pullTargets)
			}
		})
	}
}

func TestAppleManifestUnknownIsPullOnlyAndNotTransport(t *testing.T) {
	t.Parallel()
	pullErr := func(stderr string) error {
		return &cli.CLIError{
			Binary:   "container",
			Args:     []string{"image", "pull", "redis:7-alpine"},
			ExitCode: 1,
			Stderr:   stderr,
		}
	}
	if !(appleEngine{}).imageMissing(pullErr(`MANIFEST_UNKNOWN`)) {
		t.Fatal("Apple image-pull MANIFEST_UNKNOWN was not classified as absent")
	}
	if !(appleEngine{}).imageMissing(pullErr(`HTTP request failed with response: 404 Not Found`)) {
		t.Fatal("Apple image-pull HTTP 404 was not classified as absent")
	}
	for _, stderr := range []string{`MANIFEST_UNKNOWN`, `HTTP response: 404 Not Found`} {
		if (appleEngine{}).imageMissing(&cli.CLIError{
			Binary:   "container",
			Args:     []string{"image", "inspect", "redis:7-alpine"},
			ExitCode: 1,
			Stderr:   stderr,
		}) {
			t.Fatalf("Apple image inspect pull-only reason was classified as absent: %q", stderr)
		}
	}
	for _, stderr := range []string{
		`permission denied: MANIFEST_UNKNOWN`,
		`permission denied: HTTP response: 404 Not Found`,
		`connection refused: HTTP response: 404 Not Found`,
		`XPC connection error: 404`,
	} {
		if (appleEngine{}).imageMissing(pullErr(stderr)) {
			t.Fatalf("transport/permission error was classified as absent: %q", stderr)
		}
	}
}

type dockerImageAbsenceRunner struct {
	*fakeRunner
	reason    string
	available bool
	pullCalls int
}

func (r *dockerImageAbsenceRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		if r.available {
			r.imagePresent = true
			return r.fakeRunner.Run(ctx, args...)
		}
		return nil, nil, &cli.CLIError{
			Binary:   "docker",
			Args:     append([]string(nil), args...),
			ExitCode: 1,
			Stderr:   r.reason,
		}
	}
	if len(args) > 0 && (args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull")) {
		r.available = true
		r.pullCalls++
		r.imagePresent = true
		return nil, nil, nil
	}
	return r.fakeRunner.Run(ctx, args...)
}

func TestDockerPlatformAndManifestAbsenceDrivePullPolicy(t *testing.T) {
	cases := []struct {
		name     string
		image    string
		platform string
		reason   string
	}{
		{
			name:     "platform mismatch",
			image:    "docker.io/library/redis:7-alpine",
			platform: "linux/arm64/v8",
			reason:   "Error response from daemon: no matching manifest for linux/arm64/v8 in the manifest list entries",
		},
		{
			name:     "manifest unknown",
			image:    "docker.io/library/redis:7-alpine",
			platform: "linux/arm64/v8",
			reason:   "Error response from daemon: manifest unknown: docker.io/library/redis:7-alpine",
		},
		{
			name:     "manifest unknown code",
			image:    "docker.io/library/redis:7-alpine",
			platform: "linux/arm64/v8",
			reason:   `Error response from daemon: {"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`,
		},
		{
			name:     "installed image lacks requested platform",
			image:    "docker.io/library/redis:7-alpine",
			platform: "linux/amd64",
			reason:   "Error response from daemon: image with reference docker.io/library/redis:7-alpine was found but does not provide the specified platform (linux/amd64)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, policy := range []PullPolicy{PullMissing, PullNever} {
				t.Run(policyName(policy), func(t *testing.T) {
					r := &dockerImageAbsenceRunner{
						fakeRunner: newTestRunner(),
						reason:     tc.reason,
					}
					_, err := Run(context.Background(), tc.image,
						WithName("myctr"), WithPlatform(tc.platform), WithPullPolicy(policy),
						withRunner(r), withEngine(dockerEngine{}))
					if policy == PullNever {
						if !errors.Is(err, ErrImageNotFound) {
							t.Fatalf("error = %v, want ErrImageNotFound", err)
						}
						if r.pullCalls != 0 || r.callWith("run") != nil {
							t.Fatalf("PullNever fetched or ran: pulls=%d calls=%v", r.pullCalls, r.calls)
						}
					} else {
						if err != nil {
							t.Fatalf("PullMissing Run: %v", err)
						}
						if r.pullCalls != 1 || r.callWith("run") == nil {
							t.Fatalf("PullMissing did not pull and run once: pulls=%d calls=%v", r.pullCalls, r.calls)
						}
					}
				})
			}
		})
	}
}

func TestDockerAbsenceMatcherIsOperationScoped(t *testing.T) {
	t.Parallel()
	reason := "no matching manifest for linux/arm64/v8 in the manifest list entries"
	if (dockerEngine{}).imageMissing(&cli.CLIError{
		Binary:   "docker",
		Args:     []string{"run", "--platform", "linux/arm64/v8", "redis"},
		ExitCode: 1,
		Stderr:   reason,
	}) {
		t.Fatal("run-time platform mismatch was classified as image absence")
	}
	if (dockerEngine{}).imageMissing(&cli.CLIError{
		Binary:   "docker",
		Args:     []string{"image", "inspect", "redis"},
		ExitCode: 1,
		Stderr:   "pull access denied: " + reason,
	}) {
		t.Fatal("permission error was classified as image absence")
	}
}

func TestDockerImagePlatformAbsenceRequiresMatchingTargetAndPlatform(t *testing.T) {
	t.Parallel()
	const stderr = "Error response from daemon: image with reference redis:7-alpine was found but does not provide the specified platform (linux/amd64)"
	cases := []struct {
		name   string
		args   []string
		target string
		stderr string
		want   bool
	}{
		{
			name:   "matching target and platform",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   true,
		},
		{
			name:   "joined platform option",
			args:   []string{"image", "inspect", "--platform=linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   true,
		},
		{
			name:   "platform option after target",
			args:   []string{"image", "inspect", "redis:7-alpine", "--platform", "linux/amd64"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   true,
		},
		{
			name:   "different target in message",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: "Error response from daemon: image with reference other:tag was found but does not provide the specified platform (linux/amd64)",
			want:   false,
		},
		{
			name:   "different platform in message",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: "Error response from daemon: image with reference redis:7-alpine was found but does not provide the specified platform (linux/arm64)",
			want:   false,
		},
		{
			name:   "platform selector omitted from argv",
			args:   []string{"image", "inspect", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   false,
		},
		{
			name:   "platform option terminator before message",
			args:   []string{"image", "inspect", "--", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   false,
		},
		{
			name:   "pull operation",
			args:   []string{"pull", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   false,
		},
		{
			name:   "run operation",
			args:   []string{"run", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr,
			want:   false,
		},
		{
			name:   "operational failure veto",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: "Error response from daemon: permission denied: " + strings.TrimPrefix(stderr, "Error response from daemon: "),
			want:   false,
		},
		{
			name:   "trailing suffix",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: stderr + " extra",
			want:   false,
		},
		{
			name:   "invalid UTF-8 growth in message reference does not panic",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: "Error response from daemon: image with reference \xff\xff\xff was found but does not provide the specified platform (x)",
			want:   false,
		},
		{
			name:   "non-ASCII growth in message reference does not panic",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "redis:7-alpine",
			stderr: "Error response from daemon: image with reference \u023a\u023a\u023a\u023a was found but does not provide the specified platform (x)",
			want:   false,
		},
		{
			name:   "requested target differs from classifier target",
			args:   []string{"image", "inspect", "--platform", "linux/amd64", "redis:7-alpine"},
			target: "other:tag",
			stderr: stderr,
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &cli.CLIError{
				Binary:   "docker",
				Args:     tc.args,
				ExitCode: 1,
				Stderr:   tc.stderr,
			}
			if got := (dockerEngine{}).imageMissingForTarget(err, tc.target); got != tc.want {
				t.Fatalf("imageMissingForTarget(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestDockerPlatformAbsenceMatchesDockerNormalizedPlatform(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		selector string
		reported string
		want     bool
	}{
		{name: "exact", selector: "linux/amd64", reported: "linux/amd64", want: true},
		{name: "x86_64 alias", selector: "linux/x86_64", reported: "linux/amd64", want: true},
		{name: "x86-64 alias", selector: "linux/x86-64", reported: "linux/amd64", want: true},
		{name: "amd64 v1 default", selector: "linux/amd64/v1", reported: "linux/amd64", want: true},
		{name: "aarch64 alias", selector: "linux/aarch64", reported: "linux/arm64", want: true},
		{name: "aarch64 alias with variant", selector: "linux/aarch64/v8", reported: "linux/arm64/v8", want: true},
		{name: "armhf alias", selector: "linux/armhf", reported: "linux/arm", want: true},
		{name: "armhf alias with variant", selector: "linux/armhf/v7", reported: "linux/arm/v7", want: true},
		{name: "armel alias", selector: "linux/armel", reported: "linux/arm/v6", want: true},
		{name: "arm numeric v5", selector: "linux/arm/5", reported: "linux/arm/v5", want: true},
		{name: "arm numeric v6", selector: "linux/arm/6", reported: "linux/arm/v6", want: true},
		{name: "arm numeric v7", selector: "linux/arm/7", reported: "linux/arm/v7", want: true},
		{name: "arm numeric v8", selector: "linux/arm/8", reported: "linux/arm/v8", want: true},
		{name: "arm64 numeric v8", selector: "linux/arm64/8", reported: "linux/arm64/v8", want: true},
		{name: "armhf numeric variant", selector: "linux/armhf/7", reported: "linux/arm/v7", want: true},
		{name: "armel numeric variant", selector: "linux/armel/6", reported: "linux/arm/v6", want: true},
		{name: "os-only selector", selector: "linux", reported: "linux/arm64", want: true},
		{name: "explicit variant", selector: "linux/arm64/v8", reported: "linux/arm64/v8", want: true},
		{name: "different architecture", selector: "linux/amd64", reported: "linux/arm64"},
		{name: "different os", selector: "windows/amd64", reported: "linux/amd64"},
		{name: "missing requested variant", selector: "linux/arm64/v8", reported: "linux/arm64"},
		{name: "different variant", selector: "linux/arm/v7", reported: "linux/arm/v6"},
		{name: "reported platform has no architecture", selector: "linux/amd64", reported: "linux"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &cli.CLIError{
				Binary:   "docker",
				Args:     []string{"image", "inspect", "--platform", tc.selector, "redis:7-alpine"},
				ExitCode: 1,
				Stderr: fmt.Sprintf(
					"Error response from daemon: image with reference redis:7-alpine was found but does not provide the specified platform (%s)",
					tc.reported,
				),
			}
			if got := (dockerEngine{}).imageMissing(err); got != tc.want {
				t.Fatalf("imageMissing(selector=%q, reported=%q) = %v, want %v", tc.selector, tc.reported, got, tc.want)
			}
		})
	}
}

func TestDockerHubAliasesAreCanonicalForRepositoryComparisons(t *testing.T) {
	t.Parallel()
	cases := []struct {
		requested string
		actual    string
	}{
		{
			requested: "docker.io/library/redis:7-alpine",
			actual:    "registry-1.docker.io/library/redis:7-alpine",
		},
		{
			requested: "index.docker.io/library/redis:7-alpine",
			actual:    "docker.io/redis:7-alpine",
		},
		{
			requested: "registry-1.docker.io/redis",
			actual:    "redis",
		},
	}
	for _, tc := range cases {
		if !domain.ImagesCompatible(tc.requested, tc.actual) {
			t.Errorf("domain.ImagesCompatible(%q, %q) = false", tc.requested, tc.actual)
		}
		if !domain.ImageRepositoryPathsCompatible(tc.requested, tc.actual) {
			t.Errorf("domain.ImageRepositoryPathsCompatible(%q, %q) = false", tc.requested, tc.actual)
		}
	}
	if got := domain.ImageRepository("registry-1.docker.io/redis"); got != "docker.io/library/redis" {
		t.Fatalf("domain.ImageRepository(alias) = %q, want canonical implicit-library path", got)
	}
	if imageRepositoriesCompatible("docker.io/library/redis", "registry.example/team/redis") {
		t.Fatal("custom registry was treated as a Docker Hub alias")
	}

	root := "sha256:" + strings.Repeat("a", 64)
	first := imageIdentity{
		reference:  "docker.io/library/redis@" + root,
		digest:     root,
		rootDigest: root,
		repository: "docker.io/library/redis",
		pinned:     true,
	}
	second := first
	second.reference = "registry-1.docker.io/library/redis@" + root
	second.repository = "registry-1.docker.io/library/redis"
	if !imageIdentitiesCompatible(first, second) {
		t.Fatal("Docker Hub aliases were not canonical in immutable identity comparison")
	}
}

func TestLifecycleClassifiersAreOperationBackendAndTargetAware(t *testing.T) {
	t.Parallel()
	appleConflict := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"run", "--name", "wanted", "redis"},
		ExitCode: 1,
		Stderr:   `Error: container "wanted" already exists`,
	}
	if !(appleEngine{}).nameConflictForTarget(appleConflict, "wanted") {
		t.Fatal("Apple name conflict was not recognized")
	}
	inspectConflict := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"inspect", "wanted"},
		ExitCode: 1,
		Stderr:   `Error: container "wanted" already exists`,
	}
	if (appleEngine{}).nameConflictForTarget(inspectConflict, "wanted") {
		t.Fatal("Apple name conflict was accepted for inspect")
	}
	if (appleEngine{}).nameConflictForTarget(appleConflict, "other") {
		t.Fatal("Apple name conflict was accepted for a different target")
	}
	if (appleEngine{}).nameConflictForTarget(&cli.CLIError{
		Binary:   "docker",
		Args:     appleConflict.Args,
		ExitCode: 1,
		Stderr:   appleConflict.Stderr,
	}, "wanted") {
		t.Fatal("Apple name conflict accepted a Docker error")
	}
	for _, stderr := range []string{
		`Error: image configuration "wanted" already exists`,
		`Error: container configuration "wanted" already exists`,
	} {
		if (appleEngine{}).nameConflictForTarget(&cli.CLIError{
			Binary:   "container",
			Args:     appleConflict.Args,
			ExitCode: 1,
			Stderr:   stderr,
		}, "wanted") {
			t.Fatalf("image/config conflict was classified as a container name conflict: %q", stderr)
		}
	}

	dockerConflict := &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"run", "--name", "wanted", "redis"},
		ExitCode: 1,
		Stderr:   `Conflict. The container name "/wanted" is already in use by container`,
	}
	if !(dockerEngine{}).nameConflictForTarget(dockerConflict, "wanted") {
		t.Fatal("Docker name conflict was not recognized")
	}
	if (dockerEngine{}).nameConflictForTarget(&cli.CLIError{
		Binary:   "docker",
		Args:     dockerConflict.Args,
		ExitCode: 1,
		Stderr:   `Conflict. The image configuration "wanted" already exists`,
	}, "wanted") {
		t.Fatal("Docker image configuration conflict was classified as a container name conflict")
	}

	missing := &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"inspect", "wanted"},
		ExitCode: 1,
		Stderr:   `Error: No such object: wanted`,
	}
	if !isNotFoundForOperation(dockerEngine{}, missing, "inspect", "wanted") {
		t.Fatal("Docker missing container was not recognized")
	}
	if isNotFoundForOperation(dockerEngine{}, missing, "run", "wanted") {
		t.Fatal("Docker missing container was accepted for run")
	}
	if isNotFoundForOperation(dockerEngine{}, missing, "inspect", "other") {
		t.Fatal("Docker missing container was accepted for another target")
	}
	for _, stderr := range []string{
		`/bin/sh: missing-command: not found`,
		`application error: not found: "wanted"`,
	} {
		if isNotFoundForOperation(dockerEngine{}, &cli.CLIError{
			Binary:   "docker",
			Args:     []string{"exec", "wanted", "missing-command"},
			ExitCode: 127,
			Stderr:   stderr,
		}, "exec", "wanted") {
			t.Fatalf("application not-found was classified as a missing container: %q", stderr)
		}
	}

	race := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"run", "--name", "wanted", "redis"},
		ExitCode: 1,
		Stderr:   `Error: container with id "wanted" not found`,
	}
	if !createRaceMissingForTarget(race, "wanted") {
		t.Fatal("Apple create race was not recognized")
	}
	inspectRace := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"inspect", "wanted"},
		ExitCode: 1,
		Stderr:   `Error: container with id "wanted" not found`,
	}
	if createRaceMissingForTarget(inspectRace, "wanted") {
		t.Fatal("Apple create race was accepted for inspect")
	}
	if createRaceMissingForTarget(&cli.CLIError{
		Binary:   "docker",
		Args:     race.Args,
		ExitCode: 1,
		Stderr:   race.Stderr,
	}, "wanted") {
		t.Fatal("Docker was classified as having Apple's create race")
	}
}

func TestRunDoesNotSkipCleanupForImageConfigConflict(t *testing.T) {
	r := &failRunRunner{
		fakeRunner: newTestRunner(),
		runErr: &cli.CLIError{
			Binary:   "container",
			Args:     []string{"run", "--name", "myctr", "redis"},
			ExitCode: 1,
			Stderr:   `Error: image configuration "myctr" already exists`,
		},
		inspectJSON: ownedInspectJSON("myctr"),
	}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run unexpectedly succeeded after image-config conflict")
	}
	if len(r.deleted) != 1 {
		t.Fatalf("cleanup deletes = %d, want owned container cleanup", len(r.deleted))
	}
}

type execAppRunner struct {
	*fakeRunner
	inspectCalls int
}

func (r *execAppRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "exec" {
		return nil, []byte("missing-command: not found\n"), &cli.CLIError{
			Binary:   "docker",
			Args:     append([]string(nil), args...),
			ExitCode: 127,
			Stderr:   "/bin/sh: missing-command: not found",
		}
	}
	if len(args) > 0 && args[0] == "inspect" {
		r.inspectCalls++
	}
	return r.fakeRunner.Run(ctx, args...)
}

func TestExecApplicationNotFoundDoesNotProbeAsMissingContainer(t *testing.T) {
	base := newDockerTestRunner()
	ctr := runTestContainer(t, base, withEngine(dockerEngine{}))
	r := &execAppRunner{fakeRunner: base}
	ctr.runner = r
	code, _, err := ctr.Exec(context.Background(), []string{"missing-command"})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if code != 127 {
		t.Fatalf("exit code = %d, want 127", code)
	}
	if r.inspectCalls != 0 {
		t.Fatalf("application not-found triggered %d inspect probes", r.inspectCalls)
	}
}
