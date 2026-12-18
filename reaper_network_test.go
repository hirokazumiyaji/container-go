package container

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func nativeReaperNetworkInspect(id, creation string) string {
	return fmt.Sprintf(`[{"Id":%q,"Name":"testnet","Labels":{%q:%q}}]`, id, creationLabel, creation)
}

func TestNativeReaperDeletesNetworkByImmutableID(t *testing.T) {
	cfg, logPath := nativeReaperBackend(t, dockerNetworkReaperSubcommand)
	id := nativeReaperID('1')
	var stderr strings.Builder
	if code := runNativeReaper(cfg, strings.NewReader("+\t"+id+"\n"), &stderr); code != 0 {
		t.Fatalf("runNativeReaper = %d; stderr: %s", code, stderr.String())
	}
	got := readNativeReaperLog(t, logPath)
	want := []string{"rm " + id}
	if !slices.Equal(got, want) {
		t.Fatalf("network deletes = %v, want %v; stderr: %s", got, want, stderr.String())
	}
}

func TestNativeReaperRetriesNetworkRemovalWhileEndpointsAttached(t *testing.T) {
	cfg, logPath := nativeReaperBackend(t, dockerNetworkReaperSubcommand)
	id := nativeReaperID('2')
	t.Setenv(testNativeReaperActiveEndpoints, "2")
	var stderr strings.Builder
	if code := runNativeReaper(cfg, strings.NewReader("+\t"+id+"\n"), &stderr); code != 0 {
		t.Fatalf("runNativeReaper = %d; stderr: %s", code, stderr.String())
	}
	attempts := readNativeReaperLog(t, logPath+".attempts")
	if len(attempts) != 3 {
		t.Fatalf("network rm attempts = %d, want 3 (two endpoint retries then success)", len(attempts))
	}
	got := readNativeReaperLog(t, logPath)
	want := []string{"rm " + id}
	if !slices.Equal(got, want) {
		t.Fatalf("network deletes = %v, want %v; stderr: %s", got, want, stderr.String())
	}
}

func TestNativeReaperNetworkRetryReleasesWorkersAndBacksOff(t *testing.T) {
	cfg, logPath := nativeReaperBackend(t, dockerNetworkReaperSubcommand)
	busyA, busyB, empty := nativeReaperID('a'), nativeReaperID('b'), nativeReaperID('c')
	t.Setenv(testNativeReaperBusyTargets, busyA+","+busyB)
	t.Setenv(testNativeReaperBusyFails, "100000")
	cfg.budget = time.Second
	t.Setenv(reaperParallelEnv, "2")

	stream := "+\t" + busyA + "\n+\t" + busyB + "\n+\t" + empty + "\n"
	start := time.Now()
	var stderr strings.Builder
	if code := runNativeReaper(cfg, strings.NewReader(stream), &stderr); code != 0 {
		t.Fatalf("runNativeReaper = %d; stderr: %s", code, stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("reaper took %v with a 1s budget", elapsed)
	}
	got := readNativeReaperLog(t, logPath)
	want := []string{"rm " + empty}
	if !slices.Equal(got, want) {
		t.Fatalf("network deletes = %v, want %v; busy in-use networks must not starve the empty one", got, want)
	}
	for _, id := range []string{busyA, busyB} {
		attempts := readNativeReaperLog(t, logPath+".attempts."+id)
		if len(attempts) == 0 {
			t.Fatalf("network %s had no delete attempts", id)
		}
		if len(attempts) > 20 {
			t.Fatalf("network %s made %d delete attempts in 1s; retry backoff is missing", id, len(attempts))
		}
	}
}

func TestNativeReaperDeletesNetworkGenerationAfterInspect(t *testing.T) {
	cfg, logPath := nativeReaperBackend(t, dockerNetworkReaperSubcommand)
	creation := strings.Repeat("b", 16)
	target := nativeReaperID('c')
	t.Setenv(testNativeReaperInspectJSON, nativeReaperNetworkInspect(target, creation))

	entry := nativeReaperID('d')
	var stderr strings.Builder
	if code := runNativeReaper(cfg, strings.NewReader("+\t"+entry+"\t"+creation+"\n"), &stderr); code != 0 {
		t.Fatalf("runNativeReaper = %d; stderr: %s", code, stderr.String())
	}
	got := readNativeReaperLog(t, logPath)
	want := []string{"rm " + target}
	if !slices.Equal(got, want) {
		t.Fatalf("network deletes = %v, want %v; stderr: %s", got, want, stderr.String())
	}
}

func TestNativeReaperKeepsNetworkGenerationGuard(t *testing.T) {
	cfg, logPath := nativeReaperBackend(t, dockerNetworkReaperSubcommand)
	t.Setenv(testNativeReaperInspectJSON, nativeReaperNetworkInspect(nativeReaperID('e'), strings.Repeat("f", 16)))
	var stderr strings.Builder
	if code := runNativeReaper(cfg, strings.NewReader("+\t"+nativeReaperID('d')+"\t"+strings.Repeat("1", 16)+"\n"), &stderr); code != 0 {
		t.Fatalf("runNativeReaper = %d; stderr: %s", code, stderr.String())
	}
	if got := readNativeReaperLog(t, logPath); len(got) != 0 {
		t.Fatalf("network deletes = %v, want none for a replaced generation", got)
	}
}

func TestParseNativeReaperNetworkInspect(t *testing.T) {
	t.Parallel()
	creation := strings.Repeat("a", 16)
	id := nativeReaperID('b')
	gotID, gotCreation := parseNativeReaperInspect([]byte(nativeReaperNetworkInspect(id, creation)), dockerNetworkReaperSubcommand, creationLabel)
	if gotID != id || gotCreation != creation {
		t.Fatalf("parseNativeReaperInspect = (%q, %q), want (%q, %q)", gotID, gotCreation, id, creation)
	}
	nested := fmt.Sprintf(`[{"Name":"testnet","Nested":{"Id":%q},"Labels":{%q:%q}}]`, id, creationLabel, creation)
	gotID, gotCreation = parseNativeReaperInspect([]byte(nested), dockerNetworkReaperSubcommand, creationLabel)
	if gotID != "" || gotCreation != creation {
		t.Fatalf("nested Id parse = (%q, %q), want empty ID and creation", gotID, gotCreation)
	}
}
