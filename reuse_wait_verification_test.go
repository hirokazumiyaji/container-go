package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/wait"
)

type reuseInspectSpec struct {
	uid      string
	state    string
	image    string
	creation string
	platform string
	ports    []boundPort
}

type reuseBackendFixture struct {
	name     string
	eng      engine
	uid      string
	creation string
	inspect  func(reuseInspectSpec) []byte
}

func reuseBackendFixtures() []reuseBackendFixture {
	return []reuseBackendFixture{
		{
			name:     "docker",
			eng:      dockerEngine{},
			uid:      strings.Repeat("a", 64),
			creation: "aaaaaaaaaaaaaaaa",
			inspect:  dockerReuseInspectJSON,
		},
		{
			name:     "apple",
			eng:      appleEngine{},
			creation: "aaaaaaaaaaaaaaaa",
			inspect:  appleReuseInspectJSON,
		},
	}
}

func (f reuseBackendFixture) runningSpec() reuseInspectSpec {
	platform := "linux/amd64"
	if f.eng != nil && f.eng.name() == "apple" {
		platform = appleHostPlatform()
	}
	return reuseInspectSpec{
		uid:      f.uid,
		state:    "running",
		image:    "redis:7-alpine",
		creation: f.creation,
		platform: platform,
		ports: []boundPort{{
			containerPort: 6379,
			proto:         "tcp",
			hostAddr:      "127.0.0.1",
			hostPort:      49153,
		}},
	}
}

func dockerReuseInspectJSON(spec reuseInspectSpec) []byte {
	ports := make(map[string]any, len(spec.ports))
	for _, port := range spec.ports {
		key := fmt.Sprintf("%d/%s", port.containerPort, port.proto)
		ports[key] = []map[string]string{{
			"HostIp":   port.hostAddr,
			"HostPort": fmt.Sprint(port.hostPort),
		}}
	}
	return marshalReuseInspectJSON([]map[string]any{{
		"Id":      spec.uid,
		"Created": "2026-08-19T01:23:45.678901234Z",
		"Image":   "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"Name":    "/shared",
		"State":   map[string]string{"Status": spec.state},
		"HostConfig": map[string]any{
			"NetworkMode": "bridge",
		},
		"Config": map[string]any{
			"Image":  spec.image + "@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			"Labels": reuseInspectLabels(spec.creation),
		},
		"Platform": spec.platform,
		"NetworkSettings": map[string]any{
			"IPAddress": "172.17.0.2",
			"Networks": map[string]any{
				"bridge": map[string]any{},
			},
			"Ports": ports,
		},
	}})
}

func appleReuseInspectJSON(spec reuseInspectSpec) []byte {
	ports := make([]map[string]any, 0, len(spec.ports))
	for _, port := range spec.ports {
		ports = append(ports, map[string]any{
			"hostAddress":   port.hostAddr,
			"hostPort":      port.hostPort,
			"containerPort": port.containerPort,
			"proto":         port.proto,
		})
	}
	variantDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if strings.Contains(spec.platform, "arm64") {
		variantDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	}
	return marshalReuseInspectJSON([]map[string]any{{
		"id": "shared",
		"configuration": map[string]any{
			"id": "shared",
			"image": map[string]any{
				"reference":     spec.image,
				"descriptor":    map[string]string{"digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
				"variantDigest": variantDigest,
			},
			"labels":         reuseInspectLabels(spec.creation),
			"platform":       platformInspectJSON(spec.platform),
			"publishedPorts": ports,
		},
		"status": map[string]any{
			"state": spec.state,
			"networks": []map[string]string{{
				"ipv4Address": "192.168.64.3/24",
				"network":     "default",
			}},
		},
	}})
}

func platformInspectJSON(platform string) map[string]string {
	parts := strings.Split(platform, "/")
	out := map[string]string{"os": parts[0]}
	if len(parts) > 1 {
		out["architecture"] = parts[1]
	}
	if len(parts) > 2 {
		out["variant"] = parts[2]
	}
	return out
}

func reuseInspectLabels(creation string) map[string]string {
	return map[string]string{
		managedLabel:     "true",
		reuseLabel:       "true",
		reuseConfigLabel: defaultReuseFingerprint,
		creationLabel:    creation,
	}
}

func marshalReuseInspectJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return data
}

