package container

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func staleCreatedDockerInspect(t *testing.T, spec reuseInspectSpec, mutate func(map[string]any)) []byte {
	t.Helper()
	data := dockerReuseInspectJSON(spec)
	var entries []map[string]any
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatal(err)
	}
	if _, ok := entries[0]["State"].(map[string]any); !ok {
		t.Fatal("inspect fixture has no State object")
	}
	if mutate != nil {
		mutate(entries[0])
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// staleCreatedReuseRunner answers inspect with one stale created generation
// until it is deleted, then reports absence until a new run creates a
// running generation.
type staleCreatedReuseRunner struct {
	*fakeRunner
	name       string
	staleJSON  []byte
	oldUID     string
	newUID     string
	labels     map[string]string
	created    bool
	deleted    bool
	runCalls   int
	deleteArgs [][]string
}

func newStaleCreatedReuseRunner(t *testing.T, mutate func(map[string]any)) *staleCreatedReuseRunner {
	t.Helper()
	const (
		oldUID      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		newUID      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		oldCreation = "1111111111111111"
	)
	f := newDockerTestRunner()
	f.imagePresent = true
	spec := reuseInspectSpec{
		uid:      oldUID,
		state:    "created",
		image:    "redis:7-alpine",
		creation: oldCreation,
		platform: "linux/amd64",
	}
	return &staleCreatedReuseRunner{
		fakeRunner: f,
		name:       "shared",
		staleJSON:  staleCreatedDockerInspect(t, spec, mutate),
		oldUID:     oldUID,
		newUID:     newUID,
	}
}

func (r *staleCreatedReuseRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "run":
		r.runCalls++
		r.labels = map[string]string{}
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				key, value, _ := strings.Cut(args[i+1], "=")
				r.labels[key] = value
			}
		}
		r.created = true
		return []byte(r.newUID + "\n"), nil, nil
	case "rm":
		r.deleteArgs = append(r.deleteArgs, append([]string(nil), args...))
		if args[len(args)-1] == r.oldUID {
			r.deleted = true
		}
		return []byte(args[len(args)-1] + "\n"), nil, nil
	case "inspect":
		if !r.created {
			if r.deleted {
				return nil, nil, &cli.CLIError{
					Binary:   "docker",
					Args:     args,
					ExitCode: 1,
					Stderr:   "Error response from daemon: No such container: " + args[len(args)-1],
				}
			}
			return r.staleJSON, nil, nil
		}
		return []byte(fmt.Sprintf(`[{"Id":%q,"Name":"/%s","Image":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Platform":"linux","State":{"Status":"running"},"HostConfig":{"NetworkMode":"bridge"},"Config":{"Image":"redis:7-alpine@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","Labels":%s},"NetworkSettings":{"IPAddress":"172.17.0.2","Networks":{"bridge":{}}}}]`,
			r.newUID, r.name, mustPruneJSON(r.labels))), nil, nil
	default:
		return r.fakeRunner.Run(ctx, args...)
	}
}

func TestReuseRecreatesStaleCreatedGeneration(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name: "old creation time",
			mutate: func(entry map[string]any) {
				entry["Created"] = now.Add(-2 * reuseCreatedStaleAfter).UTC().Format(time.RFC3339Nano)
			},
		},
		{
			name: "reported start error",
			mutate: func(entry map[string]any) {
				entry["Created"] = now.UTC().Format(time.RFC3339Nano)
				entry["State"].(map[string]any)["Error"] = "OCI runtime create failed"
			},
		},
		{
			name: "reported nonzero exit code",
			mutate: func(entry map[string]any) {
				entry["Created"] = now.UTC().Format(time.RFC3339Nano)
				entry["State"].(map[string]any)["ExitCode"] = 7
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newStaleCreatedReuseRunner(t, tc.mutate)
			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("shared"), WithReuse(), WithReuseAttachTimeout(time.Second),
				withRunner(r), withEngine(dockerEngine{}))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !ctr.Created() || ctr.Reused() {
				t.Fatalf("Created() = %v, Reused() = %v, want a fresh creation", ctr.Created(), ctr.Reused())
			}
			if r.runCalls != 1 {
				t.Fatalf("run calls = %d, want 1", r.runCalls)
			}
			if len(r.deleteArgs) != 1 {
				t.Fatalf("delete calls = %v, want one deletion of the stale generation", r.deleteArgs)
			}
			if got := r.deleteArgs[0][len(r.deleteArgs[0])-1]; got != r.oldUID {
				t.Fatalf("delete target = %q, want old immutable ID %s", got, r.oldUID)
			}
		})
	}
}

func TestReuseCreatedStaleDetectionRequiresFailureOrAge(t *testing.T) {
	t.Parallel()
	now := time.Now()
	fresh := &engineInfo{state: StateCreated, createdAt: now}
	if reuseCreatedStale(fresh, now) {
		t.Fatal("fresh created generation treated as stale")
	}
	zeroExit := &engineInfo{state: StateCreated, createdAt: now, exitCodeReported: true}
	if reuseCreatedStale(zeroExit, now) {
		t.Fatal("created generation with reported zero exit code treated as failed")
	}
	old := &engineInfo{state: StateCreated, createdAt: now.Add(-reuseCreatedStaleAfter - time.Second)}
	if !reuseCreatedStale(old, now) {
		t.Fatal("old created generation not treated as stale")
	}
	failed := &engineInfo{state: StateCreated, createdAt: now, stateError: "start failed"}
	if !reuseCreatedStale(failed, now) {
		t.Fatal("created generation with reported error not treated as failed")
	}
	exited := &engineInfo{state: StateCreated, createdAt: now, exitCode: 3, exitCodeReported: true}
	if !reuseCreatedStale(exited, now) {
		t.Fatal("created generation with nonzero exit code not treated as failed")
	}
	if reuseCreatedStale(&engineInfo{state: StateRunning, createdAt: now.Add(-time.Hour)}, now) {
		t.Fatal("running generation treated as stale created")
	}
}

