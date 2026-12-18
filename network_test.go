package container

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

const networkTestID = "1111111111111111111111111111111111111111111111111111111111111111"

type networkFakeRunner struct {
	*fakeRunner
	mu            sync.Mutex
	networkCalls  [][]string
	createStdout  string
	createErr     error
	inspectStdout string
	inspectErr    error
	removeStdout  string
	removeErr     error
	listStdout    string
	listErr       error
	createHook    func(args []string)
}

func (r *networkFakeRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "network" {
		r.mu.Lock()
		r.networkCalls = append(r.networkCalls, append([]string(nil), args...))
		r.mu.Unlock()
		sub := ""
		if len(args) > 1 {
			sub = args[1]
		}
		switch sub {
		case "create":
			if r.createHook != nil {
				r.createHook(args)
			}
			return []byte(r.createStdout), nil, r.createErr
		case "inspect":
			return []byte(r.inspectStdout), nil, r.inspectErr
		case "rm", "remove":
			return []byte(r.removeStdout), nil, r.removeErr
		case "ls":
			return []byte(r.listStdout), nil, r.listErr
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}

func (r *networkFakeRunner) callsFor(subcommand string) [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out [][]string
	for _, call := range r.networkCalls {
		if len(call) > 1 && call[1] == subcommand {
			out = append(out, append([]string(nil), call...))
		}
	}
	return out
}

func newNetworkTestClient(t *testing.T, runner Runner) *Client {
	t.Helper()
	client, err := NewClient(
		WithClientBackend("docker"),
		WithClientDockerHost("tcp://daemon-a:2375"),
		WithClientRunner(runner),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

func TestClientNewNetworkCreatesManagedDockerNetwork(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner(), createStdout: networkTestID + "\n"}
	client := newNetworkTestClient(t, f)

	network, err := client.NewNetwork(context.Background(), "testnet",
		WithNetworkLabels(map[string]string{"team": "alpha"}))
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	if network.Name() != "testnet" {
		t.Errorf("Name() = %q, want testnet", network.Name())
	}
	if network.ID() != networkTestID {
		t.Errorf("ID() = %q, want %q", network.ID(), networkTestID)
	}
	labels := network.Labels()
	if labels[managedLabel] != "true" {
		t.Errorf("managed label = %q, want true", labels[managedLabel])
	}
	if labels[sessionLabel] != sessionID() {
		t.Errorf("session label = %q, want %q", labels[sessionLabel], sessionID())
	}
	if !domain.IsCreationID(labels[creationLabel]) {
		t.Errorf("creation label = %q, want a 16-hex generation", labels[creationLabel])
	}
	if labels["team"] != "alpha" {
		t.Errorf("custom label = %q, want alpha", labels["team"])
	}
	labels["team"] = "mutated"
	if network.Labels()["team"] != "alpha" {
		t.Error("Labels returned a map that aliases the handle's labels")
	}

	creates := f.callsFor("create")
	if len(creates) != 1 {
		t.Fatalf("network create calls = %v, want 1", creates)
	}
	args := creates[0]
	if args[0] != "network" || args[1] != "create" || args[len(args)-1] != "testnet" {
		t.Fatalf("network create args = %v, want name last", args)
	}
	for _, want := range []string{
		managedLabel + "=true",
		sessionLabel + "=" + sessionID(),
		creationLabel + "=" + network.Labels()[creationLabel],
		"team=alpha",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("network create args = %v, missing %q", args, want)
		}
	}
	if inspect := f.callsFor("inspect"); len(inspect) != 0 {
		t.Errorf("successful create inspected the network: %v", inspect)
	}
}

func TestNewNetworkRejectsUnsupportedAppleBackend(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner()}
	client := &Client{eng: appleEngine{}, runner: f}
	if _, err := client.NewNetwork(context.Background(), "testnet"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("NewNetwork error = %v, want ErrUnsupportedCapability", err)
	}
	if calls := f.callsFor("create"); len(calls) != 0 {
		t.Fatalf("Apple NewNetwork invoked the backend: %v", calls)
	}

	handle := &Network{name: "testnet", id: networkTestID, eng: appleEngine{}, runner: f}
	if err := handle.Remove(context.Background()); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("Remove error = %v, want ErrUnsupportedCapability", err)
	}
	if calls := f.callsFor("rm"); len(calls) != 0 {
		t.Fatalf("Apple Remove invoked the backend: %v", calls)
	}
}

