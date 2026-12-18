package container

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// reuseCreateRunner answers inspect with not-found until a successful
// run, then serves a reused-container inspect payload.
type reuseCreateRunner struct {
	*fakeRunner
	created atomic.Bool
	labels  map[string]string
}

func newReuseCreateRunner() *reuseCreateRunner {
	f := newTestRunner()
	f.imagePresent = true
	return &reuseCreateRunner{fakeRunner: f}
}

func (r *reuseCreateRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		created := r.created.Load()
		r.mu.Unlock()
		if !created {
			id := args[len(args)-1]
			return nil, nil, &cli.CLIError{
				Binary: "container", Args: args, ExitCode: 1,
				Stderr: fmt.Sprintf(`Error: notFound: "container not found: %s"`, id),
			}
		}
		name := args[len(args)-1]
		r.mu.Lock()
		creation := r.creations[name]
		labels := r.labels
		r.mu.Unlock()
		if creation == "" {
			creation = "0123456789abcdef"
		}
		return reuseInspectWithLabels([]byte(reuseInspectJSONForCreation(name, "running", "redis:7-alpine", creation)), labels), nil, nil
	}
	if args[0] == "run" {
		labels := map[string]string{}
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				key, value, _ := strings.Cut(args[i+1], "=")
				labels[key] = value
			}
		}
		out, stderr, err := r.fakeRunner.Run(ctx, args...)
		if err == nil {
			r.mu.Lock()
			r.labels = labels
			r.mu.Unlock()
			r.created.Store(true)
		}
		return out, stderr, err
	}
	return r.fakeRunner.Run(ctx, args...)
}

func TestWithReuseRequiresName(t *testing.T) {
	_, err := Run(context.Background(), "redis:7-alpine", WithReuse(), withRunner(newTestRunner()))
	if err == nil || !strings.Contains(err.Error(), "WithReuse requires WithName") {
		t.Fatalf("error = %v, want WithReuse requires WithName", err)
	}
}

func TestWithReuseGroupRequiresReuse(t *testing.T) {
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuseGroup("integration"), withRunner(newTestRunner()))
	if err == nil || !strings.Contains(err.Error(), "WithReuseGroup requires WithReuse") {
		t.Fatalf("error = %v, want WithReuseGroup requires WithReuse", err)
	}
}

func TestReuseDoesNotDetachCanceledPreflight(t *testing.T) {
	f := newReuseCreateRunner()
	cfg := newConfig()
	cfg.name = "canceled-reuse"
	cfg.reuse = true
	cfg.eng = appleEngine{}
	cfg.runner = f
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ctr, err := reuseRun(ctx, "redis:7-alpine", cfg)
	if ctr != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("reuseRun = (%v, %v), want canceled before flight", ctr, err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("canceled reuse started backend work: %v", f.calls)
	}
}

func TestReuseAddsLabels(t *testing.T) {
	f := newReuseCreateRunner()
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithReuseGroup("integration"),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	joined := strings.Join(f.callWith("run"), " ")
	if !strings.Contains(joined, "--label "+reuseLabel+"=true") {
		t.Errorf("missing reuse label: %s", joined)
	}
	if !strings.Contains(joined, "--label "+reuseGroupLabel+"=integration") {
		t.Errorf("missing reuse group label: %s", joined)
	}
	if !ctr.reused {
		t.Error("handle not marked reused")
	}
}

func TestTerminateContainerSkipsReused(t *testing.T) {
	f := newReuseCreateRunner()
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	f.calls = nil
	if err := TerminateContainer(context.Background(), ctr); err != nil {
		t.Fatalf("TerminateContainer: %v", err)
	}
	if f.callWith("delete") != nil {
		t.Error("TerminateContainer deleted a reused handle")
	}
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if f.callWith("delete") == nil {
		t.Error("explicit Terminate did not delete")
	}
}

func TestCleanupSkipsReused(t *testing.T) {
	f := newReuseCreateRunner()
	t.Run("inner", func(t *testing.T) {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithReuse(), withRunner(f), withEngine(appleEngine{}))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		Cleanup(t, ctr)
	})
	if f.callWith("delete") != nil {
		t.Error("Cleanup deleted a reused handle")
	}
}

