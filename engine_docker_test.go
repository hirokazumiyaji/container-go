package container

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func dockerTestConfig(t *testing.T, opts ...Option) *config {
	t.Helper()
	cfg := newConfig()
	cfg.eng = dockerEngine{}
	cfg.name = "myctr"
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			t.Fatal(err)
		}
	}
	cfg.runner = &dockerRunner{fakeRunner: newTestRunner()}
	return cfg
}

func TestDockerRunArgsAutoPublishExposedPorts(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	cfg := dockerTestConfig(t, WithExposedPorts("6379/tcp", "8080"))

	args := dockerEngine{}.runArgs(cfg, "redis:7-alpine", "")
	joined := strings.Join(args, " ")
	if args[0] != "run" || !slices.Contains(args, "--detach") {
		t.Errorf("args = %v", args)
	}
	// Exposed ports are published to random loopback host ports.
	if !strings.Contains(joined, "--publish 127.0.0.1::6379/tcp") {
		t.Errorf("missing auto-publish for 6379: %s", joined)
	}
	if !strings.Contains(joined, "--publish 127.0.0.1::8080/tcp") {
		t.Errorf("missing auto-publish for 8080: %s", joined)
	}
	if args[len(args)-1] != "redis:7-alpine" {
		t.Errorf("image not last: %v", args)
	}
}

func TestDockerRunArgsSkipAutoPublishForExplicitlyPublished(t *testing.T) {
	t.Parallel()
	cfg := dockerTestConfig(t,
		WithExposedPorts("6379/tcp"),
		WithPublishedPort("127.0.0.1:16379:6379"))

	joined := strings.Join(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), " ")
	if !strings.Contains(joined, "--publish 127.0.0.1:16379:6379") {
		t.Errorf("explicit publish missing: %s", joined)
	}
	if strings.Contains(joined, "--publish 127.0.0.1::6379/tcp") {
		t.Errorf("auto-publish must not duplicate explicit publish: %s", joined)
	}
}

func TestDockerRunArgsOmittedHostIPKeepsAllInterfaceBinding(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	cfg := dockerTestConfig(t,
		WithExposedPorts("6379/tcp"),
		WithPublishedPort("16379:6379"))

	args := dockerEngine{}.runArgs(cfg, "redis:7-alpine", "")
	got := argvValues(args, "--publish")
	want := []string{"16379:6379"}
	if !slices.Equal(got, want) {
		t.Errorf("publish args = %v, want %v: an omitted host-ip must reach Docker unchanged so the daemon binds all interfaces (args=%v)",
			got, want, args)
	}
}

func TestDockerRemoteLoopbackPublishReturnsValidationError(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://remote.example:2375")
	cfg := dockerTestConfig(t, WithPublishedPort("127.0.0.1:18080:80"))

	check := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("remote loopback publish was accepted")
		}
		var validationErr *ValidationError
		if !errors.As(err, &validationErr) {
			t.Fatalf("error = %T %v, want *ValidationError", err, err)
		}
		if !errors.Is(err, ErrInvalidOption) {
			t.Fatalf("error = %v, want ErrInvalidOption", err)
		}
		if validationErr.Option != "WithPublishedPort" {
			t.Errorf("validation option = %q, want WithPublishedPort", validationErr.Option)
		}
	}

	check((dockerEngine{}).checkConfig(context.Background(), cfg))

	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPublishedPort("127.0.0.1:18080:80"),
		withRunner(f), withEngine(dockerEngine{}))
	check(err)
	if len(f.calls) != 0 {
		t.Fatalf("backend was called before remote-publish validation: %v", f.calls)
	}
}

func TestDockerRejectsOneCharacterVolumeNameBeforeBackend(t *testing.T) {
	mount := Mount{Type: MountVolume, Source: "x", Target: "/data"}
	cfg := dockerTestConfig(t, WithMounts(mount))

	check := func(err error) {
		t.Helper()
		if err == nil {
			t.Fatal("one-character Docker volume name was accepted")
		}
		var validationErr *ValidationError
		if !errors.As(err, &validationErr) {
			t.Fatalf("error = %T %v, want *ValidationError", err, err)
		}
		if !errors.Is(err, ErrInvalidOption) {
			t.Fatalf("error = %v, want ErrInvalidOption", err)
		}
		if validationErr.Option != "WithMounts" || validationErr.Field != "mount" {
			t.Errorf("validation option/field = %q/%q, want WithMounts/mount", validationErr.Option, validationErr.Field)
		}
	}

	check((dockerEngine{}).checkConfig(context.Background(), cfg))

	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithMounts(mount), withRunner(f), withEngine(dockerEngine{}))
	check(err)
	if len(f.calls) != 0 {
		t.Fatalf("backend was called before Docker volume validation: %v", f.calls)
	}

	// The common grammar remains permissive enough for Apple Container,
	// which accepts one-character volume names.
	if err := (appleEngine{}).checkConfig(context.Background(), cfg); err != nil {
		t.Fatalf("Apple backend rejected one-character volume name: %v", err)
	}
}

func TestDockerRunArgsCarryCommonFlags(t *testing.T) {
	t.Parallel()
	cfg := dockerTestConfig(t,
		WithCPUs(2), WithMemory("512M"), WithUser("nobody"),
		WithWorkDir("/work"), WithEntrypoint("/entry.sh"),
		WithLabels(map[string]string{"team": "core"}))

	joined := strings.Join(dockerEngine{}.runArgs(cfg, "redis:7-alpine", "/tmp/envfile"), " ")
	for _, want := range []string{
		"--name myctr", "--cpus 2", "--memory 512M", "--user nobody",
		"--workdir /work", "--entrypoint /entry.sh", "--env-file /tmp/envfile",
		"--label team=core", "--label " + managedLabel + "=true",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q: %s", want, joined)
		}
	}
}

func TestDockerParseInspect(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}

	info, err := dockerEngine{}.parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.state != StateRunning {
		t.Errorf("state = %q", info.state)
	}
	if info.name != "myctr" {
		t.Errorf("name = %q, want myctr", info.name)
	}
	if info.labels["com.github.hirokazumiyaji.container-go.session"] != "f00dcafe" {
		t.Errorf("labels = %v", info.labels)
	}
	if info.ip != "172.17.0.2" {
		t.Errorf("ip = %q", info.ip)
	}
	if info.networkMode != "bridge" {
		t.Errorf("networkMode = %q, want bridge", info.networkMode)
	}
	if !slices.Equal(info.networkNames, []string{"bridge"}) {
		t.Errorf("networkNames = %v, want [bridge]", info.networkNames)
	}
	if info.image != "redis:7-alpine" {
		t.Errorf("image = %q", info.image)
	}
	want := boundPort{containerPort: 6379, proto: "tcp", hostAddr: "127.0.0.1", hostPort: 49153}
	if !slices.Contains(info.bound, want) {
		t.Errorf("bound = %+v, want to contain %+v", info.bound, want)
	}
}

func TestDockerInspectReturnsNameAndImmutableContainerID(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	runner := &dockerRunner{fakeRunner: newDockerTestRunner(), inspectJSON: data}
	ctr := &Container{
		id:     "myctr",
		runner: runner,
		eng:    dockerEngine{},
		sync:   &lockPack{uid: dockerFixtureID},
	}

	info, err := ctr.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if got := info.ID(); got != "myctr" {
		t.Errorf("ID() = %q, want myctr", got)
	}
	if got := info.Name(); got != "myctr" {
		t.Errorf("Name() = %q, want myctr", got)
	}
	if got := info.ContainerID(); got != dockerFixtureID {
		t.Errorf("ContainerID() = %q, want %q", got, dockerFixtureID)
	}
}

func TestDockerNameInspectDoesNotPublishUnverifiedUID(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	runner := &dockerRunner{fakeRunner: newTestRunner(), inspectJSON: data}
	cfg := &config{runner: runner, eng: dockerEngine{}, name: "myctr"}
	ctr := namedContainer(cfg, cfg.name)

	info, err := ctr.inspectFresh(context.Background())
	if err != nil {
		t.Fatalf("name inspect: %v", err)
	}
	if info.uid != dockerFixtureID {
		t.Fatalf("inspected UID = %q, want fixture UID", info.uid)
	}
	if ctr.immutableID() != "" {
		t.Fatalf("name inspect published unverified UID: %q", ctr.immutableID())
	}
}

func TestDockerInspectArgsRestrictTargetToContainers(t *testing.T) {
	t.Parallel()
	got := (dockerEngine{}).inspectArgs("myctr")
	want := []string{"inspect", "--type=container", "myctr"}
	if !slices.Equal(got, want) {
		t.Errorf("inspectArgs = %v, want %v", got, want)
	}
}

func TestDockerNameInspectRequiresSlashPrefixedName(t *testing.T) {
	t.Parallel()
	data := []byte(`[{"Id":"` + dockerFixtureID + `","Name":"myctr","State":{"Status":"running"}}]`)
	if _, err := (dockerEngine{}).parseInspect(data, "myctr"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("name without slash was accepted: %v", err)
	}
}