type reuseTransitionRunner struct {
	*fakeRunner
	before         []byte
	after          []byte
	currentIsAfter bool
	inspectCalls   int
}

func newReuseTransitionRunner(before, after []byte, eng engine) *reuseTransitionRunner {
	f := newTestRunner()
	if eng != nil && eng.name() == "docker" {
		f.binary = "docker"
	}
	f.imagePresent = true
	return &reuseTransitionRunner{
		fakeRunner: f,
		before:     before,
		after:      after,
	}
}

func (r *reuseTransitionRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "version" {
		for _, arg := range args {
			if strings.Contains(arg, "json .") {
				return []byte(defaultTestDockerVersion), nil, nil
			}
		}
		return []byte("linux"), nil, nil
	}
	if len(args) == 0 || args[0] != "inspect" {
		return r.fakeRunner.Run(ctx, args...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	r.inspectCalls++
	if r.currentIsAfter {
		return r.after, nil, nil
	}
	return r.before, nil, nil
}

func (r *reuseTransitionRunner) replace() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.currentIsAfter = true
}

// triggerReplaceRunner replaces the inspected container when command runs.
// pull matches both the Docker pull command and Apple's image pull form.
type triggerReplaceRunner struct {
	*reuseTransitionRunner
	command string
	delay   time.Duration
}

func (r *triggerReplaceRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if triggerMatchesReuseCommand(args, r.command) {
		if r.delay > 0 {
			time.Sleep(r.delay)
		}
		r.replace()
	}
	return r.reuseTransitionRunner.Run(ctx, args...)
}

func triggerMatchesReuseCommand(args []string, command string) bool {
	if len(args) == 0 {
		return false
	}
	if command == "pull" {
		return args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull")
	}
	return args[0] == command
}

type replaceDuringWaitStrategy struct {
	replace func()
	called  bool
}

func (s *replaceDuringWaitStrategy) WaitUntilReady(_ context.Context, _ wait.Target) error {
	s.called = true
	s.replace()
	return nil
}

// stateThenReplaceWaitStrategy records a fresh lifecycle observation, replaces
// the container, then lets that observation age past the dynamic TTL.
type stateThenReplaceWaitStrategy struct {
	replace func()
	delay   time.Duration
	called  bool
}

func (s *stateThenReplaceWaitStrategy) WaitUntilReady(ctx context.Context, target wait.Target) error {
	stateTarget, ok := target.(wait.StateTarget)
	if !ok {
		return fmt.Errorf("wait target does not report state")
	}
	if _, err := stateTarget.State(ctx); err != nil {
		return err
	}
	s.called = true
	s.replace()
	time.Sleep(s.delay)
	return nil
}

func TestReusePostWaitSnapshotExpiryRechecksContainer(t *testing.T) {
	oldTTL := dynamicInspectTTL
	dynamicInspectTTL = 5 * time.Millisecond
	t.Cleanup(func() { dynamicInspectTTL = oldTTL })
	t.Setenv("DOCKER_HOST", "")
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			before := backend.runningSpec()
			after := before
			if backend.eng.name() == "docker" {
				after.uid = strings.Repeat("b", 64)
			} else {
				after.creation = "bbbbbbbbbbbbbbbb"
			}
			runner := newReuseTransitionRunner(backend.inspect(before), backend.inspect(after), backend.eng)
			strategy := &stateThenReplaceWaitStrategy{
				replace: runner.replace,
				delay:   25 * time.Millisecond,
			}

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				withRunner(runner), withEngine(backend.eng),
				WithWaitStrategy(strategy),
			)
			if err == nil || ctr != nil {
				t.Fatalf("Run = (%v, %v), want nil handle and replacement error", ctr, err)
			}
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("error = %v, want ErrGenerationReplaced", err)
			}
			if !strategy.called {
				t.Fatal("wait strategy did not record the lifecycle observation")
			}
			if runner.inspectCalls < 3 {
				t.Fatalf("inspect calls = %d, want initial, wait, and post-expiry verification", runner.inspectCalls)
			}
		})
	}
}