func TestReuseCollapsesConcurrentCreates(t *testing.T) {
	f := newReuseCreateRunner()
	const n = 100
	var wg sync.WaitGroup
	errs := make([]error, n)
	ids := make([]string, n)
	wg.Add(n)
	for i := range n {
		go func(i int) {
			defer wg.Done()
			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				withRunner(f), withEngine(appleEngine{}),
				WithWaitStrategy(&recordingStrategy{}),
			)
			errs[i] = err
			if ctr != nil {
				ids[i] = ctr.ID()
			}
		}(i)
	}
	wg.Wait()

	var runCalls int
	f.mu.Lock()
	for _, c := range f.calls {
		if len(c) > 0 && c[0] == "run" {
			runCalls++
		}
	}
	f.mu.Unlock()
	if runCalls != 1 {
		t.Fatalf("run calls = %d, want 1", runCalls)
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
		if ids[i] != "shared" {
			t.Fatalf("goroutine %d: id = %q", i, ids[i])
		}
	}
}

const reuseInspectDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func reuseInspectJSON(id, state, image string) string {
	return reuseInspectJSONForCreation(id, state, image, "0123456789abcdef")
}

func reuseInspectJSONWithDigest(id, state, image, digest string) string {
	return reuseInspectJSONForCreationWithDigest(id, state, image, "0123456789abcdef", digest)
}

func reuseInspectJSONForCreation(id, state, image, creation string) string {
	return reuseInspectJSONForCreationWithDigest(id, state, image, creation, reuseInspectDigest)
}

func reuseInspectJSONForCreationWithDigest(id, state, image, creation, digest string) string {
	platformParts := strings.Split(freshHostPlatform(), "/")
	platformJSON := fmt.Sprintf(`{"os": %q, "architecture": %q}`, platformParts[0], platformParts[1])
	variantDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if strings.Contains(platformParts[1], "arm") {
		variantDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	}
	if len(platformParts) == 3 {
		platformJSON = fmt.Sprintf(`{"os": %q, "architecture": %q, "variant": %q}`, platformParts[0], platformParts[1], platformParts[2])
	}
	return fmt.Sprintf(`[
  {
    "id": %q,
    "configuration": {
      "id": %q,
      "image": {"reference": %q, "descriptor": {"digest": %q}, "variantDigest": %q},
      "platform": %s,
      "publishedPorts": [],
      "labels": {
        "com.github.hirokazumiyaji.container-go": "true",
        "com.github.hirokazumiyaji.container-go.reuse": "true", "com.github.hirokazumiyaji.container-go.reuse-config": "`+defaultReuseFingerprint+`",
        "com.github.hirokazumiyaji.container-go.creation": %q
      }
    },
    "status": {
      "state": %q,
      "networks": [{"ipv4Address": "192.168.64.3/24", "network": "default"}]
    }
  }
]`, id, id, image, digest, variantDigest, platformJSON, creation, state)
}

type attachRunner struct {
	*fakeRunner
	state string
	// inspectJSON overrides the generated payload, so a test can serve
	// output that is not a readable inspect array.
	inspectJSON string
}

func (a *attachRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		a.mu.Lock()
		a.calls = append(a.calls, args)
		a.mu.Unlock()
		if a.inspectJSON != "" {
			return []byte(a.inspectJSON), nil, nil
		}
		return []byte(reuseInspectJSON(args[len(args)-1], a.state, "redis:7-alpine")), nil, nil
	}
	if args[0] == "run" {
		return nil, nil, &cli.CLIError{
			Args: args, ExitCode: 1,
			Stderr: `Error: container with id myctr already exists`,
		}
	}
	return a.fakeRunner.Run(ctx, args...)
}

func TestReuseAttachesToRunningContainer(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.callWith("run") != nil {
		t.Error("create run issued despite existing container")
	}
	if !ctr.reused || ctr.ID() != "myctr" {
		t.Errorf("ctr = %+v", ctr)
	}
}

