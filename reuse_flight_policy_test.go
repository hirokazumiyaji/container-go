package container

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// reuseFlightPolicyRunner is a Docker fake whose image store and container
// lifecycle can be paused independently so concurrent reuse callers can be
// held in a shared flight while a peer arrives with another image policy.
type reuseFlightPolicyRunner struct {
	*reuseRunner

	mu                  sync.Mutex
	imagePresent        bool
	imageInspectJSON    []byte
	pullCalls           int
	pullAttempts        int
	firstPullFails      bool
	containerInspects   int
	pullStarted         chan struct{}
	releasePull         chan struct{}
	pullStartedOnce     sync.Once
	firstInspectStarted chan struct{}
	releaseFirstInspect chan struct{}
}

func newReuseFlightPolicyRunner() *reuseFlightPolicyRunner {
	return &reuseFlightPolicyRunner{
		reuseRunner:      &reuseRunner{docker: true, containerImage: "redis:7-alpine"},
		imagePresent:     true,
		imageInspectJSON: []byte(`[{"Id":"` + reuseImageID + `"}]`),
	}
}

func (r *reuseFlightPolicyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch {
	case len(args) >= 2 && args[0] == "image" && args[1] == "inspect":
		r.mu.Lock()
		present, body := r.imagePresent, r.imageInspectJSON
		r.mu.Unlock()
		if !present {
			return nil, nil, &cli.CLIError{
				Binary:   "docker",
				Args:     args,
				ExitCode: 1,
				Stderr:   "Error response from daemon: No such image: " + args[len(args)-1],
			}
		}
		return body, nil, nil
	case len(args) > 0 && args[0] == "pull":
		r.mu.Lock()
		attempt := r.pullAttempts
		r.pullAttempts++
		r.mu.Unlock()
		if attempt == 0 && r.pullStarted != nil {
			r.pullStartedOnce.Do(func() { close(r.pullStarted) })
		}
		if attempt == 0 && r.releasePull != nil {
			select {
			case <-r.releasePull:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		r.mu.Lock()
		fail := attempt == 0 && r.firstPullFails
		if fail {
			r.mu.Unlock()
			return nil, nil, &cli.CLIError{
				Binary:   "docker",
				Args:     args,
				ExitCode: 1,
				Stderr:   "injected pull failure",
			}
		}
		r.imagePresent = true
		r.pullCalls++
		r.mu.Unlock()
		return nil, nil, nil
	case len(args) > 0 && args[0] == "inspect":
		r.mu.Lock()
		first := r.containerInspects == 0 && r.firstInspectStarted != nil
		r.containerInspects++
		r.mu.Unlock()
		if first {
			close(r.firstInspectStarted)
			select {
			case <-r.releaseFirstInspect:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		r.reuseRunner.mu.Lock()
		created := r.created
		r.reuseRunner.mu.Unlock()
		if !created {
			return nil, nil, &cli.CLIError{
				Binary:   "docker",
				Args:     args,
				ExitCode: 1,
				Stderr:   "Error response from daemon: No such object: " + args[len(args)-1],
			}
		}
	}
	return r.reuseRunner.Run(ctx, args...)
}

func (r *reuseFlightPolicyRunner) pullCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pullCalls
}

func TestReuseFlightKeyIncludesImageResolutionPolicy(t *testing.T) {
	t.Parallel()
	keys := map[string]string{}
	for _, tc := range []struct {
		name    string
		options []Option
	}{
		{name: "PullMissing"},
		{name: "PullMissing with allow mutable tag", options: []Option{WithAllowMutableImageTag()}},
		{name: "PullAlways", options: []Option{WithPullPolicy(PullAlways)}},
		{name: "PullAlways with allow mutable tag", options: []Option{WithPullPolicy(PullAlways), WithAllowMutableImageTag()}},
		{name: "PullNever", options: []Option{WithPullPolicy(PullNever)}},
		{name: "PullNever with allow mutable tag", options: []Option{WithPullPolicy(PullNever), WithAllowMutableImageTag()}},
	} {
		cfg := newConfig()
		cfg.eng = dockerEngine{}
		cfg.name = "shared"
		for _, option := range tc.options {
			if err := option(cfg); err != nil {
				t.Fatal(err)
			}
		}
		key := reuseFlightKey(cfg, "image")
		for other, otherKey := range keys {
			if key == otherKey {
				t.Fatalf("%s shares a flight with %s", tc.name, other)
			}
		}
		keys[tc.name] = key
	}
}

func TestReusePullNeverLeaderDoesNotBlockPullMissingWaiter(t *testing.T) {
	r := newReuseFlightPolicyRunner()
	r.imageID = reuseImageID
	r.imagePresent = false
	r.firstInspectStarted = make(chan struct{})
	r.releaseFirstInspect = make(chan struct{})
	var releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(r.releaseFirstInspect) }) }
	defer releaseInspect()

	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithPullPolicy(PullNever),
			withRunner(r), withEngine(dockerEngine{}))
		leaderErr <- err
	}()
	<-r.firstInspectStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(r), withEngine(dockerEngine{}))
		waiterErr <- err
	}()

	var err error
	select {
	case err = <-waiterErr:
	case <-joined:
		releaseInspect()
		leader := <-leaderErr
		waiter := <-waiterErr
		t.Fatalf("PullMissing waiter joined PullNever leader flight: waiter=%v leader=%v", waiter, leader)
	}
	releaseInspect()
	if err != nil {
		t.Fatalf("PullMissing waiter inherited the PullNever leader result: %v", err)
	}
	if err := <-leaderErr; err != nil {
		t.Fatalf("PullNever leader: %v", err)
	}
	if got := r.pullCount(); got != 1 {
		t.Fatalf("pull calls = %d, want 1 from the PullMissing waiter", got)
	}
}

