//go:build !windows

package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeReaperStub creates a fake `container` binary that logs its argv.
func writeReaperStub(t *testing.T) (binPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	binPath = filepath.Join(dir, "container")
	script := "#!/bin/sh\necho \"$@\" >> " + logPath + "\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binPath, logPath
}

// shellSingleQuote quotes s as a POSIX shell literal for a fixture script.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func waitForPath(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func uniqueReaperName(t *testing.T, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	if len(name) > 63 {
		name = name[:63]
	}
	return name
}

func waitForLogLines(t *testing.T, path string, wants ...string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var data []byte
	for time.Now().Before(deadline) {
		data, _ = os.ReadFile(path)
		found := true
		for _, w := range wants {
			if !strings.Contains(string(data), w) {
				found = false
				break
			}
		}
		if found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("log %s = %q, want all of %q", path, data, wants)
}

func TestReaperDeletesRegisteredContainersOnEOF(t *testing.T) {
	requirePOSIXShell(t)
	bin, logPath := writeReaperStub(t)
	r := newReaper(bin, "delete")

	if err := r.register("ctr-one", ""); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.register("ctr-two", ""); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Closing stdin is what the reaper sees when the parent process
	// dies, however it dies.
	r.closeStdin()

	waitForLogLines(t, logPath, "delete --force ctr-one", "delete --force ctr-two")
}

func TestReaperAcceptsDockerIDAndVolumeFlag(t *testing.T) {
	bin, logPath := writeReaperStub(t)
	uid := strings.Repeat("ab", 32)
	r := newReaperWithEnv(bin, "rm", []string{"--volumes"}, nil)

	if err := r.register(uid, ""); err != nil {
		t.Fatalf("register Docker ID: %v", err)
	}
	r.closeStdin()

	waitForLogLines(t, logPath, "rm --force --volumes "+uid)
}

func TestReaperAcceptsNetworkSubcommand(t *testing.T) {
	bin, logPath := writeReaperStub(t)
	uid := strings.Repeat("cd", 32)
	r := newReaper(bin, dockerNetworkReaperSubcommand)

	if err := r.register(uid, ""); err != nil {
		t.Fatalf("register network ID: %v", err)
	}
	r.closeStdin()

	waitForLogLines(t, logPath, "network rm "+uid)
}

func TestReaperRejectsInvalidID(t *testing.T) {
	bin, _ := writeReaperStub(t)
	r := newReaper(bin, "delete")
	defer r.closeStdin()

	for _, id := range []string{"", "bad id", "a;b", "x\ny", "-leading"} {
		if err := r.register(id, ""); err == nil {
			t.Errorf("register(%q): want error", id)
		}
	}
	if err := r.register("ctr-one", "not-hex"); err == nil {
		t.Error("register bad creation: want error")
	}
	if err := r.register(strings.Repeat("g", 64), ""); err == nil {
		t.Error("register non-hex Docker ID: want error")
	}
}

func TestReaperRespawnsAndReRegisters(t *testing.T) {
	requirePOSIXShell(t)
	bin, logPath := writeReaperStub(t)
	r := newReaper(bin, "delete")

	if err := r.register("before-crash", ""); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Kill the reaper child; killing closes its stdin read side, so it
	// reaps what it knows, then the next register must respawn it.
	r.killForTest()

	if err := r.register("after-crash", ""); err != nil {
		t.Fatalf("register after crash: %v", err)
	}
	r.closeStdin()

	waitForLogLines(t, logPath, "delete --force before-crash", "delete --force after-crash")
}

func TestReaperSIGKILLDoesNotStageInspectSecrets(t *testing.T) {
	stagingDir := t.TempDir()
	workDir := t.TempDir()
	started := filepath.Join(workDir, "inspect-started")
	release := filepath.Join(workDir, "release-inspect")
	done := filepath.Join(workDir, "inspect-done")
	binPath := filepath.Join(workDir, "container")
	const secret = "reaper-secret-4f8c2a"

	// Keep the fake binary and its marker outside the directory used as
	// TMPDIR so only reaper-created files are inspected below.
	t.Setenv("TMPDIR", stagingDir)
	t.Setenv("REAPER_TEST_STARTED", started)
	t.Setenv("REAPER_TEST_RELEASE", release)
	t.Setenv("REAPER_TEST_DONE", done)
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = inspect ]; then\n" +
		"  echo '['\n" +
		"  echo '  {'\n" +
		"  echo '    \"environment\": [\"PASSWORD=" + secret + "\"],'\n" +
		"  echo '    \"" + creationLabel + "\": \"0123456789abcdef\"'\n" +
		"  echo '  }'\n" +
		"  echo ']'\n" +
		"  : > \"$REAPER_TEST_STARTED\"\n" +
		"  while [ ! -e \"$REAPER_TEST_RELEASE\" ]; do sleep 1; done\n" +
		"  : > \"$REAPER_TEST_DONE\"\n" +
		"fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	r := newReaper(binPath, "delete")
	reaperKilled := false
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		if !reaperKilled {
			r.killForTest()
		}
	})
	if err := r.register(uniqueReaperName(t, "guarded"), "0123456789abcdef"); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.closeStdin()
	waitForPath(t, started)
	r.killForTest()
	reaperKilled = true
	_ = os.WriteFile(release, nil, 0o600)
	// Stopping the reaper owns the complete process tree. The backend
	// inspect descendant must not survive the stopped shell.
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(done); err == nil {
		t.Fatal("reaper descendant survived process-group shutdown")
	}

	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(stagingDir, entry.Name()))
		if readErr != nil {
			t.Fatalf("read reaper staging file %s: %v", entry.Name(), readErr)
		}
		if strings.Contains(string(data), secret) {
			t.Fatalf("secret remained in reaper staging file %s", entry.Name())
		}
	}
}

