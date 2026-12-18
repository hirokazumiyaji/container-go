package container

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type identitySwitchRunner struct {
	*fakeRunner
	mu          sync.Mutex
	inspects    int
	first       chan struct{}
	releaseBase chan struct{}
}

const (
	reuseTestUIDA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reuseTestUIDB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	reuseTestGenA = "0123456789abcdef"
	reuseTestGenB = "fedcba9876543210"
)

func (r *identitySwitchRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] != "inspect" {
		return r.fakeRunner.Run(ctx, args...)
	}

	r.mu.Lock()
	r.inspects++
	inspect := r.inspects
	r.mu.Unlock()

	switch inspect {
	case 1:
		close(r.first)
		created := strings.Replace(reuseTestInspectJSON(reuseTestUIDA, reuseTestGenA, false), `"Status":"running"`, `"Status":"created"`, 1)
		return []byte(created), nil, nil
	case 2:
		<-r.releaseBase
		return []byte(reuseTestInspectJSON(reuseTestUIDA, reuseTestGenA, false)), nil, nil
	default:
		return []byte(reuseTestInspectJSON(reuseTestUIDB, reuseTestGenB, true)), nil, nil
	}
}

func reuseTestInspectJSON(uid, generation string, bound bool) string {
	ports := `{}`
	if bound {
		ports = `{"6379/tcp":[{"HostIp":"127.0.0.1","HostPort":"49153"}]}`
	}
	return fmt.Sprintf(`[{
		"Id":%q,
		"Image":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"Name":"/shared",
		"Config":{"Image":"redis:7-alpine","Labels":{
			"com.github.hirokazumiyaji.container-go":"true",
			"com.github.hirokazumiyaji.container-go.reuse":"true", "com.github.hirokazumiyaji.container-go.reuse-config": "`+defaultReuseFingerprint+`",
			"com.github.hirokazumiyaji.container-go.creation":%q
		}},
		"HostConfig":{"NetworkMode":"bridge"},
		"State":{"Status":"running"},
		"NetworkSettings":{"IPAddress":"172.17.0.2","Networks":{"bridge":{}},"Ports":%s}
	}]`, uid, generation, ports)
}

func TestReuseWaiterRefreshRejectsReplacedIdentity(t *testing.T) {
	oldPoll, oldTimeout := reusePollInterval, reuseAttachTimeout
	reusePollInterval = time.Millisecond
	reuseAttachTimeout = time.Second
	t.Cleanup(func() {
		reusePollInterval, reuseAttachTimeout = oldPoll, oldTimeout
	})

	runner := &identitySwitchRunner{
		fakeRunner:  newTestRunner(),
		first:       make(chan struct{}),
		releaseBase: make(chan struct{}),
	}
	runner.imagePresent = true

	joined := make(chan struct{})
	var joinedOnce sync.Once
	oldHook := reuseFlights.onJoin
	reuseFlights.onJoin = func(string) { joinedOnce.Do(func() { close(joined) }) }
	t.Cleanup(func() { reuseFlights.onJoin = oldHook })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	type runResult struct {
		ctr *Container
		err error
	}
	leaderResult := make(chan runResult, 1)
	go func() {
		ctr, err := Run(ctx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(runner), withEngine(dockerEngine{}))
		leaderResult <- runResult{ctr: ctr, err: err}
	}()

	<-runner.first
	waiterResult := make(chan error, 1)
	go func() {
		_, err := Run(ctx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(runner), withEngine(dockerEngine{}))
		waiterResult <- err
	}()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("second caller did not join the reuse flight")
	}
	close(runner.releaseBase)

	if got := <-leaderResult; got.err != nil || got.ctr == nil {
		t.Fatalf("leader result = (%v, %v), want the ensure generation handle", got.ctr, got.err)
	} else if uid := got.ctr.immutableID(); uid != reuseTestUIDA {
		t.Fatalf("leader uid = %q, want ensure observation uid %q", uid, reuseTestUIDA)
	}
	if err := <-waiterResult; !errors.Is(err, ErrGenerationReplaced) {
		t.Fatalf("waiting caller error = %v, want ErrGenerationReplaced", err)
	}
}

