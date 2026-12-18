// Package workflowcheck holds the repository's CI workflow policy as a test.
//
// The rules live in Go rather than only in CI so they are checked by
// `go test ./...` on a developer machine, not just after a push.
package workflowcheck

import (
	"crypto/sha256"
	"fmt"
	"go/build/constraint"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const workflowDir = "../../.github/workflows"

var (
	// usesLine matches a `uses:` step, capturing the reference.
	usesLine = regexp.MustCompile(`uses:\s*(\S+)`)
	// jobLine matches a job key at two-space indentation.
	jobLine = regexp.MustCompile(`(?m)^  ([a-zA-Z0-9_-]+):\s*$`)
	// shaRef matches an action pinned to a full commit SHA.
	shaRef = regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	// localAction is a reference to a path inside this repository, which has
	// no upstream commit to pin.
	localAction = regexp.MustCompile(`^\./`)
	// makeIntegration matches the make targets that drive a container backend.
	makeIntegration = regexp.MustCompile(`\bmake\s+(?:bench-)?integration\b`)
	// dockerOrContainerCmd matches a direct docker/container CLI invocation.
	dockerOrContainerCmd = regexp.MustCompile(`^\s*(?:docker|container)\s`)
	// runStepKey matches a step's run: key, with or without the list dash.
	runStepKey = regexp.MustCompile(`^(\s*)(?:-\s*)?run:\s*(.*)$`)
	// blockScalar marks a YAML block scalar introducer for run:.
	blockScalar = regexp.MustCompile(`^[|>][-+]?$`)
	// jobIfKey matches a job-level if: at four-space indentation.
	jobIfKey = regexp.MustCompile(`^    if:\s*(.*)$`)
	// jobTimeoutKey matches a job-level timeout-minutes: at four-space indentation.
	jobTimeoutKey = regexp.MustCompile(`^    timeout-minutes:\s*`)
	// jobRunsOnKey matches a job-level runs-on: at four-space indentation.
	jobRunsOnKey = regexp.MustCompile(`^    runs-on:\s*(.*)$`)
	// stepWithKey matches a step-level with: mapping key.
	stepWithKey = regexp.MustCompile(`^(\s*)with:\s*(?:#.*)?$`)
	// setupGoMatrixRef matches a with: value that is exactly one matrix lookup.
	setupGoMatrixRef = regexp.MustCompile(`^\$\{\{\s*matrix\.([A-Za-z0-9_-]+)\s*\}\}$`)
	// vetIntegrationVar captures the command the Makefile centralizes as
	// VET_INTEGRATION, which every tagged vet gate is expected to share.
	vetIntegrationVar = regexp.MustCompile(`^VET_INTEGRATION\s*:?=\s*(.+)$`)
	// buildTagsKey matches golangci-lint's run.build-tags mapping key.
	buildTagsKey = regexp.MustCompile(`^\s*build-tags:\s*$`)
	// integrationTaggedTestFunc matches top-level test and example functions.
	integrationTaggedTestFunc = regexp.MustCompile(`(?m)^func ((?:Test|Example)[A-Za-z0-9_]*)\s*\(`)
	// raceRunStep matches the cross-platform race step's `go test -run` flag
	// and the packages it selects.
	raceRunStep = regexp.MustCompile(`^go test -race -run '([^']+)'\s+(.+)$`)
	// testFuncDecl matches a top-level Go test function declaration.
	testFuncDecl = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
)

// knownGOOS lists the GOOS values go/build recognizes, so an OS-only build
// constraint can be told apart from one that covers several platforms.
var knownGOOS = []string{
	"aix", "android", "darwin", "dragonfly", "freebsd", "illumos", "ios", "js",
	"linux", "netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows",
}

// Every third-party action must be pinned to a full commit SHA. A mutable tag
// means the same commit of this repository can be checked out by different
// code, so a compromised or force-pushed upstream tag changes what CI runs.
func TestActionsArePinnedToCommitSHA(t *testing.T) {
	for _, path := range workflowFiles(t) {
		for i, line := range readLines(t, path) {
			m := usesLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ref := m[1]
			if localAction.MatchString(ref) {
				continue
			}
			if !shaRef.MatchString(ref) {
				t.Errorf("%s:%d: action %q is not pinned to a full commit SHA", path, i+1, ref)
				continue
			}
			// A pin is unreadable without the tag it came from.
			if !strings.Contains(line, "#") {
				t.Errorf("%s:%d: action %q has no version comment to show which release it is", path, i+1, ref)
			}
		}
	}
}

// Every job needs an explicit timeout. GitHub Actions has no workflow-level
// timeout that applies to jobs, so timeout-minutes before jobs: — including
// in a comment — does not cover them. Without a per-job timeout a hang
// occupies a runner until the six-hour default.
func TestEveryJobHasTimeout(t *testing.T) {
	for _, path := range workflowFiles(t) {
		lines := readLines(t, path)
		for _, job := range jobs(lines) {
			if !jobHasTimeout(lines, job) {
				t.Errorf("%s: job %q has no timeout-minutes", path, job)
			}
		}
	}
}

// A timeout-minutes mention before jobs: must not exempt any job.
func TestTimeoutBeforeJobsDoesNotExemptJobs(t *testing.T) {
	lines := []string{
		"# timeout-minutes: 10",
		"name: example",
		"on: push",
		"jobs:",
		"  build:",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - run: echo hi",
		"  lint:",
		"    runs-on: ubuntu-latest",
		"    timeout-minutes: 5",
		"    steps:",
		"      - run: echo hi",
	}
	var missing []string
	for _, job := range jobs(lines) {
		if !jobHasTimeout(lines, job) {
			missing = append(missing, job)
		}
	}
	if len(missing) != 1 || missing[0] != "build" {
		t.Fatalf("jobs missing timeout = %v, want [build]", missing)
	}
}

// jobHasTimeout must require the four-space job-level key, not a comment,
// env value, or run-script occurrence of the same literal.
func TestJobHasTimeoutRequiresJobLevelKey(t *testing.T) {
	lines := []string{
		"jobs:",
		"  build:",
		"    runs-on: ubuntu-latest",
		"    # timeout-minutes: 10",
		"    env:",
		"      NOTE: timeout-minutes: 99",
		"    steps:",
		"      - run: echo timeout-minutes: 1",
		"  lint:",
		"    runs-on: ubuntu-latest",
		"    timeout-minutes: 5",
		"    steps:",
		"      - run: echo hi",
	}
	if jobHasTimeout(lines, "build") {
		t.Fatal("comment/env/run timeout-minutes must not count as a job timeout")
	}
	if !jobHasTimeout(lines, "lint") {
		t.Fatal("job-level timeout-minutes must count")
	}
}

// checkout must not leave the token in .git/config, where any later step
// (including code under test) could read it.
func TestCheckoutDoesNotPersistCredentials(t *testing.T) {
	for _, path := range workflowFiles(t) {
		lines := readLines(t, path)
		for i, line := range lines {
			if !strings.Contains(line, "actions/checkout@") {
				continue
			}
			if !checkoutWithHas(lines, i) {
				t.Errorf("%s:%d: checkout does not set persist-credentials: false", path, i+1)
			}
		}
	}
}

// persist-credentials must appear in checkout's own with: mapping. A later
// comment, run script, or unrelated step before the next uses: must not count.
func TestCheckoutWithRequiresPersistCredentialsInWith(t *testing.T) {
	missing := []string{
		"      - uses: actions/checkout@0123456789abcdef0123456789abcdef01234567",
		"      # persist-credentials: false",
		"      - run: echo persist-credentials: false",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
	}
	if checkoutWithHas(missing, 0) {
		t.Fatal("literal outside checkout with: must not count")
	}

	commentOnly := []string{
		"      - uses: actions/checkout@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          # persist-credentials: false",
		"          fetch-depth: 1",
	}
	if checkoutWithHas(commentOnly, 0) {
		t.Fatal("comment inside with: must not count as the option")
	}

	good := []string{
		"      - uses: actions/checkout@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          persist-credentials: false",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
	}
	if !checkoutWithHas(good, 0) {
		t.Fatal("with: persist-credentials: false must count")
	}
}

// trustedTriggerIf is the exact allowlist every Docker-touching job must use.
// Trusted events are enumerated rather than negated: under pull_request_target
// or workflow_run a fork's code is still untrusted, so a "not pull_request"
// test would pass them through.
const trustedTriggerIf = "github.event_name == 'push' || github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository)"

// A job that hands a container backend to the checked-out code must not run on
// a fork pull request, where that code is untrusted.
func TestUntrustedDockerJobsAreGuarded(t *testing.T) {
	for _, path := range workflowFiles(t) {
		lines := readLines(t, path)
		for _, job := range jobs(lines) {
			body := jobBodyLines(lines, job)
			if !jobDrivesDocker(body) {
				continue
			}
			if !hasTrustedTrigger(body) {
				t.Errorf("%s: job %q drives a container backend without the trusted-trigger allowlist; "+
					"add a job-level 'if:' that trusts only push, workflow_dispatch, and a same-repo PR",
					path, job)
			}
		}
	}
}

func TestHasTrustedTriggerRejectsNegatedPullRequest(t *testing.T) {
	// The previously unsafe form admits pull_request_target / workflow_run.
	body := []string{
		"    if: github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - run: make integration-docker",
	}
	if hasTrustedTrigger(body) {
		t.Fatal("negated pull_request condition must not pass as a trusted trigger")
	}
}

// A step-level if: (or a comment naming the guard) must not count as the job
// fork guard. Kept from the cross-platform branch's parallel hardening;
// main's allowlist parser already ignores both, and this pins that.
func TestHasTrustedTriggerRejectsStepLevelOrComment(t *testing.T) {
	body := []string{
		"    # github.event.pull_request.head.repo.full_name == github.repository",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - if: github.event_name == 'push' || github.event_name == 'workflow_dispatch' || (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository)",
		"        run: make integration-docker",
	}
	if hasTrustedTrigger(body) {
		t.Fatal("step-level if: or comment must not count as the job fork guard")
	}
}

func TestHasTrustedTriggerAcceptsAllowlist(t *testing.T) {
	body := []string{
		"    if: >-",
		"      github.event_name == 'push' || github.event_name == 'workflow_dispatch' ||",
		"      (github.event_name == 'pull_request' &&",
		"      github.event.pull_request.head.repo.full_name == github.repository)",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - run: make integration-docker",
	}
	if !hasTrustedTrigger(body) {
		t.Fatal("folded allowlist if: must be accepted")
	}
}

func TestJobDrivesDockerDetectsMultilineRun(t *testing.T) {
	body := []string{
		"    steps:",
		"      - name: Integrate",
		"        run: |",
		"          make integration",
		"          echo done",
	}
	if !jobDrivesDocker(body) {
		t.Fatal("block-scalar run with make integration must be classified as Docker usage")
	}
}

func TestJobDrivesDockerDetectsInlineRun(t *testing.T) {
	body := []string{
		"    steps:",
		"      - run: make bench-integration",
	}
	if !jobDrivesDocker(body) {
		t.Fatal("inline make bench-integration must be classified as Docker usage")
	}
}

func TestJobDrivesDockerIgnoresCommentOnly(t *testing.T) {
	body := []string{
		"    # make integration runs locally",
		"    steps:",
		"      - run: go test ./...",
	}
	if jobDrivesDocker(body) {
		t.Fatal("comment mentioning make integration must not count as Docker usage")
	}
}

// The cross-platform legs run the tagged vet natively, which is the only way
// the Windows-only integration files get type-checked, but they cannot call
// `make vet-integration`: the Windows runner image ships no GNU Make. That
// leaves a second copy of the integration tag in the workflow, and Go ignores
// an unknown build tag and exits 0, so a rename that missed the copy would
// silently stop compiling the very files the step exists for. Compare the
// commands rather than trusting the cross-reference comment to stay honest.
func TestTaggedVetMatchesMakefileCommand(t *testing.T) {
	want := makefileVetIntegration(t)
	found := 0
	for _, path := range workflowFiles(t) {
		lines := readLines(t, path)
		for _, job := range jobs(lines) {
			for _, line := range jobBodyLines(lines, job) {
				m := runStepKey.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				cmd := strings.TrimSpace(m[2])
				if !strings.HasPrefix(cmd, "go vet -tags ") {
					continue
				}
				found++
				if cmd != want {
					t.Errorf("%s: job %q runs %q, want the Makefile VET_INTEGRATION command %q",
						path, job, cmd, want)
				}
			}
		}
	}
	if found == 0 {
		t.Fatalf("no tagged vet step found under %s; the Windows-only integration files would go unchecked", workflowDir)
	}
}

// Solaris, illumos, and AIX cannot execute their tests on the Linux runner,
// but a direct syscall or build-tag error in a shared Unix helper must not
// ship unnoticed. Pin the cross-build job and its targets.
func TestCrossBuildCoversSolarisIllumosAndAIX(t *testing.T) {
	lines := readLines(t, filepath.Join(workflowDir, "ci.yml"))
	body := strings.Join(jobBodyLines(lines, "cross-build"), "\n")
	if body == "" {
		t.Fatal("ci.yml: no cross-build job")
	}
	for _, want := range []string{
		"GOOS: ${{ matrix.goos }}",
		"GOARCH: ${{ matrix.goarch }}",
		"go build ./...",
		"go vet ./...",
		"goos: solaris",
		"goarch: amd64",
		"goos: illumos",
		"goos: aix",
		"goarch: ppc64",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ci.yml cross-build job is missing %q", want)
		}
	}
}

