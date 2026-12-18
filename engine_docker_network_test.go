package container

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestDockerNetworkArgs(t *testing.T) {
	t.Parallel()
	eng := dockerEngine{}
	create := eng.networkCreateArgs("testnet", map[string]string{
		managedLabel:  "true",
		creationLabel: "0123456789abcdef",
		"team":        "alpha",
	})
	wantCreate := []string{
		"network", "create",
		"--label", managedLabel + "=true",
		"--label", creationLabel + "=0123456789abcdef",
		"--label", "team=alpha",
		"testnet",
	}
	if !slices.Equal(create, wantCreate) {
		t.Errorf("networkCreateArgs = %v, want %v", create, wantCreate)
	}
	if got := eng.networkInspectArgs("testnet"); !slices.Equal(got, []string{"network", "inspect", "testnet"}) {
		t.Errorf("networkInspectArgs = %v", got)
	}
	if got := eng.networkRemoveArgs(networkTestID); !slices.Equal(got, []string{"network", "rm", networkTestID}) {
		t.Errorf("networkRemoveArgs = %v", got)
	}
	refs := eng.networkContainerReferencesArgs("testnet")
	for _, want := range []string{"ps", "--all", "--no-trunc", "--format", "{{.ID}}", "network=testnet"} {
		if !slices.Contains(refs, want) {
			t.Errorf("networkContainerReferencesArgs = %v, missing %q", refs, want)
		}
	}
	list := eng.networkListArgs()
	for _, want := range []string{"network", "ls", "--no-trunc", "--format", "{{.ID}}", "label=" + managedLabel + "=true"} {
		if !slices.Contains(list, want) {
			t.Errorf("networkListArgs = %v, missing %q", list, want)
		}
	}
	if got := eng.parseNetworkID([]byte(networkTestID + "\n")); got != networkTestID {
		t.Errorf("parseNetworkID = %q", got)
	}
	for _, out := range []string{"", "short", "not-an-id\n"} {
		if got := eng.parseNetworkID([]byte(out)); got != "" {
			t.Errorf("parseNetworkID(%q) = %q, want empty", out, got)
		}
	}
}

func TestDockerParseNetworkInspect(t *testing.T) {
	t.Parallel()
	data := []byte(fmt.Sprintf(`[{"Id":%q,"Name":"testnet","Driver":"bridge","Created":"2026-01-02T03:04:05Z","Labels":{%q:"true",%q:"0123456789abcdef"},"Containers":{"a":{}}}]`,
		networkTestID, managedLabel, creationLabel))
	for _, target := range []string{networkTestID, "testnet"} {
		info, err := (dockerEngine{}).parseNetworkInspect(data, target)
		if err != nil {
			t.Fatalf("parseNetworkInspect(%q): %v", target, err)
		}
		if info.id != networkTestID || info.name != "testnet" {
			t.Errorf("info id/name = %q/%q", info.id, info.name)
		}
		if info.labels[managedLabel] != "true" || info.labels[creationLabel] != "0123456789abcdef" {
			t.Errorf("labels = %v", info.labels)
		}
		if info.attachedContainers != 1 {
			t.Errorf("attachedContainers = %d, want 1", info.attachedContainers)
		}
		if want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC); !info.createdAt.Equal(want) {
			t.Errorf("createdAt = %v, want %v", info.createdAt, want)
		}
	}

	for _, tc := range []struct {
		name   string
		data   string
		target string
	}{
		{name: "empty target", data: string(data), target: ""},
		{name: "missing", data: string(data), target: "other"},
		{name: "invalid array", data: "{}", target: "testnet"},
		{name: "duplicate", data: `[{"Id":"` + networkTestID + `","Name":"testnet"},{"Id":"` + networkTestID + `","Name":"testnet"}]`, target: "testnet"},
		{name: "invalid id", data: `[{"Id":"short","Name":"testnet"}]`, target: "testnet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (dockerEngine{}).parseNetworkInspect([]byte(tc.data), tc.target); err == nil {
				t.Fatal("parseNetworkInspect succeeded, want error")
			}
		})
	}
}

func TestDockerNetworkMissingClassification(t *testing.T) {
	t.Parallel()
	eng := dockerEngine{}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "inspect missing",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"network", "inspect", "net"}, ExitCode: 1, Stderr: "Error response from daemon: network net not found"},
			want: true,
		},
		{
			name: "rm missing",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"network", "rm", networkTestID}, ExitCode: 1, Stderr: "Error response from daemon: network " + networkTestID + " not found"},
			want: true,
		},
		{
			name: "legacy no such network",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"network", "inspect", "net"}, ExitCode: 1, Stderr: "Error: No such network: net"},
			want: true,
		},
		{
			name: "different target",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"network", "inspect", "net"}, ExitCode: 1, Stderr: "Error response from daemon: network other not found"},
			want: false,
		},
		{
			name: "container inspect",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"inspect", "net"}, ExitCode: 1, Stderr: "Error response from daemon: network net not found"},
			want: false,
		},
		{
			name: "daemon down",
			err:  &cli.CLIError{Binary: "docker", Args: []string{"network", "inspect", "net"}, ExitCode: 1, Stderr: "Cannot connect to the Docker daemon"},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := eng.networkMissing(tc.err); got != tc.want {
				t.Errorf("networkMissing() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDockerNetworkInUseClassification(t *testing.T) {
	t.Parallel()
	eng := dockerEngine{}
	inUse := &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"network", "rm", networkTestID},
		ExitCode: 1,
		Stderr:   "Error response from daemon: error while removing network: network testnet id " + networkTestID + " has active endpoints",
	}
	if !eng.networkInUse(inUse) {
		t.Fatal("networkInUse = false, want true")
	}
	if eng.networkInUse(&cli.CLIError{Binary: "docker", Args: []string{"network", "rm", networkTestID}, Stderr: "permission denied"}) {
		t.Fatal("networkInUse = true for an unrelated failure")
	}
	if eng.networkInUse(&cli.CLIError{Binary: "docker", Args: []string{"rm", networkTestID}, Stderr: "network id has active endpoints"}) {
		t.Fatal("networkInUse accepted a container rm branch")
	}
}

func TestNetworkOperationsAreParsedAsNetworkCommands(t *testing.T) {
	t.Parallel()
	args := []string{"network", "inspect", "net"}
	if got := cli.CommandOperation(args); got != "network inspect" {
		t.Fatalf("CommandOperation = %q, want network inspect", got)
	}
	if got := commandTarget(args, cli.CommandOperation(args)); got != "net" {
		t.Fatalf("commandTarget = %q, want net", got)
	}
	create := []string{"network", "create", "--label", "team=alpha", "net"}
	if got := commandTarget(create, cli.CommandOperation(create)); got != "net" {
		t.Fatalf("create commandTarget = %q, want net", got)
	}
}