type singleInspectRunner struct {
	data string
	err  error
}

func (r singleInspectRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		return []byte(r.data), nil, r.err
	}
	return nil, nil, nil
}

func TestReuseRefreshVerifiesGenerationAndUID(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		creation string
		uid      string
	}{
		"generation": {creation: reuseTestGenB, uid: reuseTestUIDA},
		"uid":        {creation: reuseTestGenA, uid: reuseTestUIDB},
	}
	for name, replacement := range cases {
		t.Run(name, func(t *testing.T) {
			initial := &engineInfo{
				state:  StateCreated,
				labels: map[string]string{creationLabel: reuseTestGenA},
				uid:    reuseTestUIDA,
			}
			base := &Container{
				creation: reuseTestGenA,
				sync:     &lockPack{uid: reuseTestUIDA, info: initial},
			}
			cfg := &config{
				runner: singleInspectRunner{data: reuseTestInspectJSON(replacement.uid, replacement.creation, false)},
				eng:    dockerEngine{},
				name:   "shared",
			}
			info, err := reuseInfoForCallerFrom(context.Background(), cfg, base, imageIdentity{reference: "redis:7-alpine"}, "redis:7-alpine", nil)
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("info = %+v, error = %v, want ErrGenerationReplaced", info, err)
			}
			if info != nil {
				t.Fatalf("info = %+v, want no mixed identity", info)
			}
		})
	}
}

type createdRunner struct{}

func (createdRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "image" && len(args) > 1 && args[1] == "inspect" {
		return []byte(`[{"Id":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","RepoDigests":["docker.io/library/redis@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"]}]`), nil, nil
	}
	if args[0] == "inspect" {
		return []byte(fmt.Sprintf(`[{
			"Id":%q,
			"Image":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"Name":"/shared",
			"Config":{"Image":"redis:7-alpine","Labels":{
				"com.github.hirokazumiyaji.container-go":"true",
				"com.github.hirokazumiyaji.container-go.reuse":"true", "com.github.hirokazumiyaji.container-go.reuse-config": "`+defaultReuseFingerprint+`",
				"com.github.hirokazumiyaji.container-go.creation":%q
			}},
			"State":{"Status":"created"},
			"NetworkSettings":{}
		}]`, reuseTestUIDA, reuseTestGenA)), nil, nil
	}
	return nil, nil, nil
}