// The cross-platform race job only runs tests whose names match its -run
// filter. An OS-specific test whose name carries none of the filter tokens is
// skipped on the one platform it exercises, and a token that matches no test
// hides what the filter was meant to cover.
func TestCrossPlatformRaceFilterCoversOSSpecificTests(t *testing.T) {
	pattern, pkgs := crossPlatformRaceFilter(t)
	filter, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("ci.yml cross-platform -run %q: %v", pattern, err)
	}

	var all []string
	for _, pkg := range pkgs {
		dir := racePackageDir(pkg)
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("package %q has no test files under %s", pkg, dir)
		}
		for _, path := range files {
			source := readFile(t, path)
			if !testFileInRaceJob(path, source) {
				continue
			}
			only := testFileOnlyGOOS(path, source)
			for _, name := range testFuncNames(source) {
				all = append(all, name)
				if (only == "windows" || only == "darwin") && !filter.MatchString(name) {
					prefix := "Test" + strings.ToUpper(only[:1]) + only[1:]
					t.Errorf("%s: %s only builds on %s but ci.yml race -run %q does not select it; "+
						"name it %s...", path, name, only, pattern, prefix)
				}
			}
		}
	}
	if len(all) == 0 {
		t.Fatal("no tests matched the cross-platform race packages")
	}

	// A token matching nothing (like the former EnvLock, which no test was
	// ever named after) does not select a single test on either runner.
	for _, token := range strings.Split(pattern, "|") {
		tokenRE, err := regexp.Compile(token)
		if err != nil {
			t.Fatalf("ci.yml cross-platform -run token %q: %v", token, err)
		}
		if !slices.ContainsFunc(all, tokenRE.MatchString) {
			t.Errorf("ci.yml cross-platform race -run token %q matches no test in %v", token, pkgs)
		}
	}
}

// testFileOnlyGOOS classifies filename and //go:build constraints. A file is
// OS-specific only when it compiles on one GOOS and no other.
func TestTestFileOnlyGOOSClassifiesBuildConstraints(t *testing.T) {
	cases := []struct {
		path   string
		source string
		want   string
	}{
		{"x_windows_test.go", "//go:build windows\n\npackage cli\n", "windows"},
		{"x_darwin_test.go", "//go:build darwin\n\npackage cli\n", "darwin"},
		{"x_test.go", "//go:build windows && amd64\n\npackage cli\n", "windows"},
		{"x_test.go", "//go:build darwin || linux\n\npackage cli\n", ""},
		{"x_test.go", "//go:build !windows\n\npackage cli\n", ""},
		{"x_test.go", "//go:build integration && windows\n\npackage cli\n", ""},
		{"x_windows_test.go", "package cli\n", "windows"},
	}
	for _, tc := range cases {
		if got := testFileOnlyGOOS(tc.path, []byte(tc.source)); got != tc.want {
			t.Errorf("testFileOnlyGOOS(%q, %q) = %q, want %q", tc.path, tc.source, got, tc.want)
		}
	}
}

// Lint stays a single cached Linux job so release-check.yml's verify job can
// restore its setup-go key. The Windows and Darwin targets are type-checked in
// a separate lint-cross matrix; its legs share one runner and toolchain, so
// both caches must be disabled and GOOS must be scoped to the linter step.
func TestLintCoversWindowsAndDarwin(t *testing.T) {
	lines := readLines(t, filepath.Join(workflowDir, "ci.yml"))

	lintBody := strings.Join(jobBodyLines(lines, "lint"), "\n")
	if strings.Contains(lintBody, "matrix:") || strings.Contains(lintBody, "GOOS:") {
		t.Error("ci.yml lint job must stay a single cached Linux job; keep other GOOS targets in lint-cross")
	}
	if !strings.Contains(lintBody, "run: make deadcode") {
		t.Error("ci.yml lint job does not run make deadcode")
	}

	cross := jobBodyLines(lines, "lint-cross")
	if len(cross) == 0 {
		t.Fatal("ci.yml: no lint-cross job")
	}
	crossJoined := strings.Join(cross, "\n")
	if !strings.Contains(crossJoined, "goos: [windows, darwin]") {
		t.Error("ci.yml lint-cross job does not run with a windows/darwin GOOS matrix")
	}
	if strings.Contains(crossJoined, "\n    env:\n") {
		t.Error("ci.yml lint-cross job sets job-level env; GOOS must be scoped to the golangci-lint step")
	}
	goosSet := false
	for i, line := range cross {
		if !strings.Contains(line, "golangci/golangci-lint-action@") {
			continue
		}
		for _, next := range cross[i+1:] {
			trim := strings.TrimSpace(next)
			if strings.HasPrefix(trim, "- ") {
				break
			}
			if trim == "GOOS: ${{ matrix.goos }}" {
				goosSet = true
			}
		}
	}
	if !goosSet {
		t.Error("ci.yml lint-cross golangci-lint step does not set GOOS from the matrix")
	}
	with := map[string]string{}
	for _, entry := range actionWithEntries(cross, "golangci/golangci-lint-action@") {
		with[entry.key] = entry.value
	}
	if with["skip-cache"] != "true" {
		t.Error("ci.yml lint-cross golangci-lint step must set skip-cache: true; its matrix legs share one runner")
	}
	foundSetup := false
	for _, step := range setupGoSteps(t, filepath.Join(workflowDir, "ci.yml")) {
		if step.job != "lint-cross" {
			continue
		}
		foundSetup = true
		if step.cache {
			t.Error("ci.yml lint-cross must disable setup-go caching; its matrix legs share one key and lint owns the key release-check restores")
		}
	}
	if !foundSetup {
		t.Error("ci.yml: no setup-go step for lint-cross")
	}
}

