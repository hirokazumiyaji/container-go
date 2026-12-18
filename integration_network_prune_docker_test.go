//go:build integration

package container

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func setNetworkPruneMinimumAgeForTest(t *testing.T, age time.Duration) {
	t.Helper()
	previous := networkPruneMinimumAge
	networkPruneMinimumAge = age
	t.Cleanup(func() { networkPruneMinimumAge = previous })
}

func dockerNetworkExistsForTest(t *testing.T, name string) bool {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", "network", "inspect", name).CombinedOutput()
	if err == nil {
		return true
	}
	text := strings.ToLower(string(out))
	if strings.Contains(text, "no such network") || strings.Contains(text, "not found") {
		return false
	}
	t.Fatalf("docker network inspect %s: %v: %s", name, err, out)
	return false
}

func TestIntegrationDockerPruneReclaimsNetwork(t *testing.T) {
	requireDockerPruneIntegration(t)
	setNetworkPruneMinimumAgeForTest(t, 0)
	ctx := context.Background()
	client, err := NewClient(WithClientBackend("docker"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	name := "containergo-it-prune-net-" + suffix
	labelKey := "com.github.hirokazumiyaji.container-go.test.network"
	labelValue := suffix
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "network", "rm", name).Run()
	})

	network, err := client.NewNetwork(ctx, name,
		WithNetworkLabels(map[string]string{labelKey: labelValue}))
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	ctr, err := client.Run(ctx, integrationAlpine,
		WithNetwork(name),
		WithCmd("sleep", "120"))
	if err != nil {
		t.Fatalf("Run on created network: %v", err)
	}
	Cleanup(t, ctr)

	removed, err := client.Prune(ctx, WithPruneLabel(labelKey, labelValue))
	if err != nil {
		t.Fatalf("Prune attached network: %v", err)
	}
	if slices.Contains(removed, network.ID()) {
		t.Fatalf("Prune reported attached network %s as removed: %v", network.ID(), removed)
	}
	if !dockerNetworkExistsForTest(t, name) {
		t.Fatal("Prune removed a network with an attached container")
	}

	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate container: %v", err)
	}
	removed, err = client.Prune(ctx, WithPruneLabel(labelKey, labelValue))
	if err != nil {
		t.Fatalf("Prune unattached network: %v", err)
	}
	if !slices.Contains(removed, network.ID()) {
		t.Fatalf("Prune removed = %v, want network %s", removed, network.ID())
	}
	if dockerNetworkExistsForTest(t, name) {
		t.Fatal("network still exists after Prune")
	}
}

func TestIntegrationDockerPruneSkipsNetworkReferencedByCreatedContainer(t *testing.T) {
	requireDockerPruneIntegration(t)
	setNetworkPruneMinimumAgeForTest(t, 0)
	ctx := context.Background()
	client, err := NewClient(WithClientBackend("docker"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	name := "containergo-it-created-net-" + suffix
	containerName := "containergo-it-created-ctr-" + suffix
	labelKey := "com.github.hirokazumiyaji.container-go.test.network"
	labelValue := suffix
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", containerName).Run()
		_ = exec.CommandContext(context.Background(), "docker", "network", "rm", name).Run()
	})

	network, err := client.NewNetwork(ctx, name,
		WithNetworkLabels(map[string]string{labelKey: labelValue}))
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	if out, err := exec.CommandContext(ctx, "docker", "create",
		"--network", name, "--name", containerName, integrationAlpine, "true").CombinedOutput(); err != nil {
		t.Fatalf("docker create on network: %v: %s", err, out)
	}

	removed, err := client.Prune(ctx, WithPruneLabel(labelKey, labelValue))
	if err != nil {
		t.Fatalf("Prune network referenced by created container: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("Prune removed = %v, want network preserved while a created container references it", removed)
	}
	if !dockerNetworkExistsForTest(t, name) {
		t.Fatal("Prune removed a network referenced by a created container")
	}

	if out, err := exec.CommandContext(ctx, "docker", "rm", "--force", containerName).CombinedOutput(); err != nil {
		t.Fatalf("docker rm created container: %v: %s", err, out)
	}
	if err := network.Remove(ctx); err != nil {
		t.Fatalf("Remove network after container cleanup: %v", err)
	}
	if dockerNetworkExistsForTest(t, name) {
		t.Fatal("network still exists after Remove")
	}
}