func TestReuseEnsureTimeoutPreservesDeadlineExceeded(t *testing.T) {
	oldPoll, oldTimeout := reusePollInterval, reuseAttachTimeout
	reusePollInterval = time.Millisecond
	reuseAttachTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		reusePollInterval, reuseAttachTimeout = oldPoll, oldTimeout
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := reuseEnsure(ctx, "redis:7-alpine", &config{
		runner: createdRunner{},
		eng:    dockerEngine{},
		name:   "shared",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

type refreshTimeoutRunner struct {
	*fakeRunner
	mu          sync.Mutex
	inspects    int
	first       chan struct{}
	releaseBase chan struct{}
}

func (r *refreshTimeoutRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] != "inspect" {
		return r.fakeRunner.Run(ctx, args...)
	}
	r.mu.Lock()
	r.inspects++
	inspect := r.inspects
	r.mu.Unlock()
	switch inspect {
	case 1:
		close(r.first)
		created := strings.Replace(reuseTestInspectJSON(reuseTestUIDA, reuseTestGenA, false), `"Status":"running"`, `"Status":"created"`, 1)
		return []byte(created), nil, nil
	case 2:
		<-r.releaseBase
		return []byte(reuseTestInspectJSON(reuseTestUIDA, reuseTestGenA, false)), nil, nil
	default:
		return nil, nil, errors.New("temporary refreshed inspect failure")
	}
}

func TestReuseCallerRefreshTimeoutPreservesDeadlineExceeded(t *testing.T) {
	oldPoll, oldTimeout := reusePollInterval, reuseAttachTimeout
	reusePollInterval = time.Millisecond
	reuseAttachTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		reusePollInterval, reuseAttachTimeout = oldPoll, oldTimeout
	})

	runner := &refreshTimeoutRunner{
		fakeRunner:  newTestRunner(),
		first:       make(chan struct{}),
		releaseBase: make(chan struct{}),
	}
	runner.imagePresent = true
	joined := make(chan struct{})
	var joinedOnce sync.Once
	oldHook := reuseFlights.onJoin
	reuseFlights.onJoin = func(string) { joinedOnce.Do(func() { close(joined) }) }
	t.Cleanup(func() { reuseFlights.onJoin = oldHook })

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	type runResult struct {
		ctr *Container
		err error
	}
	leaderResult := make(chan runResult, 1)
	go func() {
		ctr, err := Run(ctx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(runner), withEngine(dockerEngine{}))
		leaderResult <- runResult{ctr: ctr, err: err}
	}()

	<-runner.first
	waiterResult := make(chan error, 1)
	go func() {
		_, err := Run(ctx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(runner), withEngine(dockerEngine{}))
		waiterResult <- err
	}()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("second caller did not join the reuse flight")
	}
	close(runner.releaseBase)

	if got := <-leaderResult; got.err != nil || got.ctr == nil {
		t.Fatalf("leader result = (%v, %v), want the ensure generation handle", got.ctr, got.err)
	}
	if err := <-waiterResult; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller error = %v, want context.DeadlineExceeded", err)
	}
}

type lazyUIDRunner struct {
	inspectDelay time.Duration
	mu           sync.Mutex
	deleted      []string
}

func (r *lazyUIDRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "inspect":
		// Keep inspect in flight while concurrent Terminate calls read the
		// lazy immutable-ID field.
		time.Sleep(r.inspectDelay)
		return []byte(ownedDockerInspect(reuseTestUIDA, reuseTestGenA, false, false)), nil, nil
	case "rm":
		r.mu.Lock()
		r.deleted = append(r.deleted, args[len(args)-1])
		r.mu.Unlock()
		return nil, nil, nil
	default:
		return nil, nil, nil
	}
}

func TestLazyUIDCacheConcurrentWithTerminate(t *testing.T) {
	t.Parallel()
	runner := &lazyUIDRunner{inspectDelay: 50 * time.Millisecond}
	ctr := &Container{
		id:       "shared",
		runner:   runner,
		eng:      dockerEngine{},
		creation: reuseTestGenA,
		sync:     &lockPack{uid: reuseTestUIDA},
	}

	start := make(chan struct{})
	cacheResult := make(chan error, 1)
	go func() {
		<-start
		_, err := ctr.cachedInfo(context.Background())
		cacheResult <- err
	}()

	const terminators = 8
	terminateResults := make(chan error, terminators)
	for range terminators {
		go func() {
			<-start
			terminateResults <- ctr.Terminate(context.Background())
		}()
	}
	close(start)

	if err := <-cacheResult; err != nil {
		t.Fatalf("cachedInfo: %v", err)
	}
	for range terminators {
		if err := <-terminateResults; err != nil {
			t.Fatalf("Terminate: %v", err)
		}
	}
	runner.mu.Lock()
	deleted := append([]string(nil), runner.deleted...)
	runner.mu.Unlock()
	if len(deleted) != terminators {
		t.Fatalf("delete calls = %d, want %d", len(deleted), terminators)
	}
	for _, target := range deleted {
		if target != reuseTestUIDA {
			t.Fatalf("deleted target = %q, want immutable UID", target)
		}
	}
}

func TestReuseContextErrorWrapsDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := reuseContextError(ctx, "shared")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "shared") {
		t.Fatalf("error = %v, want container name", err)
	}
}