// A reuse handle must freeze the target host resolved at creation so a
// later environment change cannot retarget diagnostics or endpoints.
func TestReuseHandleRetainsTargetHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://reuse-original:2375")
	r := &reuseRunner{
		imageID:        reuseImageID,
		docker:         true,
		containerImage: "other:tag",
	}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := ctr.targetHost; got != "reuse-original" {
		t.Fatalf("reuse handle targetHost = %q, want reuse-original", got)
	}
	if got := ctr.Shared().targetHost; got != ctr.targetHost {
		t.Errorf("Shared().targetHost = %q, want %q", got, ctr.targetHost)
	}
}

// Unreadable inspect output does not mean the container is absent. The
// attach path must surface the decode failure instead of trying to create
// a same-name container that already exists and retrying until the attach
// deadline.
func TestReuseDoesNotCreateWhenInspectOutputIsUnreadable(t *testing.T) {
	oldAttach, oldPoll := reuseAttachTimeout, reusePollInterval
	reuseAttachTimeout, reusePollInterval = 200*time.Millisecond, 10*time.Millisecond
	defer func() { reuseAttachTimeout, reusePollInterval = oldAttach, oldPoll }()

	f := &attachRunner{fakeRunner: newTestRunner(), state: "running", inspectJSON: `[null]`}
	f.imagePresent = true
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("Run: want error for unreadable inspect output")
	}
	if errors.Is(err, ErrContainerNotFound) {
		t.Errorf("error = %v, want a schema error, not ErrContainerNotFound", err)
	}
	if !strings.Contains(err.Error(), "decode container inspect output") {
		t.Errorf("error = %v, want the decode failure surfaced", err)
	}
	if f.callWith("run") != nil {
		t.Errorf("create run issued after an unreadable inspect: %v", f.callWith("run"))
	}
}

func TestReuseNameConflictFallsBackToAttach(t *testing.T) {
	f := &conflictThenAttachRunner{fakeRunner: newTestRunner()}
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctr.ID() != "myctr" {
		t.Errorf("id = %q", ctr.ID())
	}
	if f.createAttempts < 1 {
		t.Error("expected a create attempt before attach")
	}
}

// TestReuseCreateNotFoundFallsBackToAttach covers Apple Container's
// concurrent-create race: run fails with "container with ID … not found"
// instead of "already exists", and reuse must re-inspect and attach.
func TestReuseCreateNotFoundFallsBackToAttach(t *testing.T) {
	f := &notFoundThenAttachRunner{fakeRunner: newTestRunner()}
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctr.ID() != "myctr" {
		t.Errorf("id = %q", ctr.ID())
	}
	if f.createAttempts < 1 {
		t.Error("expected a create attempt before attach")
	}
	if f.callWith("delete") != nil {
		t.Error("create not-found path must not delete another process's container")
	}
}

type conflictThenAttachRunner struct {
	*fakeRunner
	createAttempts int
	seenConflict   atomic.Bool
}

func (c *conflictThenAttachRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	c.mu.Lock()
	c.calls = append(c.calls, args)
	c.mu.Unlock()

	if args[0] == "image" {
		return c.fakeRunner.Run(ctx, args...)
	}
	if args[0] == "inspect" {
		if !c.seenConflict.Load() {
			return nil, nil, &cli.CLIError{
				Binary: "container", Args: args, ExitCode: 1,
				Stderr: fmt.Sprintf(`Error: notFound: "container not found: %s"`, args[len(args)-1]),
			}
		}
		return []byte(reuseInspectJSON(args[len(args)-1], "running", "redis:7-alpine")), nil, nil
	}
	if args[0] == "run" {
		c.createAttempts++
		c.seenConflict.Store(true)
		return nil, nil, &cli.CLIError{
			Binary: "container", Args: args, ExitCode: 1,
			Stderr: `Error: exists: "container with id myctr already exists"`,
		}
	}
	return nil, nil, nil
}

type notFoundThenAttachRunner struct {
	*fakeRunner
	createAttempts int
	seenNotFound   atomic.Bool
}

