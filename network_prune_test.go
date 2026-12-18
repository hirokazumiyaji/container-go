package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

type networkPruneRunner struct {
	*fakeRunner
	mu            sync.Mutex
	networkCall   [][]string
	listStdout    string
	listErr       error
	inspectJSON   map[string]string
	inspectErr    map[string]error
	removeErr     map[string]error
	removed       []string
	networkRefs   map[string]string
	networkRefErr map[string]error
	psNetwork     [][]string
}

func (r *networkPruneRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "ps" {
		for _, arg := range args {
			if name, ok := strings.CutPrefix(arg, "network="); ok {
				r.mu.Lock()
				r.psNetwork = append(r.psNetwork, append([]string(nil), args...))
				r.mu.Unlock()
				if err := r.networkRefErr[name]; err != nil {
					return nil, nil, err
				}
				return []byte(r.networkRefs[name]), nil, nil
			}
		}
	}
	if len(args) > 0 && args[0] == "network" {
		r.mu.Lock()
		r.networkCall = append(r.networkCall, append([]string(nil), args...))
		r.mu.Unlock()
		if len(args) < 2 {
			return nil, nil, fmt.Errorf("unexpected network command: %v", args)
		}
		target := args[len(args)-1]
		switch args[1] {
		case "ls":
			return []byte(r.listStdout), nil, r.listErr
		case "inspect":
			if err := r.inspectErr[target]; err != nil {
				return nil, nil, err
			}
			return []byte(r.inspectJSON[target]), nil, nil
		case "rm", "remove":
			if err := r.removeErr[target]; err != nil {
				return nil, nil, err
			}
			r.mu.Lock()
			r.removed = append(r.removed, target)
			r.mu.Unlock()
			return nil, nil, nil
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}

func (r *networkPruneRunner) callsFor(subcommand string) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out [][]string
	for _, call := range r.networkCall {
		if len(call) > 1 && call[1] == subcommand {
			out = append(out, append([]string(nil), call...))
		}
	}
	return out
}

func managedNetworkJSON(id, name, creation, created string, extra map[string]string, attached bool) string {
	labels := map[string]string{managedLabel: "true", creationLabel: creation}
	for key, value := range extra {
		labels[key] = value
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		panic(err)
	}
	containers := "{}"
	if attached {
		containers = `{"endpoint":{}}`
	}
	if created == "" {
		created = time.Now().Add(-time.Hour).Format(time.RFC3339)
	}
	return fmt.Sprintf(`[{"Id":%q,"Name":%q,"Created":%q,"Labels":%s,"Containers":%s}]`,
		id, name, created, encoded, containers)
}

func TestPruneRemovesManagedDockerNetwork(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: networkTestID + "\n",
		inspectJSON: map[string]string{
			networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(removed, []string{networkTestID}) {
		t.Fatalf("removed = %v, want [%s]", removed, networkTestID)
	}
	lists := r.callsFor("ls")
	if len(lists) != 1 || !slices.Contains(lists[0], "label="+managedLabel+"=true") {
		t.Fatalf("network ls args = %v, want managed label filter", lists)
	}
	if calls := r.callsFor("inspect"); len(calls) != 1 {
		t.Fatalf("network inspect calls = %v, want candidate verification", calls)
	}
	if calls := r.callsFor("rm"); len(calls) != 1 || !slices.Equal(calls[0], []string{"network", "rm", networkTestID}) {
		t.Fatalf("network rm calls = %v, want delete by verified ID", calls)
	}
}

func TestPruneSkipsUnmanagedAttachedAndUnverifiedNetworks(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	unmanagedID := "2222222222222222222222222222222222222222222222222222222222222222"
	attachedID := "3333333333333333333333333333333333333333333333333333333333333333"
	badCreationID := "4444444444444444444444444444444444444444444444444444444444444444"
	eligibleID := "5555555555555555555555555555555555555555555555555555555555555555"
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n", unmanagedID, attachedID, badCreationID, eligibleID, "not a valid network"),
		inspectJSON: map[string]string{
			unmanagedID:   `[{"Id":"` + unmanagedID + `","Name":"unmanaged","Labels":{"team":"alpha"}}]`,
			attachedID:    managedNetworkJSON(attachedID, "attached", creation, "", nil, true),
			badCreationID: managedNetworkJSON(badCreationID, "bad-creation", "not-a-generation", "", nil, false),
			eligibleID:    managedNetworkJSON(eligibleID, "eligible", creation, "", nil, false),
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(removed, []string{eligibleID}) {
		t.Fatalf("removed = %v, want [%s]", removed, eligibleID)
	}
	if calls := r.callsFor("rm"); len(calls) != 1 || calls[0][len(calls[0])-1] != eligibleID {
		t.Fatalf("network rm calls = %v, want only %s", calls, eligibleID)
	}
}

func TestPruneNetworkSkipsRemovalRace(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: networkTestID + "\n",
		inspectJSON: map[string]string{
			networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
		},
		removeErr: map[string]error{
			networkTestID: &cli.CLIError{
				Binary:   "docker",
				Args:     []string{"network", "rm", networkTestID},
				ExitCode: 1,
				Stderr:   "Error response from daemon: error while removing network: network testnet id " + networkTestID + " has active endpoints",
			},
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{})
	if err != nil || len(removed) != 0 {
		t.Fatalf("prune=(%v,%v), want in-use network skipped", removed, err)
	}
}

func TestPruneNetworkSkipsContainerReferences(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry-run=%v", dryRun), func(t *testing.T) {
			r := &networkPruneRunner{
				fakeRunner: newDockerTestRunner(),
				listStdout: networkTestID + "\n",
				inspectJSON: map[string]string{
					networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
				},
				networkRefs: map[string]string{"testnet": cleanupDockerIDOne + "\n"},
			}
			var opts []PruneOption
			if dryRun {
				opts = append(opts, WithPruneDryRun())
			}
			removed, err := pruneWith(context.Background(), r, dockerEngine{}, opts...)
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if len(removed) != 0 {
				t.Fatalf("removed = %v, want referenced network preserved", removed)
			}
			if calls := r.callsFor("rm"); len(calls) != 0 {
				t.Fatalf("referenced network was removed: %v", calls)
			}
			if len(r.psNetwork) != 1 {
				t.Fatalf("container reference queries = %v, want one", r.psNetwork)
			}
			for _, want := range []string{"ps", "--all", "--filter", "network=testnet"} {
				if !slices.Contains(r.psNetwork[0], want) {
					t.Errorf("container reference args = %v, missing %q", r.psNetwork[0], want)
				}
			}
		})
	}
}