func TestReusePullMissingLeaderDoesNotSatisfyPullNeverWaiter(t *testing.T) {
	r := newReuseFlightPolicyRunner()
	r.imageID = reuseImageID
	r.imagePresent = false
	r.pullStarted = make(chan struct{})
	r.releasePull = make(chan struct{})
	var releaseOnce sync.Once
	releasePull := func() { releaseOnce.Do(func() { close(r.releasePull) }) }
	defer releasePull()

	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(r), withEngine(dockerEngine{}))
		leaderErr <- err
	}()
	<-r.pullStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithPullPolicy(PullNever),
			withRunner(r), withEngine(dockerEngine{}))
		waiterErr <- err
	}()

	var err error
	select {
	case err = <-waiterErr:
	case <-joined:
		releasePull()
		leader := <-leaderErr
		waiter := <-waiterErr
		t.Fatalf("PullNever waiter joined PullMissing leader flight: waiter=%v leader=%v", waiter, leader)
	}
	releasePull()
	if !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("PullNever waiter error = %v, want ErrImageNotFound", err)
	}
	if err := <-leaderErr; err != nil {
		t.Fatalf("PullMissing leader: %v", err)
	}
	if got := r.pullCount(); got != 1 {
		t.Fatalf("pull calls = %d, want 1 from the PullMissing leader", got)
	}
}

func TestReusePullMissingLeaderPullFailureDoesNotFailPullAlwaysWaiter(t *testing.T) {
	r := newReuseFlightPolicyRunner()
	r.imageID = reuseImageID
	r.imagePresent = false
	r.firstPullFails = true
	r.pullStarted = make(chan struct{})
	r.releasePull = make(chan struct{})
	var releaseOnce sync.Once
	releasePull := func() { releaseOnce.Do(func() { close(r.releasePull) }) }
	defer releasePull()

	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(r), withEngine(dockerEngine{}))
		leaderErr <- err
	}()
	<-r.pullStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(r), withEngine(dockerEngine{}))
		waiterErr <- err
	}()

	var err error
	select {
	case err = <-waiterErr:
	case <-joined:
		releasePull()
		leader := <-leaderErr
		waiter := <-waiterErr
		t.Fatalf("PullAlways waiter joined PullMissing leader flight: waiter=%v leader=%v", waiter, leader)
	}
	releasePull()
	if err != nil {
		t.Fatalf("PullAlways waiter inherited the PullMissing leader pull failure: %v", err)
	}
	leader := <-leaderErr
	if leader == nil || !strings.Contains(leader.Error(), "injected pull failure") {
		t.Fatalf("PullMissing leader error = %v, want injected pull failure", leader)
	}
	if got := r.pullCount(); got != 1 {
		t.Fatalf("successful pull calls = %d, want 1 from the PullAlways waiter", got)
	}
}