func (n *notFoundThenAttachRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	n.mu.Lock()
	n.calls = append(n.calls, args)
	n.mu.Unlock()

	if args[0] == "image" {
		return n.fakeRunner.Run(ctx, args...)
	}
	if args[0] == "inspect" {
		if !n.seenNotFound.Load() {
			return nil, nil, &cli.CLIError{
				Binary: "container", Args: args, ExitCode: 1,
				Stderr: fmt.Sprintf(`Error: notFound: "container not found: %s"`, args[len(args)-1]),
			}
		}
		return []byte(reuseInspectJSON(args[len(args)-1], "running", "redis:7-alpine")), nil, nil
	}
	if args[0] == "run" {
		n.createAttempts++
		n.seenNotFound.Store(true)
		return nil, nil, &cli.CLIError{
			Binary: "container", Args: args, ExitCode: 1,
			Stderr: `Error: internalError: "failed to bootstrap container" (cause: "notFound: "container with ID myctr not found"")`,
		}
	}
	return nil, nil, nil
}

func TestReuseRecreatesStoppedContainer(t *testing.T) {
	f := &stoppedThenCreateRunner{fakeRunner: newTestRunner()}
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !f.deleted {
		t.Error("stopped container was not deleted")
	}
	if !f.created {
		t.Error("replacement container was not created")
	}
	if ctr.ID() != "myctr" {
		t.Errorf("id = %q", ctr.ID())
	}
}

type stoppedThenCreateRunner struct {
	*fakeRunner
	deleted  bool
	created  bool
	phase    int
	creation string
}

func (s *stoppedThenCreateRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	s.mu.Lock()
	s.calls = append(s.calls, args)
	s.mu.Unlock()

	if args[0] == "image" {
		return s.fakeRunner.Run(ctx, args...)
	}
	switch args[0] {
	case "inspect":
		if s.phase == 0 {
			return []byte(reuseInspectJSON(args[len(args)-1], "stopped", "redis:7-alpine")), nil, nil
		}
		if !s.created {
			return nil, nil, &cli.CLIError{
				Binary: "container", Args: args, ExitCode: 1,
				Stderr: fmt.Sprintf(`Error: notFound: "container not found: %s"`, args[len(args)-1]),
			}
		}
		return []byte(reuseInspectJSONForCreation(args[len(args)-1], "running", "redis:7-alpine", s.creation)), nil, nil
	case "delete":
		s.deleted = true
		s.phase = 1
		return nil, nil, nil
	case "run":
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				if value, ok := strings.CutPrefix(args[i+1], creationLabel+"="); ok {
					s.creation = value
				}
			}
		}
		s.created = true
		return []byte("myctr\n"), nil, nil
	default:
		return nil, nil, nil
	}
}

func TestReuseRunningNotReadyDoesNotDelete(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}),
		WithWaitStrategy(&recordingStrategy{err: errors.New("never ready")}),
	)
	if err == nil {
		t.Fatal("want readiness error")
	}
	if !strings.Contains(err.Error(), "failed to become ready") {
		t.Errorf("error = %v", err)
	}
	if f.callWith("delete") != nil {
		t.Error("running-not-ready path must not delete the shared container")
	}
}

func TestReuseImageMismatch(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	bad := &mismatchRunner{attachRunner: f, image: "nginx:alpine"}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(bad), withEngine(appleEngine{}))
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("error = %v, want image mismatch", err)
	}
}

type mismatchRunner struct {
	*attachRunner
	image string
}

func (m *mismatchRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		m.mu.Lock()
		m.calls = append(m.calls, args)
		m.mu.Unlock()
		return []byte(reuseInspectJSONWithDigest(args[len(args)-1], "running", m.image, reuseInspectDigest)), nil, nil
	}
	return m.attachRunner.Run(ctx, args...)
}

func TestReuseWaitsForCreatedState(t *testing.T) {
	f := &createdThenRunningRunner{fakeRunner: newTestRunner()}
	f.imagePresent = true
	start := time.Now()
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if time.Since(start) < reusePollInterval {
		t.Error("expected at least one created-state poll")
	}
	if ctr.ID() != "myctr" {
		t.Errorf("id = %q", ctr.ID())
	}
}

type createdThenRunningRunner struct {
	*fakeRunner
	inspects int
}