func TestPruneNetworkReferenceErrorSkipsOnlyThatNetwork(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	const otherID = "8888888888888888888888888888888888888888888888888888888888888888"
	const thirdID = "9999999999999999999999999999999999999999999999999999999999999999"
	refErrOne := errors.New("injected first reference query failure")
	refErrTwo := errors.New("injected second reference query failure")
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: networkTestID + "\n" + otherID + "\n" + thirdID + "\n",
		inspectJSON: map[string]string{
			networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
			otherID:       managedNetworkJSON(otherID, "other", creation, "", nil, false),
			thirdID:       managedNetworkJSON(thirdID, "third", creation, "", nil, false),
		},
		networkRefErr: map[string]error{
			"testnet": refErrOne,
			"third":   refErrTwo,
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{})
	if err == nil {
		t.Fatal("prune succeeded, want joined reference check errors")
	}
	if !slices.Equal(removed, []string{otherID}) {
		t.Fatalf("removed = %v, want only the network whose reference check succeeded", removed)
	}
	if !errors.Is(err, refErrOne) || !errors.Is(err, refErrTwo) {
		t.Fatalf("error = %v, want both joined reference check failures", err)
	}
	if !strings.Contains(err.Error(), networkTestID) || !strings.Contains(err.Error(), thirdID) {
		t.Fatalf("error = %v, want both skipped network IDs", err)
	}
	if calls := r.callsFor("rm"); len(calls) != 1 || calls[0][len(calls[0])-1] != otherID {
		t.Fatalf("network rm calls = %v, want only %s", calls, otherID)
	}
}