func TestNewNetworkValidationRejectsBeforeBackend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		network    string
		opts       []NetworkOption
		option     string
		field      string
		wantErr    string
		wantOption string
	}{
		{name: "empty name", network: "", option: "NewNetwork", field: "name", wantErr: "invalid network name"},
		{name: "invalid name", network: "bad name", option: "NewNetwork", field: "name", wantErr: "invalid network name"},
		{name: "leading dash", network: "-bad", option: "NewNetwork", field: "name", wantErr: "invalid network name"},
		{name: "too long", network: strings.Repeat("a", 64), option: "NewNetwork", field: "name", wantErr: "invalid network name"},
		{name: "reserved host", network: "host", option: "NewNetwork", field: "name", wantErr: "reserved"},
		{name: "reserved none", network: "none", option: "NewNetwork", field: "name", wantErr: "reserved"},
		{name: "reserved default", network: "default", option: "NewNetwork", field: "name", wantErr: "reserved"},
		{name: "reserved bridge", network: "BRIDGE", option: "NewNetwork", field: "name", wantErr: "reserved"},
		{name: "reserved nat", network: "nat", option: "NewNetwork", field: "name", wantErr: "reserved"},
		{
			name:    "nil option",
			network: "testnet",
			opts:    []NetworkOption{nil},
			option:  "NewNetwork",
			field:   "NewNetwork",
			wantErr: "option 0 is nil",
		},
		{
			name:    "invalid label key",
			network: "testnet",
			opts:    []NetworkOption{WithNetworkLabels(map[string]string{"bad key": "x"})},
			option:  "WithNetworkLabels",
			field:   "key",
			wantErr: "invalid label key",
		},
		{
			name:    "reserved label key",
			network: "testnet",
			opts:    []NetworkOption{WithNetworkLabels(map[string]string{managedLabel: "false"})},
			option:  "WithNetworkLabels",
			field:   "key",
			wantErr: "reserved",
		},
		{
			name:    "NUL label value",
			network: "testnet",
			opts:    []NetworkOption{WithNetworkLabels(map[string]string{"team": "a\x00b"})},
			option:  "WithNetworkLabels",
			field:   "value",
			wantErr: "must not contain NUL",
		},
		{
			name:    "oversized label",
			network: "testnet",
			opts:    []NetworkOption{WithNetworkLabels(map[string]string{"team": strings.Repeat("x", 4096)})},
			option:  "WithNetworkLabels",
			field:   "value",
			wantErr: "exceeds 4096 bytes",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &networkFakeRunner{fakeRunner: newDockerTestRunner()}
			client := newNetworkTestClient(t, f)
			_, err := client.NewNetwork(context.Background(), tc.network, tc.opts...)
			if err == nil {
				t.Fatal("NewNetwork succeeded, want validation error")
			}
			if !errors.Is(err, ErrInvalidOption) {
				t.Fatalf("error = %v, want ErrInvalidOption", err)
			}
			var validation *ValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("error = %T %v, want *ValidationError", err, err)
			}
			if validation.Option != tc.option || validation.Field != tc.field {
				t.Errorf("option/field = %q/%q, want %q/%q", validation.Option, validation.Field, tc.option, tc.field)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want text %q", err, tc.wantErr)
			}
			if len(f.networkCalls) != 0 {
				t.Fatalf("backend called before validation: %v", f.networkCalls)
			}
		})
	}
}