func TestReaperSpawnFailuresResetOnEstablishedChildWrite(t *testing.T) {
	requirePOSIXShell(t)
	clock := &fakeReaperClock{now: time.Unix(100, 0)}
	r := newReaper("unused", "delete")
	t.Cleanup(func() {
		r.killForTest()
		r.closeStdin()
	})
	r.now = clock.Now
	r.spawnCommand = func() (*exec.Cmd, error) {
		return exec.CommandContext(context.Background(), "/bin/sh", "-c", "exec cat >/dev/null"), nil
	}
	r.spawnFailures = 2
	if err := r.register("ok", ""); err != nil {
		t.Fatalf("register: %v", err)
	}
	if r.spawnFailuresValue() != 2 {
		t.Fatalf("spawnFailures = %d after fresh child spawn, want 2 (not cleared before the child is established)", r.spawnFailuresValue())
	}
	clock.Advance(minReaperChildLifetime)
	if err := r.register("ok-2", ""); err != nil {
		t.Fatalf("register established child: %v", err)
	}
	if got := r.spawnFailuresValue(); got != 0 {
		t.Errorf("spawnFailures = %d, want 0 after write to an established child (consecutive counting)", got)
	}
}

func TestReaperGiveUpLogsOnlyOnce(t *testing.T) {
	r := newReaper("reaper-binary-test", "delete")
	r.spawnCommand = func() (*exec.Cmd, error) {
		return nil, errors.New("spawn failed")
	}

	var buf bytes.Buffer
	origOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOutput)

	// First registration should trigger spawn failures up to maxReaperSpawnFailures and log give-up once.
	_ = r.register("id1", "")

	giveUpCount := strings.Count(buf.String(), "reaper giving up temporarily")
	if giveUpCount != 1 {
		t.Fatalf("give-up log count = %d, want 1; output: %s", giveUpCount, buf.String())
	}

	// Next registration with new entry should retry recovery burst, but must not log give-up again.
	_ = r.register("id2", "")
	giveUpCount2 := strings.Count(buf.String(), "reaper giving up temporarily")
	if giveUpCount2 != 1 {
		t.Fatalf("give-up log count after 2nd registration = %d, want 1; output: %s", giveUpCount2, buf.String())
	}
}