func TestDockerParseInspectSkipsNetworkBeforeContainer(t *testing.T) {
	t.Parallel()
	networkID := strings.Repeat("b", 64)
	data := []byte(`[{"Id":"` + networkID + `","Name":"/myctr","Driver":"bridge","Scope":"local"},` +
		`{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.uid != dockerFixtureID {
		t.Errorf("uid = %q, want container %q", info.uid, dockerFixtureID)
	}
	if info.state != StateRunning {
		t.Errorf("state = %q, want %q", info.state, StateRunning)
	}
}

func TestParseInspectTargetErrors(t *testing.T) {
	t.Parallel()
	engines := []struct {
		name       string
		eng        engine
		absentData string
	}{
		{name: "apple", eng: appleEngine{}, absentData: `[{"id":"other"}]`},
		{name: "docker", eng: dockerEngine{}, absentData: `[{"Id":"other"}]`},
	}
	cases := []struct {
		name            string
		data            string
		backendData     bool
		wantNotFound    bool
		wantSyntaxError bool
		wantSchema      string
	}{
		{name: "empty", data: `[]`, wantNotFound: true},
		{name: "target absent", backendData: true, wantNotFound: true},
		{name: "ID missing", data: `[{}]`, wantNotFound: true},
		{name: "malformed JSON", data: `{not json`, wantSyntaxError: true},
		{name: "top-level null", data: `null`, wantSchema: "expected a JSON array"},
		// A null entry decodes to a zero value, so a skipped non-match
		// would report a missing container for output that never said so.
		{name: "null entry", data: `[null]`, wantSchema: "got null"},
		{name: "null entry after another", data: `[{"id":"other"},null]`, wantSchema: "got null"},
	}
	for _, backend := range engines {
		for _, tc := range cases {
			t.Run(backend.name+"/"+tc.name, func(t *testing.T) {
				data := tc.data
				if tc.backendData {
					data = backend.absentData
				}
				_, err := backend.eng.parseInspect([]byte(data), "requested")
				if err == nil {
					t.Fatal("parseInspect: want error, got nil")
				}
				if got := errors.Is(err, ErrContainerNotFound); got != tc.wantNotFound {
					t.Errorf("errors.Is(ErrContainerNotFound) = %t, want %t: %v", got, tc.wantNotFound, err)
				}
				var syntaxErr *json.SyntaxError
				if got := errors.As(err, &syntaxErr); got != tc.wantSyntaxError {
					t.Errorf("errors.As(*json.SyntaxError) = %t, want %t: %v", got, tc.wantSyntaxError, err)
				}
				if tc.wantSchema != "" {
					if errors.Is(err, ErrContainerNotFound) || !strings.Contains(err.Error(), tc.wantSchema) {
						t.Errorf("error = %v, want a schema error containing %q and distinct from ErrContainerNotFound", err, tc.wantSchema)
					}
				}
			})
		}
	}
}

func TestDockerParseInspectSelectsRequestedID(t *testing.T) {
	t.Parallel()
	otherID := strings.Repeat("a", 64)
	cases := []struct {
		name         string
		target       string
		data         string
		wantUID      string
		wantNotFound bool
	}{
		{
			name:    "exact ID",
			target:  dockerFixtureID,
			data:    `[{"Id":"` + dockerFixtureID + `","State":{"Status":"running"}}]`,
			wantUID: dockerFixtureID,
		},
		{
			name:    "logical name",
			target:  "myctr",
			data:    `[{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}]`,
			wantUID: dockerFixtureID,
		},
		{
			name:   "logical name with multiple objects",
			target: "myctr",
			data: `[{"Id":"` + otherID + `","Name":"/other","State":{"Status":"exited"}},` +
				`{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}]`,
			wantUID: dockerFixtureID,
		},
		{
			name:   "exact ID wins over matching name",
			target: dockerFixtureID,
			data: `[{"Id":"` + otherID + `","Name":"/` + dockerFixtureID + `","State":{"Status":"exited"}},` +
				`{"Id":"` + dockerFixtureID + `","State":{"Status":"running"}}]`,
			wantUID: dockerFixtureID,
		},
		{
			name:         "full ID does not fall back to name",
			target:       dockerFixtureID,
			data:         `[{"Id":"` + otherID + `","Name":"/` + dockerFixtureID + `","State":{"Status":"running"}}]`,
			wantNotFound: true,
		},
		{
			name:   "multiple objects",
			target: dockerFixtureID,
			data: `[{"Id":"` + otherID + `","State":{"Status":"exited"}},` +
				`{"Id":"` + dockerFixtureID + `","State":{"Status":"running"}}]`,
			wantUID: dockerFixtureID,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := (dockerEngine{}).parseInspect([]byte(tc.data), tc.target)
			if tc.wantNotFound {
				if !errors.Is(err, ErrContainerNotFound) {
					t.Fatalf("error = %v, want ErrContainerNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseInspect: %v", err)
			}
			if info.uid != tc.wantUID {
				t.Errorf("uid = %q, want %q", info.uid, tc.wantUID)
			}
			if info.state != StateRunning {
				t.Errorf("state = %q, want %q", info.state, StateRunning)
			}
		})
	}
}

// The same entry must be classified the same way whether the caller
// addressed it by ID or by name. The name branch used to accept an empty
// State.Status and to report a missing State as ErrContainerNotFound,
// while the ID branch reported a schema error.
func TestDockerParseInspectClassifiesMalformedTargetsByIDAndName(t *testing.T) {
	t.Parallel()
	otherID := strings.Repeat("a", 64)
	targets := []struct {
		name   string
		target string
	}{
		{name: "ID", target: dockerFixtureID},
		{name: "name", target: "myctr"},
	}
	cases := []struct {
		name         string
		entry        string
		wantSchema   string
		wantNotFound bool
	}{
		{
			name:  "valid target",
			entry: `{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}`,
		},
		{
			name:       "missing State",
			entry:      `{"Id":"` + dockerFixtureID + `","Name":"/myctr"}`,
			wantSchema: "container State.Status is required",
		},
		{
			name:       "missing State.Status",
			entry:      `{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{}}`,
			wantSchema: "container State.Status is required",
		},
		{
			name:       "blank State.Status",
			entry:      `{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"  "}}`,
			wantSchema: "container State.Status is required",
		},
		{
			name:         "other target",
			entry:        `{"Id":"` + otherID + `","Name":"/other","State":{"Status":"running"}}`,
			wantNotFound: true,
		},
	}
	for _, target := range targets {
		for _, tc := range cases {
			t.Run(target.name+"/"+tc.name, func(t *testing.T) {
				info, err := (dockerEngine{}).parseInspect([]byte("["+tc.entry+"]"), target.target)
				if tc.wantNotFound {
					if !errors.Is(err, ErrContainerNotFound) {
						t.Fatalf("error = %v, want ErrContainerNotFound", err)
					}
					return
				}
				if tc.wantSchema != "" {
					if err == nil || errors.Is(err, ErrContainerNotFound) {
						t.Fatalf("parseInspect = %+v/%v, want a schema error", info, err)
					}
					if !strings.Contains(err.Error(), tc.wantSchema) {
						t.Fatalf("error = %v, want it to contain %q", err, tc.wantSchema)
					}
					return
				}
				if err != nil {
					t.Fatalf("parseInspect: %v", err)
				}
				if info.uid != dockerFixtureID || info.state != StateRunning {
					t.Fatalf("info = %+v, want the requested running container", info)
				}
			})
		}
	}
}

// A name-matched entry with no container ID used to be skipped and
// classified as an absent target. It is unreadable output like any other
// non-canonical ID.
func TestDockerParseInspectRejectsNameMatchedEmptyID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		entry string
	}{
		{name: "empty Id", entry: `{"Id":"","Name":"/myctr","State":{"Status":"running"}}`},
		{name: "absent Id", entry: `{"Name":"/myctr","State":{"Status":"running"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := (dockerEngine{}).parseInspect([]byte("["+tc.entry+"]"), "myctr")
			if err == nil {
				t.Fatalf("parseInspect = %+v, want a schema error", info)
			}
			if errors.Is(err, ErrContainerNotFound) {
				t.Fatalf("error = %v, want a schema error, not ErrContainerNotFound", err)
			}
			if !strings.Contains(err.Error(), `invalid ID ""`) {
				t.Fatalf("error = %v, want it to report the empty ID", err)
			}
		})
	}
}

func TestDockerParseInspectNameSkipsMalformedIDAndNonmatchingName(t *testing.T) {
	t.Parallel()
	data := []byte(`[{"Id":"myctr","Name":"/other","State":{"Status":"exited"}},` +
		`{"Id":"malicious","Name":"/myctr","State":{"Status":"exited"}},` +
		`{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.uid != dockerFixtureID {
		t.Errorf("uid = %q, want %q", info.uid, dockerFixtureID)
	}
	if info.state != StateRunning {
		t.Errorf("state = %q, want %q", info.state, StateRunning)
	}
}

// An explicit null in a field the matcher reads is unreadable output, not
// a missing container. Reporting ErrContainerNotFound would let a delete
// that verified nothing pass as a removal that happened.
func TestDockerParseInspectRejectsNullIdentityFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		entry  string
		target string
		field  string
	}{
		{
			name:   "Id null on an ID target",
			entry:  `{"Id":null,"Name":"/myctr","State":{"Status":"running"}}`,
			target: dockerFixtureID,
			field:  "Id",
		},
		{
			name:   "Id null on a name target",
			entry:  `{"Id":null,"Name":"/myctr","State":{"Status":"running"}}`,
			target: "myctr",
			field:  "Id",
		},
		{
			name:   "Name null on a name target",
			entry:  `{"Id":"` + dockerFixtureID + `","Name":null,"State":{"Status":"running"}}`,
			target: "myctr",
			field:  "Name",
		},
		{
			name:   "State null",
			entry:  `{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":null}`,
			target: "myctr",
			field:  "State",
		},
		{
			name:   "State.Status null",
			entry:  `{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":null}}`,
			target: "myctr",
			field:  "State.Status",
		},
		{
			// A malformed entry is unusable output whatever the target is.
			name:   "State null for an unrelated target",
			entry:  `{"Id":"` + strings.Repeat("a", 64) + `","Name":"/other","State":null}`,
			target: "myctr",
			field:  "State",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := (dockerEngine{}).parseInspect([]byte("["+tc.entry+"]"), tc.target)
			if err == nil {
				t.Fatalf("parseInspect = %+v, want a schema error", info)
			}
			if errors.Is(err, ErrContainerNotFound) {
				t.Errorf("error = %v, want a schema error, not ErrContainerNotFound", err)
			}
			if want := fmt.Sprintf("field %q", tc.field); !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to report %s", err, want)
			}
		})
	}
}

