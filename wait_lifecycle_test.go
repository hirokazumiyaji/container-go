package container

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/wait"
)

type inspectSequenceRunner struct {
	mu         sync.Mutex
	steps      []inspectStep
	inspects   int
	image      bool
	generation string
}

type inspectStep struct {
	data string
	err  error
}

func newInspectSequenceRunner(steps []inspectStep) *inspectSequenceRunner {
	return &inspectSequenceRunner{steps: steps, image: true}
}

func (r *inspectSequenceRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch args[0] {
	case "image":
		if len(args) > 1 && args[1] == "inspect" && r.image {
			return []byte(`[{"reference":"redis:7-alpine","descriptor":{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"variants":[{"platform":{"os":"linux","architecture":"amd64"},"digest":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},{"platform":{"os":"linux","architecture":"arm64","variant":"v8"},"digest":"sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}]}]`), nil, nil
		}
		return nil, nil, nil
	case "run":
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				if generation, ok := strings.CutPrefix(args[i+1], creationLabel+"="); ok {
					r.generation = generation
				}
			}
		}
		return []byte("myctr\n"), nil, nil
	case "inspect":
		i := r.inspects
		r.inspects++
		if i < len(r.steps) {
			step := r.steps[i]
			return []byte(r.withAppleOwnership(step.data)), nil, step.err
		}
		if len(r.steps) == 0 {
			return nil, nil, errors.New("unexpected inspect")
		}
		step := r.steps[len(r.steps)-1]
		return []byte(r.withAppleOwnership(step.data)), nil, step.err
	case "version":
		for _, arg := range args {
			if strings.Contains(arg, "json .") {
				return []byte(defaultTestDockerVersion), nil, nil
			}
		}
		return []byte("linux"), nil, nil
	default:
		return nil, nil, nil
	}
}

func (r *inspectSequenceRunner) withAppleOwnership(data string) string {
	generation := r.generation
	if generation == "" {
		generation = "0123456789abcdef"
	}
	oldLabel := `"` + managedLabel + `": "true"`
	newLabels := fmt.Sprintf(`%q: "true", %q: %q, %q: %q`, managedLabel, sessionLabel, sessionID(), creationLabel, generation)
	return strings.Replace(data, oldLabel, newLabels, 1)
}

func appleInspectWithNetwork(state, address string) string {
	const id = "myctr"
	network := "null"
	if address != "" {
		network = fmt.Sprintf(`[{"ipv4Address":%q,"network":"default"}]`, address)
	}
	platformParts := strings.Split(appleHostPlatform(), "/")
	platformJSON := fmt.Sprintf(`{"os": %q, "architecture": %q}`, platformParts[0], platformParts[1])
	variantDigest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if strings.Contains(platformParts[1], "arm") {
		variantDigest = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	}
	if len(platformParts) == 3 {
		platformJSON = fmt.Sprintf(`{"os": %q, "architecture": %q, "variant": %q}`, platformParts[0], platformParts[1], platformParts[2])
	}
	return fmt.Sprintf(`[{
		"id": %q,
		"configuration": {
			"platform": %s,
			"image": {"reference": "redis:7-alpine", "descriptor": {"digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, "variantDigest": %q},
			"labels": {"com.github.hirokazumiyaji.container-go": "true"},
			"publishedPorts": []
		},
		"status": {"state": %q, "networks": %s}
	}]`, id, platformJSON, variantDigest, state, network)
}

func TestEndpointRefreshesIncompleteCreatedInspect(t *testing.T) {
	t.Parallel()
	created := appleInspectWithNetwork("created", "")
	running := appleInspectWithNetwork("running", "192.168.64.3/24")
	runner := newInspectSequenceRunner([]inspectStep{{data: created}, {data: running}})
	ctr := &Container{id: "myctr", runner: runner, eng: appleEngine{}, creation: "0123456789abcdef", exposed: []portSpec{{Port: 6379, Proto: "tcp"}}}

	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err == nil {
		t.Fatal("first Endpoint should report that Created has no IP yet")
	}
	endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("Endpoint after Created -> Running: %v", err)
	}
	if endpoint != "192.168.64.3:6379" {
		t.Fatalf("Endpoint = %q", endpoint)
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("cached complete Endpoint: %v", err)
	}
	runner.mu.Lock()
	inspects := runner.inspects
	runner.mu.Unlock()
	if inspects != 2 {
		t.Fatalf("inspect calls = %d, want incomplete then complete (third reuses TTL)", inspects)
	}
}

func dockerInspectWithBinding(id, state, address string, hostPort int) string {
	ports := "null"
	if hostPort > 0 {
		ports = fmt.Sprintf(`{"%s/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}`, "6379", hostPort)
	}
	return fmt.Sprintf(`[{
		"Id": %q,
		"Config": {"Image": "redis:7-alpine", "Labels": {}},
		"State": {"Status": %q},
		"HostConfig": {"NetworkMode": "bridge"},
		"NetworkSettings": {"IPAddress": %q, "Ports": %s, "Networks": {"bridge": {"IPAddress": %q}}}
	}]`, id, state, address, ports, address)
}