// Windows-only reachability is invisible to the host deadcode run: a helper
// whose only callers are Unix tests is unreachable in the Windows test binary,
// and the Windows files are not loaded at all without GOOS=windows.
func TestDeadcodeCoversWindows(t *testing.T) {
	makefile := makefileText(t)
	if !strings.Contains(makefile, `GOOS=windows "$$tmp/deadcode" -test -tags integration ./...`) {
		t.Error("Makefile deadcode target does not analyze the Windows target")
	}
}

// .golangci.yml repeats the integration tag in run.build-tags so the lint job
// analyzes the tagged files. Nothing else ties that copy to the Makefile's, and
// Go ignores an unknown build tag, so a rename that missed this file would keep
// lint green while it quietly stopped analyzing the tagged code.
func TestGolangciBuildTagsMatchMakefileCommand(t *testing.T) {
	tag := vetIntegrationTag(t)
	if tags := golangciBuildTags(t); !slices.Contains(tags, tag) {
		t.Errorf(".golangci.yml: run.build-tags = %v, want it to contain %q from the Makefile VET_INTEGRATION command",
			tags, tag)
	}
}

// gocyclo is a ratchet pinned to the highest remaining cyclomatic complexity
// (createEnvFileContext at 66 after splitting cleanupEnvFileAt and execute).
const wantGocycloMinComplexity = 66

func TestGolangciEnablesGocycloRatchet(t *testing.T) {
	text := strings.Join(readLines(t, filepath.Join(workflowDir, "..", "..", ".golangci.yml")), "\n")
	enable := regexp.MustCompile(`(?m)^linters:\n(?:.*\n)*?  enable:\n((?:    - \S+\n)+)`).FindStringSubmatch(text)
	if enable == nil || !strings.Contains(enable[1], "- gocyclo\n") {
		t.Error(".golangci.yml: gocyclo is not enabled in linters.enable")
	}
	match := regexp.MustCompile(`(?m)^    gocyclo:\n(?:      #.*\n)*      min-complexity: (\d+)\s*$`).FindStringSubmatch(text)
	if match == nil {
		t.Fatal(".golangci.yml: gocyclo min-complexity is not configured under linters.settings.gocyclo")
	}
	threshold, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf(".golangci.yml: gocyclo min-complexity %q is not an integer: %v", match[1], err)
	}
	if threshold != wantGocycloMinComplexity {
		t.Errorf(".golangci.yml: gocyclo min-complexity = %d, want pinned ratchet %d; update both only when the highest remaining complexity drops",
			threshold, wantGocycloMinComplexity)
	}
}

// mise.toml is the single place developers install the Go and golangci-lint
// toolchain from, but every workflow repeats the versions in its setup steps.
// A bump that misses one copy leaves CI on a different toolchain than mise, so
// compare every literal pin with mise.toml. Floating aliases ("stable") and
// go-version-file references are not pins and are skipped.
func TestWorkflowToolVersionsMatchMise(t *testing.T) {
	tools := miseToolVersions(t)
	goVersion := tools["go"]
	lintVersion := tools["golangci-lint"]
	if goVersion == "" {
		t.Fatal("mise.toml [tools] does not pin go")
	}
	if lintVersion == "" {
		t.Fatal("mise.toml [tools] does not pin golangci-lint")
	}

	pinnedGo, pinnedLint := 0, 0
	for _, path := range workflowFiles(t) {
		pins := workflowToolPins(readLines(t, path))
		for _, pin := range pins {
			switch pin.tool {
			case "go":
				pinnedGo++
			case "golangci-lint":
				pinnedLint++
			}
		}
		for _, mismatch := range checkToolVersionPins(path, pins, goVersion, lintVersion) {
			t.Error(mismatch)
		}
	}
	if pinnedGo == 0 {
		t.Fatal("no pinned go-version found in the workflows; the check would pass vacuously")
	}
	if pinnedLint == 0 {
		t.Fatal("no pinned golangci-lint version found in the workflows; the check would pass vacuously")
	}
}

// A pin that drifts from mise.toml must be reported with its line. A version:
// given to a different action must not be mistaken for the golangci-lint pin.
func TestToolVersionPinsReportMismatch(t *testing.T) {
	lines := []string{
		"jobs:",
		"  lint:",
		"    steps:",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          go-version: '1.27.4'",
		"      - uses: golangci/golangci-lint-action@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          version: v2.13.0",
		"      - uses: docker/setup-docker-action@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          version: v29.7.2",
	}
	pins := workflowToolPins(lines)
	if len(pins) != 2 {
		t.Fatalf("pins = %+v, want 2 (go and golangci-lint; the Docker action's version is not a lint pin)", pins)
	}
	errs := checkToolVersionPins("ci.yml", pins, "1.27.5", "2.14.0")
	if len(errs) != 2 {
		t.Fatalf("mismatches = %v, want both pins reported", errs)
	}
	if !strings.Contains(errs[0], "go-version") || !strings.Contains(errs[0], "1.27.4") {
		t.Errorf("go mismatch message = %q", errs[0])
	}
	if !strings.Contains(errs[1], "golangci-lint") || !strings.Contains(errs[1], "v2.13.0") {
		t.Errorf("golangci-lint mismatch message = %q", errs[1])
	}

	matching := []string{
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          go-version: '1.27.5'",
		"      - uses: golangci/golangci-lint-action@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          version: v2.14.0",
	}
	if errs := checkToolVersionPins("ci.yml", workflowToolPins(matching), "1.27.5", "2.14.0"); len(errs) != 0 {
		t.Errorf("matching pins reported %v", errs)
	}
}

// Floating toolchain values, matrix expressions, go-version-file, and
// comments are not pins and must not be compared with mise.toml.
func TestToolVersionPinsSkipFloatingAndFileReferences(t *testing.T) {
	lines := []string{
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          go-version: stable",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          go-version: ${{ matrix.go-version }}",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          go-version-file: go.mod",
		"      - uses: actions/setup-go@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          # go-version: '1.20.0'",
		"          go-version: '1.27.5'",
		"      - uses: golangci/golangci-lint-action@0123456789abcdef0123456789abcdef01234567",
		"        with:",
		"          version: latest",
	}
	pins := workflowToolPins(lines)
	if len(pins) != 1 || pins[0].tool != "go" || pins[0].value != "1.27.5" {
		t.Fatalf("pins = %+v, want only the literal go-version", pins)
	}
}

func workflowFiles(t *testing.T) []string {
	t.Helper()
	// Both extensions: GitHub accepts .yml and .yaml, and a workflow added
	// with the latter must not escape every rule below.
	seen := map[string]bool{}
	var out []string
	for _, ext := range []string{"*.yml", "*.yaml"} {
		matches, err := filepath.Glob(filepath.Join(workflowDir, ext))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range matches {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("no workflow files found under %s", workflowDir)
	}
	return out
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	return strings.Split(string(readFile(t, path)), "\n")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A Windows checkout has CRLF endings. These helpers compare whole lines
	// (`line == "jobs:"`) as well as anchoring patterns with $, so a trailing
	// CR would make them match nothing: every jobs()-based rule would pass
	// vacuously on the one platform some of them exist to guard.
	return []byte(strings.ReplaceAll(string(data), "\r\n", "\n"))
}

// crossPlatformRaceFilter returns the -run pattern and package arguments of
// the cross-platform job's race step.
func crossPlatformRaceFilter(t *testing.T) (string, []string) {
	t.Helper()
	lines := readLines(t, filepath.Join(workflowDir, "ci.yml"))
	body := jobBodyLines(lines, "cross-platform")
	if len(body) == 0 {
		t.Fatal("ci.yml: no cross-platform job")
	}
	for _, line := range body {
		m := runStepKey.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		cmd := strings.TrimSpace(m[2])
		if !strings.HasPrefix(cmd, "go test -race ") {
			continue
		}
		sub := raceRunStep.FindStringSubmatch(cmd)
		if sub == nil {
			t.Fatalf("ci.yml: cross-platform race step %q does not use go test -race -run '<pattern>' <packages>", cmd)
		}
		return sub[1], strings.Fields(sub[2])
	}
	t.Fatal("ci.yml: cross-platform job has no go test -race step")
	return "", nil
}

// racePackageDir maps a `go test` package argument to its directory relative
// to internal/workflowcheck.
func racePackageDir(pkg string) string {
	rel := strings.TrimPrefix(pkg, "./")
	if rel == "." {
		rel = ""
	}
	return filepath.Join("..", "..", rel)
}

// testFuncNames returns the top-level Test functions declared in source.
func testFuncNames(source []byte) []string {
	var names []string
	for _, m := range testFuncDecl.FindAllSubmatch(source, -1) {
		if name := string(m[1]); name != "TestMain" {
			names = append(names, name)
		}
	}
	return names
}

// buildExpr parses the file's //go:build expression, or returns nil when it
// has none.
func buildExpr(source []byte) constraint.Expr {
	for _, line := range strings.Split(string(source), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "//go:build ") {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			return nil
		}
		return expr
	}
	return nil
}

// implicitGOOS returns the GOOS encoded in a _GOOS_test.go filename, if any.
func implicitGOOS(path string) string {
	base := filepath.Base(path)
	for _, goos := range knownGOOS {
		if strings.HasSuffix(base, "_"+goos+"_test.go") {
			return goos
		}
	}
	return ""
}