func TestReaperRegisterWithCreationValidation(t *testing.T) {
	requirePOSIXShell(t)
	bin, _ := writeReaperStub(t)
	r := newReaper(bin, "delete")
	defer r.closeStdin()
	if err := r.register("good-id", "0123456789abcdef"); err != nil {
		t.Errorf("valid creation rejected: %v", err)
	}
	if err := r.register("good-id", "not-hex"); err == nil {
		t.Error("invalid creation accepted")
	}
}

func TestReaperGuardsDeleteByCreation(t *testing.T) {
	requirePOSIXShell(t)
	t.Helper()
	dir := t.TempDir()
	logPath := dir + "/calls.log"
	binPath := dir + "/container"
	// Stub: inspect reports one current generation; delete is logged.
	inspectJSON := fmt.Sprintf(`[{"id":"ctr","configuration":{"labels":{%q:%q}}}]`, creationLabel, "0123456789abcdef")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = \"inspect\" ]; then printf '%s\\n' " + shellSingleQuote(inspectJSON) + "; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	guarded := uniqueReaperName(t, "guarded")
	stale := uniqueReaperName(t, "stale")
	if err := r.register(guarded, "0123456789abcdef"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.register(stale, "ffffffffffffffff"); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "delete --force "+guarded)
	// Stale generation must not be deleted; poll briefly to confirm absence.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "delete --force "+stale) {
			t.Fatal("stale generation was deleted; want guard to skip it")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestReaperRejectsLabelValueContainingAssociation(t *testing.T) {
	requirePOSIXShell(t)
	dir := t.TempDir()
	logPath := dir + "/calls.log"
	binPath := dir + "/container"
	oldCreation := "0123456789abcdef"
	// The live creation label differs; the old generation appears only
	// inside user label values, in both key=value and (JSON-escaped)
	// quoted forms, and under a look-alike key. None is the field.
	inspectJSON := fmt.Sprintf(`[{"id":"ctr","configuration":{"labels":{%q:%q,%q:%q,%q:%q,%q:%q}}}]`,
		creationLabel, "ffffffffffffffff",
		"user.a", creationLabel+"="+oldCreation,
		"user.b", `"`+creationLabel+`": "`+oldCreation+`"`,
		strings.ReplaceAll(creationLabel, ".", "-"), oldCreation)
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = \"inspect\" ]; then printf '%s\\n' " + shellSingleQuote(inspectJSON) + "; fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	if err := r.register("ctr", oldCreation); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "inspect ctr")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "delete --force ctr") {
			t.Fatalf("reaper deleted on label value collision: %q", data)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestReaperDeletesByImmutableID(t *testing.T) {
	requirePOSIXShell(t)
	dir := t.TempDir()
	logPath := dir + "/calls.log"
	binPath := dir + "/docker"
	creation := "0123456789abcdef"
	uid := strings.Repeat("ab", 32)
	// Docker-style inspect: the generation matches and an immutable Id is
	// present, so the delete must target the Id rather than the name.
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = \"inspect\" ]; then\n" +
		"  cat <<'JSON'\n" +
		"[\n" +
		"  {\n" +
		"    \"Id\": \"" + uid + "\",\n" +
		"    \"Config\": {\n" +
		"      \"Labels\": {\n" +
		"        \"" + creationLabel + "\": \"" + creation + "\"\n" +
		"      }\n" +
		"    }\n" +
		"  }\n" +
		"]\n" +
		"JSON\n" +
		"fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaperWithEnv(binPath, "rm", []string{"--volumes"}, nil)
	if err := r.register("ctr", creation); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "rm --force --volumes "+uid)
	if data, _ := os.ReadFile(logPath); strings.Contains(string(data), "rm --force --volumes ctr") {
		t.Fatalf("reaper deleted by name despite an immutable Id: %q", data)
	}
}

// A Docker name+creation entry is deleted by the immutable ID inspect
// returns, so registration must not depend on the name-lock cache, which may
// be unusable on some hosts. Apple name deletes still require that lock.
func TestReaperDockerNameEntrySkipsNameLock(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "unusable-lock")
	if err := os.Mkdir(lockDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockDir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTAINERGO_LOCK_DIR", lockDir)

	creation := strings.Repeat("a", 16)
	docker := newReaper("backend", "rm")
	for _, pending := range []bool{false, true} {
		entry, err := docker.prepareEntry(reaperEntry{id: "docker-name", creation: creation, pending: pending})
		if err != nil {
			t.Fatalf("prepareEntry(pending=%v): %v", pending, err)
		}
		if entry.lockPath != "" {
			t.Fatalf("lockPath(pending=%v) = %q, want empty for a Docker name entry", pending, entry.lockPath)
		}
	}

	apple := newReaper("backend", "delete")
	if _, err := apple.prepareEntry(reaperEntry{id: "apple-name", creation: creation}); err == nil {
		t.Fatal("Apple entry prepared without a usable name lock")
	}
}

func TestReaperPendingRegistrationRetriesSettlingCreate(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	countPath := filepath.Join(dir, "inspect-count")
	binPath := filepath.Join(dir, "container")
	creation := "0123456789abcdef"
	inspectJSON := fmt.Sprintf(`[{"id":"settling","configuration":{"labels":{%q:%q}}}]`, creationLabel, creation)
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = inspect ]; then\n" +
		"  count=0\n" +
		"  [ -f " + countPath + " ] && count=$(cat " + countPath + ")\n" +
		"  count=$((count + 1))\n" +
		"  echo \"$count\" > " + countPath + "\n" +
		"  [ \"$count\" -ge 2 ] || exit 1\n" +
		"  printf '%s\\n' " + shellSingleQuote(inspectJSON) + "\n" +
		"fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	r.pendingAttempts = 4
	if err := r.registerPending("settling", creation); err != nil {
		t.Fatalf("registerPending: %v", err)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "delete --force settling")
}