func TestEndpointRefreshesIncompleteDockerBinding(t *testing.T) {
	t.Parallel()
	validUID := strings.Repeat("a", 64)
	created := dockerInspectWithBinding(validUID, "created", "", 0)
	running := dockerInspectWithBinding(validUID, "running", "172.17.0.2", 49153)
	runner := newInspectSequenceRunner([]inspectStep{{data: created}, {data: running}})
	ctr := &Container{id: "myctr", sync: &lockPack{uid: validUID}, runner: runner, eng: dockerEngine{}, exposed: []portSpec{{Port: 6379, Proto: "tcp"}}}

	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err == nil {
		t.Fatal("first Endpoint should report that Created has no host binding yet")
	}
	endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("Endpoint after Created -> Running: %v", err)
	}
	if endpoint != "127.0.0.1:49153" {
		t.Fatalf("Endpoint = %q", endpoint)
	}
}

func TestForHTTPRefreshesCreatedEndpointAndRecoversFromInspectError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	created := appleInspectWithNetwork("created", "")
	running := appleInspectWithNetwork("running", u.Hostname()+"/32")
	transient := errors.New("temporary inspect failure")
	runner := newInspectSequenceRunner([]inspectStep{
		{data: created},  // initial state probe
		{data: created},  // first endpoint resolution is incomplete
		{err: transient}, // state inspection fails transiently
		{data: created},  // endpoint retry still must not cache incomplete data
		{err: transient}, // another transient inspect failure
		{data: running},  // endpoint retry observes Running and can resolve
	})

	_, err = Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithExposedPorts(u.Port()),
		WithWaitStrategy(wait.ForHTTP("/ready").
			WithPort(u.Port()).
			WithStartupTimeout(2*time.Second).
			WithPollInterval(10*time.Millisecond)),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	runner.mu.Lock()
	inspects := runner.inspects
	runner.mu.Unlock()
	if inspects < 6 {
		t.Fatalf("inspect calls = %d, want Created/error/Running recovery sequence", inspects)
	}
}

func TestContainerStateCanonicalizesUnknownAppleState(t *testing.T) {
	t.Parallel()
	runner := newInspectSequenceRunner([]inspectStep{{
		data: appleInspectWithNetwork("future-state", "192.168.64.3/24"),
	}})
	ctr := &Container{id: "myctr", runner: runner, eng: appleEngine{}, creation: "0123456789abcdef"}

	state, err := ctr.State(context.Background())
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state != StateUnknown {
		t.Fatalf("State = %q, want %q", state, StateUnknown)
	}
}

type dockerStateRunner struct {
	*fakeRunner
	status string
}

func (r *dockerStateRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return []byte(fmt.Sprintf(`[{
			"Id": %q,
			"Name": "/myctr",
			"Image": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"Config": {"Image": "redis:7-alpine", "Labels": {%q:"true",%q:"true",%q:"aaaaaaaaaaaaaaaa"}},
			"State": {"Status": %q},
			"NetworkSettings": {"IPAddress": "172.17.0.2", "Ports": {}}
		}]`, strings.Repeat("a", 64), managedLabel, reuseLabel, creationLabel, r.status)), nil, nil
	}
	return r.fakeRunner.Run(ctx, args...)
}

func TestReuseFailsFastForPausedAndStoppingContainers(t *testing.T) {
	oldTimeout := reuseAttachTimeout
	oldInterval := reusePollInterval
	reuseAttachTimeout = 250 * time.Millisecond
	reusePollInterval = time.Millisecond
	t.Cleanup(func() {
		reuseAttachTimeout = oldTimeout
		reusePollInterval = oldInterval
	})

	for _, tc := range []struct {
		name   string
		status string
		want   string
		docker bool
	}{
		{name: "paused", status: "paused", want: "paused", docker: true},
		{name: "stopping", status: "stopping", want: "stopping"},
		{name: "removing", status: "removing", want: "stopping", docker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			var err error
			if tc.docker {
				runner := &dockerStateRunner{fakeRunner: newTestRunner(), status: tc.status}
				runner.imagePresent = true
				_, err = Run(context.Background(), "redis:7-alpine",
					WithName("myctr"), WithReuse(), withRunner(runner), withEngine(dockerEngine{}))
			} else {
				runner := &attachRunner{fakeRunner: newTestRunner(), state: tc.status}
				runner.imagePresent = true
				_, err = Run(context.Background(), "redis:7-alpine",
					WithName("myctr"), WithReuse(), withRunner(runner), withEngine(appleEngine{}))
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %s diagnostic", err, tc.want)
			}
			if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
				t.Fatalf("reuse %s took %v; want fail-fast", tc.name, elapsed)
			}
		})
	}
}