// evalForGOOS evaluates a build constraint for one GOOS without the
// integration tag, which is how the cross-platform race step compiles tests.
// Unknown tags count as set so the GOOS dimension decides the result.
func evalForGOOS(expr constraint.Expr, goos string) bool {
	return expr.Eval(func(tag string) bool {
		if tag == "integration" {
			return false
		}
		if slices.Contains(knownGOOS, tag) {
			return tag == goos
		}
		if tag == "unix" {
			return goos != "windows" && goos != "plan9" && goos != "js" && goos != "wasip1"
		}
		return true
	})
}

// testFileInRaceJob reports whether path compiles on at least one of the two
// cross-platform race runners without the integration tag.
func testFileInRaceJob(path string, source []byte) bool {
	implicit := implicitGOOS(path)
	expr := buildExpr(source)
	for _, goos := range []string{"darwin", "windows"} {
		if implicit != "" && implicit != goos {
			continue
		}
		if expr == nil || evalForGOOS(expr, goos) {
			return true
		}
	}
	return false
}

// testFileOnlyGOOS returns the single GOOS a file compiles for, or "" when it
// is shared across platforms or built only with tags the race step does not
// pass.
func testFileOnlyGOOS(path string, source []byte) string {
	implicit := implicitGOOS(path)
	expr := buildExpr(source)
	only := ""
	for _, goos := range knownGOOS {
		if implicit != "" && implicit != goos {
			continue
		}
		if expr != nil && !evalForGOOS(expr, goos) {
			continue
		}
		if only != "" {
			return ""
		}
		only = goos
	}
	return only
}

func makefileVetIntegration(t *testing.T) string {
	t.Helper()
	path := filepath.Join(workflowDir, "..", "..", "Makefile")
	for _, line := range readLines(t, path) {
		if m := vetIntegrationVar.FindStringSubmatch(line); m != nil {
			return strings.TrimSpace(m[1])
		}
	}
	t.Fatalf("%s: no VET_INTEGRATION assignment found", path)
	return ""
}

// vetIntegrationTag returns the build tag the VET_INTEGRATION command passes.
func vetIntegrationTag(t *testing.T) string {
	t.Helper()
	fields := strings.Fields(makefileVetIntegration(t))
	for i, field := range fields {
		if field == "-tags" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	t.Fatalf("VET_INTEGRATION does not pass -tags: %q", strings.Join(fields, " "))
	return ""
}

// golangciBuildTags returns the entries under run.build-tags in .golangci.yml.
func golangciBuildTags(t *testing.T) []string {
	t.Helper()
	path := filepath.Join(workflowDir, "..", "..", ".golangci.yml")
	lines := readLines(t, path)
	for i, line := range lines {
		if !buildTagsKey.MatchString(line) {
			continue
		}
		keyIndent := leadingSpaces(line)
		var out []string
		for _, next := range lines[i+1:] {
			trim := strings.TrimSpace(next)
			if trim == "" {
				continue
			}
			if leadingSpaces(next) <= keyIndent || !strings.HasPrefix(trim, "- ") {
				break
			}
			out = append(out, strings.TrimSpace(strings.TrimPrefix(trim, "- ")))
		}
		return out
	}
	t.Fatalf("%s: no run.build-tags key found", path)
	return nil
}

// miseToolVersions returns the [tools] table from mise.toml.
func miseToolVersions(t *testing.T) map[string]string {
	t.Helper()
	path := filepath.Join("..", "..", "mise.toml")
	tools := make(map[string]string)
	inTools := false
	for _, line := range readLines(t, path) {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if strings.HasPrefix(trim, "[") {
			inTools = trim == "[tools]"
			continue
		}
		if !inTools {
			continue
		}
		key, value, ok := strings.Cut(trim, "=")
		if !ok {
			continue
		}
		tools[strings.TrimSpace(key)] = unquoteYAML(strings.TrimSpace(strings.SplitN(value, "#", 2)[0]))
	}
	if len(tools) == 0 {
		t.Fatalf("%s: no [tools] entries", path)
	}
	return tools
}

// withEntry is one key/value pair inside a step's with: mapping.
type withEntry struct {
	key   string
	value string
	line  int
}

// actionWithEntries returns the with: entries of every step whose uses:
// reference starts with action. Only the step's own mapping is read, so a
// version: given to a different action is not attributed to this one.
func actionWithEntries(lines []string, action string) []withEntry {
	var out []withEntry
	for i, line := range lines {
		m := usesLine.FindStringSubmatch(line)
		if m == nil || !strings.HasPrefix(m[1], action) {
			continue
		}
		keyIndent := stepKeyIndent(line)
		listIndent := leadingSpaces(line)
		inWith := false
		withIndent := -1
		for j := i + 1; j < len(lines); j++ {
			raw := lines[j]
			trim := strings.TrimSpace(raw)
			if trim == "" || strings.HasPrefix(trim, "#") {
				continue
			}
			indent := leadingSpaces(raw)
			if (trim == "-" || strings.HasPrefix(trim, "- ")) && indent <= listIndent {
				break
			}
			if indent < keyIndent {
				break
			}
			if !inWith {
				if indent == keyIndent && stepWithKey.MatchString(raw) {
					inWith = true
					withIndent = indent
				}
				continue
			}
			if indent <= withIndent {
				break
			}
			entry := strings.TrimSpace(strings.SplitN(trim, "#", 2)[0])
			key, value, ok := strings.Cut(entry, ":")
			if !ok {
				continue
			}
			out = append(out, withEntry{
				key:   strings.TrimSpace(key),
				value: unquoteYAML(strings.TrimSpace(value)),
				line:  j + 1,
			})
		}
	}
	return out
}

// isPinnedToolVersion reports whether v names an exact tool version. setup-go
// accepts floating aliases such as "stable" and "oldstable" and GitHub
// expressions such as matrix references; golangci-lint-action accepts
// "latest". None of those is a pin mise.toml should agree with.
func isPinnedToolVersion(v string) bool {
	if v == "" || strings.Contains(v, "${{") {
		return false
	}
	switch v {
	case "stable", "oldstable", "latest":
		return false
	}
	return true
}

// workflowToolPin is one literal toolchain version pinned in a workflow step.
type workflowToolPin struct {
	tool  string
	value string
	line  int
}

// workflowToolPins returns the literal go-version and golangci-lint version
// pins in a workflow. A step that uses go-version-file, a floating alias, or
// an expression has no pin to compare and is skipped.
func workflowToolPins(lines []string) []workflowToolPin {
	var pins []workflowToolPin
	for _, entry := range actionWithEntries(lines, "actions/setup-go@") {
		if entry.key != "go-version" || !isPinnedToolVersion(entry.value) {
			continue
		}
		pins = append(pins, workflowToolPin{tool: "go", value: entry.value, line: entry.line})
	}
	for _, entry := range actionWithEntries(lines, "golangci/golangci-lint-action@") {
		if entry.key != "version" || !isPinnedToolVersion(entry.value) {
			continue
		}
		pins = append(pins, workflowToolPin{tool: "golangci-lint", value: entry.value, line: entry.line})
	}
	return pins
}

// checkToolVersionPins compares workflow pins with the versions in mise.toml
// and returns a message for each mismatch.
func checkToolVersionPins(path string, pins []workflowToolPin, goVersion, lintVersion string) []string {
	var errs []string
	for _, pin := range pins {
		switch pin.tool {
		case "go":
			if pin.value != goVersion {
				errs = append(errs, fmt.Sprintf("%s:%d: go-version %q does not match mise.toml go = %q",
					path, pin.line, pin.value, goVersion))
			}
		case "golangci-lint":
			want := strings.TrimPrefix(lintVersion, "v")
			got := strings.TrimPrefix(pin.value, "v")
			if got != want {
				errs = append(errs, fmt.Sprintf("%s:%d: golangci-lint version %q does not match mise.toml golangci-lint = %q",
					path, pin.line, pin.value, lintVersion))
			}
		}
	}
	return errs
}

// unquoteYAML strips one pair of surrounding single or double quotes.
func unquoteYAML(s string) string {
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		return s[1 : len(s)-1]
	}
	return s
}