// A target-naming entry that carries no container State is unreadable as a
// container entry, so it must not be classified as absence. A complete
// container entry alongside non-container objects still resolves exactly.
func TestDockerParseInspectNameMatchedEntriesRequireContainerState(t *testing.T) {
	t.Parallel()
	networkID := strings.Repeat("b", 64)
	// The name and ID would match, so only the absent State keeps this
	// entry from being taken for the requested container.
	data := []byte(`[{"Id":"` + networkID + `","Name":"/myctr","Driver":"bridge"}]`)
	if _, err := (dockerEngine{}).parseInspect(data, "myctr"); err == nil || errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("error = %v, want a schema error for a name-matched entry without State", err)
	}
	// A volume-shaped entry alongside the real one still resolves exactly.
	data = []byte(`[{"Id":"` + networkID + `","Name":"vol","Mountpoint":"/var/lib/volumes/vol"},` +
		`{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"exited"}}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.uid != dockerFixtureID || info.state != StateStopped {
		t.Errorf("info = %+v, want the exact container entry", info)
	}
}

func TestDockerInspectUsesRunIDAndRejectsMismatch(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d)
	d.inspectJSON = []byte(`[{"Id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Name":"/myctr","State":{"Status":"running"}}]`)

	_, err := ctr.State(context.Background())
	inspectCall := d.callWith("inspect")
	if inspectCall == nil {
		t.Fatal("inspect was not called")
	}
	if got := inspectCall[len(inspectCall)-1]; got != dockerFixtureID {
		t.Errorf("inspect target = %q, want Docker run ID %q", got, dockerFixtureID)
	}
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("State error = %v, want ErrContainerNotFound", err)
	}
}

type blockingDockerInspectRunner struct {
	*fakeRunner
	data []byte

	mu            sync.Mutex
	inspectTarget []string
	firstStarted  chan struct{}
	secondStarted chan struct{}
}

func (r *blockingDockerInspectRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 || args[0] != "inspect" {
		return r.fakeRunner.Run(ctx, args...)
	}
	r.mu.Lock()
	r.inspectTarget = append(r.inspectTarget, args[len(args)-1])
	call := len(r.inspectTarget)
	if call == 1 {
		close(r.firstStarted)
	}
	if call == 2 {
		close(r.secondStarted)
	}
	r.mu.Unlock()

	if call == 1 {
		select {
		case <-r.secondStarted:
		case <-time.After(500 * time.Millisecond):
		}
	}
	return r.data, nil, nil
}

func (r *blockingDockerInspectRunner) targets() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.inspectTarget)
}

func TestDockerPinnedTargetEnvCoversEveryComponent(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://daemon-a:2375")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("DOCKER_DEFAULT_PLATFORM", "")

	env := dockerEngine{}.pinnedTargetEnv()
	want := []string{
		"DOCKER_HOST=tcp://daemon-a:2375",
		"DOCKER_CONTEXT",
		"DOCKER_CONFIG",
		"DOCKER_DEFAULT_PLATFORM",
	}
	if !slices.Equal(env, want) {
		t.Fatalf("pinnedTargetEnv() = %v, want %v", env, want)
	}

	// The bare keys remove the inherited entries, so a variable exported
	// after the target was frozen cannot repoint the child.
	merged := cli.MergeEnv([]string{
		"DOCKER_HOST=tcp://late:2375",
		"DOCKER_CONTEXT=late",
		"DOCKER_CONFIG=/late",
		"DOCKER_DEFAULT_PLATFORM=linux/arm64",
		"KEEP=1",
	}, env)
	got := map[string]string{}
	for _, entry := range merged {
		key, value, _ := strings.Cut(entry, "=")
		got[key] = value
	}
	if len(got) != 2 || got["DOCKER_HOST"] != "tcp://daemon-a:2375" || got["KEEP"] != "1" {
		t.Fatalf("merged env = %v, want the frozen host and KEEP=1 only", merged)
	}
}

func TestPinRunnerEnvKeepsRunnerValues(t *testing.T) {
	t.Parallel()
	runnerEnv := []string{"DOCKER_HOST=tcp://runner-host:2375"}
	pinned := []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"}

	// A removal marker must not delete a value the runner sets itself, and
	// the marker has to survive into the runner environment so the
	// inherited process value is still stripped at exec time.
	got := pinRunnerEnv(runnerEnv, pinned)
	want := []string{"DOCKER_HOST=tcp://runner-host:2375", "DOCKER_CONTEXT", "DOCKER_CONFIG"}
	if !slices.Equal(got, want) {
		t.Fatalf("pinRunnerEnv() = %v, want %v", got, want)
	}

	got = pinRunnerEnv([]string{"DOCKER_HOST=tcp://old:2375"}, []string{"DOCKER_HOST=tcp://new:2375"})
	want = []string{"DOCKER_HOST=tcp://new:2375"}
	if !slices.Equal(got, want) {
		t.Fatalf("pinRunnerEnv() = %v, want %v", got, want)
	}

	// A duplicate key in the runner environment collapses to the last
	// occurrence, so first-match lookup cannot prefer a stale value.
	got = pinRunnerEnv(
		[]string{"DOCKER_HOST=tcp://stale:2375", "KEEP=1", "DOCKER_HOST=tcp://old:2375"},
		[]string{"DOCKER_HOST=tcp://new:2375"},
	)
	want = []string{"DOCKER_HOST=tcp://new:2375", "KEEP=1"}
	if !slices.Equal(got, want) {
		t.Fatalf("pinRunnerEnv() = %v, want %v", got, want)
	}

	// Re-applying the pinned environment is idempotent: markers are not
	// duplicated, and a later value replaces a marker in place.
	pinned = []string{"DOCKER_HOST=tcp://new:2375", "DOCKER_CONTEXT", "DOCKER_CONFIG"}
	once := pinRunnerEnv(nil, pinned)
	twice := pinRunnerEnv(once, pinned)
	if !slices.Equal(once, twice) {
		t.Fatalf("pinRunnerEnv() re-application = %v, want %v", twice, once)
	}
}

func TestDockerConcurrentFirstInspectUsesResolvedID(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	runner := &blockingDockerInspectRunner{
		fakeRunner:    newTestRunner(),
		data:          data,
		firstStarted:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	ctr := &Container{
		id:      "myctr",
		runner:  runner,
		eng:     dockerEngine{},
		exposed: []portSpec{{Port: 6379, Proto: "tcp"}},
		sync:    &lockPack{uid: dockerFixtureID},
	}

	start := make(chan struct{})
	endpointResult := make(chan error, 1)
	stateResult := make(chan struct {
		state State
		err   error
	}, 1)
	var ready sync.WaitGroup
	ready.Add(2)
	go func() {
		ready.Done()
		<-start
		_, err := ctr.Endpoint(context.Background(), "6379/tcp")
		endpointResult <- err
	}()
	go func() {
		ready.Done()
		<-start
		state, err := ctr.State(context.Background())
		stateResult <- struct {
			state State
			err   error
		}{state: state, err: err}
	}()
	ready.Wait()
	close(start)

	select {
	case <-runner.firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first inspect did not start")
	}
	if err := <-endpointResult; err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	result := <-stateResult
	if result.err != nil {
		t.Fatalf("State: %v", result.err)
	}
	if result.state != StateRunning {
		t.Fatalf("State = %q, want %q", result.state, StateRunning)
	}
	if got := ctr.immutableID(); got != dockerFixtureID {
		t.Fatalf("uid = %q, want %q", got, dockerFixtureID)
	}
	// Endpoint may reuse State's fresh snapshot within the dynamic TTL, so
	// the number of inspects can be 1 or 2. Every inspect must still target
	// the resolved Docker UID rather than the logical name.
	got := runner.targets()
	if len(got) == 0 {
		t.Fatal("no inspect calls")
	}
	for _, target := range got {
		if target != dockerFixtureID {
			t.Errorf("inspect target = %q, want resolved UID %q (all targets %v)", target, dockerFixtureID, got)
		}
	}
}

type cancelingDockerInspectRunner struct {
	*fakeRunner
	data []byte

	mu           sync.Mutex
	inspectCalls int
	firstStarted chan struct{}
	releaseFirst chan struct{}
}

func (r *cancelingDockerInspectRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 || args[0] != "inspect" {
		return r.fakeRunner.Run(ctx, args...)
	}
	r.mu.Lock()
	r.inspectCalls++
	call := r.inspectCalls
	r.mu.Unlock()
	if call == 1 {
		close(r.firstStarted)
		select {
		case <-r.releaseFirst:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return r.data, nil, nil
}

func (r *cancelingDockerInspectRunner) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inspectCalls
}

func TestDockerCanceledInspectDoesNotWaitBehindInspectLock(t *testing.T) {
	t.Parallel()
	runner := &cancelingDockerInspectRunner{
		fakeRunner:   newTestRunner(),
		data:         []byte(`[{"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"}}]`),
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	ctr := &Container{id: "myctr", sync: &lockPack{uid: dockerFixtureID}, runner: runner, eng: dockerEngine{}}

	release := func() {
		select {
		case <-runner.releaseFirst:
		default:
			close(runner.releaseFirst)
		}
	}
	defer release()

	firstDone := make(chan error, 1)
	go func() {
		_, err := ctr.State(context.Background())
		firstDone <- err
	}()
	select {
	case <-runner.firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first inspect did not start")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	secondDone := make(chan error, 1)
	go func() {
		_, err := ctr.State(ctx)
		secondDone <- err
	}()

	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second inspect error = %v, want context.Canceled", err)
		}
	case <-time.After(250 * time.Millisecond):
		release()
		<-firstDone
		t.Fatal("canceled second inspect waited behind the first inspect")
	}

	release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first inspect: %v", err)
	}
	if got := runner.calls(); got != 1 {
		t.Errorf("inspect calls = %d, want 1", got)
	}
}

func TestDockerStopUsesBoundUID(t *testing.T) {
	t.Parallel()
	runner := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := &Container{id: "myctr", sync: &lockPack{uid: dockerFixtureID}, runner: runner, eng: dockerEngine{}}
	if err := ctr.Stop(context.Background(), nil); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	call := runner.callWith("stop")
	if len(call) == 0 || call[len(call)-1] != dockerFixtureID {
		t.Fatalf("stop target = %v, want immutable UID", call)
	}
}

func TestDockerTerminateDoesNotWaitBehindInspectLock(t *testing.T) {
	t.Parallel()
	runner := &cancelingDockerInspectRunner{
		fakeRunner:   newTestRunner(),
		data:         []byte(`[{"Id":"` + dockerFixtureID + `","State":{"Status":"running"}}]`),
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	ctr := &Container{id: "myctr", sync: &lockPack{uid: dockerFixtureID}, runner: runner, eng: dockerEngine{}}
	release := func() {
		select {
		case <-runner.releaseFirst:
		default:
			close(runner.releaseFirst)
		}
	}
	defer release()

	firstDone := make(chan error, 1)
	go func() {
		_, err := ctr.State(context.Background())
		firstDone <- err
	}()
	select {
	case <-runner.firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first inspect did not start")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	terminateDone := make(chan error, 1)
	go func() { terminateDone <- ctr.Terminate(ctx) }()
	select {
	case err := <-terminateDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Terminate error = %v, want context.Canceled", err)
		}
	case <-time.After(250 * time.Millisecond):
		release()
		<-firstDone
		t.Fatal("canceled Terminate waited behind inspectMu")
	}

	release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first inspect: %v", err)
	}
}

func TestDockerOperationFailsClosedWithoutUID(t *testing.T) {
	t.Parallel()
	runner := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := &Container{id: "myctr", runner: runner, eng: dockerEngine{}}
	if err := ctr.Stop(context.Background(), nil); !errors.Is(err, ErrGenerationReplaced) {
		t.Fatalf("Stop error = %v, want ErrGenerationReplaced", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("unverified Docker handle issued calls: %v", runner.calls)
	}
}

// Unreadable inspect output says nothing about whether the container
// exists. Reporting ErrContainerNotFound would let callers that read a
// missing container as a removed one act on a container that is still up.
func TestDockerInspectSchemaErrorIsNotNotFound(t *testing.T) {
	for _, data := range []string{`[null]`, `[{"Id":"` + dockerFixtureID + `","State":null}]`} {
		t.Run(data, func(t *testing.T) {
			d := &dockerRunner{fakeRunner: newTestRunner()}
			ctr := runDockerTestContainer(t, d)
			// runDockerTestContainer installs a well-formed fixture; replace
			// it with the unreadable output under test.
			d.inspectJSON = []byte(data)

			state, err := ctr.State(context.Background())
			if err == nil {
				t.Fatalf("State = %q, want an error for unreadable output", state)
			}
			if errors.Is(err, ErrContainerNotFound) {
				t.Errorf("State error = %v, want a schema error, not ErrContainerNotFound", err)
			}
			if !strings.Contains(err.Error(), "decode docker inspect output") {
				t.Errorf("State error = %v, want a decode error", err)
			}
			// A rejected entry must not publish a UID to the handle; the
			// handle keeps only the ID docker run itself printed.
			if ctr.immutableID() != dockerFixtureID {
				t.Errorf("uid = %q, want the run ID %q", ctr.immutableID(), dockerFixtureID)
			}
		})
	}
}

func TestDockerParseInspectRejectsWrongTarget(t *testing.T) {
	t.Parallel()
	_, err := (dockerEngine{}).parseInspect([]byte(`[{"Id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","Name":"/myctr"}]`), dockerFixtureID)
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("parseInspect error = %v, want ErrContainerNotFound", err)
	}
}

func TestDockerParseInspectInfersNetworkMode(t *testing.T) {
	t.Parallel()
	info, err := (dockerEngine{}).parseInspect([]byte(`[
  {"Id":"`+dockerFixtureID+`","State":{"Status":"running"},"NetworkSettings":{"Networks":{"test-net":{"IPAddress":"172.20.0.2"}}}}
]`), dockerFixtureID)
	if err != nil {
		t.Fatal(err)
	}
	if info.networkMode != "test-net" {
		t.Errorf("networkMode = %q, want test-net", info.networkMode)
	}
}

func TestDockerParseNetworkInspectRequiresMatchingIdentity(t *testing.T) {
	t.Parallel()
	if _, err := parseDockerNetworkInspect([]byte(`[{"Name":"other","Driver":"bridge"}]`), "private"); err == nil {
		t.Fatal("mismatched network name was accepted")
	}
	if _, err := parseDockerNetworkInspect([]byte(`[{"Name":"private"}]`), "private"); err == nil {
		t.Fatal("missing network driver was accepted")
	}
}

func TestDockerStateMapping(t *testing.T) {
	t.Parallel()
	cases := map[string]State{
		"running":    StateRunning,
		"exited":     StateStopped,
		"dead":       StateStopped,
		"created":    StateCreated,
		"restarting": StateRestarting,
		"removing":   StateStopping,
		"paused":     StatePaused,
		"unexpected": StateUnknown,
	}
	for docker, want := range cases {
		if got := dockerState(docker); got != want {
			t.Errorf("dockerState(%q) = %q, want %q", docker, got, want)
		}
	}
}

func TestDockerLifecycleArgs(t *testing.T) {
	t.Parallel()
	e := dockerEngine{}
	if got := e.inspectArgs("myctr"); !slices.Equal(got, []string{"inspect", "--type=container", "myctr"}) {
		t.Errorf("inspectArgs = %v", got)
	}
	d := 10 * time.Second
	if got, err := e.stopArgs("myctr", &d); err != nil || !slices.Equal(got, []string{"stop", "-t", "10", "myctr"}) {
		t.Errorf("stopArgs = %v, %v", got, err)
	}
	if got := e.deleteArgs("myctr"); !slices.Equal(got, []string{"rm", "--force", "--volumes", "myctr"}) {
		t.Errorf("deleteArgs = %v", got)
	}
	if e.reaperSubcommand() != "rm" {
		t.Errorf("reaperSubcommand = %q", e.reaperSubcommand())
	}
	if got := e.reaperDeleteFlags(); !slices.Equal(got, []string{"--volumes"}) {
		t.Errorf("reaperDeleteFlags = %v", got)
	}
	if got := e.logsFollowArgs("myctr"); !slices.Equal(got, []string{"logs", "--follow", "myctr"}) {
		t.Errorf("logsFollowArgs = %v", got)
	}
	since := time.Date(2026, 10, 22, 12, 0, 0, 123456789, time.UTC)
	if got := e.logsFollowResumeArgs("myctr", since); !slices.Equal(got, []string{"logs", "--follow", "--since", "2026-10-22T12:00:00.123456789Z", "myctr"}) {
		t.Errorf("logsFollowResumeArgs = %v", got)
	}
	execArgs := e.execArgs("myctr", &execConfig{user: "u", workdir: "/w"}, "/tmp/env", []string{"id"})
	if !slices.Equal(execArgs, []string{"exec", "--env-file", "/tmp/env", "--user", "u", "--workdir", "/w", "myctr", "id"}) {
		t.Errorf("execArgs = %v", execArgs)
	}
	if got := e.probe().Args; !slices.Equal(got, []string{"version", "--format", "{{.Server.Version}}"}) {
		t.Errorf("probe = %v", got)
	}
}

func TestDockerRestartArgsValidatesTimeout(t *testing.T) {
	t.Parallel()
	e := dockerEngine{}
	if got, err := e.restartArgs("myctr", nil); err != nil || !slices.Equal(got, []string{"restart", "myctr"}) {
		t.Errorf("restartArgs(nil) = %v, %v", got, err)
	}
	d := 5 * time.Second
	if got, err := e.restartArgs("myctr", &d); err != nil || !slices.Equal(got, []string{"restart", "-t", "5", "myctr"}) {
		t.Errorf("restartArgs(5s) = %v, %v", got, err)
	}
	// A positive sub-second timeout rounds up like stop, while a negative or
	// unbounded one is rejected before the CLI sees it.
	sub := 500 * time.Millisecond
	if got, err := e.restartArgs("myctr", &sub); err != nil || !slices.Equal(got, []string{"restart", "-t", "1", "myctr"}) {
		t.Errorf("restartArgs(500ms) = %v, %v", got, err)
	}
	for name, timeout := range map[string]time.Duration{
		"sub-second negative":   -time.Millisecond,
		"above backend maximum": time.Duration(maxDockerStopSeconds)*time.Second + time.Nanosecond,
		"maximum duration":      math.MaxInt64,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := e.restartArgs("myctr", &timeout); err == nil || got != nil {
				t.Errorf("restartArgs(%v) = %v, %v, want a rejected timeout", timeout, got, err)
			}
		})
	}
}

func TestParseInspectTimeReportsUnknownAsZero(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		value    string
		wantZero bool
	}{
		{name: "empty is unknown", value: "", wantZero: true},
		{name: "go zero value is unknown", value: "0001-01-01T00:00:00Z", wantZero: true},
		{name: "malformed is unknown", value: "yesterday", wantZero: true},
		{name: "rfc3339", value: "2025-03-04T05:06:07Z"},
		{name: "rfc3339nano", value: "2025-03-04T05:06:07.123456789Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseInspectTime(tc.value)
			if got.IsZero() != tc.wantZero {
				t.Fatalf("parseInspectTime(%q) = %v, wantZero %v", tc.value, got, tc.wantZero)
			}
		})
	}
}

func TestDockerProbeUnavailableFailsClosedForConfiguration(t *testing.T) {
	t.Parallel()
	probeArgs := []string{"version", "--format", "{{.Server.Version}}"}
	cases := []struct {
		name   string
		stderr string
		want   bool
	}{
		{
			name:   "daemon unavailable",
			stderr: "Cannot connect to the Docker daemon. Is the docker daemon running?",
			want:   true,
		},
		{
			name:   "connection refused",
			stderr: "dial unix /var/run/docker.sock: connect: connection refused",
			want:   true,
		},
		{
			name:   "windows named pipe missing",
			stderr: "error during connect: open //./pipe/docker_engine: The system cannot find the file specified.",
			want:   true,
		},
		{
			name:   "windows named pipe missing backslash spelling",
			stderr: `error during connect: open \\.\pipe\dockerDesktopLinuxEngine: The system cannot find the file specified.`,
			want:   true,
		},
		{
			name:   "windows named pipe state missing",
			stderr: "error during connect: GetNamedPipeInfo: The system cannot find the file specified.",
			want:   true,
		},
		{
			name:   "windows file missing outside the docker pipe namespace",
			stderr: "error during connect: open C:/ProgramData/docker/config: The system cannot find the file specified.",
			want:   false,
		},
		{
			name:   "windows other pipe missing",
			stderr: "error during connect: open //./pipe/otherdaemon: The system cannot find the file specified.",
			want:   false,
		},
		{
			name:   "broad connect alone",
			stderr: "error during connect",
			want:   false,
		},
		{
			name:   "unknown certificate authority",
			stderr: "error during connect: x509: certificate signed by unknown authority",
			want:   false,
		},
		{
			name:   "TLS failure",
			stderr: "error during connect: tls: failed to verify certificate",
			want:   false,
		},
		{
			name:   "SSH failure",
			stderr: "error during connect: ssh: handshake failed",
			want:   false,
		},
		{
			name:   "proxy failure",
			stderr: "error during connect: proxyconnect tcp: connection refused",
			want:   false,
		},
		{
			name:   "configuration failure",
			stderr: "error during connect: invalid configuration for current context",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &cli.CLIError{
				Binary: "docker", Args: probeArgs, ExitCode: 1, Stderr: tc.stderr,
			}
			if got := dockerProbeUnavailable(err); got != tc.want {
				t.Fatalf("dockerProbeUnavailable(%q) = %v, want %v", tc.stderr, got, tc.want)
			}
		})
	}
}

func TestParseDockerVersionPair(t *testing.T) {
	t.Parallel()
	client, server, err := parseDockerVersionPair([]byte(`{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.2"}}`))
	if err != nil {
		t.Fatalf("parseDockerVersionPair: %v", err)
	}
	if client != (dockerVersion{major: 29, minor: 7, patch: 0}) {
		t.Errorf("client version = %s", client)
	}
	if server != (dockerVersion{major: 29, minor: 7, patch: 2}) {
		t.Errorf("server version = %s", server)
	}
	for _, raw := range []string{
		`{"Client":{"Version":"29.7"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.07.0"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"v29.7.0"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":" 29.7.0 "},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"-29.7.0"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-rc.1"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-dev"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-10-gdeadbee"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-0.1"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0-ce"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0+garbage"},"Server":{"Version":"29.7.0"}}`,
		`{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.2+desktop"}}`,
		`{"Client":{"Version":"29.7.0"},"Server":{"Version":"not-a-version"}}`,
	} {
		if _, _, err := parseDockerVersionPair([]byte(raw)); err == nil {
			t.Errorf("parseDockerVersionPair(%s) = nil error", raw)
		}
	}
}