func TestPruneNetworkInspectAndRemoveErrorsContinue(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	inspectFailID := strings.Repeat("a", 64)
	removeFailID := strings.Repeat("b", 64)
	goodID := strings.Repeat("c", 64)
	inspectErr := errors.New("injected network inspect failure")
	removeErr := errors.New("injected network remove failure")
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: inspectFailID + "\n" + removeFailID + "\n" + goodID + "\n",
		inspectJSON: map[string]string{
			removeFailID: managedNetworkJSON(removeFailID, "remove-fail", creation, "", nil, false),
			goodID:       managedNetworkJSON(goodID, "good", creation, "", nil, false),
		},
		inspectErr: map[string]error{
			inspectFailID: inspectErr,
		},
		removeErr: map[string]error{
			removeFailID: removeErr,
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{})
	if err == nil {
		t.Fatal("prune succeeded, want joined inspect and remove errors")
	}
	if !slices.Equal(removed, []string{goodID}) {
		t.Fatalf("removed = %v, want [%s]", removed, goodID)
	}
	if !errors.Is(err, inspectErr) || !errors.Is(err, removeErr) {
		t.Fatalf("error = %v, want both joined per-network failures", err)
	}
	if !strings.Contains(err.Error(), inspectFailID) || !strings.Contains(err.Error(), removeFailID) {
		t.Fatalf("error = %v, want both failed network IDs", err)
	}
	removes := r.callsFor("rm")
	if len(removes) != 2 {
		t.Fatalf("network rm calls = %v, want failed-remove and successful networks", removes)
	}
	removedTargets := map[string]bool{}
	for _, call := range removes {
		removedTargets[call[len(call)-1]] = true
	}
	if removedTargets[inspectFailID] || !removedTargets[removeFailID] || !removedTargets[goodID] {
		t.Fatalf("network rm targets = %v, want remove-fail and good only", removedTargets)
	}
}

func TestPruneNetworkMinimumAgeProtectsNewNetwork(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		created time.Time
		want    bool
	}{
		{name: "recent", created: now.Add(-5 * time.Second), want: false},
		{name: "inside slow image pull window", created: now.Add(-5 * time.Minute), want: false},
		{name: "older than minimum", created: now.Add(-networkPruneMinimumAge - time.Second), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &networkPruneRunner{
				fakeRunner: newDockerTestRunner(),
				listStdout: networkTestID + "\n",
				inspectJSON: map[string]string{
					networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, tc.created.Format(time.RFC3339), nil, false),
				},
			}
			removed, err := pruneWithConfig(context.Background(), r, dockerEngine{}, pruneConfig{
				now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if got := slices.Contains(removed, networkTestID); got != tc.want {
				t.Fatalf("removed = %v, want network removed=%v", removed, tc.want)
			}
		})
	}
}

func TestPruneNetworkDryRun(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: networkTestID + "\n",
		inspectJSON: map[string]string{
			networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
		},
	}
	removed, err := pruneWith(context.Background(), r, dockerEngine{}, WithPruneDryRun())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(removed, []string{networkTestID}) {
		t.Fatalf("removed = %v, want dry-run candidate", removed)
	}
	if calls := r.callsFor("rm"); len(calls) != 0 {
		t.Fatalf("dry run issued network rm: %v", calls)
	}
}

type pruneEquivalenceRunner struct {
	mu             sync.Mutex
	containerAlive bool
	networkAlive   bool
	containerID    string
	networkID      string
	containerJSON  string
	networkJSON    string
}