// jobs returns the job keys of a workflow. The top-level keys before the
// first job are on:, permissions:, concurrency:, and env.
func jobs(lines []string) []string {
	inJobs := false
	var out []string
	for _, line := range lines {
		if line == "jobs:" {
			inJobs = true
			continue
		}
		if !inJobs {
			continue
		}
		if m := jobLine.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func jobBodyLines(lines []string, job string) []string {
	var out []string
	inJob := false
	for _, line := range lines {
		if m := jobLine.FindStringSubmatch(line); m != nil {
			if inJob {
				break
			}
			inJob = m[1] == job
			continue
		}
		if inJob {
			out = append(out, line)
		}
	}
	return out
}

func jobHasTimeout(lines []string, job string) bool {
	for _, line := range jobBodyLines(lines, job) {
		if jobTimeoutKey.MatchString(line) {
			return true
		}
	}
	return false
}

// hasTrustedTrigger reports whether the job-level if: matches the trusted
// allowlist exactly (after collapsing whitespace). A same-repo substring
// alone is not enough: a negated pull_request test would still pass it.
func hasTrustedTrigger(body []string) bool {
	cond, ok := jobIfCondition(body)
	if !ok {
		return false
	}
	return normalizeExpr(cond) == normalizeExpr(trustedTriggerIf)
}

// jobIfCondition extracts the job-level if: value, including folded/block
// scalar continuations. Step-level if: keys are ignored (they sit under steps:).
func jobIfCondition(body []string) (string, bool) {
	inSteps := false
	for i, line := range body {
		trimmed := strings.TrimSpace(line)
		if trimmed == "steps:" {
			inSteps = true
			continue
		}
		if inSteps {
			continue
		}
		m := jobIfKey.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value := strings.TrimSpace(m[1])
		if blockScalar.MatchString(value) {
			var parts []string
			baseIndent := leadingSpaces(line)
			for _, cont := range body[i+1:] {
				if strings.TrimSpace(cont) == "" {
					continue
				}
				if leadingSpaces(cont) <= baseIndent {
					break
				}
				parts = append(parts, strings.TrimSpace(cont))
			}
			return strings.Join(parts, " "), true
		}
		return value, true
	}
	return "", false
}

func normalizeExpr(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// jobDrivesDocker reports whether any run: step in the job body invokes a
// container backend. Inline and block-scalar (multiline) run values are both
// inspected so `run: |` / `make integration` is not missed.
func jobDrivesDocker(body []string) bool {
	for i := 0; i < len(body); i++ {
		m := runStepKey.FindStringSubmatch(body[i])
		if m == nil {
			continue
		}
		indent, value := m[1], strings.TrimSpace(m[2])
		if blockScalar.MatchString(value) {
			baseIndent := len(indent)
			for j := i + 1; j < len(body); j++ {
				cont := body[j]
				if strings.TrimSpace(cont) == "" {
					continue
				}
				if leadingSpaces(cont) <= baseIndent {
					break
				}
				script := strings.TrimSpace(cont)
				if makeIntegration.MatchString(script) || dockerOrContainerCmd.MatchString(script) {
					return true
				}
			}
			continue
		}
		if makeIntegration.MatchString(value) || dockerOrContainerCmd.MatchString(value) {
			return true
		}
	}
	return false
}

func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r != ' ' {
			break
		}
		n++
	}
	return n
}

// stepKeyIndent returns the indentation of sibling keys under the step that
// owns usesIdx. For `- uses: ...` that is the column of `uses`; for a bare
// `uses:` line (when name: carried the dash) it is the line's own indent.
func stepKeyIndent(usesLine string) int {
	trimmed := strings.TrimSpace(usesLine)
	if !strings.HasPrefix(trimmed, "-") {
		return leadingSpaces(usesLine)
	}
	dash := strings.Index(usesLine, "-")
	rest := usesLine[dash+1:]
	return dash + 1 + leadingSpaces(rest)
}

// checkoutWithHas reports whether the checkout step at usesIdx sets
// persist-credentials: false inside its with: mapping. Later steps, comments,
// and run scripts are ignored.
func checkoutWithHas(lines []string, usesIdx int) bool {
	const want = "persist-credentials: false"
	keyIndent := stepKeyIndent(lines[usesIdx])
	listIndent := leadingSpaces(lines[usesIdx])
	inWith := false
	withIndent := -1
	for _, line := range lines[usesIdx+1:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := leadingSpaces(line)
		trim := strings.TrimSpace(line)

		// A new list item at the same (or outer) dash indent ends the step.
		if strings.HasPrefix(trim, "-") && indent <= listIndent {
			return false
		}
		if indent < keyIndent {
			return false
		}

		if !inWith {
			if indent == keyIndent && stepWithKey.MatchString(line) {
				inWith = true
				withIndent = indent
			}
			continue
		}

		if indent <= withIndent {
			return false
		}
		// Strip a trailing comment so only a real mapping entry counts.
		key := strings.TrimSpace(strings.SplitN(trim, "#", 2)[0])
		if key == want {
			return true
		}
	}
	return false
}

var (
	// toolVersionPin matches a `go run`-style pin to a released tool version.
	// Versions belong in tools/go.mod, where go.sum verifies the module tree;
	// a copy here or in a workflow is what the test below rejects.
	toolVersionPin = regexp.MustCompile(`(?:govulncheck|actionlint)@v\S+`)
	// integrationImageLine matches the exported image constants in
	// internal/integrationtest/images.go.
	integrationImageLine = regexp.MustCompile(`^\s*([A-Z][A-Za-z0-9]*Image)\s*=\s*"([^"]+)"`)
	// deadcodeAllowedLine matches one allowlist assignment in the Makefile.
	deadcodeAllowedLine = regexp.MustCompile(`^DEADCODE_ALLOWED(_BENCH)?\s*:=\s*(.+)$`)
)

func parseModRequires(t *testing.T, path string) map[string]string {
	t.Helper()
	lines := readLines(t, path)
	requires := make(map[string]string)
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "v") {
			requires[fields[0]] = fields[1]
		}
	}
	return requires
}

func makefileText(t *testing.T) string {
	t.Helper()
	return strings.Join(readLines(t, filepath.Join("..", "..", "Makefile")), "\n")
}

// Dependabot tracks developer tool dependencies declared in tools/go.mod.
// govulncheck and actionlint have to be built from that module: `go run
// pkg@version` runs outside the current module, so the downloaded tree is
// never checked against tools/go.sum and the version Dependabot bumps can
// differ from the one CI executes.
func TestToolsAreBuiltFromToolsModule(t *testing.T) {
	toolsModPath := filepath.Join("..", "..", "tools", "go.mod")
	requires := parseModRequires(t, toolsModPath)
	for _, module := range []string{"golang.org/x/vuln", "github.com/rhysd/actionlint"} {
		if requires[module] == "" {
			t.Errorf("%s: missing require for %s", toolsModPath, module)
		}
	}

	makefile := makefileText(t)
	for _, pin := range toolVersionPin.FindAllString(makefile, -1) {
		t.Errorf("Makefile pins %q; build the tool from tools/go.mod instead", pin)
	}
	for _, want := range []string{
		"GOVULNCHECK_TOOL := golang.org/x/vuln/cmd/govulncheck",
		"ACTIONLINT_TOOL := github.com/rhysd/actionlint/cmd/actionlint",
		"$(GOVULNCHECK_TOOL)",
		"$(ACTIONLINT_TOOL)",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile does not use the tools/go.mod tool build (%q)", want)
		}
	}

	for _, wf := range workflowFiles(t) {
		body := strings.Join(readLines(t, wf), "\n")
		for _, pin := range toolVersionPin.FindAllString(body, -1) {
			t.Errorf("%s pins %q; build the tool from tools/go.mod instead", wf, pin)
		}
	}
	ci := strings.Join(readLines(t, filepath.Join(workflowDir, "ci.yml")), "\n")
	for _, tool := range []string{
		"golang.org/x/vuln/cmd/govulncheck",
		"github.com/rhysd/actionlint/cmd/actionlint",
	} {
		if !strings.Contains(ci, tool) {
			t.Errorf("ci.yml no longer checks with %s", tool)
		}
	}
}

// actionlint's shellcheck integration is what checks the run: blocks as shell
// scripts. `-shellcheck=` turns it off, leaving only Actions-expression
// validation.
func TestActionlintDoesNotDisableShellcheck(t *testing.T) {
	paths := append(workflowFiles(t), filepath.Join("..", "..", "Makefile"))
	for _, path := range paths {
		if strings.Contains(strings.Join(readLines(t, path), "\n"), "-shellcheck=") {
			t.Errorf("%s disables actionlint's shellcheck integration", path)
		}
	}
}

// The integration suites import their image refs from
// internal/integrationtest/images.go, and ci.yml's Docker-image cache lists
// the same refs. Before this test the list existed three times with nothing
// checking the copies agreed, so a mirror or tag change could leave CI
// pre-pulling an image the tests no longer use.
func TestIntegrationDockerImageListIsSingleSource(t *testing.T) {
	images := integrationImageConstants(t)
	want := make([]string, 0, len(images))
	for _, ref := range images {
		if !strings.HasPrefix(ref, "public.ecr.aws/docker/library/") {
			t.Errorf("image %q is not a public ECR library mirror", ref)
		}
		want = append(want, ref)
	}
	slices.Sort(want)

	ci := strings.Join(readLines(t, filepath.Join(workflowDir, "ci.yml")), "\n")
	got := integrationWorkflowImages(t)
	if len(got) != len(want) {
		t.Fatalf("ci.yml target_images = %v, want %v", got, want)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("ci.yml target_images = %v, want %v from internal/integrationtest/images.go", got, want)
	}
	for _, ref := range want {
		if n := strings.Count(ci, ref); n != 1 {
			t.Errorf("ci.yml mentions %q %d times; the image list must be defined once", ref, n)
		}
	}

	// The Docker Hub fallback is the mirror path without its prefix, so the
	// two lists cannot drift.
	if !strings.Contains(ci, `dockerhub_prefix="public.ecr.aws/docker/library/"`) {
		t.Error("ci.yml does not define the Docker Hub mirror prefix")
	}
	if !strings.Contains(ci, "fallback_images+=(") {
		t.Error("ci.yml does not derive the fallback image list from target_images")
	}

	for _, rel := range []string{
		"integration_image_test.go",
		"integration_image_ext_test.go",
		filepath.Join("examples", "integration_image_test.go"),
	} {
		body := strings.Join(readLines(t, filepath.Join("..", "..", rel)), "\n")
		for _, ref := range want {
			if strings.Contains(body, ref) {
				t.Errorf("%s restates %q; alias internal/integrationtest instead", rel, ref)
			}
		}
		for _, name := range []string{"RedisImage", "NginxImage", "AlpineImage"} {
			if !strings.Contains(body, "integrationtest."+name) {
				t.Errorf("%s does not alias integrationtest.%s", rel, name)
			}
		}
	}

	// The cache key must follow the image list, or a ref change reuses the
	// previous tarball.
	if !strings.Contains(ci, "hashFiles('internal/integrationtest/images.go')") {
		t.Error("ci.yml cache key does not hash internal/integrationtest/images.go")
	}
}