type dockerCreatedGroupPruneRunner struct {
	deleted []string
}

func (r *dockerCreatedGroupPruneRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	id := strings.Repeat("c", 64)
	switch args[0] {
	case "ps":
		return []byte(id + "\n"), nil, nil
	case "inspect":
		return []byte(fmt.Sprintf(`[{"Id":%q,"Name":"/shared","State":{"Status":"created"},"Config":{"Labels":{%q:"true",%q:"true",%q:"0123456789abcdef",%q:"integration"}}}]`,
			id, managedLabel, reuseLabel, creationLabel, reuseGroupLabel)), nil, nil
	case "rm":
		r.deleted = append(r.deleted, args[len(args)-1])
		return []byte(id + "\n"), nil, nil
	default:
		return nil, nil, nil
	}
}

func TestDockerPruneReuseGroupRemovesCreated(t *testing.T) {
	t.Parallel()
	id := strings.Repeat("c", 64)
	r := &dockerCreatedGroupPruneRunner{}
	removed, err := pruneReuseGroupWith(context.Background(), r, dockerEngine{}, "integration")
	if err != nil {
		t.Fatalf("PruneReuseGroup: %v", err)
	}
	if len(removed) != 1 || removed[0] != id {
		t.Fatalf("removed = %v, want [%s]", removed, id)
	}
	if len(r.deleted) != 1 || r.deleted[0] != id {
		t.Fatalf("deleted = %v, want [%s]", r.deleted, id)
	}
}

func TestPruneAppleRemovesCreatedManagedContainer(t *testing.T) {
	t.Parallel()
	const creation = "aaaaaaaaaaaaaaaa"
	fixture := pruneFixture("created", creation, string(StateCreated), "", true)
	r := &pruneSafetyRunner{
		list:     []pruneFixtureContainer{fixture},
		inspects: []pruneFixtureContainer{fixture},
	}
	removed, err := pruneWith(context.Background(), r, appleEngine{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(removed) != 1 || removed[0] != "created" {
		t.Fatalf("removed = %v, want [created]", removed)
	}
	if len(r.deleted) != 1 || r.deleted[0] != "created" {
		t.Fatalf("deleted = %v, want [created]", r.deleted)
	}
}

// createdThenRunningReuseRunner returns a stale created generation on the
// first inspect, then a running container with the same generation on later
// inspects. It models a stale decision racing with a peer that started the
// generation before the guarded delete.
type createdThenRunningReuseRunner struct {
	*fakeRunner
	createdJSON  []byte
	runningJSON  []byte
	inspectCalls int
	deleteCalls  int
	runCalls     int
}

func newCreatedThenRunningReuseRunner(t *testing.T) *createdThenRunningReuseRunner {
	t.Helper()
	const (
		uid      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		creation = "1111111111111111"
	)
	f := newDockerTestRunner()
	f.imagePresent = true
	spec := reuseInspectSpec{
		uid:      uid,
		state:    "created",
		image:    "redis:7-alpine",
		creation: creation,
		platform: "linux/amd64",
	}
	createdJSON := staleCreatedDockerInspect(t, spec, func(entry map[string]any) {
		entry["Created"] = time.Now().Add(-2 * reuseCreatedStaleAfter).UTC().Format(time.RFC3339Nano)
	})
	spec.state = "running"
	return &createdThenRunningReuseRunner{
		fakeRunner:  f,
		createdJSON: createdJSON,
		runningJSON: dockerReuseInspectJSON(spec),
	}
}

func (r *createdThenRunningReuseRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "inspect":
		r.inspectCalls++
		if r.inspectCalls == 1 {
			return r.createdJSON, nil, nil
		}
		return r.runningJSON, nil, nil
	case "rm":
		r.deleteCalls++
		return nil, nil, fmt.Errorf("unexpected delete: %v", args)
	case "run":
		r.runCalls++
		return nil, nil, fmt.Errorf("unexpected run: %v", args)
	default:
		return r.fakeRunner.Run(ctx, args...)
	}
}

func TestReuseCreatedStartedBeforeDeleteAttachesWithoutDeleting(t *testing.T) {
	r := newCreatedThenRunningReuseRunner(t)
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("shared"), WithReuse(), WithReuseAttachTimeout(time.Second),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ctr.Created() || !ctr.Reused() {
		t.Fatalf("Created() = %v, Reused() = %v, want attach to the started generation", ctr.Created(), ctr.Reused())
	}
	if r.deleteCalls != 0 {
		t.Fatalf("delete calls = %d, want 0 after the same generation became running", r.deleteCalls)
	}
	if r.runCalls != 0 {
		t.Fatalf("run calls = %d, want 0 when attaching to the started generation", r.runCalls)
	}
}