func (r *pruneEquivalenceRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch args[0] {
	case "ps":
		for _, arg := range args {
			if _, ok := strings.CutPrefix(arg, "network="); ok {
				if r.containerAlive {
					return []byte(r.containerID + "\n"), nil, nil
				}
				return nil, nil, nil
			}
		}
		if r.containerAlive {
			return []byte(r.containerID + "\n"), nil, nil
		}
		return nil, nil, nil
	case "inspect":
		id := args[len(args)-1]
		if id == r.containerID && r.containerAlive {
			return []byte(r.containerJSON), nil, nil
		}
	case "rm":
		if args[len(args)-1] == r.containerID {
			r.containerAlive = false
		}
		return nil, nil, nil
	case "network":
		switch args[1] {
		case "ls":
			if r.networkAlive {
				return []byte(r.networkID + "\n"), nil, nil
			}
			return nil, nil, nil
		case "inspect":
			if r.networkAlive {
				return []byte(r.networkJSON), nil, nil
			}
			return nil, nil, &cli.CLIError{Binary: "docker", Args: args, ExitCode: 1, Stderr: "Error response from daemon: network " + r.networkID + " not found"}
		case "rm":
			if args[len(args)-1] == r.networkID {
				r.networkAlive = false
			}
			return nil, nil, nil
		}
	}
	return nil, nil, nil
}

func TestPruneNetworkDryRunMatchesRealPruneForStoppedContainer(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	newRunner := func() *pruneEquivalenceRunner {
		return &pruneEquivalenceRunner{
			containerAlive: true,
			networkAlive:   true,
			containerID:    cleanupDockerIDOne,
			networkID:      networkTestID,
			containerJSON: fmt.Sprintf(
				`[{"Id":%q,"Name":"/stopped","State":{"Status":"exited"},"HostConfig":{"NetworkMode":"testnet"},"Config":{"Image":"alpine","Labels":{%q:"true",%q:%q}},"NetworkSettings":{"Networks":{"testnet":{}}}}]`,
				cleanupDockerIDOne, managedLabel, creationLabel, creation,
			),
			networkJSON: managedNetworkJSON(networkTestID, "testnet", creation,
				time.Now().Add(-time.Hour).Format(time.RFC3339), nil, false),
		}
	}
	want := []string{cleanupDockerIDOne, networkTestID}

	dryRunner := newRunner()
	dryRemoved, err := pruneWith(context.Background(), dryRunner, dockerEngine{}, WithPruneDryRun())
	if err != nil {
		t.Fatalf("dry-run prune: %v", err)
	}
	if !slices.Equal(dryRemoved, want) {
		t.Fatalf("dry-run removed = %v, want %v", dryRemoved, want)
	}
	if !dryRunner.containerAlive || !dryRunner.networkAlive {
		t.Fatalf("dry run changed resources: containerAlive=%v networkAlive=%v", dryRunner.containerAlive, dryRunner.networkAlive)
	}

	realRunner := newRunner()
	realRemoved, err := pruneWith(context.Background(), realRunner, dockerEngine{})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(realRemoved, want) {
		t.Fatalf("prune removed = %v, want %v", realRemoved, want)
	}
	if !slices.Equal(dryRemoved, realRemoved) {
		t.Fatalf("dry-run removed %v != real prune removed %v", dryRemoved, realRemoved)
	}
	if realRunner.containerAlive || realRunner.networkAlive {
		t.Fatalf("real prune left resources: containerAlive=%v networkAlive=%v", realRunner.containerAlive, realRunner.networkAlive)
	}
}

func TestPruneNetworkLabelFilter(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	for _, tc := range []struct {
		name      string
		network   string
		wantMatch bool
	}{
		{name: "matching", network: "alpha", wantMatch: true},
		{name: "mismatched", network: "beta", wantMatch: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &networkPruneRunner{
				fakeRunner: newDockerTestRunner(),
				listStdout: networkTestID + "\n",
				inspectJSON: map[string]string{
					networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", map[string]string{"team": tc.network}, false),
				},
			}
			removed, err := pruneWith(context.Background(), r, dockerEngine{}, WithPruneLabel("team", "alpha"))
			if err != nil {
				t.Fatalf("prune: %v", err)
			}
			if lists := r.callsFor("ls"); len(lists) != 1 || !slices.Contains(lists[0], "label=team=alpha") {
				t.Fatalf("network ls args = %v, want daemon-side label filter", lists)
			}
			if got := len(removed) == 1; got != tc.wantMatch {
				t.Fatalf("removed = %v, want match=%v", removed, tc.wantMatch)
			}
		})
	}
}