// -run IntegrationDocker never selects examples' TestExample* tests, so
// make integration-docker must run ./examples explicitly and require each
// example to PASS under REQUIRE_BACKEND. Otherwise Docker CI can go green
// without ever exercising the documented usage paths.
func TestIntegrationDockerMakefileRunsExamples(t *testing.T) {
	makefile := makefileText(t)
	for _, want := range []string{
		`go test -tags integration -count=1 -timeout 20m -v -run '^TestExample' ./examples`,
		"TestExampleRedis",
		"TestExampleNginx",
		"TestExampleClientAndReuse",
		"TestExampleCopyWithFiles",
	} {
		if !strings.Contains(makefile, want) {
			t.Errorf("Makefile integration-docker is missing %q", want)
		}
	}
	// The examples PASS gate must be REQUIRE_BACKEND-gated the same way the
	// TestIntegrationDocker gate is, or a daemon outage skips every example
	// and the required job still exits 0.
	if !strings.Contains(makefile, `[ "$$REQUIRE_BACKEND" = 1 ] && ! grep -qE "^--- PASS:[[:space:]]+$${name}`) {
		t.Error("Makefile integration-docker does not require each TestExample to PASS under REQUIRE_BACKEND")
	}
}

// actions/cache skips its post-job upload only on an exact key hit. A
// restore-keys partial hit restores an older tarball, and unless the script
// rewrites it after pulling what was missing, the job uploads the stale set
// under the new key and the cache never catches up.
func TestIntegrationDockerCacheRebuildsOnPartialHit(t *testing.T) {
	lines := readLines(t, filepath.Join(workflowDir, "ci.yml"))
	body := strings.Join(jobBodyLines(lines, "integration-docker"), "\n")
	for _, want := range []string{
		"id: cache-images",
		"CACHE_EXACT_HIT: ${{ steps.cache-images.outputs.cache-hit }}",
		`if [ "$CACHE_EXACT_HIT" != "true" ] || [ "$loaded" -ne 1 ]; then`,
		`docker save -o /tmp/docker-images.tar "${target_images[@]}"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("integration-docker job is missing %q", want)
		}
	}
	if strings.Contains(body, "if [ ! -f /tmp/docker-images.tar ]; then") {
		t.Error("integration-docker job only saves when the tarball is missing; a partial hit keeps the stale file")
	}
	// Primary and fallback pulls both need retries against a throttled
	// registry.
	for _, want := range []string{
		`pull_with_retry "$target"`,
		`pull_with_retry "$fallback"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("integration-docker job does not retry %s", want)
		}
	}
}

// The release gate runs `make release-check`, so its pull_request filter has
// to list every input that can flip a gate result. A missing entry means a PR
// touching that input runs no release check at all.
func TestReleaseCheckPathsCoverGateInputs(t *testing.T) {
	paths := releaseCheckPaths(t)
	for _, want := range []string{
		"CHANGELOG.md",
		"README.md",
		"README.ja.md",
		"SECURITY.md",
		"docs/**",
		"testdata/**",
		"internal/**/testdata/**",
		"go.mod",
		"go.sum",
		"bench/go.mod",
		"bench/go.sum",
		"**/*.go",
		"bench/**",
		"tools/**",
		"mise.toml",
		"Makefile",
		".golangci.yml",
		".github/workflows/**",
		".github/dependabot.yml",
		"internal/releasecheck/**",
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("release-check.yml pull_request.paths is missing %q", want)
		}
	}
}

// DEADCODE_ALLOWED documents functions that only an external caller can
// reach. An entry for a deleted function hides nothing, and an entry for a
// function in-repo tests reach would mask a regression. bench/ is a separate
// module, so its exported result-schema API needs its own checked list and the
// target has to run deadcode inside that module.
func TestDeadcodeAllowlistIsAnchoredAndCoversBench(t *testing.T) {
	makefile := makefileText(t)
	allowed := deadcodeAllowlist(t, makefile, "DEADCODE_ALLOWED")
	benchAllowed := deadcodeAllowlist(t, makefile, "DEADCODE_ALLOWED_BENCH")
	if len(allowed) == 0 || len(benchAllowed) == 0 {
		t.Fatalf("DEADCODE_ALLOWED = %v, DEADCODE_ALLOWED_BENCH = %v; both must be non-empty", allowed, benchAllowed)
	}

	for _, stale := range []string{"DiagnosticSecrets", "SecretValues"} {
		if slices.Contains(allowed, stale) {
			t.Errorf("DEADCODE_ALLOWED still names %q, which no longer exists", stale)
		}
	}
	// Unit tests reach these, so deadcode reports them as reachable; listing
	// them would suppress a future regression instead of documenting API.
	for _, reachable := range []string{"WithClientDockerConfig", "WithClientPlatform"} {
		if slices.Contains(allowed, reachable) {
			t.Errorf("DEADCODE_ALLOWED names %q, which in-repo code reaches", reachable)
		}
	}

	for _, name := range allowed {
		if !declaredFunction(t, filepath.Join("..", ".."), name) {
			t.Errorf("DEADCODE_ALLOWED names %q, which is not declared", name)
		}
	}
	for _, name := range benchAllowed {
		if !declaredFunction(t, filepath.Join("..", "..", "bench"), name) {
			t.Errorf("DEADCODE_ALLOWED_BENCH names %q, which is not declared in bench/", name)
		}
	}

	// The report is reduced to its symbol and compared as a whole token; a
	// substring match would let a longer name hide behind an allowed prefix.
	if !strings.Contains(makefile, "grep -Evx") {
		t.Error("deadcode target does not match allowlisted symbols as whole tokens")
	}
	if !strings.Contains(makefile, `(cd bench && "$$tmp/deadcode" -test -tags integration ./...`) {
		t.Error("deadcode target does not run the bench module")
	}
}

// integrationImageConstants returns name to ref for the exported constants in
// internal/integrationtest/images.go.
func integrationImageConstants(t *testing.T) map[string]string {
	t.Helper()
	lines := readLines(t, filepath.Join("..", "..", "internal", "integrationtest", "images.go"))
	out := make(map[string]string)
	for _, line := range lines {
		if m := integrationImageLine.FindStringSubmatch(line); m != nil {
			out[m[1]] = m[2]
		}
	}
	if len(out) == 0 {
		t.Fatal("internal/integrationtest/images.go declares no image constants")
	}
	return out
}

// integrationWorkflowImages returns the refs in ci.yml's target_images array.
func integrationWorkflowImages(t *testing.T) []string {
	t.Helper()
	lines := readLines(t, filepath.Join(workflowDir, "ci.yml"))
	start := -1
	for i, line := range lines {
		if strings.Contains(line, "target_images=(") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("ci.yml: no target_images array")
	}
	var out []string
	for _, line := range lines[start+1:] {
		trim := strings.TrimSpace(line)
		if trim == ")" {
			return out
		}
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		out = append(out, strings.Trim(trim, `"'`))
	}
	t.Fatal("ci.yml: unterminated target_images array")
	return nil
}

// releaseCheckPaths returns the pull_request.paths entries of release-check.yml.
func releaseCheckPaths(t *testing.T) []string {
	t.Helper()
	lines := readLines(t, filepath.Join(workflowDir, "release-check.yml"))
	inPullRequest := false
	for i, line := range lines {
		if strings.TrimSuffix(line, " ") == "  pull_request:" {
			inPullRequest = true
			continue
		}
		if !inPullRequest || strings.TrimSpace(line) != "paths:" {
			continue
		}
		keyIndent := leadingSpaces(line)
		var out []string
		for _, next := range lines[i+1:] {
			trim := strings.TrimSpace(next)
			if trim == "" || strings.HasPrefix(trim, "#") {
				continue
			}
			if leadingSpaces(next) <= keyIndent || !strings.HasPrefix(trim, "- ") {
				break
			}
			out = append(out, strings.Trim(strings.TrimPrefix(trim, "- "), `"'`))
		}
		return out
	}
	t.Fatal("release-check.yml: no pull_request.paths list")
	return nil
}

// deadcodeAllowlist splits one Makefile allowlist assignment into its names.
func deadcodeAllowlist(t *testing.T, makefile, name string) []string {
	t.Helper()
	for _, line := range strings.Split(makefile, "\n") {
		m := deadcodeAllowedLine.FindStringSubmatch(line)
		if m == nil || "DEADCODE_ALLOWED"+m[1] != name {
			continue
		}
		var out []string
		for _, entry := range strings.Split(m[2], "|") {
			if entry = strings.TrimSpace(entry); entry != "" {
				out = append(out, entry)
			}
		}
		return out
	}
	t.Fatalf("Makefile: no %s assignment", name)
	return nil
}

// declaredFunction reports whether dir declares a top-level func with name.
func declaredFunction(t *testing.T, dir, name string) bool {
	t.Helper()
	pattern := regexp.MustCompile(`(?m)^func ` + regexp.QuoteMeta(name) + `\(`)
	found := false
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "testdata", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if pattern.Match(data) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan %s for func %s: %v", dir, name, err)
	}
	return found
}