func (c *createdThenRunningRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		c.mu.Lock()
		c.calls = append(c.calls, args)
		c.inspects++
		n := c.inspects
		c.mu.Unlock()
		state := "created"
		if n >= 2 {
			state = "running"
		}
		return []byte(reuseInspectJSON(args[len(args)-1], state, "redis:7-alpine")), nil, nil
	}
	if args[0] == "run" {
		return nil, nil, &cli.CLIError{Args: args, ExitCode: 1, Stderr: `Error: container with id myctr already exists`}
	}
	return c.fakeRunner.Run(ctx, args...)
}

func TestImagesCompatible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		req, act string
		ok       bool
	}{
		{"redis:7-alpine", "redis:7-alpine", true},
		{"redis:7-alpine", "docker.io/library/redis:7-alpine", true},
		{"redis:7-alpine", "nginx:alpine", false},
		{"redis:7-alpine", "redis:7-alpine@sha256:abc", true},
		{"redis:7-alpine@sha256:abc", "redis:7-alpine@sha256:abc", true},
		{"redis:7-alpine@sha256:abc", "docker.io/library/redis:7-alpine@sha256:abc", true},
		{"redis:7-alpine@sha256:new", "redis:7-alpine@sha256:old", false},
		{"redis:7-alpine@sha256:abc", "redis:7-alpine", false},
		{"evil/redis:7-alpine", "library/redis:7-alpine", false},
		{"evil/redis:7-alpine", "docker.io/library/redis:7-alpine", false},
		{"myorg/app:v1", "otherorg/app:v1", false},
	}
	for _, tc := range cases {
		if got := domain.ImagesCompatible(tc.req, tc.act); got != tc.ok {
			t.Errorf("domain.ImagesCompatible(%q,%q) = %v, want %v", tc.req, tc.act, got, tc.ok)
		}
	}
}

func TestPruneReuseGroupRemovesLabeled(t *testing.T) {
	t.Parallel()
	lsJSON := `[
  {"id":"g1","configuration":{"labels":{"com.github.hirokazumiyaji.container-go":"true","com.github.hirokazumiyaji.container-go.reuse":"true", "com.github.hirokazumiyaji.container-go.reuse-config": "` + defaultReuseFingerprint + `","com.github.hirokazumiyaji.container-go.creation":"0123456789abcdef","com.github.hirokazumiyaji.container-go.reuse-group":"integration"}},"status":{"state":"running","networks":[]}},
  {"id":"g2","configuration":{"labels":{"com.github.hirokazumiyaji.container-go":"true","com.github.hirokazumiyaji.container-go.reuse":"true", "com.github.hirokazumiyaji.container-go.reuse-config": "` + defaultReuseFingerprint + `","com.github.hirokazumiyaji.container-go.creation":"0123456789abcdef","com.github.hirokazumiyaji.container-go.reuse-group":"other"}},"status":{"state":"running","networks":[]}},
  {"id":"g3","configuration":{"labels":{}},"status":{"state":"stopped","networks":[]}}
]`
	f := &lsRunner{fakeRunner: newTestRunner(), lsJSON: lsJSON}
	removed, err := pruneReuseGroupWith(context.Background(), f, appleEngine{}, "integration")
	if err != nil {
		t.Fatalf("PruneReuseGroup: %v", err)
	}
	if !slices.Equal(removed, []string{"g1"}) {
		t.Errorf("removed = %v, want [g1]", removed)
	}
}

func TestAppleNameConflict(t *testing.T) {
	t.Parallel()
	err := &cli.CLIError{Binary: "container", Args: []string{"run", "--name", "x"}, Stderr: `Error: container with id x already exists`}
	if !(appleEngine{}).nameConflict(err) {
		t.Error("want nameConflict")
	}
}

func TestDockerNameConflict(t *testing.T) {
	t.Parallel()
	err := &cli.CLIError{Binary: "docker", Args: []string{"run", "--name", "x"}, Stderr: `Conflict. The container name "/x" is already in use by container`}
	if !(dockerEngine{}).nameConflict(err) {
		t.Error("want nameConflict")
	}
}