func TestPruneNetworkOlderThanUsesCreatedTime(t *testing.T) {
	t.Parallel()
	const creation = "0123456789abcdef"
	oldID := "6666666666666666666666666666666666666666666666666666666666666666"
	newID := "7777777777777777777777777777777777777777777777777777777777777777"
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	r := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: oldID + "\n" + newID + "\n",
		inspectJSON: map[string]string{
			oldID: managedNetworkJSON(oldID, "old", creation, now.Add(-2*time.Hour).Format(time.RFC3339), nil, false),
			newID: managedNetworkJSON(newID, "new", creation, now.Add(-time.Hour).Format(time.RFC3339), nil, false),
		},
	}
	removed, err := pruneWithConfig(context.Background(), r, dockerEngine{}, pruneConfig{
		olderThan: 90 * time.Minute,
		now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(removed, []string{oldID}) {
		t.Fatalf("removed = %v, want only the old network", removed)
	}
}

func TestApplePruneDoesNotSweepNetworks(t *testing.T) {
	t.Parallel()
	r := &lsRunner{fakeRunner: newTestRunner(), lsJSON: "[]"}
	if _, err := pruneWith(context.Background(), r, appleEngine{}); err != nil {
		t.Fatalf("prune: %v", err)
	}
	for _, call := range r.calls {
		if len(call) > 0 && call[0] == "network" {
			t.Fatalf("Apple prune issued network command: %v", call)
		}
	}
}

type externalNetworkPruneRunner struct {
	*networkPruneRunner
	bin string
}

func (r *externalNetworkPruneRunner) External() bool         { return true }
func (r *externalNetworkPruneRunner) ExternalBinary() string { return r.bin }

func TestPruneNetworkUnregistersReaper(t *testing.T) {
	t.Setenv("CONTAINERGO_KEEP", "")
	bin := filepath.Join(t.TempDir(), "docker")
	const creation = "0123456789abcdef"
	base := &networkPruneRunner{
		fakeRunner: newDockerTestRunner(),
		listStdout: networkTestID + "\n",
		inspectJSON: map[string]string{
			networkTestID: managedNetworkJSON(networkTestID, "testnet", creation, "", nil, false),
		},
	}
	runner := &externalNetworkPruneRunner{networkPruneRunner: base, bin: bin}
	eng := dockerEngine{}
	target, ok := networkReaperTarget(eng, runner)
	if !ok {
		t.Fatal("networkReaperTarget returned false for an external Docker runner")
	}
	watchdog := newReaper(bin, dockerNetworkReaperSubcommand)
	if err := watchdog.register("testnet", creation); err != nil {
		t.Fatalf("register name entry: %v", err)
	}
	if err := watchdog.register(networkTestID, ""); err != nil {
		t.Fatalf("register ID entry: %v", err)
	}
	globalReapersMu.Lock()
	globalReapers[target.reaperKey] = watchdog
	globalReapersMu.Unlock()
	t.Cleanup(func() {
		globalReapersMu.Lock()
		delete(globalReapers, target.reaperKey)
		globalReapersMu.Unlock()
		watchdog.closeStdin()
	})

	removed, err := pruneWith(context.Background(), runner, eng)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.Equal(removed, []string{networkTestID}) {
		t.Fatalf("removed = %v, want [%s]", removed, networkTestID)
	}
	watchdog.mu.Lock()
	entries := append([]reaperEntry(nil), watchdog.entries...)
	watchdog.mu.Unlock()
	if len(entries) != 0 {
		t.Fatalf("reaper retained %d network records after prune: %+v", len(entries), entries)
	}
}