// Dependabot configuration must track the /tools directory.
func TestDependabotTracksToolsModule(t *testing.T) {
	dependabotPath := filepath.Join("..", "..", ".github", "dependabot.yml")
	content, err := os.ReadFile(dependabotPath)
	if err != nil {
		t.Fatalf("read dependabot.yml: %v", err)
	}
	if !strings.Contains(string(content), `directory: "/tools"`) {
		t.Fatalf("%s must track directory: \"/tools\"", dependabotPath)
	}
}

// setupGoStep is the cache-relevant configuration of one actions/setup-go
// step: whether caching is enabled, which dependency files build its cache
// key, and which Go versions and runner OSes it can run with.
type setupGoStep struct {
	workflow    string
	job         string
	line        int
	cache       bool
	explicitDep bool
	depPatterns []string
	goVersions  []string
	runnerOS    []string
}

// setup-go derives its cache key from the runner OS/architecture, the resolved
// Go version, and the contents of cache-dependency-path. Two jobs on the same
// runner and toolchain with the same dependency files therefore share one key:
// the first to finish saves it and the other's build cache is never stored.
// Each caching job must select dependency files that no other caching job on
// the same runner uses, except release-check.yml verify, which deliberately
// shares ci.yml lint's key so it restores from main.
func TestSetupGoCacheKeysAreIsolated(t *testing.T) {
	seen := map[string][]setupGoStep{}
	for _, step := range allSetupGoSteps(t) {
		if !step.cache {
			continue
		}
		if !step.explicitDep {
			t.Errorf("%s:%d: job %q caches setup-go without cache-dependency-path; its key would be the implicit root go.mod default",
				step.workflow, step.line, step.job)
			continue
		}
		hash := setupGoDependencyHash(t, step.depPatterns)
		for _, osName := range step.runnerOS {
			key := osName + "\x00" + hash
			for _, prev := range seen[key] {
				if prev.workflow == step.workflow && prev.job == step.job {
					continue
				}
				if setupGoSharesCacheKey(prev, step) {
					continue
				}
				if !goVersionsOverlap(prev.goVersions, step.goVersions) {
					continue
				}
				t.Errorf("%s:%d: job %q and %s:%d: job %q share a setup-go cache key on %s: dependency selection %v with overlapping Go versions %v / %v",
					step.workflow, step.line, step.job, prev.workflow, prev.line, prev.job, osName,
					step.depPatterns, prev.goVersions, step.goVersions)
			}
			seen[key] = append(seen[key], step)
		}
	}
}

// setupGoSharesCacheKey reports whether two jobs deliberately share one
// setup-go cache key. release-check's verify job never runs on pushes to main,
// so a key of its own could never be primed there; it reuses ci.yml lint's key
// (same runner, pinned 1.27.5 toolchain, and dependency selection), which lint
// populates on main.
func setupGoSharesCacheKey(a, b setupGoStep) bool {
	aID := filepath.Base(a.workflow) + "/" + a.job
	bID := filepath.Base(b.workflow) + "/" + b.job
	shared := [][2]string{
		{"ci.yml/lint", "release-check.yml/verify"},
	}
	for _, pair := range shared {
		if (pair[0] == aID && pair[1] == bID) || (pair[0] == bID && pair[1] == aID) {
			return true
		}
	}
	return false
}

// Tool-only jobs must not claim a module cache key, the lint-cross matrix must
// keep caching disabled because its legs share one key and lint owns the key
// release-check restores, the bench test job keys on the bench module's go.sum,
// and the heavy build/test jobs must keep caching so their caches can actually
// be saved under the isolated keys above.
func TestSetupGoCachesAreScopedByJob(t *testing.T) {
	byWorkflow := map[string]map[string]setupGoStep{}
	for _, step := range allSetupGoSteps(t) {
		name := filepath.Base(step.workflow)
		if byWorkflow[name] == nil {
			byWorkflow[name] = map[string]setupGoStep{}
		}
		if _, dup := byWorkflow[name][step.job]; dup {
			t.Errorf("%s: job %q has more than one setup-go step; this check expects one", name, step.job)
			continue
		}
		byWorkflow[name][step.job] = step
	}

	for _, job := range []string{"govulncheck", "bench-govulncheck", "workflow-lint", "bench-lint"} {
		step, ok := byWorkflow["ci.yml"][job]
		if !ok {
			t.Errorf("ci.yml: no setup-go step for tool-only job %q", job)
			continue
		}
		if !step.cache {
			continue
		}
		if !slices.Equal(step.depPatterns, []string{"tools/go.sum"}) {
			t.Errorf("ci.yml: tool-only job %q caches setup-go with %v; set cache: false or cache-dependency-path: tools/go.sum",
				job, step.depPatterns)
		}
	}

	crossBuild, ok := byWorkflow["ci.yml"]["cross-build"]
	if !ok {
		t.Fatal("ci.yml: no setup-go step for cross-build")
	}
	if crossBuild.cache {
		t.Error("ci.yml: cross-build must keep setup-go caching disabled; its matrix legs share one cache key")
	}

	lintCross, ok := byWorkflow["ci.yml"]["lint-cross"]
	if !ok {
		t.Fatal("ci.yml: no setup-go step for lint-cross")
	}
	if lintCross.cache {
		t.Error("ci.yml: lint-cross must keep setup-go caching disabled; its matrix legs share one cache key and lint owns the key release-check restores")
	}

	benchTest, ok := byWorkflow["ci.yml"]["bench-test"]
	if !ok {
		t.Fatal("ci.yml: no setup-go step for bench-test")
	}
	if !benchTest.cache {
		t.Error("ci.yml: bench-test must keep its build cache enabled")
	}
	if !slices.Equal(benchTest.depPatterns, []string{"bench/go.sum"}) {
		t.Errorf("ci.yml: bench-test cache-dependency-path = %v, want [bench/go.sum]", benchTest.depPatterns)
	}

	for _, want := range []struct {
		workflow string
		job      string
	}{
		{"ci.yml", "cross-platform"},
		{"ci.yml", "test"},
		{"ci.yml", "race"},
		{"ci.yml", "lint"},
		{"ci.yml", "vet-integration"},
		{"ci.yml", "integration-docker"},
		{"release-check.yml", "verify"},
	} {
		step, ok := byWorkflow[want.workflow][want.job]
		if !ok {
			t.Errorf("%s: no setup-go step for job %q", want.workflow, want.job)
			continue
		}
		if !step.cache {
			t.Errorf("%s: job %q must keep its build cache enabled so its isolated key can be saved",
				want.workflow, want.job)
		}
	}

	lint, lintOK := byWorkflow["ci.yml"]["lint"]
	verify, verifyOK := byWorkflow["release-check.yml"]["verify"]
	if lintOK && verifyOK {
		if !slices.Equal(lint.depPatterns, verify.depPatterns) ||
			!slices.Equal(lint.goVersions, verify.goVersions) ||
			!slices.Equal(lint.runnerOS, verify.runnerOS) {
			t.Errorf("release-check.yml: verify must reuse ci.yml lint's setup-go cache key; lint = (%v, %v, %v), verify = (%v, %v, %v)",
				lint.depPatterns, lint.goVersions, lint.runnerOS,
				verify.depPatterns, verify.goVersions, verify.runnerOS)
		}
	}
}

// allSetupGoSteps parses every setup-go step in every workflow file.
func allSetupGoSteps(t *testing.T) []setupGoStep {
	t.Helper()
	var out []setupGoStep
	for _, path := range workflowFiles(t) {
		out = append(out, setupGoSteps(t, path)...)
	}
	return out
}

func setupGoSteps(t *testing.T, path string) []setupGoStep {
	t.Helper()
	lines := readLines(t, path)
	var out []setupGoStep
	for i, line := range lines {
		if !strings.Contains(line, "actions/setup-go@") {
			continue
		}
		job := jobAtLine(lines, i)
		if job == "" {
			t.Errorf("%s:%d: setup-go step outside a job", path, i+1)
			continue
		}
		with := stepWithValues(lines, i)
		step := setupGoStep{
			workflow: path,
			job:      job,
			line:     i + 1,
			cache:    true,
		}
		if v, ok := with["cache"]; ok {
			if len(v) != 1 || (v[0] != "true" && v[0] != "false") {
				t.Errorf("%s:%d: job %q cache = %v, want true or false", path, i+1, job, v)
				continue
			}
			step.cache = v[0] == "true"
		}
		if v, ok := with["cache-dependency-path"]; ok {
			step.depPatterns = v
			step.explicitDep = true
		} else {
			// setup-go defaults to the root go.mod.
			step.depPatterns = []string{"go.mod"}
		}
		switch {
		case len(with["go-version"]) > 0:
			step.goVersions = expandSetupGoMatrix(t, path, lines, job, with["go-version"])
		case len(with["go-version-file"]) > 0:
			if len(with["go-version-file"]) != 1 {
				t.Errorf("%s:%d: job %q go-version-file = %v, want one path", path, i+1, job, with["go-version-file"])
				continue
			}
			step.goVersions = []string{moduleGoVersion(t, filepath.Join("..", "..", with["go-version-file"][0]))}
		default:
			t.Errorf("%s:%d: job %q setup-go has neither go-version nor go-version-file", path, i+1, job)
			continue
		}
		step.runnerOS = setupGoRunnerOS(t, path, lines, job)
		out = append(out, step)
	}
	return out
}