func TestReusePullAlwaysLeaderMissingImageDoesNotBlockPullMissingWaiter(t *testing.T) {
	r := newReuseFlightPolicyRunner()
	r.imageID = reuseImageID
	r.imagePresent = true
	r.firstInspectStarted = make(chan struct{})
	r.releaseFirstInspect = make(chan struct{})
	var releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(r.releaseFirstInspect) }) }
	defer releaseInspect()

	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(r), withEngine(dockerEngine{}))
		leaderErr <- err
	}()
	<-r.firstInspectStarted

	// The PullAlways leader has already pulled. If the image disappears before
	// its in-flight resolution, only the PullMissing waiter may fetch it again.
	r.mu.Lock()
	r.imagePresent = false
	r.mu.Unlock()

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(r), withEngine(dockerEngine{}))
		waiterErr <- err
	}()

	var err error
	select {
	case err = <-waiterErr:
	case <-joined:
		releaseInspect()
		leader := <-leaderErr
		waiter := <-waiterErr
		t.Fatalf("PullMissing waiter joined PullAlways leader flight: waiter=%v leader=%v", waiter, leader)
	}
	releaseInspect()
	if err != nil {
		t.Fatalf("PullMissing waiter: %v", err)
	}
	if err := <-leaderErr; err != nil {
		t.Fatalf("PullAlways leader: %v", err)
	}
	if got := r.pullCount(); got != 2 {
		t.Fatalf("successful pull calls = %d, want the pre-pull and the waiter pull", got)
	}
}

func TestReuseConcurrentMutableTagPolicyIsolation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		leaderAllow bool
		waiterAllow bool
		wantLeader  error
		wantWaiter  error
	}{
		{
			name:        "fail-closed leader does not fail opt-in waiter",
			leaderAllow: false,
			waiterAllow: true,
			wantLeader:  ErrImageIdentityUnavailable,
		},
		{
			name:        "opt-in leader does not satisfy fail-closed waiter",
			leaderAllow: true,
			waiterAllow: false,
			wantWaiter:  ErrImageIdentityUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReuseFlightPolicyRunner()
			r.imageInspectJSON = []byte("[{}]")
			r.firstInspectStarted = make(chan struct{})
			r.releaseFirstInspect = make(chan struct{})
			var releaseOnce sync.Once
			releaseInspect := func() { releaseOnce.Do(func() { close(r.releaseFirstInspect) }) }
			defer releaseInspect()

			options := func(allow bool) []Option {
				opts := []Option{WithName("shared"), WithReuse(), withRunner(r), withEngine(dockerEngine{})}
				if allow {
					opts = append(opts, WithAllowMutableImageTag())
				}
				return opts
			}

			joined := waitForReuseFlightJoin(t)
			leaderErr := make(chan error, 1)
			go func() {
				_, err := Run(context.Background(), "redis:7-alpine", options(tc.leaderAllow)...)
				leaderErr <- err
			}()
			<-r.firstInspectStarted

			waiterErr := make(chan error, 1)
			go func() {
				_, err := Run(context.Background(), "redis:7-alpine", options(tc.waiterAllow)...)
				waiterErr <- err
			}()

			var err error
			select {
			case err = <-waiterErr:
			case <-joined:
				releaseInspect()
				leader := <-leaderErr
				waiter := <-waiterErr
				t.Fatalf("waiter joined a flight with a different mutable-tag policy: waiter=%v leader=%v", waiter, leader)
			}
			releaseInspect()
			leader := <-leaderErr
			for _, check := range []struct {
				role string
				got  error
				want error
			}{
				{role: "leader", got: leader, want: tc.wantLeader},
				{role: "waiter", got: err, want: tc.wantWaiter},
			} {
				if check.want == nil {
					if check.got != nil {
						t.Fatalf("%s: %v", check.role, check.got)
					}
					continue
				}
				if !errors.Is(check.got, check.want) {
					t.Fatalf("%s error = %v, want %v", check.role, check.got, check.want)
				}
			}
		})
	}
}