func TestReaperRestartsAndReplaysAfterUnexpectedChildExit(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	binPath := filepath.Join(dir, "container")
	creation := "0123456789abcdef"
	inspectJSON := fmt.Sprintf(`[{"id":"replayed","configuration":{"labels":{%q:%q}}}]`, creationLabel, creation)
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = inspect ]; then printf '%s\\n' " + shellSingleQuote(inspectJSON) + "; fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	if err := r.register("replayed", creation); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.mu.Lock()
	old := r.cmd
	r.mu.Unlock()
	if old == nil || old.Process == nil {
		t.Fatal("reaper did not start a child")
	}
	if err := old.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		current := r.cmd
		r.mu.Unlock()
		if current != nil && current != old {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "inspect replayed", "delete --force replayed")
}

func TestReaperCompletionRetainsActiveEntry(t *testing.T) {
	bin, _ := writeReaperStub(t)
	r := newReaper(bin, "delete")
	creation := "0123456789abcdef"
	if err := r.registerPending("completed", creation); err != nil {
		t.Fatalf("registerPending: %v", err)
	}
	if err := r.completePending("completed", creation); err != nil {
		t.Fatalf("completePending: %v", err)
	}
	r.mu.Lock()
	entries := append([]reaperEntry(nil), r.entries...)
	r.mu.Unlock()
	if len(entries) != 1 || entries[0].pending || entries[0].shared {
		t.Fatalf("entries = %+v, want one active entry", entries)
	}
	r.closeStdin()
}

func TestReaperSharedEntryIsNotDeletedOnEOF(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	binPath := filepath.Join(dir, "container")
	creation := "0123456789abcdef"
	inspectJSON := fmt.Sprintf(`[{"id":"shared","configuration":{"labels":{%q:%q}}}]`, creationLabel, creation)
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + logPath + "\n" +
		"if [ \"$1\" = inspect ]; then printf '%s\\n' " + shellSingleQuote(inspectJSON) + "; fi\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	if err := r.registerPending("shared", creation); err != nil {
		t.Fatal(err)
	}
	if err := r.markShared("shared", creation); err != nil {
		t.Fatal(err)
	}
	r.closeStdin()
	time.Sleep(250 * time.Millisecond)
	if data, _ := os.ReadFile(logPath); strings.Contains(string(data), "delete --force shared") {
		t.Fatalf("shared entry was deleted: %q", data)
	}
}