func TestNetworkRemoveDeletesByImmutableIDAndIsIdempotent(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner(), createStdout: networkTestID + "\n"}
	client := newNetworkTestClient(t, f)
	network, err := client.NewNetwork(context.Background(), "testnet")
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	if err := network.Remove(context.Background()); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	removes := f.callsFor("rm")
	if len(removes) != 1 || !slices.Equal(removes[0], []string{"network", "rm", networkTestID}) {
		t.Fatalf("network rm calls = %v, want delete by immutable ID", removes)
	}

	f.removeErr = &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"network", "rm", networkTestID},
		ExitCode: 1,
		Stderr:   "Error response from daemon: network " + networkTestID + " not found",
	}
	if err := network.Remove(context.Background()); err != nil {
		t.Fatalf("second Remove = %v, want idempotent success", err)
	}
}

func TestNetworkRemoveReportsInUseNetwork(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner(), createStdout: networkTestID + "\n"}
	client := newNetworkTestClient(t, f)
	network, err := client.NewNetwork(context.Background(), "testnet")
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	f.removeErr = &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"network", "rm", networkTestID},
		ExitCode: 1,
		Stderr:   "Error response from daemon: error while removing network: network testnet id " + networkTestID + " has active endpoints",
	}
	if err := network.Remove(context.Background()); !errors.Is(err, ErrNetworkInUse) {
		t.Fatalf("Remove error = %v, want ErrNetworkInUse", err)
	}
}

func TestNetworkRemoveRejectsHandleWithoutImmutableID(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner()}
	network := &Network{name: "testnet", eng: dockerEngine{}, runner: f}
	err := network.Remove(context.Background())
	if !errors.Is(err, ErrGenerationReplaced) {
		t.Fatalf("Remove error = %v, want ErrGenerationReplaced", err)
	}
	if len(f.callsFor("rm")) != 0 {
		t.Fatalf("invalid handle removed a network: %v", f.callsFor("rm"))
	}
}

func TestNewNetworkInvalidIDCleansUpOwnedNetwork(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{fakeRunner: newDockerTestRunner(), createStdout: "not-an-id\n"}
	f.createHook = func(args []string) {
		for i, arg := range args {
			if arg != "--label" || i+1 >= len(args) {
				continue
			}
			if creation, ok := strings.CutPrefix(args[i+1], creationLabel+"="); ok {
				f.inspectStdout = fmt.Sprintf(
					`[{"Id":%q,"Name":"testnet","Labels":{%q:"true",%q:%q}}]`,
					networkTestID, managedLabel, creationLabel, creation,
				)
			}
		}
	}
	client := newNetworkTestClient(t, f)
	if _, err := client.NewNetwork(context.Background(), "testnet"); err == nil {
		t.Fatal("NewNetwork succeeded, want invalid ID error")
	}
	removes := f.callsFor("rm")
	if len(removes) != 1 || !slices.Equal(removes[0], []string{"network", "rm", networkTestID}) {
		t.Fatalf("cleanup network rm calls = %v, want owned network removed", removes)
	}
}

func TestNewNetworkCleanupFailureReturnsNetworkCleanupError(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{
		fakeRunner:   newDockerTestRunner(),
		createStdout: "not-an-id\n",
		removeErr: &cli.CLIError{
			Binary:   "docker",
			Args:     []string{"network", "rm", networkTestID},
			ExitCode: 1,
			Stderr:   "permission denied",
		},
	}
	f.createHook = func(args []string) {
		for i, arg := range args {
			if arg != "--label" || i+1 >= len(args) {
				continue
			}
			if creation, ok := strings.CutPrefix(args[i+1], creationLabel+"="); ok {
				f.inspectStdout = fmt.Sprintf(
					`[{"Id":%q,"Name":"testnet","Labels":{%q:"true",%q:%q}}]`,
					networkTestID, managedLabel, creationLabel, creation,
				)
			}
		}
	}
	client := newNetworkTestClient(t, f)
	_, err := client.NewNetwork(context.Background(), "testnet")
	if err == nil {
		t.Fatal("NewNetwork succeeded, want cleanup failure")
	}
	if !errors.Is(err, ErrCleanupFailed) {
		t.Fatalf("error = %v, want ErrCleanupFailed", err)
	}
	var cleanupErr *NetworkCleanupError
	if !errors.As(err, &cleanupErr) {
		t.Fatalf("error = %T %v, want *NetworkCleanupError", err, err)
	}
	if cleanupErr.Network != "testnet" {
		t.Errorf("NetworkCleanupError.Network = %q, want testnet", cleanupErr.Network)
	}
	if !strings.Contains(err.Error(), "network testnet left behind") {
		t.Errorf("error = %v, want network cleanup context", err)
	}
	if strings.Contains(err.Error(), "container cleanup failed") {
		t.Errorf("error = %v, must not use the container cleanup message", err)
	}
}