func TestDockerReuseGroupListsFullIDs(t *testing.T) {
	t.Parallel()
	e := dockerEngine{}
	got := e.listReuseGroupArgs("group")
	if !slices.Contains(got, "--no-trunc") || !slices.Contains(got, "{{.ID}}") || slices.Contains(got, "--quiet") {
		t.Errorf("listReuseGroupArgs = %v, want non-truncated {{.ID}} output", got)
	}
	if _, _, err := e.parsePruneListed([]byte("group-member\n"), "group"); err == nil {
		t.Error("parsePruneListed accepted a container name")
	}
}

func TestDockerParseStoppedManaged(t *testing.T) {
	t.Parallel()
	e := dockerEngine{}
	if got := e.listArgs(); !slices.Contains(got, "--filter") {
		t.Errorf("listArgs = %v, want daemon-side filters", got)
	}
	one := strings.Repeat("1", 64)
	two := strings.Repeat("2", 64)
	ids, _, err := e.parsePruneListed([]byte(one+"\n"+two+"\n\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{one, two}) {
		t.Errorf("ids = %v", ids)
	}
	if _, _, err := e.parsePruneListed([]byte("short\n"), ""); err == nil {
		t.Fatal("parsePruneListed accepted a short ID")
	}
}

func TestDockerListArgsIncludeStoppedAndCreatedStatuses(t *testing.T) {
	t.Parallel()
	args := (dockerEngine{}).listArgs()
	for _, want := range []string{"status=exited", "status=dead", "status=created"} {
		if !slices.Contains(args, want) {
			t.Errorf("listArgs = %v, missing %q", args, want)
		}
	}
	for _, unwanted := range []string{"status=running"} {
		if slices.Contains(args, unwanted) {
			t.Errorf("listArgs = %v, unexpectedly includes %q", args, unwanted)
		}
	}
}

type dockerPruneCandidate struct {
	id      string
	status  string
	managed bool
}

// dockerPruneRunner models Docker's repeated status filters and the
// inspect revalidation pruneDockerCandidate performs before delete.
type dockerPruneRunner struct {
	mu         sync.Mutex
	calls      [][]string
	candidates []dockerPruneCandidate
	creation   string
}

func (d *dockerPruneRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	// Prune deletes candidates from several workers at once.
	d.mu.Lock()
	d.calls = append(d.calls, args)
	d.mu.Unlock()
	switch args[0] {
	case "ps":
		var ids []string
		for _, candidate := range d.candidates {
			if !candidate.managed || !slices.Contains(args, "label="+managedLabel+"=true") {
				continue
			}
			if slices.Contains(args, "status="+candidate.status) {
				ids = append(ids, candidate.id)
			}
		}
		if len(ids) == 0 {
			return nil, nil, nil
		}
		return []byte(strings.Join(ids, "\n") + "\n"), nil, nil
	case "inspect":
		target := args[len(args)-1]
		for _, candidate := range d.candidates {
			if candidate.id != target {
				continue
			}
			managed := "false"
			if candidate.managed {
				managed = "true"
			}
			return []byte(fmt.Sprintf(
				`[{"Id":%q,"Name":"/%s","State":{"Status":%q},"Config":{"Labels":{%q:%q,%q:%q}}}]`,
				candidate.id, candidate.id[:12], candidate.status,
				managedLabel, managed, creationLabel, d.creation,
			)), nil, nil
		}
		return nil, nil, &cli.CLIError{Binary: "docker", Args: args, ExitCode: 1, Stderr: "No such container"}
	case "rm":
		return []byte(args[len(args)-1] + "\n"), nil, nil
	default:
		return nil, nil, nil
	}
}

func TestDockerPruneRemovesExitedDeadAndCreated(t *testing.T) {
	t.Parallel()
	exitedID := strings.Repeat("a", 64)
	deadID := strings.Repeat("b", 64)
	createdID := strings.Repeat("c", 64)
	runningID := strings.Repeat("d", 64)
	unmanagedID := strings.Repeat("e", 64)
	f := &dockerPruneRunner{
		creation: "0123456789abcdef",
		candidates: []dockerPruneCandidate{
			{id: exitedID, status: "exited", managed: true},
			{id: deadID, status: "dead", managed: true},
			{id: createdID, status: "created", managed: true},
			{id: runningID, status: "running", managed: true},
			{id: unmanagedID, status: "exited"},
		},
	}

	removed, err := pruneWith(context.Background(), f, dockerEngine{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if want := []string{exitedID, deadID, createdID}; !slices.Equal(removed, want) {
		t.Fatalf("removed = %v, want %v", removed, want)
	}

	var deleted []string
	for _, call := range f.calls {
		if call[0] == "rm" {
			deleted = append(deleted, call[len(call)-1])
		}
	}
	// Deletion runs on several workers, so the order of the rm calls is not
	// part of the contract. The returned slice asserted above carries the
	// ordering guarantee.
	slices.Sort(deleted)
	wantDeleted := []string{exitedID, deadID, createdID}
	slices.Sort(wantDeleted)
	if !slices.Equal(deleted, wantDeleted) {
		t.Errorf("deleted = %v, want %v", deleted, wantDeleted)
	}
}

// dockerRunner serves docker-shaped responses.
// dockerFixtureID is the Id in testdata/docker_inspect_v29.json, which
// `docker run --detach` also prints on stdout.
const dockerFixtureID = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"

type dockerRunner struct {
	*fakeRunner
	serverOS           string
	inspectJSON        []byte
	inspectResponses   [][]byte
	inspectIndex       int
	inspectError       error
	networkInspectJSON []byte
	failInspect        bool
	runID              string
}

func (d *dockerRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if d.fakeRunner != nil && d.binary != "docker" {
		d.binary = "docker"
	}
	d.calls = append(d.calls, args)
	switch args[0] {
	case "version":
		for _, a := range args {
			if strings.Contains(a, "json .") {
				serverOS := d.serverOS
				if serverOS == "" {
					serverOS = "linux"
				}
				return []byte(`{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0","Os":"` + serverOS + `"}}`), nil, nil
			}
		}
		if d.serverOS != "" {
			return []byte(d.serverOS), nil, nil
		}
		return []byte("linux"), nil, nil
	case "info":
		return []byte("ok"), nil, nil
	case "network":
		if d.networkInspectJSON != nil {
			return d.networkInspectJSON, nil, nil
		}
		name := args[len(args)-1]
		return []byte(`[{"Name":"` + name + `","Driver":"bridge","Internal":false,"Options":{}}]`), nil, nil
	case "run":
		if d.runID != "" {
			return []byte(d.runID + "\n"), nil, nil
		}
		return []byte(dockerFixtureID + "\n"), nil, nil
	case "inspect":
		if d.failInspect {
			return nil, nil, &cli.CLIError{Binary: "docker", Args: args, ExitCode: 1, Stderr: "injected failure"}
		}
		if d.inspectError != nil {
			return nil, nil, d.inspectError
		}
		if len(d.inspectResponses) > 0 {
			index := d.inspectIndex
			if index >= len(d.inspectResponses) {
				index = len(d.inspectResponses) - 1
			}
			d.inspectIndex++
			return d.inspectResponses[index], nil, nil
		}
		return d.inspectJSON, nil, nil
	case "image", "pull", "context":
		return d.fakeRunner.Run(ctx, args...)
	default:
		return nil, nil, nil
	}
}

func TestDockerTerminateDeletesByRunIDWithoutInspect(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d)
	if ctr.immutableID() != dockerFixtureID {
		t.Fatalf("uid = %q, want the ID docker run printed", ctr.immutableID())
	}
	inspects := len(d.calls)
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	// Delete by immutable ID needs no inspect: exactly one call follows.
	if extra := d.calls[inspects:]; len(extra) != 1 || extra[0][0] != "rm" {
		t.Errorf("Terminate issued %v, want a single rm", extra)
	}
	if rm := d.callWith("rm"); rm == nil || rm[len(rm)-1] != dockerFixtureID {
		t.Errorf("rm = %v, want delete by %s", rm, dockerFixtureID)
	}
}

func TestDockerParseRunID(t *testing.T) {
	t.Parallel()
	e := dockerEngine{}
	if got := e.parseRunID([]byte(dockerFixtureID + "\n")); got != dockerFixtureID {
		t.Errorf("parseRunID = %q", got)
	}
	for _, out := range []string{"", "0f1e2d3c\n", "WARNING: something\n" + dockerFixtureID + "\n"} {
		if got := e.parseRunID([]byte(out)); got != "" {
			t.Errorf("parseRunID(%q) = %q, want empty", out, got)
		}
	}
}

func TestDockerRunRejectsInvalidImmutableID(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{name: "create"},
		{name: "reuse", opts: []Option{WithReuse()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &dockerRunner{
				fakeRunner:  newTestRunner(),
				runID:       "not-an-immutable-id",
				inspectJSON: []byte(`[]`),
			}
			d.imagePresent = true
			opts := append([]Option{WithName("myctr"), withRunner(d), withEngine(dockerEngine{})}, tc.opts...)
			ctr, err := Run(context.Background(), "redis:7-alpine", opts...)
			if ctr != nil {
				t.Fatalf("Run returned container %+v after invalid ID", ctr)
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "no valid immutable") {
				t.Fatalf("Run error = %v, want invalid immutable ID error", err)
			}
			if rm := d.callWith("rm"); rm != nil {
				t.Fatalf("invalid run output issued an unverified delete: %v", rm)
			}
		})
	}
}

func runDockerTestContainer(t *testing.T, d *dockerRunner, opts ...Option) *Container {
	t.Helper()
	if d.inspectJSON == nil {
		data, err := os.ReadFile("testdata/docker_inspect_v29.json")
		if err != nil {
			t.Fatal(err)
		}
		d.inspectJSON = data
	}
	opts = append([]Option{WithName("myctr"), withRunner(d), withEngine(dockerEngine{})}, opts...)
	ctr, err := Run(context.Background(), "redis:7-alpine", opts...)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return ctr
}

func TestDockerEndpointsUseAssignedHostPort(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))

	host, err := ctr.Host(context.Background())
	if err != nil {
		t.Fatalf("Host: %v", err)
	}
	if host != "127.0.0.1" {
		t.Errorf("Host = %q", host)
	}
	port, err := ctr.MappedPort(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("MappedPort: %v", err)
	}
	if port != 49153 {
		t.Errorf("MappedPort = %d, want 49153 (daemon-assigned)", port)
	}
	ep, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if ep != "127.0.0.1:49153" {
		t.Errorf("Endpoint = %q", ep)
	}
}