func TestReaperUnregisterRemovesCompletedEntryFromEOF(t *testing.T) {
	requirePOSIXShell(t)
	bin, logPath := writeReaperStub(t)
	r := newReaper(bin, "delete")

	if err := r.register("completed", ""); err != nil {
		t.Fatalf("register completed: %v", err)
	}
	if err := r.register("active", ""); err != nil {
		t.Fatalf("register active: %v", err)
	}
	if err := r.unregister("completed", ""); err != nil {
		t.Fatalf("unregister completed: %v", err)
	}

	r.closeStdin()
	waitForLogLines(t, logPath, "delete --force active")

	data, _ := os.ReadFile(logPath)
	if strings.Contains(string(data), "delete --force completed") {
		t.Fatalf("reaper deleted completed entry: %q", data)
	}
}

// failingReaperStdin stands in for a reaper pipe whose reader is gone.
type failingReaperStdin struct {
	writes int
}

func (w *failingReaperStdin) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func (*failingReaperStdin) Close() error { return nil }

// TestReaperUnregisterRemovesEntryWhenRemovalWriteFails is the regression
// for replaying an unregistered entry: the delete is already confirmed, so
// the entry must leave the replay set before the removal write. A broken
// pipe then respawns with only the remaining targets instead of resurrecting
// a container the caller already deleted.
func TestReaperUnregisterRemovesEntryWhenRemovalWriteFails(t *testing.T) {
	r := newReaper("unused", "delete")
	r.entries = []reaperEntry{{id: "removed"}, {id: "retained"}}
	stdin := &failingReaperStdin{}
	r.stdin = stdin
	r.exited = make(chan struct{}) // open, so unregister takes the write path
	r.spawnCommand = func() (*exec.Cmd, error) {
		return nil, errors.New("synthetic respawn failure")
	}

	err := r.unregister("removed", "")
	if !errors.Is(err, errReaperSpawnFailed) {
		t.Fatalf("unregister error = %v, want repeated spawn failure", err)
	}
	if stdin.writes != 1 {
		t.Fatalf("removal writes = %d, want 1", stdin.writes)
	}
	r.mu.Lock()
	entries := append([]reaperEntry(nil), r.entries...)
	r.mu.Unlock()
	if len(entries) != 1 || entries[0].id != "retained" {
		t.Fatalf("retained entries = %+v, want only the untouched entry", entries)
	}
}

func TestReaperRespawnReplaysOnlyActiveEntries(t *testing.T) {
	requirePOSIXShell(t)
	bin, logPath := writeReaperStub(t)
	r := newReaper(bin, "delete")

	if err := r.register("completed", ""); err != nil {
		t.Fatalf("register completed: %v", err)
	}
	if err := r.unregister("completed", ""); err != nil {
		t.Fatalf("unregister completed: %v", err)
	}
	if err := r.register("active", ""); err != nil {
		t.Fatalf("register active: %v", err)
	}

	r.killForTest()
	if err := r.register("after-crash", ""); err != nil {
		t.Fatalf("register after crash: %v", err)
	}
	r.closeStdin()
	waitForLogLines(t, logPath, "delete --force active", "delete --force after-crash")

	data, _ := os.ReadFile(logPath)
	if strings.Contains(string(data), "delete --force completed") {
		t.Fatalf("reaper replayed completed entry after crash: %q", data)
	}
}

func TestReaperCompletedEntriesAreBounded(t *testing.T) {
	requirePOSIXShell(t)
	bin, _ := writeReaperStub(t)
	r := newReaper(bin, "delete")

	// Anchor keeps child process alive during the batch of 10,000 register/unregister cycles.
	if err := r.register("anchor", ""); err != nil {
		t.Fatalf("register anchor: %v", err)
	}

	const lifecycles = 10_000
	for i := 0; i < lifecycles; i++ {
		id := fmt.Sprintf("ctr-%d", i)
		if err := r.register(id, ""); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
		if err := r.unregister(id, ""); err != nil {
			t.Fatalf("unregister %d: %v", i, err)
		}
	}

	if err := r.unregister("anchor", ""); err != nil {
		t.Fatalf("unregister anchor: %v", err)
	}

	r.mu.Lock()
	activeCount := len(r.entries)
	r.mu.Unlock()
	if activeCount != 0 {
		t.Fatalf("active entries after %d lifecycles = %d, want 0", lifecycles, activeCount)
	}
	if !r.entriesEmpty() {
		t.Fatal("entriesEmpty() returned false, want true")
	}
}