// expandSetupGoMatrix resolves a single value that may be a ${{ matrix.* }}
// lookup into the inline matrix list it refers to.
func expandSetupGoMatrix(t *testing.T, path string, lines []string, job string, values []string) []string {
	t.Helper()
	if len(values) != 1 {
		t.Errorf("%s: job %q setup-go value = %v, want one value", path, job, values)
		return nil
	}
	m := setupGoMatrixRef.FindStringSubmatch(values[0])
	if m == nil {
		return []string{values[0]}
	}
	out, ok := matrixValues(lines, job, m[1])
	if !ok {
		t.Errorf("%s: job %q references matrix.%s but no inline matrix list declares it", path, job, m[1])
		return nil
	}
	return out
}

// matrixValues returns the entries of an inline matrix list (`key: [a, b]`) in
// the job's body.
func matrixValues(lines []string, job, key string) ([]string, bool) {
	pattern := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `:\s*\[(.*)\]\s*(?:#.*)?$`)
	for _, line := range jobBodyLines(lines, job) {
		m := pattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		var out []string
		for _, entry := range strings.Split(m[1], ",") {
			entry = strings.Trim(strings.TrimSpace(entry), `"'`)
			if entry != "" {
				out = append(out, entry)
			}
		}
		return out, true
	}
	return nil, false
}

// setupGoRunnerOS maps the job's runs-on labels to setup-go's RUNNER_OS key
// component.
func setupGoRunnerOS(t *testing.T, path string, lines []string, job string) []string {
	t.Helper()
	raw := ""
	for _, line := range jobBodyLines(lines, job) {
		if m := jobRunsOnKey.FindStringSubmatch(line); m != nil {
			raw = strings.TrimSpace(strings.SplitN(m[1], "#", 2)[0])
			break
		}
	}
	if raw == "" {
		t.Errorf("%s: job %q has no runs-on", path, job)
		return nil
	}
	var out []string
	for _, label := range expandSetupGoMatrix(t, path, lines, job, []string{raw}) {
		label = strings.Trim(label, `"'`)
		var osName string
		switch {
		case strings.HasPrefix(label, "ubuntu-"):
			osName = "Linux"
		case strings.HasPrefix(label, "windows-"):
			osName = "Windows"
		case strings.HasPrefix(label, "macos-"):
			osName = "macOS"
		default:
			t.Errorf("%s: job %q runs-on %q has no known RUNNER_OS mapping", path, job, label)
			continue
		}
		if !slices.Contains(out, osName) {
			out = append(out, osName)
		}
	}
	return out
}

// jobAtLine returns the job key that owns the line at idx.
func jobAtLine(lines []string, idx int) string {
	job := ""
	for _, line := range lines[:idx] {
		if m := jobLine.FindStringSubmatch(line); m != nil {
			job = m[1]
		}
	}
	return job
}

// stepWithValues returns the entries of the with: mapping of the step whose
// uses: line is at usesIdx. Block-scalar values are split into their items.
func stepWithValues(lines []string, usesIdx int) map[string][]string {
	keyIndent := stepKeyIndent(lines[usesIdx])
	listIndent := leadingSpaces(lines[usesIdx])
	values := map[string][]string{}
	inWith := false
	for i := usesIdx + 1; i < len(lines); {
		line := lines[i]
		trim := strings.TrimSpace(line)
		if trim == "" {
			i++
			continue
		}
		indent := leadingSpaces(line)
		if strings.HasPrefix(trim, "-") && indent <= listIndent {
			break
		}
		if indent < keyIndent {
			break
		}
		if !inWith {
			if indent == keyIndent && stepWithKey.MatchString(line) {
				inWith = true
			}
			i++
			continue
		}
		if indent <= keyIndent {
			break
		}
		if strings.HasPrefix(trim, "#") {
			i++
			continue
		}
		key, raw, ok := strings.Cut(trim, ":")
		if !ok {
			i++
			continue
		}
		key = strings.TrimSpace(key)
		value := strings.TrimSpace(raw)
		if blockScalar.MatchString(value) {
			var items []string
			j := i + 1
			for ; j < len(lines); j++ {
				cont := lines[j]
				if strings.TrimSpace(cont) == "" {
					continue
				}
				if leadingSpaces(cont) <= indent {
					break
				}
				items = append(items, strings.Trim(strings.TrimSpace(cont), `"'`))
			}
			values[key] = items
			i = j
			continue
		}
		value = strings.TrimSpace(strings.SplitN(value, "#", 2)[0])
		values[key] = []string{strings.Trim(value, `"'`)}
		i++
	}
	return values
}

// setupGoDependencyHash reproduces setup-go's dependency-path digest: the
// concatenated SHA-256 of each matched file's contents. Paths are not part of
// the digest, so two jobs keyed on different files with the same contents
// would still collide.
func setupGoDependencyHash(t *testing.T, patterns []string) string {
	t.Helper()
	if len(patterns) == 0 {
		t.Fatal("cache-dependency-path resolved to no files")
	}
	files := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if strings.Contains(pattern, "${{") || strings.ContainsAny(pattern, "*?[") {
			t.Fatalf("cache-dependency-path %q uses glob or expression syntax this check does not model; extend the check before adding it", pattern)
		}
		path := filepath.Join("..", "..", pattern)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("cache-dependency-path %q: %v", pattern, err)
		}
		files = append(files, path)
	}
	slices.Sort(files)
	hash := sha256.New()
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		digest := sha256.Sum256(data)
		if _, err := hash.Write(digest[:]); err != nil {
			t.Fatalf("hash %s: %v", path, err)
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// goVersionsOverlap reports whether two setup-go steps can resolve to the same
// Go release. `stable` is treated as overlapping every pinned version: it
// floats, so a pinned job and a stable job can land on the same release.
func goVersionsOverlap(a, b []string) bool {
	if slices.Contains(a, "stable") || slices.Contains(b, "stable") {
		return true
	}
	for _, version := range a {
		if slices.Contains(b, version) {
			return true
		}
	}
	return false
}

// moduleGoVersion returns the go directive of a go.mod file.
func moduleGoVersion(t *testing.T, path string) string {
	t.Helper()
	for _, line := range readLines(t, path) {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "go" {
			return fields[1]
		}
	}
	t.Fatalf("%s: no go directive", path)
	return ""
}

// An integration-tagged test is excluded from the default untagged suite, so
// its name is the only thing that selects it in the backend CI jobs. A name
// that does not start with TestIntegration or TestExample (or Example) runs
// in neither: `make integration-docker` selects IntegrationDocker, and the
// examples job selects TestExample, while a backend-free test hidden behind
// the tag is simply skipped. Backend-free tests belong in an untagged file.
func TestIntegrationTaggedTestsAreNamedForTheIntegrationJobs(t *testing.T) {
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == root {
				return nil
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, name := range integrationTaggedTestViolations(string(data)) {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			t.Errorf("%s: integration-tagged test %s must be named TestIntegration... or TestExample...; move backend-free tests to an untagged file", rel, name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository for integration-tagged tests: %v", err)
	}
}

func TestIntegrationTaggedTestNameRule(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   []string
	}{
		{
			name:   "untagged test",
			source: "package p\n\nfunc TestDockerVolumeInspect(t *testing.T) {}\n",
		},
		{
			name:   "tagged misnamed test",
			source: "//go:build integration\n\npackage p\n\nfunc TestDockerVolumeInspect(t *testing.T) {}\n",
			want:   []string{"TestDockerVolumeInspect"},
		},
		{
			name:   "integration build expression",
			source: "//go:build integration && !windows\n\npackage p\n\nfunc TestDockerVolumeInspect(t *testing.T) {}\n",
			want:   []string{"TestDockerVolumeInspect"},
		},
		{
			name:   "other build tag",
			source: "//go:build linux\n\npackage p\n\nfunc TestDockerVolumeInspect(t *testing.T) {}\n",
		},
		{
			name: "accepted integration names",
			source: "//go:build integration\n\npackage p\n\nfunc TestMain(m *testing.M) {}\n" +
				"func TestIntegrationDockerLifecycle(t *testing.T) {}\n" +
				"func TestExampleRedis(t *testing.T) {}\n" +
				"func ExampleClient() {}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := integrationTaggedTestViolations(tc.source)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("violations = %v, want %v", got, tc.want)
			}
		})
	}
}

// integrationTaggedTestViolations returns the test and example function names
// in source that an integration-only job would not select.
func integrationTaggedTestViolations(source string) []string {
	if !integrationTaggedSource(source) {
		return nil
	}
	var violations []string
	for _, match := range integrationTaggedTestFunc.FindAllStringSubmatch(source, -1) {
		name := match[1]
		if name == "TestMain" ||
			strings.HasPrefix(name, "TestIntegration") ||
			strings.HasPrefix(name, "TestExample") ||
			strings.HasPrefix(name, "Example") {
			continue
		}
		violations = append(violations, name)
	}
	return violations
}

// integrationTaggedSource reports whether the //go:build line names the
// integration tag, without matching a tag that merely contains the word.
func integrationTaggedSource(source string) bool {
	for _, line := range strings.Split(source, "\n") {
		if strings.HasPrefix(line, "package ") {
			return false
		}
		expr, ok := strings.CutPrefix(line, "//go:build ")
		if !ok {
			continue
		}
		fields := strings.FieldsFunc(expr, func(r rune) bool {
			return r == ' ' || r == '\t' || r == '&' || r == '|' || r == '(' || r == ')' || r == '!'
		})
		if slices.Contains(fields, "integration") {
			return true
		}
	}
	return false
}