func TestDockerEndpointRefreshesDynamicBinding(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.Replace(data, []byte(`"HostPort": "49153"`), []byte(`"HostPort": "49154"`), 1)
	d := &dockerRunner{
		fakeRunner:       newTestRunner(),
		inspectResponses: [][]byte{data, updated},
	}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))
	clock := installDynamicClock(ctr)

	first, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("first Endpoint: %v", err)
	}
	clock.Advance(dynamicInspectTTL)
	second, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil {
		t.Fatalf("second Endpoint: %v", err)
	}
	if first != "127.0.0.1:49153" || second != "127.0.0.1:49154" {
		t.Fatalf("Endpoint values = %q then %q", first, second)
	}
	inspectCalls := 0
	versionCalls := 0
	for _, call := range d.calls {
		if len(call) > 0 && call[0] == "version" {
			versionCalls++
		}
		if len(call) > 0 && call[0] == "inspect" {
			inspectCalls++
			if call[len(call)-1] != dockerFixtureID {
				t.Errorf("inspect target = %q, want immutable Docker ID", call[len(call)-1])
			}
		}
	}
	if versionCalls != 0 {
		t.Fatalf("server platform calls = %d, want none: inspect platform determines the default network", versionCalls)
	}
	if inspectCalls != 2 {
		t.Fatalf("inspect calls = %d, want 2", inspectCalls)
	}
	ctr.pack().mu.Lock()
	cached := ctr.pack().info
	ctr.pack().mu.Unlock()
	if cached == nil || cached.ip != "" || cached.networkMode != "" || len(cached.bound) != 0 {
		t.Fatalf("identity cache contains dynamic data: %+v", cached)
	}
}

func TestDockerContainerIPRefreshesDynamicNetwork(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.Replace(data, []byte(`"IPAddress": "172.17.0.2"`), []byte(`"IPAddress": "172.17.0.3"`), 1)
	d := &dockerRunner{
		fakeRunner:       newTestRunner(),
		inspectResponses: [][]byte{data, updated},
	}
	ctr := runDockerTestContainer(t, d)
	clock := installDynamicClock(ctr)
	first, err := ctr.ContainerIP(context.Background())
	if err != nil {
		t.Fatalf("first ContainerIP: %v", err)
	}
	clock.Advance(dynamicInspectTTL)
	second, err := ctr.ContainerIP(context.Background())
	if err != nil {
		t.Fatalf("second ContainerIP: %v", err)
	}
	if first != "172.17.0.2" || second != "172.17.0.3" {
		t.Fatalf("ContainerIP values = %q then %q", first, second)
	}
}

func TestDockerEndpointAfterTerminationDoesNotUseCache(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	d.inspectError = &cli.CLIError{
		Binary:   "docker",
		Args:     []string{"inspect", dockerFixtureID},
		ExitCode: 1,
		Stderr:   "Error response from daemon: No such container: " + dockerFixtureID,
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("Endpoint after Terminate = %v, want ErrContainerNotFound", err)
	}
}

func TestDockerEndpointUsesUIDWhenNameIsReplaced(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	replacement := bytes.Replace(data, []byte(`"Id": "`+dockerFixtureID+`"`), []byte(`"Id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`), 1)
	d := &dockerRunner{
		fakeRunner:       newTestRunner(),
		inspectResponses: [][]byte{data, replacement},
	}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))
	clock := installDynamicClock(ctr)
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("first Endpoint: %v", err)
	}
	clock.Advance(dynamicInspectTTL)
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("replacement Endpoint = %v, want ErrContainerNotFound", err)
	}
}

func TestDockerMappedPortRejectsUndeclaredPort(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))

	if _, err := ctr.MappedPort(context.Background(), "5432/tcp"); err == nil {
		t.Fatal("want error for undeclared port")
	}
}

func TestDockerHostHonorsDockerHostEnv(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	if got := (dockerEngine{}).defaultHost(); got != "10.0.0.5" {
		t.Errorf("defaultHost = %q, want 10.0.0.5", got)
	}
	t.Setenv("DOCKER_HOST", "tcp://[2001:0db8:0000:0000:0000:0000:0000:0005]:2375")
	if got := (dockerEngine{}).defaultHost(); got != "2001:db8::5" {
		t.Errorf("expanded IPv6 defaultHost = %q, want 2001:db8::5", got)
	}
	t.Setenv("DOCKER_HOST", "tcp://[::]:2375")
	if got := (dockerEngine{}).defaultHost(); got != "::1" {
		t.Errorf("IPv6 unspecified defaultHost = %q, want ::1", got)
	}

	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	if got := (dockerEngine{}).defaultHost(); got != "127.0.0.1" {
		t.Errorf("defaultHost = %q, want 127.0.0.1", got)
	}
}

func TestDockerRunArgsBindAllInterfacesOnRemoteDaemon(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://docker:2375")
	cfg := dockerTestConfig(t, WithExposedPorts("6379/tcp"))
	joined := strings.Join(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), " ")
	if !strings.Contains(joined, "--publish 0.0.0.0::6379/tcp") {
		t.Errorf("remote auto-publish must bind 0.0.0.0: %s", joined)
	}
	if strings.Contains(joined, "127.0.0.1::6379") {
		t.Errorf("remote must not bind loopback: %s", joined)
	}

	t.Setenv("DOCKER_HOST", "")
	cfg = dockerTestConfig(t, WithExposedPorts("6379/tcp"))
	joined = strings.Join(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), " ")
	if !strings.Contains(joined, "--publish 127.0.0.1::6379/tcp") {
		t.Errorf("local auto-publish must bind loopback: %s", joined)
	}
}

func TestDockerEndpointsRejectLoopbackOnRemoteDaemon(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithNetwork("bridge"), WithExposedPorts("6379/tcp"))
	// testdata binds 127.0.0.1:49153 on the daemon. Rewriting that to
	// the remote host would not reach the actual listener.
	ep, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if !errors.Is(err, ErrEndpointUnreachable) {
		t.Fatalf("Endpoint = %q, err = %v; want ErrEndpointUnreachable", ep, err)
	}
}

func TestDockerConnectHostMapping(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	eng := dockerEngine{}
	for _, addr := range []string{"", "0.0.0.0", "::", "127.0.0.1", "127.0.0.2", "::1", "localhost"} {
		if got := dockerConnectHost(addr, eng); got != "10.0.0.5" {
			t.Errorf("dockerConnectHost(%q) = %q, want 10.0.0.5", addr, got)
		}
	}
	if got := dockerConnectHost("192.168.1.10", eng); got != "192.168.1.10" {
		t.Errorf("explicit host must pass through, got %q", got)
	}

	t.Setenv("DOCKER_HOST", "")
	for _, addr := range []string{"", "0.0.0.0"} {
		if got := dockerConnectHost(addr, eng); got != "127.0.0.1" {
			t.Errorf("local IPv4 unspecified dockerConnectHost(%q) = %q, want 127.0.0.1", addr, got)
		}
	}
	for _, addr := range []string{"::", "0:0:0:0:0:0:0:0"} {
		if got := dockerConnectHost(addr, eng); got != "::1" {
			t.Errorf("local IPv6 unspecified dockerConnectHost(%q) = %q, want ::1", addr, got)
		}
	}
	for _, tc := range [][2]string{
		{"127.0.0.1", "127.0.0.1"},
		{"127.0.0.2", "127.0.0.2"},
		{"::1", "::1"},
		{"0:0:0:0:0:0:0:1", "::1"},
		{"localhost", "localhost"},
	} {
		if got := dockerConnectHost(tc[0], eng); got != tc[1] {
			t.Errorf("local explicit dockerConnectHost(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestIsRemoteDockerHostUsesFullLoopbackRange(t *testing.T) {
	for _, host := range []string{
		"",
		"unix:///var/run/docker.sock",
		"tcp://127.0.0.1:2375",
		"tcp://127.0.0.2:2375",
		"tcp://[::1]:2375",
		// Docker substitutes defaultAddr.Hostname() for an empty TCP host.
		"tcp://:2375",
		":2375",
	} {
		t.Setenv("DOCKER_HOST", host)
		if isRemoteDockerHost() {
			t.Errorf("DOCKER_HOST=%q: want local (not remote)", host)
		}
	}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	if !isRemoteDockerHost() {
		t.Error("tcp://10.0.0.5:2375 must be remote")
	}
}

// ssh:// is a first-class Docker remote transport, and the daemon there
// resolves bind-mount sources on its own host. Detecting only tcp:// let that
// configuration through unchanged.
func TestIsRemoteDockerHostCoversNonTCPRemoteSchemes(t *testing.T) {
	for _, host := range []string{
		"ssh://user@remote-host",
		"ssh://user@10.0.0.5",
		"http://10.0.0.5:2375",
		"https://10.0.0.5:2376",
	} {
		t.Setenv("DOCKER_HOST", host)
		if !isRemoteDockerHost() {
			t.Errorf("DOCKER_HOST=%q: want remote", host)
		}
	}
	// A Windows named pipe is a local transport.
	t.Setenv("DOCKER_HOST", "npipe:////./pipe/docker_engine")
	if isRemoteDockerHost() {
		t.Error("npipe:// must be local")
	}
	// An ssh host on loopback is still this machine.
	t.Setenv("DOCKER_HOST", "ssh://user@127.0.0.1")
	if isRemoteDockerHost() {
		t.Error("ssh:// to loopback must be local")
	}
	// A malformed value must fail closed rather than permit a bind the
	// daemon would resolve in the wrong place.
	t.Setenv("DOCKER_HOST", "://///")
	if !isRemoteDockerHost() {
		t.Error("a malformed DOCKER_HOST must be treated as remote")
	}
}

// A bind mount must be rejected on an ssh:// daemon, which is the exact
// failure the guard exists to prevent.
func TestDockerRejectsBindMountOnSSHDaemon(t *testing.T) {
	t.Setenv("DOCKER_HOST", "ssh://user@remote-host")
	err := (dockerEngine{}).checkConfig(context.Background(), &config{
		mounts: []Mount{{Type: MountBind, Source: "/host/data"}},
	})
	if !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("err = %v, want ErrUnsupportedCapability", err)
	}
}

// Remote-daemon rejections fail closed with distinct sentinels: bind mounts
// carry ErrUnsupportedCapability, loopback publishes carry
// ErrEndpointUnreachable.
func TestDockerRemoteRejectionsShareSentinel(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	eng := dockerEngine{}
	ctx := context.Background()

	bindErr := eng.checkConfig(ctx, &config{mounts: []Mount{{Type: MountBind, Source: "/host/data"}}})
	if !errors.Is(bindErr, ErrUnsupportedCapability) {
		t.Errorf("bind mount err = %v, want ErrUnsupportedCapability", bindErr)
	}

	publishErr := eng.checkConfig(ctx, &config{published: []publishSpec{{HostAddr: netip.MustParseAddr("127.0.0.1"), Raw: "127.0.0.1:18080:80"}}})
	if !errors.Is(publishErr, ErrEndpointUnreachable) {
		t.Errorf("loopback publish err = %v, want ErrEndpointUnreachable", publishErr)
	}
}

func TestNormalizeDockerHostEmptyPort(t *testing.T) {
	t.Parallel()
	if got := normalizeDockerHost(":2375"); got != "tcp://:2375" {
		t.Errorf("normalizeDockerHost(:2375) = %q, want tcp://:2375", got)
	}
	if got := normalizeDockerHost("tcp://:2375"); got != "tcp://:2375" {
		t.Errorf("normalizeDockerHost(tcp://:2375) = %q, want unchanged", got)
	}
}

func TestDockerRejectsLoopbackPublishOnRemoteDaemon(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	d := &dockerRunner{fakeRunner: newTestRunner()}
	for _, spec := range []string{"127.0.0.1:18080:80", "[::1]:18080:80", "127.0.0.2:18080:80"} {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), withRunner(d), withEngine(dockerEngine{}), WithPublishedPort(spec))
		if err == nil || !strings.Contains(err.Error(), "unreachable") {
			t.Errorf("WithPublishedPort(%q) on remote daemon: err = %v, want unreachable rejection", spec, err)
		}
		if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ErrEndpointUnreachable) {
			t.Errorf("WithPublishedPort(%q) error = %v, want config and unreachable sentinels", spec, err)
		}
		var configErr *ConfigError
		if !errors.As(err, &configErr) {
			t.Errorf("WithPublishedPort(%q) error = %v, want *ConfigError", spec, err)
		}
	}
	if len(d.callWith("run")) != 0 {
		t.Errorf("run must not be issued: %v", d.callWith("run"))
	}
	// Unspecified and non-loopback binds stay allowed.
	for _, spec := range []string{"0.0.0.0:18080:80", "10.0.0.5:18080:80", "18080:80"} {
		cfg := dockerTestConfig(t, WithPublishedPort(spec))
		if err := (dockerEngine{}).checkConfig(context.Background(), cfg); err != nil {
			t.Errorf("checkConfig(%q) = %v, want nil", spec, err)
		}
	}

	t.Setenv("DOCKER_HOST", "")
	cfg := dockerTestConfig(t, WithPublishedPort("127.0.0.1:18080:80"))
	if err := (dockerEngine{}).checkConfig(context.Background(), cfg); err != nil {
		t.Errorf("local loopback publish must be allowed: %v", err)
	}
}

