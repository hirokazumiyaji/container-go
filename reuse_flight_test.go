package container

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func newFlightCreatedContainer(runner *resettableReuseCreateRunner) *Container {
	runner.created.Store(true)
	return &Container{
		id:       "shared",
		runner:   runner,
		eng:      appleEngine{},
		creation: "0123456789abcdef",
		created:  true,
		sync:     &lockPack{},
	}
}

func TestReuseFlightWaiterUnusableResultDiscardsCreatedGeneration(t *testing.T) {
	t.Parallel()
	var g reuseFlightGroup
	joined := make(chan struct{})
	var joinedOnce sync.Once
	g.onJoin = func(string) { joinedOnce.Do(func() { close(joined) }) }

	runner := newResettableReuseCreateRunner()
	ctr := newFlightCreatedContainer(runner)
	leaderOnlyErr := errors.New("leader-only result")

	leaderCtx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	leaderDone := make(chan error, 1)
	go func() {
		_, _, _, err := g.do(leaderCtx, "key", func() (*Container, error) {
			close(started)
			<-release
			return ctr, leaderOnlyErr
		})
		leaderDone <- err
	}()
	<-started

	type waiterOutcome struct {
		created bool
		leader  bool
		err     error
	}
	waiterDone := make(chan waiterOutcome, 1)
	go func() {
		_, created, leader, err := g.do(context.Background(), "key", func() (*Container, error) {
			return nil, errors.New("waiter unexpectedly executed the flight")
		})
		waiterDone <- waiterOutcome{created: created, leader: leader, err: err}
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never joined the in-flight key")
	}

	cancel()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	close(release)

	waiter := <-waiterDone
	if waiter.leader {
		t.Fatal("waiter reported leader role")
	}
	if waiter.created {
		t.Fatal("waiter claimed creation from an unusable leader-only result")
	}
	if !errors.Is(waiter.err, leaderOnlyErr) {
		t.Fatalf("waiter error = %v, want leader-only error", waiter.err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for countRunnerCalls(runner.fakeRunner, "delete") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("waiter did not discard the created generation")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReuseFlightLeaderCanceledAfterFinishDiscardsCreatedGeneration(t *testing.T) {
	t.Parallel()
	var g reuseFlightGroup
	joined := make(chan struct{})
	g.onJoin = func(string) { close(joined) }

	runner := newResettableReuseCreateRunner()
	ctr := newFlightCreatedContainer(runner)
	f := &reuseFlight{
		done:           make(chan struct{}),
		leaderResolved: make(chan struct{}),
		active:         1,
	}
	g.inflight = map[string]*reuseFlight{"key": f}

	type waiterOutcome struct {
		created bool
		leader  bool
		err     error
	}
	waiterDone := make(chan waiterOutcome, 1)
	go func() {
		_, created, leader, err := g.do(context.Background(), "key", func() (*Container, error) {
			return nil, errors.New("waiter unexpectedly executed the flight")
		})
		waiterDone <- waiterOutcome{created: created, leader: leader, err: err}
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter never joined the in-flight key")
	}

	// The flight finishes first, then the leader is canceled before it can
	// observe the result. Waiters must not receive the created generation.
	g.finish(f, "key", ctr, nil)
	g.leave(f, "key", true)

	waiter := <-waiterDone
	if waiter.leader {
		t.Fatal("waiter reported leader role")
	}
	if waiter.created {
		t.Fatal("waiter claimed creation after the leader canceled post-finish")
	}
	if !errors.Is(waiter.err, errReuseFlightRetry) {
		t.Fatalf("waiter error = %v, want errReuseFlightRetry", waiter.err)
	}
	if got := countRunnerCalls(runner.fakeRunner, "delete"); got != 1 {
		t.Fatalf("delete calls = %d, want 1", got)
	}
	g.mu.Lock()
	_, remains := g.inflight["key"]
	g.mu.Unlock()
	if remains {
		t.Fatal("discarded flight remains in the inflight map")
	}
}
