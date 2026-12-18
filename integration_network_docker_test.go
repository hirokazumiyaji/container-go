//go:build integration

package container_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	container "github.com/hirokazumiyaji/container-go"
)

func dockerNetworkExists(t *testing.T, name string) bool {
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

func TestIntegrationDockerNetworkLifecycle(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	client, err := container.NewClient(container.WithClientBackend("docker"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	name := fmt.Sprintf("containergo-it-net-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "network", "rm", name).Run()
	})

	network, err := client.NewNetwork(ctx, name,
		container.WithNetworkLabels(map[string]string{"containergo.test": name}))
	if err != nil {
		t.Fatalf("NewNetwork: %v", err)
	}
	if network.Name() != name {
		t.Errorf("Name() = %q, want %q", network.Name(), name)
	}
	if len(network.ID()) != 64 {
		t.Errorf("ID() = %q, want Docker's 64-hex network ID", network.ID())
	}
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "--format", "{{json .Labels}}", name).Output()
	if err != nil {
		t.Fatalf("inspect created network labels: %v", err)
	}
	var daemonLabels map[string]string
	if err := json.Unmarshal(out, &daemonLabels); err != nil {
		t.Fatalf("decode network labels: %v (%s)", err, out)
	}
	for key, want := range network.Labels() {
		if got := daemonLabels[key]; got != want {
			t.Errorf("daemon label %s = %q, want %q", key, got, want)
		}
	}
	if daemonLabels["com.github.hirokazumiyaji.container-go"] != "true" {
		t.Errorf("daemon labels = %v, want managed marker", daemonLabels)
	}

	ctr, err := client.Run(ctx, integrationAlpine,
		container.WithNetwork(name),
		container.WithNetworkAliases("svc"),
		container.WithCmd("sleep", "120"))
	if err != nil {
		t.Fatalf("Run on created network: %v", err)
	}
	container.Cleanup(t, ctr)

	if err := network.Remove(ctx); !errors.Is(err, container.ErrNetworkInUse) {
		t.Fatalf("Remove attached network error = %v, want ErrNetworkInUse", err)
	}
	if !dockerNetworkExists(t, name) {
		t.Fatal("attached network disappeared after ErrNetworkInUse")
	}
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("Terminate container: %v", err)
	}
	if err := network.Remove(ctx); err != nil {
		t.Fatalf("Remove network: %v", err)
	}
	if err := network.Remove(ctx); err != nil {
		t.Fatalf("second Remove network: %v", err)
	}
	if dockerNetworkExists(t, name) {
		t.Fatal("network still exists after Remove")
	}
}