func TestReuseRejectsReplacementDuringWait(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			before := backend.runningSpec()
			after := before
			if backend.eng.name() == "docker" {
				after.uid = strings.Repeat("b", 64)
			} else {
				after.creation = "bbbbbbbbbbbbbbbb"
			}
			runner := newReuseTransitionRunner(backend.inspect(before), backend.inspect(after), backend.eng)
			strategy := &replaceDuringWaitStrategy{replace: runner.replace}

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				withRunner(runner), withEngine(backend.eng),
				WithWaitStrategy(strategy),
			)
			if err == nil || ctr != nil {
				t.Fatalf("Run = (%v, %v), want nil handle and replacement error", ctr, err)
			}
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("error = %v, want ErrGenerationReplaced", err)
			}
			if !strategy.called {
				t.Fatal("wait strategy was not called")
			}
			if runner.inspectCalls < 2 {
				t.Fatalf("inspect calls = %d, want at least initial and post-wait inspect", runner.inspectCalls)
			}
		})
	}
}

func TestReuseVerifiesGenerationWithoutWait(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			before := backend.runningSpec()
			after := before
			if backend.eng.name() == "docker" {
				after.uid = strings.Repeat("b", 64)
			} else {
				after.creation = "bbbbbbbbbbbbbbbb"
			}
			runner := &triggerReplaceRunner{
				reuseTransitionRunner: newReuseTransitionRunner(backend.inspect(before), backend.inspect(after), backend.eng),
				command:               "cp",
			}

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				WithFiles(File{Content: []byte("payload"), ContainerPath: "/payload.txt"}),
				withRunner(runner), withEngine(backend.eng),
			)
			if err == nil || ctr != nil {
				t.Fatalf("Run = (%v, %v), want nil handle and replacement error", ctr, err)
			}
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("error = %v, want ErrGenerationReplaced", err)
			}
			if runner.inspectCalls < 2 {
				t.Fatalf("inspect calls = %d, want initial and post-copy verification", runner.inspectCalls)
			}
		})
	}
}

func TestReuseSlowPullRechecksContainer(t *testing.T) {
	oldTTL := dynamicInspectTTL
	dynamicInspectTTL = 5 * time.Millisecond
	t.Cleanup(func() { dynamicInspectTTL = oldTTL })
	t.Setenv("DOCKER_HOST", "")
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			before := backend.runningSpec()
			after := before
			if backend.eng.name() == "docker" {
				after.uid = strings.Repeat("b", 64)
			} else {
				after.creation = "bbbbbbbbbbbbbbbb"
			}
			transition := newReuseTransitionRunner(backend.inspect(before), backend.inspect(after), backend.eng)
			transition.imagePresent = false
			runner := &triggerReplaceRunner{
				reuseTransitionRunner: transition,
				command:               "pull",
				delay:                 25 * time.Millisecond,
			}

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				withRunner(runner), withEngine(backend.eng),
			)
			if err == nil || ctr != nil {
				t.Fatalf("Run = (%v, %v), want nil handle and replacement error", ctr, err)
			}
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("error = %v, want ErrGenerationReplaced", err)
			}
			if runner.inspectCalls < 2 {
				t.Fatalf("inspect calls = %d, want initial and post-pull verification", runner.inspectCalls)
			}
		})
	}
}

type reuseCreateFilesCopyRunner struct {
	*reuseCreateRunner
	afterCopy bool
}

