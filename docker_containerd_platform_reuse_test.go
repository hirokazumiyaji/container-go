package container

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

const (
	issue447IndexDigest      = "sha256:7f7d30b7fdd09467bac58198a1f166dd69789d348d4fe859cccb20e0cf287fbe"
	issue447ManifestDigest   = "sha256:52d1ea8a654b10f06af3ecda4e9dbcd035c7868b5c49ee7975de917f81de13db"
	issue447ContainerID      = "cff03299c6c60487636eca3c7e27190555b1d6c18bbe89e6f70394d007a897c9"
	issue447ImageInspect     = "testdata/docker_image_inspect_platform_linux_arm64.json"
	issue447ContainerInspect = "testdata/docker_inspect_containerd_platform_linux_arm64.json"
	issue447NoVariantInspect = "testdata/docker_inspect_containerd_platform_linux_arm64_no_variant.json"
)

func readDockerContainerdPlatformFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDockerContainerdPlatformInspectDescriptorRegression(t *testing.T) {
	t.Parallel()
	data := readDockerContainerdPlatformFixture(t, issue447ContainerInspect)
	info, err := (dockerEngine{}).parseInspect(data, "issue447-probe2")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if got, want := info.platform, "linux/arm64/v8"; got != want {
		t.Fatalf("platform = %q, want %q from ImageManifestDescriptor.platform", got, want)
	}
	if !info.platformMeta.valid || !info.platformMeta.osSet || !info.platformMeta.archSet || !info.platformMeta.variantSet {
		t.Fatalf("platformMeta = %+v, want os/arch/variant reported", info.platformMeta)
	}
	if !enginePlatformCompatible(dockerEngine{}, "linux/arm64", info) {
		t.Fatal("architecture selector was rejected against ImageManifestDescriptor.platform")
	}
	if !enginePlatformCompatible(dockerEngine{}, "linux/arm64/v8", info) {
		t.Fatal("variant selector was rejected against ImageManifestDescriptor.platform")
	}
	if enginePlatformCompatible(dockerEngine{}, "linux/amd64", info) {
		t.Fatal("different architecture was accepted")
	}
	if got, want := info.imageID, issue447IndexDigest; got != want {
		t.Errorf("imageID = %q, want container index digest %q", got, want)
	}
	if got, want := info.image, "redis:7-alpine@"+issue447IndexDigest; got != want {
		t.Errorf("image = %q, want pinned reference %q", got, want)
	}
	if got := info.imageDigest; got != issue447IndexDigest {
		t.Errorf("imageDigest = %q, want %q", got, issue447IndexDigest)
	}
}

func TestDockerContainerdPlatformImageIdentityRegression(t *testing.T) {
	t.Parallel()
	imageData := readDockerContainerdPlatformFixture(t, issue447ImageInspect)
	lookup := (dockerEngine{}).parseImageIdentity(imageData, "redis:7-alpine", "linux/arm64")
	if !lookup.found() || lookup.availability != imageAvailable {
		t.Fatalf("lookup = %+v, found = %v, want available", lookup, lookup.found())
	}
	identity := lookup.identity
	if !identity.pinned {
		t.Fatalf("identity = %+v, want pinned", identity)
	}
	if identity.rootDigest != issue447IndexDigest || identity.digest != issue447IndexDigest {
		t.Fatalf("identity = %+v, want index digest %q", identity, issue447IndexDigest)
	}
	if identity.reference != "redis:7-alpine@"+issue447IndexDigest {
		t.Fatalf("reference = %q, want pinned index reference", identity.reference)
	}
	if identity.id != issue447ManifestDigest {
		t.Fatalf("id = %q, want platform manifest digest %q", identity.id, issue447ManifestDigest)
	}

	containerData := readDockerContainerdPlatformFixture(t, issue447ContainerInspect)
	info, err := (dockerEngine{}).parseInspect(containerData, "issue447-probe2")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	actual := imageFromInfo(info)
	if !requestedImageIdentitiesCompatible(identity, actual) {
		t.Fatalf("platform inspect identity %+v is incompatible with container identity %+v", identity, actual)
	}

	otherRoot := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other := actual
	other.digest = otherRoot
	other.rootDigest = otherRoot
	other.reference = "redis:7-alpine@" + otherRoot
	if requestedImageIdentitiesCompatible(identity, other) {
		t.Fatal("different index digest was accepted for a platform-selected image")
	}
	otherPlatform := actual
	otherPlatform.platform = "linux/amd64"
	if requestedImageIdentitiesCompatible(identity, otherPlatform) {
		t.Fatal("different container platform was accepted")
	}
}

func TestDockerContainerdPlatformLegacyFallbackRegression(t *testing.T) {
	t.Parallel()
	data := []byte(`[{"Id":"` + strings.Repeat("a", 64) + `","Name":"/myctr","Platform":"linux/arm64","State":{"Status":"running"}}]`)
	info, err := (dockerEngine{}).parseInspect(data, "myctr")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if got, want := info.platform, "linux/arm64"; got != want {
		t.Fatalf("platform = %q, want fallback %q", got, want)
	}
	if !enginePlatformCompatible(dockerEngine{}, "linux/arm64", info) {
		t.Fatal("fallback Platform field was not used")
	}
}

type dockerContainerdPlatformReuseFixtureRunner struct {
	*fakeRunner
	mu           sync.Mutex
	imageJSON    []byte
	containerRaw []byte
	name         string
	created      bool
	labels       map[string]string
	runImage     string
	runCalls     int
}

