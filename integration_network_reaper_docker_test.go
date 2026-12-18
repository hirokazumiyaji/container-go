//go:build integration && !windows

package container_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	container "github.com/hirokazumiyaji/container-go"
)

const (
	networkReaperChildEnv     = "CONTAINERGO_NETWORK_REAPER_CHILD"
	networkReaperNameEnv      = "CONTAINERGO_NETWORK_REAPER_NAME"
	networkReaperContainerEnv = "CONTAINERGO_NETWORK_REAPER_CONTAINER"
)

func dockerNetworkExistsForReaper(name string) (bool, error) {
	out, err := exec.CommandContext(context.Background(), "docker", "network", "inspect", name).CombinedOutput()
	if err == nil {
		return true, nil
	}
	text := strings.ToLower(string(out))
	if strings.Contains(text, "no such network") || strings.Contains(text, "not found") {
		return false, nil
	}
	return false, fmt.Errorf("docker network inspect %s: %w: %s", name, err, out)
}

func dockerContainerExistsForReaper(name string) (bool, error) {
	out, err := exec.CommandContext(context.Background(), "docker", "inspect", name).CombinedOutput()
	if err == nil {
		return true, nil
	}
	text := strings.ToLower(string(out))
	if strings.Contains(text, "no such object") || strings.Contains(text, "no such container") || strings.Contains(text, "not found") {
		return false, nil
	}
	return false, fmt.Errorf("docker inspect %s: %w: %s", name, err, out)
}

func TestIntegrationDockerNetworkReaperReclaimsAttachedContainer(t *testing.T) {
	if os.Getenv(networkReaperChildEnv) == "1" {
		t.Setenv("CONTAINERGO_BACKEND", "docker")
		_ = os.Unsetenv("CONTAINERGO_KEEP")
		ctx := context.Background()
		client, err := container.NewClient(container.WithClientBackend("docker"))
		if err != nil {
			fmt.Println("CHILD-ERROR:", err)
			os.Exit(1)
		}
		network, err := client.NewNetwork(ctx, os.Getenv(networkReaperNameEnv))
		if err != nil {
			fmt.Println("CHILD-ERROR:", err)
			os.Exit(1)
		}
		ctr, err := client.Run(ctx, integrationAlpine,
			container.WithName(os.Getenv(networkReaperContainerEnv)),
			container.WithNetwork(network.Name()),
			container.WithCmd("sleep", "120"))
		if err != nil {
			fmt.Println("CHILD-ERROR:", err)
			os.Exit(1)
		}
		fmt.Println("READY:", ctr.ID())
		select {}
	}

	requireDocker(t)
	t.Setenv("CONTAINERGO_KEEP", "")
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	networkName := "containergo-netreap-" + suffix
	containerName := "containergo-netreap-ctr-" + suffix
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "rm", "--force", containerName).Run()
		_ = exec.CommandContext(context.Background(), "docker", "network", "rm", networkName).Run()
	})

	cmd := exec.CommandContext(context.Background(), os.Args[0],
		"-test.run", "TestIntegrationDockerNetworkReaperReclaimsAttachedContainer")
	cmd.Env = append(os.Environ(),
		"CONTAINERGO_BACKEND=docker",
		networkReaperChildEnv+"=1",
		networkReaperNameEnv+"="+networkName,
		networkReaperContainerEnv+"="+containerName)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var acc string
		for {
			n, err := stdout.Read(buf)
			acc += string(buf[:n])
			if strings.Contains(acc, "READY:") || err != nil {
				ready <- acc
				return
			}
		}
	}()
	select {
	case out := <-ready:
		if !strings.Contains(out, "READY:") {
			t.Fatalf("child failed before starting container: %q", out)
		}
	case <-time.After(5 * time.Minute):
		_ = cmd.Process.Kill()
		t.Fatal("child never became ready")
	}

	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		containerExists, err := dockerContainerExistsForReaper(containerName)
		if err != nil {
			lastErr = err
			time.Sleep(250 * time.Millisecond)
			continue
		}
		networkExists, err := dockerNetworkExistsForReaper(networkName)
		if err != nil {
			lastErr = err
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if !containerExists && !networkExists {
			return
		}
		lastErr = nil
		time.Sleep(250 * time.Millisecond)
	}
	containerExists, _ := dockerContainerExistsForReaper(containerName)
	networkExists, _ := dockerNetworkExistsForReaper(networkName)
	t.Fatalf("60s after SIGKILL: container %s exists=%v, network %s exists=%v (last error: %v)",
		containerName, containerExists, networkName, networkExists, lastErr)
}