func (r *reuseCreateFilesCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 {
		return r.reuseCreateRunner.Run(ctx, args...)
	}
	if args[0] == "cp" {
		r.mu.Lock()
		r.afterCopy = true
		r.mu.Unlock()
	}
	if args[0] == "inspect" && r.created.Load() {
		r.mu.Lock()
		afterCopy := r.afterCopy
		name := args[len(args)-1]
		creation := r.creations[name]
		if afterCopy {
			r.calls = append(r.calls, args)
		}
		r.mu.Unlock()
		if afterCopy {
			if creation == "" {
				creation = "0123456789abcdef"
			}
			return []byte(reuseInspectJSONForCreation(name, "stopped", "redis:7-alpine", creation)), nil, nil
		}
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseCreateRechecksContainerAfterFilesCopy(t *testing.T) {
	runner := &reuseCreateFilesCopyRunner{reuseCreateRunner: newReuseCreateRunner()}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		WithFiles(File{Content: []byte("payload"), ContainerPath: "/payload.txt"}),
		withRunner(runner), withEngine(appleEngine{}),
	)
	if err == nil || ctr != nil {
		t.Fatalf("Run = (%v, %v), want nil handle and state verification error", ctr, err)
	}
	if !strings.Contains(err.Error(), "state changed to stopped") {
		t.Fatalf("error = %v, want stopped-state verification failure", err)
	}
}

func TestReuseEnsuredObservationRejectsDifferentGeneration(t *testing.T) {
	t.Parallel()
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			spec := backend.runningSpec()
			base := &Container{
				id:       "shared",
				eng:      backend.eng,
				creation: spec.creation,
			}
			if backend.uid != "" {
				base.sync = &lockPack{uid: spec.uid}
			}
			other := spec
			other.creation = "bbbbbbbbbbbbbbbb"
			if backend.uid != "" {
				other.uid = strings.Repeat("b", 64)
			}
			data := backend.inspect(other)
			info, err := backend.eng.parseInspect(data, "shared")
			if err != nil {
				t.Fatalf("parseInspect: %v", err)
			}
			cfg := &config{name: "shared", eng: backend.eng}
			got, err := reuseInfoForCallerFrom(context.Background(), cfg, base, imageIdentity{reference: "redis:7-alpine"}, "redis:7-alpine", info)
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("reuseInfoForCallerFrom = (%+v, %v), want ErrGenerationReplaced", got, err)
			}
		})
	}
}

func TestReuseSucceedsWhenGenerationUnchangedAfterWait(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	for _, backend := range reuseBackendFixtures() {
		t.Run(backend.name, func(t *testing.T) {
			spec := backend.runningSpec()
			runner := newReuseTransitionRunner(backend.inspect(spec), backend.inspect(spec), backend.eng)
			strategy := &replaceDuringWaitStrategy{replace: func() {}}

			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(),
				withRunner(runner), withEngine(backend.eng),
				WithWaitStrategy(strategy),
			)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if ctr == nil || ctr.creation != spec.creation {
				t.Fatalf("handle = %+v, want creation %q", ctr, spec.creation)
			}
			if backend.eng.name() == "docker" && ctr.immutableID() != spec.uid {
				t.Fatalf("uid = %q, want %q", ctr.immutableID(), spec.uid)
			}
			if runner.inspectCalls < 2 {
				t.Fatalf("inspect calls = %d, want at least initial and post-wait inspect", runner.inspectCalls)
			}
		})
	}
}

func TestReuseRejectsChangedContainerDuringWait(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	mutations := []struct {
		name   string
		change func(*reuseInspectSpec)
		want   string
	}{
		{
			name: "image",
			change: func(spec *reuseInspectSpec) {
				spec.image = "nginx:alpine"
			},
			want: "image",
		},
		{
			name: "port",
			change: func(spec *reuseInspectSpec) {
				spec.ports[0].hostPort++
			},
			want: "port",
		},
		{
			name: "platform",
			change: func(spec *reuseInspectSpec) {
				spec.platform = "linux/arm64"
			},
			want: "platform",
		},
		{
			name: "state",
			change: func(spec *reuseInspectSpec) {
				spec.state = "stopped"
			},
			want: "state",
		},
	}

	for _, backend := range reuseBackendFixtures() {
		for _, mutation := range mutations {
			t.Run(backend.name+"/"+mutation.name, func(t *testing.T) {
				before := backend.runningSpec()
				before.platform = "linux/amd64"
				after := before
				after.ports = append([]boundPort(nil), before.ports...)
				mutation.change(&after)
				runner := newReuseTransitionRunner(backend.inspect(before), backend.inspect(after), backend.eng)
				strategy := &replaceDuringWaitStrategy{replace: runner.replace}

				ctr, err := Run(context.Background(), "redis:7-alpine",
					WithName("shared"), WithReuse(),
					withRunner(runner), withEngine(backend.eng),
					WithPublishedPort("127.0.0.1:49153:6379"),
					WithPlatform("linux/amd64"),
					WithWaitStrategy(strategy),
				)
				if err == nil || ctr != nil {
					t.Fatalf("Run = (%v, %v), want changed-%s error", ctr, err, mutation.name)
				}
				if !strings.Contains(err.Error(), mutation.want) && !errors.Is(err, ErrGenerationReplaced) {
					t.Fatalf("error = %v, want mention of changed %s or ErrGenerationReplaced", err, mutation.want)
				}
			})
		}
	}
}