func newDockerContainerdPlatformReuseRunner(t *testing.T, name string) *dockerContainerdPlatformReuseFixtureRunner {
	return newDockerContainerdPlatformReuseRunnerWithContainer(t, name, issue447ContainerInspect)
}

func newDockerContainerdPlatformReuseRunnerWithContainer(t *testing.T, name, containerFixture string) *dockerContainerdPlatformReuseFixtureRunner {
	t.Helper()
	return &dockerContainerdPlatformReuseFixtureRunner{
		fakeRunner:   newDockerTestRunner(),
		imageJSON:    readDockerContainerdPlatformFixture(t, issue447ImageInspect),
		containerRaw: readDockerContainerdPlatformFixture(t, containerFixture),
		name:         name,
	}
}

func (r *dockerContainerdPlatformReuseFixtureRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case len(args) >= 2 && args[0] == "image" && args[1] == "inspect":
		return append([]byte(nil), r.imageJSON...), nil, nil
	case args[0] == "run":
		r.runCalls++
		r.runImage = args[len(args)-1]
		labels := map[string]string{}
		for i, arg := range args {
			if arg == "--label" && i+1 < len(args) {
				if key, value, ok := strings.Cut(args[i+1], "="); ok {
					labels[key] = value
				}
			}
		}
		r.labels = labels
		r.created = true
		return []byte(issue447ContainerID + "\n"), nil, nil
	case args[0] == "inspect":
		if !r.created {
			return nil, nil, &cli.CLIError{
				Binary:   "docker",
				Args:     args,
				ExitCode: 1,
				Stderr:   "Error response from daemon: No such container: " + args[len(args)-1],
			}
		}
		data, err := r.containerJSON()
		if err != nil {
			return nil, nil, err
		}
		return data, nil, nil
	default:
		return r.fakeRunner.Run(context.Background(), args...)
	}
}

func (r *dockerContainerdPlatformReuseFixtureRunner) containerJSON() ([]byte, error) {
	var entries []map[string]any
	if err := json.Unmarshal(r.containerRaw, &entries); err != nil {
		return nil, err
	}
	entry := entries[0]
	entry["Id"] = issue447ContainerID
	entry["Name"] = "/" + r.name
	entry["Image"] = issue447IndexDigest
	entry["Platform"] = "linux"
	state, ok := entry["State"].(map[string]any)
	if !ok {
		state = map[string]any{}
		entry["State"] = state
	}
	state["Status"] = "running"
	state["Running"] = true
	config, ok := entry["Config"].(map[string]any)
	if !ok {
		config = map[string]any{}
		entry["Config"] = config
	}
	config["Image"] = r.runImage
	config["Labels"] = r.labels
	return json.Marshal(entries)
}

func TestDockerContainerdPlatformReuseCreateRegression(t *testing.T) {
	r := newDockerContainerdPlatformReuseRunner(t, "issue447-probe2")
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/arm64"),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if !ctr.reused {
		t.Fatal("handle is not a reuse handle")
	}
	if r.runCalls != 1 {
		t.Fatalf("run calls = %d, want 1", r.runCalls)
	}
	if want := "redis:7-alpine@" + issue447IndexDigest; r.runImage != want {
		t.Fatalf("run image = %q, want pinned index reference %q", r.runImage, want)
	}
	info, err := ctr.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if got, want := info.Platform(), "linux/arm64/v8"; got != want {
		t.Fatalf("Inspect().Platform() = %q, want %q", got, want)
	}

	attached, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/arm64"),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if !attached.reused || r.runCalls != 1 {
		t.Fatalf("second Run created a container: reused=%v run calls=%d", attached.reused, r.runCalls)
	}
}

func TestDockerContainerdPlatformReuseMismatchRegression(t *testing.T) {
	r := newDockerContainerdPlatformReuseRunner(t, "issue447-probe2")
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/arm64"),
		withRunner(r), withEngine(dockerEngine{})); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/amd64"),
		withRunner(r), withEngine(dockerEngine{}))
	if !errors.Is(err, ErrReuseMismatch) {
		t.Fatalf("error = %v, want ErrReuseMismatch", err)
	}
	if r.runCalls != 1 {
		t.Fatalf("run calls = %d, want existing container reused or rejected without create", r.runCalls)
	}
}

func TestDockerContainerdPlatformReuseArm64DefaultVariantRegression(t *testing.T) {
	r := newDockerContainerdPlatformReuseRunnerWithContainer(t, "issue447-probe2", issue447NoVariantInspect)
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/arm64/v8"),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if r.runCalls != 1 {
		t.Fatalf("run calls = %d, want 1", r.runCalls)
	}
	info, err := ctr.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if got, want := info.Platform(), "linux/arm64/v8"; got != want {
		t.Fatalf("Inspect().Platform() = %q, want normalized arm64 default %q", got, want)
	}
	parsed, err := (dockerEngine{}).parseInspect(readDockerContainerdPlatformFixture(t, issue447NoVariantInspect), "issue447-probe2")
	if err != nil {
		t.Fatalf("parseInspect: %v", err)
	}
	if enginePlatformCompatible(dockerEngine{}, "linux/arm64/v7", parsed) {
		t.Fatal("missing descriptor variant was treated as an arbitrary arm64 variant")
	}

	attached, err := Run(context.Background(), "redis:7-alpine",
		WithName("issue447-probe2"), WithReuse(), WithPlatform("linux/arm64/v8"),
		withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if !attached.reused || r.runCalls != 1 {
		t.Fatalf("second Run created a container: reused=%v run calls=%d", attached.reused, r.runCalls)
	}
}