func TestDockerRunArgsKeepLoopbackOnLoopbackDOCKERHOST(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.2:2375")
	cfg := dockerTestConfig(t, WithExposedPorts("6379/tcp"))
	joined := strings.Join(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), " ")
	if !strings.Contains(joined, "--publish 127.0.0.1::6379/tcp") {
		t.Errorf("loopback DOCKER_HOST must keep loopback publish: %s", joined)
	}
	if strings.Contains(joined, "0.0.0.0::6379") {
		t.Errorf("loopback DOCKER_HOST must not bind all interfaces: %s", joined)
	}
}

func TestDockerContainerIPComesFromInspect(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d)

	ip, err := ctr.ContainerIP(context.Background())
	if err != nil {
		t.Fatalf("ContainerIP: %v", err)
	}
	if ip != "172.17.0.2" {
		t.Errorf("ContainerIP = %q", ip)
	}
}

func TestDockerRejectsHostNetworkPublishingBeforeRun(t *testing.T) {
	cases := []struct {
		name    string
		network string
		option  Option
		wantErr string
	}{
		{
			name:    "host auto-publish",
			network: "host",
			option:  WithExposedPorts("80/tcp"),
			wantErr: "WithExposedPorts",
		},
		{
			name:    "host explicit publish",
			network: "host",
			option:  WithPublishedPort("127.0.0.1:18080:80"),
			wantErr: "WithPublishedPort",
		},
		{
			name:    "none auto-publish",
			network: "none",
			option:  WithExposedPorts("80/tcp"),
			wantErr: "WithExposedPorts",
		},
		{
			name:    "none explicit publish",
			network: "none",
			option:  WithPublishedPort("127.0.0.1:18080:80"),
			wantErr: "WithPublishedPort",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &dockerRunner{fakeRunner: newTestRunner()}
			_, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), WithNetwork(tc.network), tc.option,
				withRunner(d), withEngine(dockerEngine{}))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Run error = %v, want %q", err, tc.wantErr)
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("Run error = %v, want ErrInvalidConfig", err)
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Errorf("Run error = %v, want *ConfigError", err)
			}
			if len(d.calls) != 0 {
				t.Errorf("CLI called before configuration rejection: %v", d.calls)
			}
		})
	}
}

func TestDockerRunArgsNetworkModeMatrix(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	cases := []struct {
		name        string
		network     string
		opts        []Option
		wantNetwork string
		wantPublish []string
	}{
		{
			name:        "daemon default auto-publish",
			opts:        []Option{WithExposedPorts("80/tcp")},
			wantNetwork: "",
			wantPublish: []string{"127.0.0.1::80/tcp"},
		},
		{
			name:        "bridge auto-publish",
			network:     "bridge",
			opts:        []Option{WithExposedPorts("80/tcp")},
			wantNetwork: "bridge",
			wantPublish: []string{"127.0.0.1::80/tcp"},
		},
		{
			name:        "named auto-publish",
			network:     "test-net",
			opts:        []Option{WithExposedPorts("80/tcp")},
			wantNetwork: "test-net",
			wantPublish: []string{"127.0.0.1::80/tcp"},
		},
		{
			name:        "named explicit publish",
			network:     "test-net",
			opts:        []Option{WithPublishedPort("127.0.0.1:18080:80")},
			wantNetwork: "test-net",
			wantPublish: []string{"127.0.0.1:18080:80"},
		},
		{
			name:        "host no publish",
			network:     "host",
			wantNetwork: "host",
		},
		{
			name:        "none no publish",
			network:     "none",
			wantNetwork: "none",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]Option(nil), tc.opts...)
			if tc.network != "" {
				opts = append(opts, WithNetwork(tc.network))
			}
			cfg := dockerTestConfig(t, opts...)
			eng := dockerEngine{}
			if err := eng.checkConfig(context.Background(), cfg); err != nil {
				t.Fatalf("checkConfig: %v", err)
			}
			args := eng.runArgs(cfg, "redis:7-alpine", "")
			if got := argvValue(args, "--network"); got != tc.wantNetwork {
				t.Errorf("--network = %q, want %q (args=%v)", got, tc.wantNetwork, args)
			}
			if got := argvValues(args, "--publish"); !slices.Equal(got, tc.wantPublish) {
				t.Errorf("publish args = %v, want %v (args=%v)", got, tc.wantPublish, args)
			}
		})
	}
}

func TestDockerRunArgsNeverPublishInNonPublishableNetwork(t *testing.T) {
	t.Parallel()
	for _, network := range []string{"host", "none"} {
		t.Run(network, func(t *testing.T) {
			cfg := dockerTestConfig(t,
				WithNetwork(network),
				WithExposedPorts("80/tcp"),
				WithPublishedPort("127.0.0.1:18080:80"),
			)
			if got := argvValues(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), "--publish"); len(got) != 0 {
				t.Fatalf("publish args = %v, want none", got)
			}
		})
	}
}

func TestDockerReuseRejectsNetworkModeMismatch(t *testing.T) {
	t.Parallel()
	cfg := dockerTestConfig(t, WithName("myctr"), WithReuse(), WithNetwork("bridge"))
	info := &engineInfo{
		labels: map[string]string{
			managedLabel:     "true",
			reuseLabel:       "true",
			reuseConfigLabel: defaultReuseFingerprint,
			creationLabel:    "0123456789abcdef",
		},
		uid:          dockerFixtureID,
		image:        "redis:7-alpine",
		networkMode:  dockerNetworkHost,
		networkNames: []string{dockerNetworkBridge},
	}
	if err := checkReuseCompat(info, "redis:7-alpine", cfg); err == nil || !strings.Contains(err.Error(), "network mode") {
		t.Fatalf("checkReuseCompat error = %v, want network mode mismatch", err)
	}
}

func TestDockerExplicitEndpointUsesInspectBinding(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	d.inspectJSON = data
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithNetwork("bridge"),
		WithPublishedPort("127.0.0.1:49153:6379"),
		withRunner(d), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	host, err := ctr.Host(context.Background())
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("Host = %q, err = %v", host, err)
	}
	endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil || endpoint != "127.0.0.1:49153" {
		t.Fatalf("Endpoint = %q, err = %v", endpoint, err)
	}
}

func TestDockerEndpointDoesNotTrustRequestedBinding(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	d.inspectJSON = data
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithNetwork("bridge"),
		WithPublishedPort("127.0.0.1:18080:80"),
		withRunner(d), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if host, err := ctr.Host(context.Background()); err == nil {
		t.Errorf("Host = %q, want an error for a binding absent from inspect", host)
	}
	if endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp"); err == nil {
		t.Errorf("Endpoint = %q, want an error for a binding absent from inspect", endpoint)
	}
}

func TestDockerEndpointNetworkModeMatrix(t *testing.T) {
	cases := []struct {
		mode         string
		wantEndpoint string
		wantErr      bool
	}{
		{mode: "bridge", wantEndpoint: "127.0.0.1:49153"},
		{mode: "host", wantErr: true},
		{mode: "none", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			d := &dockerRunner{fakeRunner: newTestRunner()}
			var inspectJSON string
			if tc.mode == dockerNetworkNone {
				// Docker creates no endpoint for none networking, so the
				// reported network map is empty. A synthetic "none"
				// entry would hide mode-check regressions.
				inspectJSON = string(dockerNoneNetworkInspect(t))
			} else {
				data, err := os.ReadFile("testdata/docker_inspect_v29.json")
				if err != nil {
					t.Fatal(err)
				}
				inspectJSON = strings.Replace(string(data), `"NetworkMode": "bridge"`, `"NetworkMode": "`+tc.mode+`"`, 1)
				inspectJSON = strings.Replace(inspectJSON, `"bridge": {`, `"`+tc.mode+`": {`, 1)
			}
			d.inspectJSON = []byte(inspectJSON)
			opts := []Option{WithName("myctr"), WithNetwork(tc.mode), withRunner(d), withEngine(dockerEngine{})}
			if tc.mode == "bridge" {
				opts = append(opts, WithExposedPorts("6379/tcp"))
			}
			ctr, err := Run(context.Background(), "redis:7-alpine", opts...)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tc.mode != "bridge" {
				// The public API rejects declarations on host/none. Add
				// one only to exercise the defensive endpoint resolver.
				ctr.exposed = []portSpec{{Port: 6379, Proto: "tcp"}}
			}
			host, hostErr := ctr.Host(context.Background())
			endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
			if tc.wantErr {
				if tc.mode == "none" {
					if !errors.Is(hostErr, ErrNoReachableHost) {
						t.Errorf("none Host error = %v, want ErrNoReachableHost", hostErr)
					}
				} else if hostErr != nil || host != "127.0.0.1" {
					t.Errorf("host-mode Host = %q, err = %v; want 127.0.0.1", host, hostErr)
				}
				if err == nil {
					t.Fatalf("Endpoint = %q, want %s network mode error", endpoint, tc.mode)
				}
				if tc.mode == "none" && (!errors.Is(err, ErrPortNotExposed) || !errors.Is(err, ErrNoReachableHost)) {
					t.Errorf("none Endpoint error = %v, want port and host sentinels", err)
				}
				return
			}
			if hostErr != nil || host != "127.0.0.1" {
				t.Errorf("Host = %q, err = %v; want 127.0.0.1", host, hostErr)
			}
			if err != nil || endpoint != tc.wantEndpoint {
				t.Errorf("Endpoint = %q, err = %v; want %q", endpoint, err, tc.wantEndpoint)
			}
		})
	}
}

