package container

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var (
	// errReuseFlightRetry tells a caller that joined a flight whose created
	// generation was discarded to start a fresh flight.
	errReuseFlightRetry = errors.New("reuse flight generation was discarded")
	// errReuseCreateAbandoned is the cause recorded when a created generation
	// is discarded because its creator left without receiving it.
	errReuseCreateAbandoned = errors.New("reuse creation abandoned by its creator")
)

// reuseFlightGroup collapses concurrent WithReuse get-or-create calls that
// share a key into one ensure operation. The caller that starts the flight is
// its leader; later callers wait for the shared result.
//
// A created generation carries a single creation ownership. The flight leader
// claims it when it receives the result. Waiters wait until the leader either
// receives the result or leaves first; if the leader leaves before the flight
// finishes, the first remaining waiter that receives the generation claims
// creation. If the leader leaves after the flight finished while creation is
// still unclaimed, or if the flight finishes without any caller receiving a
// usable result, the created generation is discarded with cleanupReuseCreate
// before the next caller can start a fresh flight.
type reuseFlightGroup struct {
	mu       sync.Mutex
	inflight map[string]*reuseFlight
	onJoin   func(key string) // test hook: invoked when a waiter joins an in-flight key
}

type reuseFlight struct {
	done           chan struct{}
	leaderResolved chan struct{}

	// guarded by reuseFlightGroup.mu
	result               *Container
	err                  error
	finished             bool
	active               int
	received             bool
	createdClaimed       bool
	leaderLeft           bool
	leaderResolvedClosed bool
	abandoning           bool
	cleanupErr           error
	cleanupDone          chan struct{}
}

// do runs fn once per key while callers are in flight. It returns the shared
// result, whether this caller owns the generation's creation, whether this
// caller started the flight, and the result error. A caller whose context ends
// before it receives the result observes its own context error.
func (g *reuseFlightGroup) do(ctx context.Context, key string, fn func() (*Container, error)) (*Container, bool, bool, error) {
	g.mu.Lock()
	if g.inflight == nil {
		g.inflight = map[string]*reuseFlight{}
	}
	if f, ok := g.inflight[key]; ok {
		if f.abandoning {
			cleanupDone := f.cleanupDone
			g.mu.Unlock()
			return nil, false, false, g.waitForCleanup(ctx, f, cleanupDone)
		}
		f.active++
		onJoin := g.onJoin
		g.mu.Unlock()
		if onJoin != nil {
			onJoin(key)
		}
		value, created, err := g.join(ctx, f, key, false)
		return value, created, false, err
	}
	f := &reuseFlight{
		done:           make(chan struct{}),
		leaderResolved: make(chan struct{}),
		active:         1,
	}
	g.inflight[key] = f
	g.mu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				g.finish(f, key, nil, fmt.Errorf("flight panic: %v", r))
			}
		}()
		value, err := fn()
		g.finish(f, key, value, err)
	}()

	value, created, err := g.join(ctx, f, key, true)
	return value, created, true, err
}

func (g *reuseFlightGroup) join(ctx context.Context, f *reuseFlight, key string, leader bool) (*Container, bool, error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		g.leave(f, key, leader)
		return nil, false, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		g.leave(f, key, leader)
		return nil, false, err
	}
	if !leader {
		select {
		case <-f.leaderResolved:
		case <-ctx.Done():
			g.leave(f, key, false)
			return nil, false, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			g.leave(f, key, false)
			return nil, false, err
		}
		g.mu.Lock()
		if f.abandoning {
			cleanupDone := f.cleanupDone
			f.active--
			g.mu.Unlock()
			return nil, false, g.waitForCleanup(ctx, f, cleanupDone)
		}
		g.mu.Unlock()
	}
	return g.receive(f, key, leader)
}

func (g *reuseFlightGroup) leave(f *reuseFlight, key string, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f.active--
	if leader {
		f.leaderLeft = true
		g.closeLeaderResolvedLocked(f)
	}
	if f.finished && leader && f.result != nil && f.result.created && !f.createdClaimed && !f.abandoning {
		g.abandonLocked(f, key)
		return
	}
	if f.finished && !f.received && f.active == 0 && !f.abandoning {
		g.abandonLocked(f, key)
	}
}

func (g *reuseFlightGroup) receive(f *reuseFlight, key string, leader bool) (*Container, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f.active--
	// Only the leader may receive a usable handle together with an error;
	// waiters receiving an error cannot claim the generation, so letting
	// them leave triggers the discard when the leader was canceled.
	usable := f.result == nil || f.err == nil || leader
	if usable {
		created := false
		if f.result != nil && f.result.created && !f.createdClaimed && (leader || f.leaderLeft) {
			f.createdClaimed = true
			created = true
		}
		f.received = true
		if g.inflight[key] == f {
			delete(g.inflight, key)
		}
		if leader {
			g.closeLeaderResolvedLocked(f)
		}
		return f.result, created, f.err
	}
	if f.active == 0 && !f.received && !f.abandoning {
		g.abandonLocked(f, key)
	}
	return nil, false, f.err
}

func (g *reuseFlightGroup) finish(f *reuseFlight, key string, result *Container, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f.result = result
	f.err = err
	f.finished = true
	if f.active == 0 && !f.received && !f.abandoning {
		g.abandonLocked(f, key)
		return
	}
	close(f.done)
}

func (g *reuseFlightGroup) waitForCleanup(ctx context.Context, f *reuseFlight, cleanupDone <-chan struct{}) error {
	select {
	case <-cleanupDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	cleanupErr := f.cleanupErr
	g.mu.Unlock()
	if cleanupErr != nil {
		return cleanupErr
	}
	return errReuseFlightRetry
}

func (g *reuseFlightGroup) abandonLocked(f *reuseFlight, key string) {
	f.abandoning = true
	f.cleanupDone = make(chan struct{})
	ctr := f.result
	go func() {
		var cleanupErr error
		if ctr != nil && ctr.created {
			if err := cleanupReuseCreate(context.Background(), ctr, errReuseCreateAbandoned); errors.Is(err, ErrCleanupFailed) {
				cleanupErr = err
			}
		}
		g.mu.Lock()
		f.cleanupErr = cleanupErr
		if g.inflight[key] == f {
			delete(g.inflight, key)
		}
		close(f.cleanupDone)
		g.mu.Unlock()
	}()
}

func (g *reuseFlightGroup) closeLeaderResolvedLocked(f *reuseFlight) {
	if !f.leaderResolvedClosed {
		f.leaderResolvedClosed = true
		close(f.leaderResolved)
	}
}