func TestNewNetworkCreateFailureSkipsForeignCleanup(t *testing.T) {
	t.Parallel()
	f := &networkFakeRunner{
		fakeRunner:    newDockerTestRunner(),
		createErr:     &cli.CLIError{Binary: "docker", Args: []string{"network", "create", "testnet"}, ExitCode: 1, Stderr: "Error response from daemon: network with name testnet already exists"},
		inspectStdout: `[{"Id":"` + networkTestID + `","Name":"testnet","Labels":{"` + managedLabel + `":"true","` + creationLabel + `":"aaaaaaaaaaaaaaaa"}}]`,
	}
	client := newNetworkTestClient(t, f)
	if _, err := client.NewNetwork(context.Background(), "testnet"); err == nil {
		t.Fatal("NewNetwork succeeded, want create error")
	}
	if removes := f.callsFor("rm"); len(removes) != 0 {
		t.Fatalf("foreign network was removed: %v", removes)
	}
}

type externalNetworkFakeRunner struct {
	*networkFakeRunner
	bin string
}

func (r *externalNetworkFakeRunner) External() bool         { return true }
func (r *externalNetworkFakeRunner) ExternalBinary() string { return r.bin }

func TestClientNewNetworkRegistersAndUnregistersNetworkReaper(t *testing.T) {
	t.Setenv("CONTAINERGO_KEEP", "")
	bin := filepath.Join(t.TempDir(), "docker")
	f := &externalNetworkFakeRunner{
		networkFakeRunner: &networkFakeRunner{fakeRunner: newDockerTestRunner(), createStdout: networkTestID + "\n"},
		bin:               bin,
	}
	client := newNetworkTestClient(t, f)
	target, ok := networkReaperTarget(client.eng, client.runner)
	if !ok {
		t.Fatal("networkReaperTarget returned false for an external Docker runner")
	}
	watchdog := newReaper(bin, dockerNetworkReaperSubcommand)
	globalReapersMu.Lock()
	globalReapers[target.reaperKey] = watchdog
	globalReapersMu.Unlock()
	t.Cleanup(func() {
		globalReapersMu.Lock()
		delete(globalReapers, target.reaperKey)
		globalReapersMu.Unlock()
		watchdog.closeStdin()
	})

	network, err := client.NewNetwork(context.Background(), "testnet")
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	watchdog.mu.Lock()
	entries := append([]reaperEntry(nil), watchdog.entries...)
	watchdog.mu.Unlock()
	if len(entries) != 1 {
		t.Fatalf("network reaper entries = %+v, want one immutable ID entry", entries)
	}
	if entries[0].id != networkTestID || entries[0].creation != "" || entries[0].pending {
		t.Fatalf("network reaper entry = %+v, want completed immutable ID entry", entries[0])
	}

	if err := network.Remove(context.Background()); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	watchdog.mu.Lock()
	entries = append([]reaperEntry(nil), watchdog.entries...)
	watchdog.mu.Unlock()
	if len(entries) != 0 {
		t.Fatalf("network reaper retained %d records after Remove: %+v", len(entries), entries)
	}
}