// dockerNoneNetworkInspect mirrors what a real Docker daemon reports for
// a --network none container: no endpoint exists, so the reported network
// map and port table are empty and only HostConfig.NetworkMode names the
// mode.
func dockerNoneNetworkInspect(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	// Normalize CRLF from Windows checkouts so the multiline fixture
	// rewrites below match the committed LF-shaped JSON.
	inspect := strings.ReplaceAll(string(data), "\r\n", "\n")
	inspect = strings.Replace(inspect, `"NetworkMode": "bridge"`, `"NetworkMode": "none"`, 1)
	inspect = strings.Replace(inspect, `"IPAddress": "172.17.0.2"`, `"IPAddress": ""`, 1)
	inspect = strings.Replace(inspect, `"Networks": {
        "bridge": {
          "IPAddress": "172.17.0.2",
          "Gateway": "172.17.0.1"
        }
      }`, `"Networks": {}`, 1)
	inspect = strings.Replace(inspect, `"Ports": {
        "6379/tcp": [
          { "HostIp": "127.0.0.1", "HostPort": "49153" }
        ],
        "8080/tcp": null
      }`, `"Ports": {}`, 1)
	if strings.Contains(inspect, `"bridge"`) || strings.Contains(inspect, "49153") {
		t.Fatal("none-network fixture still carries a bridge endpoint or binding")
	}
	return []byte(inspect)
}

func TestDockerNoneNetworkReportsModeSpecificErrors(t *testing.T) {
	d := &dockerRunner{
		fakeRunner:       newTestRunner(),
		serverOS:         "linux",
		inspectResponses: [][]byte{dockerNoneNetworkInspect(t)},
	}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithNetwork(dockerNetworkNone), withRunner(d), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := ctr.Host(context.Background()); !errors.Is(err, ErrNoReachableHost) || errors.Is(err, ErrNetworkMismatch) {
		t.Fatalf("none-mode Host error = %v, want ErrNoReachableHost without ErrNetworkMismatch", err)
	}
	// The public API rejects declarations in none mode; add one only to
	// exercise the defensive endpoint resolver.
	ctr.exposed = []portSpec{{Port: 6379, Proto: "tcp"}}
	_, err = ctr.Endpoint(context.Background(), "6379/tcp")
	if !errors.Is(err, ErrNoReachableHost) || !errors.Is(err, ErrPortNotExposed) {
		t.Fatalf("none-mode Endpoint error = %v, want port and host sentinels", err)
	}
}

func TestDockerRejectsIsolatedNetworkPublishingBeforeRun(t *testing.T) {
	cases := []struct {
		name         string
		networkJSON  string
		wantContains string
	}{
		{
			name:         "internal",
			networkJSON:  `[{"Name":"private","Driver":"bridge","Internal":true,"Options":{}}]`,
			wantContains: "internal",
		},
		{
			name:         "isolated gateway",
			networkJSON:  `[{"Name":"private","Driver":"bridge","Internal":false,"Options":{"com.docker.network.bridge.gateway_mode_ipv4":"isolated"}}]`,
			wantContains: "isolated",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, option := range []Option{WithExposedPorts("80/tcp"), WithPublishedPort("127.0.0.1:18080:80")} {
				d := &dockerRunner{
					fakeRunner:         newTestRunner(),
					networkInspectJSON: []byte(tc.networkJSON),
				}
				_, err := Run(context.Background(), "redis:7-alpine",
					WithName("myctr"), WithNetwork("private"), option,
					withRunner(d), withEngine(dockerEngine{}))
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.wantContains) {
					t.Fatalf("Run error = %v, want %s rejection", err, tc.wantContains)
				}
				if !errors.Is(err, ErrInvalidConfig) {
					t.Errorf("Run error = %v, want ErrInvalidConfig", err)
				}
				var configErr *ConfigError
				if !errors.As(err, &configErr) {
					t.Errorf("Run error = %v, want *ConfigError", err)
				} else if configErr.Backend != "docker" || configErr.Network != "private" || configErr.Option == "" {
					t.Errorf("ConfigError = %+v, want docker/private/option fields", configErr)
				}
				if len(d.callWith("run")) != 0 || len(d.callWith("image")) != 0 {
					t.Fatalf("CLI started image/container before config rejection: %v", d.calls)
				}
				if networkCall := d.callWith("network"); len(networkCall) < 3 || networkCall[1] != "inspect" || networkCall[2] != "private" {
					t.Fatalf("network inspect calls = %v, want inspect private", d.calls)
				}
			}
		})
	}
}

func TestDockerIPv6BindingsAreCanonicalAndPreserveFamily(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		publishSpec  string
		hostIP       string
		wantHost     string
		wantEndpoint string
	}{
		{
			name:         "expanded loopback",
			publishSpec:  "[0:0:0:0:0:0:0:1]:49153:6379/tcp",
			hostIP:       "::1",
			wantHost:     "::1",
			wantEndpoint: "[::1]:49153",
		},
		{
			name:         "IPv6 unspecified",
			publishSpec:  "[::]:49153:6379/tcp",
			hostIP:       "::",
			wantHost:     "::1",
			wantEndpoint: "[::1]:49153",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inspectJSON := strings.Replace(string(data), `"HostIp": "127.0.0.1"`, `"HostIp": "`+tc.hostIP+`"`, 1)
			d := &dockerRunner{fakeRunner: newTestRunner()}
			ctr := runDockerTestContainer(t, d,
				WithNetwork("bridge"), WithPublishedPort(tc.publishSpec))
			d.inspectJSON = []byte(inspectJSON)
			ctr.pack().info = nil
			host, err := ctr.Host(context.Background())
			if err != nil || host != tc.wantHost {
				t.Fatalf("Host = %q, err = %v; want %q", host, err, tc.wantHost)
			}
			endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
			if err != nil || endpoint != tc.wantEndpoint {
				t.Fatalf("Endpoint = %q, err = %v; want %q", endpoint, err, tc.wantEndpoint)
			}
		})
	}
}

func TestDockerOmittedNetworkPreservesDaemonDefault(t *testing.T) {
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))
	if ctr.network != "" || ctr.networkExplicit {
		t.Errorf("Container network = %q explicit=%t, want daemon default", ctr.network, ctr.networkExplicit)
	}
	if got := argvValue(d.callWith("run"), "--network"); got != "" {
		t.Errorf("--network = %q, want omitted", got)
	}
	if d.callWith("network") != nil {
		t.Errorf("daemon default should not be preflight-inspected as bridge: %v", d.calls)
	}

	// A stale internal normalization must not turn an implicit request
	// into an explicit network mode.
	cfg := dockerTestConfig(t, WithExposedPorts("6379/tcp"))
	cfg.network = dockerNetworkHost
	cfg.networkExplicit = false
	if err := (dockerEngine{}).checkConfig(context.Background(), cfg); err != nil {
		t.Fatalf("implicit network was interpreted as %q: %v", cfg.network, err)
	}
	if got := argvValue((dockerEngine{}).runArgs(cfg, "redis:7-alpine", ""), "--network"); got != "" {
		t.Fatalf("implicit network synthesized --network %q", got)
	}
}

func TestDockerOmittedDefaultEndpointRejectsHostFallback(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		mode     string
		network  string
		serverOS string
	}{
		{name: "host", mode: dockerNetworkHost, network: dockerNetworkBridge, serverOS: "linux"},
		{name: "none", mode: dockerNetworkNone, network: dockerNetworkBridge, serverOS: "linux"},
		{name: "linux user-defined nat", mode: dockerNetworkNAT, network: dockerNetworkNAT, serverOS: "linux"},
		{name: "windows user-defined bridge", mode: dockerNetworkBridge, network: dockerNetworkBridge, serverOS: "windows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inspect := []byte(strings.Replace(string(data), `"NetworkMode": "bridge"`, `"NetworkMode": "`+tc.mode+`"`, 1))
			inspect = []byte(strings.Replace(string(inspect), `"bridge": {`, `"`+tc.network+`": {`, 1))
			inspect = []byte(strings.Replace(string(inspect), `"Platform": "linux"`, `"Platform": "`+tc.serverOS+`"`, 1))
			d := &dockerRunner{
				fakeRunner:       newTestRunner(),
				serverOS:         tc.serverOS,
				inspectResponses: [][]byte{inspect},
			}
			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), WithExposedPorts("6379/tcp"),
				withRunner(d), withEngine(dockerEngine{}))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); !errors.Is(err, ErrNetworkMismatch) {
				t.Fatalf("Endpoint error = %v, want ErrNetworkMismatch", err)
			}
		})
	}
}