func BenchmarkReaperLifecycle(b *testing.B) {
	dir := b.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	binPath := filepath.Join(dir, "container")
	script := "#!/bin/sh\necho \"$@\" >> " + logPath + "\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		b.Fatal(err)
	}
	r := newReaper(binPath, "delete")
	if err := r.register("anchor", ""); err != nil {
		b.Fatal(err)
	}
	defer func() {
		_ = r.unregister("anchor", "")
		r.closeStdin()
	}()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("bench-%d", i)
		if err := r.register(id, ""); err != nil {
			b.Fatal(err)
		}
		if err := r.unregister(id, ""); err != nil {
			b.Fatal(err)
		}
	}
}

type fakeAppleTerminateRunner struct {
	bin      string
	notFound bool
	replaced bool
}

func (r *fakeAppleTerminateRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 {
		return nil, nil, nil
	}
	switch args[0] {
	case "inspect":
		if r.notFound {
			return nil, []byte("container not found"), fmt.Errorf("%w: exit status 1", ErrContainerNotFound)
		}
		target := "ctr"
		if len(args) > 1 {
			target = args[1]
		}
		gen := "0123456789abcdef"
		if r.replaced {
			gen = "fedcba9876543210"
		}
		return []byte(fmt.Sprintf(`[{"id":%q,"configuration":{"id":%q,"image":{"reference":"alpine"},"labels":{%q:"true",%q:%q,%q:%q}},"status":{"state":"running","networks":[]}}]`, target, target, managedLabel, sessionLabel, sessionID(), creationLabel, gen)), nil, nil
	case "delete":
		return nil, nil, nil
	default:
		return nil, nil, nil
	}
}

func (r *fakeAppleTerminateRunner) External() bool         { return true }
func (r *fakeAppleTerminateRunner) ExternalBinary() string { return r.bin }

func TestTerminateAppleNotFoundUnregistersReaper(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "container")
	runner := &fakeAppleTerminateRunner{bin: bin, notFound: true}
	watchdog := newReaper(bin, "delete")
	creation := "0123456789abcdef"
	if err := watchdog.register("apple-not-found", creation); err != nil {
		t.Fatal(err)
	}
	globalReapersMu.Lock()
	globalReapers[bin] = watchdog
	globalReapersMu.Unlock()
	t.Cleanup(func() {
		globalReapersMu.Lock()
		delete(globalReapers, bin)
		globalReapersMu.Unlock()
		watchdog.closeStdin()
	})

	ctr := &Container{id: "apple-not-found", creation: creation, runner: runner, eng: appleEngine{}}
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	watchdog.mu.Lock()
	entries := len(watchdog.entries)
	watchdog.mu.Unlock()
	if entries != 0 {
		t.Fatalf("reaper retained %d records after not found Terminate, want 0", entries)
	}
}

func TestTerminateAppleReplacedUnregistersReaper(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "container")
	runner := &fakeAppleTerminateRunner{bin: bin, replaced: true}
	watchdog := newReaper(bin, "delete")
	creation := "0123456789abcdef"
	if err := watchdog.register("apple-replaced", creation); err != nil {
		t.Fatal(err)
	}
	globalReapersMu.Lock()
	globalReapers[bin] = watchdog
	globalReapersMu.Unlock()
	t.Cleanup(func() {
		globalReapersMu.Lock()
		delete(globalReapers, bin)
		globalReapersMu.Unlock()
		watchdog.closeStdin()
	})

	ctr := &Container{id: "apple-replaced", creation: creation, runner: runner, eng: appleEngine{}}
	err := ctr.Terminate(context.Background())
	if !errors.Is(err, ErrGenerationReplaced) {
		t.Fatalf("Terminate error = %v, want ErrGenerationReplaced", err)
	}
	watchdog.mu.Lock()
	entries := len(watchdog.entries)
	watchdog.mu.Unlock()
	if entries != 0 {
		t.Fatalf("reaper retained %d records after replaced Terminate, want 0", entries)
	}
}