func TestDockerDefaultNATEndpointUsesActualNetworkName(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"NetworkMode": "bridge"`), []byte(`"NetworkMode": "default"`), 1)
	data = bytes.Replace(data, []byte(`"bridge": {`), []byte(`"nat": {`), 1)
	data = bytes.Replace(data, []byte(`"Platform": "linux"`), []byte(`"Platform": "windows"`), 1)
	d := &dockerRunner{
		fakeRunner:       newTestRunner(),
		serverOS:         "windows",
		inspectResponses: [][]byte{data},
	}
	ctr := runDockerTestContainer(t, d, WithExposedPorts("6379/tcp"))
	endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp")
	if err != nil || endpoint != "127.0.0.1:49153" {
		t.Fatalf("NAT default endpoint = %q, err = %v", endpoint, err)
	}
}

func TestDockerExplicitNATNetworkIsPassedThrough(t *testing.T) {
	t.Parallel()
	cfg := dockerTestConfig(t, WithNetwork(dockerNetworkNAT), WithExposedPorts("6379/tcp"))
	if got := argvValue(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), "--network"); got != dockerNetworkNAT {
		t.Fatalf("--network = %q, want %q", got, dockerNetworkNAT)
	}
}

func TestDockerExplicitDefaultUsesDockerSpecialMode(t *testing.T) {
	t.Parallel()
	cfg := dockerTestConfig(t, WithNetwork(dockerNetworkDefault), WithExposedPorts("6379/tcp"))
	if err := (dockerEngine{}).checkConfig(context.Background(), cfg); err != nil {
		t.Fatalf("checkConfig(default): %v", err)
	}
	if got := argvValue(dockerEngine{}.runArgs(cfg, "redis:7-alpine", ""), "--network"); got != dockerNetworkDefault {
		t.Fatalf("--network = %q, want %q", got, dockerNetworkDefault)
	}
}

func TestDockerReuseRejectsOmittedNetworkWildcard(t *testing.T) {
	t.Parallel()
	for _, actual := range []string{"host", "none", "test-net", "default", ""} {
		t.Run("actual="+actual, func(t *testing.T) {
			cfg := dockerTestConfig(t, WithName("myctr"), WithReuse())
			names := []string(nil)
			if actual != "" {
				names = []string{actual}
			}
			if actual == dockerNetworkDefault {
				names = []string{dockerNetworkBridge}
			}
			info := &engineInfo{
				labels: map[string]string{
					managedLabel:     "true",
					reuseLabel:       "true",
					reuseConfigLabel: defaultReuseFingerprint,
					creationLabel:    "0123456789abcdef",
				},
				uid:          dockerFixtureID,
				image:        "redis:7-alpine",
				networkMode:  actual,
				networkNames: names,
			}
			if err := checkReuseCompat(info, "redis:7-alpine", cfg); err == nil || !errors.Is(err, ErrNetworkMismatch) {
				t.Fatalf("checkReuseCompat error = %v, want ErrNetworkMismatch", err)
			}
		})
	}
}

func TestDockerReuseCanonicalizesDaemonDefaultNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		actual         string
		names          []string
		defaultNetwork string
	}{
		{name: "linux bridge", actual: dockerNetworkDefault, names: []string{dockerNetworkBridge}, defaultNetwork: dockerNetworkBridge},
		{name: "windows nat", actual: dockerNetworkDefault, names: []string{dockerNetworkNAT}, defaultNetwork: dockerNetworkNAT},
		{name: "reported bridge", actual: dockerNetworkBridge, names: []string{dockerNetworkBridge}, defaultNetwork: dockerNetworkBridge},
		{name: "reported nat", actual: dockerNetworkNAT, names: []string{dockerNetworkNAT}, defaultNetwork: dockerNetworkNAT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dockerTestConfig(t, WithName("myctr"), WithReuse())
			info := &engineInfo{
				labels: map[string]string{
					managedLabel:     "true",
					reuseLabel:       "true",
					reuseConfigLabel: defaultReuseFingerprint,
					creationLabel:    "0123456789abcdef",
				},
				uid:            dockerFixtureID,
				image:          "redis:7-alpine",
				networkMode:    tc.actual,
				networkNames:   tc.names,
				defaultNetwork: tc.defaultNetwork,
			}
			if err := checkReuseCompat(info, "redis:7-alpine", cfg); err != nil {
				t.Fatalf("checkReuseCompat: %v", err)
			}
		})
	}
}

func TestDockerOmittedNetworkRejectsUserDefinedPlatformName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		actual         string
		names          []string
		defaultNetwork string
	}{
		{name: "linux user-defined nat", actual: dockerNetworkNAT, names: []string{dockerNetworkNAT}, defaultNetwork: dockerNetworkBridge},
		{name: "windows user-defined bridge", actual: dockerNetworkBridge, names: []string{dockerNetworkBridge}, defaultNetwork: dockerNetworkNAT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := dockerTestConfig(t, WithName("myctr"), WithReuse())
			info := &engineInfo{
				labels: map[string]string{
					managedLabel:     "true",
					reuseLabel:       "true",
					reuseConfigLabel: defaultReuseFingerprint,
					creationLabel:    "0123456789abcdef",
				},
				uid:            dockerFixtureID,
				image:          "redis:7-alpine",
				networkMode:    tc.actual,
				networkNames:   tc.names,
				defaultNetwork: tc.defaultNetwork,
			}
			if err := checkReuseCompat(info, "redis:7-alpine", cfg); !errors.Is(err, ErrNetworkMismatch) {
				t.Fatalf("checkReuseCompat error = %v, want ErrNetworkMismatch", err)
			}
		})
	}
}

func TestDockerReuseRejectsRemoteLoopbackBinding(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	cfg := dockerTestConfig(t,
		WithName("myctr"), WithReuse(), WithNetwork("bridge"),
		WithExposedPorts("6379/tcp"),
	)
	info := &engineInfo{
		labels: map[string]string{
			managedLabel:     "true",
			reuseLabel:       "true",
			reuseConfigLabel: defaultReuseFingerprint,
			creationLabel:    "0123456789abcdef",
		},
		uid:          dockerFixtureID,
		image:        "redis:7-alpine",
		networkMode:  "bridge",
		networkNames: []string{"bridge"},
		bound: []boundPort{{
			containerPort: 6379,
			proto:         "tcp",
			hostAddr:      "0:0:0:0:0:0:0:1",
			hostPort:      49153,
		}},
	}
	err := checkReuseCompat(info, "redis:7-alpine", cfg)
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("checkReuseCompat error = %v, want unreachable loopback rejection", err)
	}
	if !errors.Is(err, ErrEndpointUnreachable) {
		t.Errorf("checkReuseCompat error = %v, want ErrEndpointUnreachable", err)
	}
}

func TestDockerHostModeHostReturnsDaemonHostWithoutInventingPort(t *testing.T) {
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	inspectJSON := strings.Replace(string(data), `"NetworkMode": "bridge"`, `"NetworkMode": "host"`, 1)
	inspectJSON = strings.Replace(inspectJSON, `"bridge": {`, `"host": {`, 1)
	d := &dockerRunner{fakeRunner: newTestRunner()}
	ctr := runDockerTestContainer(t, d, WithNetwork("host"))
	d.inspectJSON = []byte(inspectJSON)
	ctr.pack().info = nil
	host, err := ctr.Host(context.Background())
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("Host = %q, err = %v; want daemon host", host, err)
	}
	if endpoint, err := ctr.Endpoint(context.Background(), "6379/tcp"); err == nil {
		t.Fatalf("Endpoint = %q, want host-network port inference to fail", endpoint)
	}
}

func argvValue(args []string, flag string) string { //nolint:unparam // the flag name stays explicit at call sites
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func argvValues(args []string, flag string) []string {
	var values []string
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			values = append(values, args[i+1])
		}
	}
	return values
}

func TestFrozenDockerTargetIgnoresLateEnvironment(t *testing.T) {
	t.Run("unset components stay unset", func(t *testing.T) {
		for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_DEFAULT_PLATFORM"} {
			t.Setenv(key, "")
		}
		frozen, ok := frozenTarget(dockerEngine{}).(dockerEngine)
		if !ok {
			t.Fatal("frozenTarget did not return dockerEngine")
		}
		if !frozen.frozenEnv {
			t.Fatal("frozen target did not record the frozen environment")
		}

		t.Setenv("DOCKER_HOST", "tcp://late-host:2375")
		t.Setenv("DOCKER_CONTEXT", "late-context")
		t.Setenv("DOCKER_CONFIG", "/late/config")
		t.Setenv("DOCKER_DEFAULT_PLATFORM", "linux/arm64")

		if got := frozen.effectiveHost(); got != "" {
			t.Errorf("effectiveHost() = %q, want empty after freeze", got)
		}
		if got := frozen.effectiveContext(); got != "" {
			t.Errorf("effectiveContext() = %q, want empty after freeze", got)
		}
		if got := frozen.effectiveConfigDir(); got != "" {
			t.Errorf("effectiveConfigDir() = %q, want empty after freeze", got)
		}
		if got := frozen.effectiveDefaultPlatform(); got != "" {
			t.Errorf("effectiveDefaultPlatform() = %q, want empty after freeze", got)
		}
		want := []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_DEFAULT_PLATFORM"}
		if env := frozen.pinnedTargetEnv(); !slices.Equal(env, want) {
			t.Errorf("pinnedTargetEnv() = %v, want %v", env, want)
		}
	})

	t.Run("snapshot is not replaced by a later value", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "tcp://first-host:2375")
		t.Setenv("DOCKER_CONTEXT", "first-context")
		t.Setenv("DOCKER_CONFIG", "/first/config")
		t.Setenv("DOCKER_DEFAULT_PLATFORM", "linux/amd64")
		frozen, ok := frozenTarget(dockerEngine{}).(dockerEngine)
		if !ok {
			t.Fatal("frozenTarget did not return dockerEngine")
		}

		t.Setenv("DOCKER_HOST", "tcp://late-host:2375")
		t.Setenv("DOCKER_CONTEXT", "late-context")
		t.Setenv("DOCKER_CONFIG", "/late/config")
		t.Setenv("DOCKER_DEFAULT_PLATFORM", "linux/arm64")

		if got := frozen.effectiveHost(); got != "tcp://first-host:2375" {
			t.Errorf("effectiveHost() = %q, want first-host", got)
		}
		if got := frozen.effectiveContext(); got != "first-context" {
			t.Errorf("effectiveContext() = %q, want first-context", got)
		}
		if got := frozen.effectiveConfigDir(); got != "/first/config" {
			t.Errorf("effectiveConfigDir() = %q, want /first/config", got)
		}
		if got := frozen.effectiveDefaultPlatform(); got != "linux/amd64" {
			t.Errorf("effectiveDefaultPlatform() = %q, want linux/amd64", got)
		}
	})
}

func TestDockerInspectResolvesAliasesAfterNetworkModeFallback(t *testing.T) {
	t.Parallel()
	data := []byte(`[{
		"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"},
		"NetworkSettings":{"Networks":{"test-net":{
			"Aliases":["myctr","db"],"DNSNames":["myctr","db","abc123"]
		}}}
	}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.networkMode != "test-net" {
		t.Fatalf("networkMode = %q, want test-net from the network map", info.networkMode)
	}
	want := []string{"abc123", "db", "myctr"}
	if !slices.Equal(info.networkAliases, want) {
		t.Errorf("networkAliases = %v, want sorted and deduplicated %v", info.networkAliases, want)
	}
	if got := info.networkAliasMap["test-net"]; !slices.Equal(got, want) {
		t.Errorf("networkAliasMap[test-net] = %v, want %v", got, want)
	}
}

func TestDockerInspectPortOrderIsDeterministic(t *testing.T) {
	t.Parallel()
	data := []byte(`[{
		"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"},
		"NetworkSettings":{"Ports":{
			"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"18080"}],
			"6379/tcp":[{"HostIp":"127.0.0.1","HostPort":"16379"}],
			"53/udp":[{"HostIp":"127.0.0.1","HostPort":"1053"}]
		}}
	}]`)
	var first []int
	for i := 0; i < 20; i++ {
		info, err := (dockerEngine{}).parseInspect(data, "myctr")
		if err != nil {
			t.Fatalf("parseInspect: %v", err)
		}
		ports := make([]int, 0, len(info.bound))
		for _, b := range info.bound {
			ports = append(ports, b.containerPort)
		}
		if i == 0 {
			first = ports
			if want := []int{53, 6379, 8080}; !slices.Equal(ports, want) {
				t.Fatalf("port order = %v, want %v", ports, want)
			}
			continue
		}
		if !slices.Equal(ports, first) {
			t.Fatalf("port order changed between parses: %v then %v", first, ports)
		}
	}
}

func TestDockerInspectRejectsOutOfRangeHostPort(t *testing.T) {
	t.Parallel()
	data := []byte(`[{
		"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"},
		"NetworkSettings":{"Ports":{"6379/tcp":[
			{"HostIp":"127.0.0.1","HostPort":"49153"},
			{"HostIp":"127.0.0.1","HostPort":"70000"},
			{"HostIp":"127.0.0.1","HostPort":"0"},
			{"HostIp":"127.0.0.1","HostPort":"-1"},
			{"HostIp":"127.0.0.1","HostPort":"abc"},
			{"HostIp":"127.0.0.1","HostPort":""}
		]}}
	}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if len(info.bound) != 1 {
		t.Fatalf("bound = %+v, want only the valid host-port binding", info.bound)
	}
	if info.bound[0].hostPort != 49153 {
		t.Errorf("hostPort = %d, want 49153", info.bound[0].hostPort)
	}
}

func TestDockerInspectRejectsNegativeShmSize(t *testing.T) {
	t.Parallel()
	data := []byte(`[{
		"Id":"` + dockerFixtureID + `","Name":"/myctr","State":{"Status":"running"},
		"HostConfig":{"ShmSize":-1}
	}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if info.runOptions.shmSizeReported || info.runOptions.shmSizeBytes != 0 {
		t.Errorf("shm size = %d reported=%t, want unreported for a negative value",
			info.runOptions.shmSizeBytes, info.runOptions.shmSizeReported)
	}
}

func TestDockerParseImageIdentityRejectsNullInspectEntry(t *testing.T) {
	t.Parallel()
	for _, data := range []string{`null`, `[null]`} {
		lookup := (dockerEngine{}).parseImageIdentity([]byte(data), "redis:7-alpine", "")
		if lookup.availability != imageUnreadable {
			t.Errorf("parseImageIdentity(%q) availability = %v, want unreadable", data, lookup.availability)
		}
	}
}

func TestDockerImageIdentityNormalizesRegistryCase(t *testing.T) {
	t.Parallel()
	digest := "sha256:" + strings.Repeat("b", 64)
	data := []byte(`[{"Id":"sha256:` + strings.Repeat("a", 64) + `","RepoDigests":["ghcr.io/owner/repo@` + digest + `"]}]`)
	lookup := (dockerEngine{}).parseImageIdentity(data, "GHCR.IO/owner/repo:v1", "")
	if !lookup.found() {
		t.Fatal("image record was reported absent")
	}
	if !lookup.identity.pinned {
		t.Fatalf("identity = %+v, want a digest-pinned identity", lookup.identity)
	}
	if !strings.EqualFold(lookup.identity.digest, digest) {
		t.Errorf("digest = %q, want %q", lookup.identity.digest, digest)
	}
	if lookup.identity.repository != "ghcr.io/owner/repo" {
		t.Errorf("repository = %q, want ghcr.io/owner/repo", lookup.identity.repository)
	}
}

type networkInspectBlockingRunner struct {
	calls []string
}

func (r *networkInspectBlockingRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, strings.Join(args, " "))
	if len(args) > 0 && args[0] == "network" {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	return []byte("ok"), nil, nil
}

func TestInspectDockerNetworkHonorsQueryTimeout(t *testing.T) {
	t.Parallel()
	runner := &networkInspectBlockingRunner{}
	cfg := &config{
		network:      "test-net",
		queryTimeout: 10 * time.Millisecond,
		runner:       runner,
		eng:          dockerEngine{},
	}
	_, err := inspectDockerNetwork(context.Background(), cfg)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inspectDockerNetwork error = %v, want a deadline error", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %v, want only the timed-out network inspect", runner.calls)
	}
}
