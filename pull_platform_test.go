package container

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestEnsureImagePassesPlatformToPull(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = true
	cfg := &config{runner: f, eng: dockerEngine{}, pullPolicy: PullAlways, platform: "linux/amd64", name: "myctr"}
	if err := cfg.ensureImage(context.Background(), "redis:7-alpine"); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	var pullArgs []string
	for _, c := range f.calls {
		if len(c) > 0 && c[0] == "pull" {
			pullArgs = c
		}
	}
	if pullArgs == nil {
		t.Fatal("no pull call")
	}
	joined := strings.Join(pullArgs, " ")
	if !strings.Contains(joined, "--platform linux/amd64") {
		t.Errorf("pull args missing platform: %v", pullArgs)
	}
}

func TestEnsureImagePassesPlatformToInspect(t *testing.T) {
	t.Parallel()
	f := newDockerTestRunner()
	f.imagePresent = true
	cfg := &config{runner: f, eng: dockerEngine{}, pullPolicy: PullNever, platform: "linux/amd64", name: "myctr"}
	if _, err := imageExists(context.Background(), f, dockerEngine{}, "redis:7-alpine", "linux/amd64"); err != nil {
		t.Fatalf("imageExists: %v", err)
	}
	found := false
	for _, c := range f.calls {
		if len(c) > 1 && c[0] == "image" && c[1] == "inspect" {
			if strings.Contains(strings.Join(c, " "), "--platform linux/amd64") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("inspect missing platform: %v", f.calls)
	}
	_ = cfg
}

func TestPullNeverWithPlatformReportsMissing(t *testing.T) {
	f := newDockerTestRunner()
	f.imagePresent = false
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPullPolicy(PullNever), WithPlatform("linux/amd64"),
		withRunner(f), withEngine(dockerEngine{}))
	if !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("error = %v, want ErrImageNotFound", err)
	}
	if !strings.Contains(err.Error(), "linux/amd64") {
		t.Errorf("error %v does not mention platform", err)
	}
	if f.callWith("run") != nil {
		t.Error("run was called despite missing image")
	}
}

func TestPlatformEmptyPreservesCallCounts(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(f), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	_ = ctr
	// image inspect + run, no platform flags.
	for _, c := range f.calls {
		for _, a := range c {
			if a == "--platform" {
				t.Fatalf("unexpected --platform in %v", c)
			}
		}
	}
}

func hasPlatformArg(args []string, platform string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--platform" && args[i+1] == platform {
			return true
		}
	}
	return false
}

func TestRunResolvesDefaultPlatformForInspectPullAndRun(t *testing.T) {
	t.Setenv(defaultPlatformEnv, "linux/arm64")
	f := newTestRunner()
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPullPolicy(PullMissing), withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}

	var inspect, pull, run []string
	for _, call := range f.calls {
		switch {
		case len(call) >= 2 && call[0] == "image" && call[1] == "inspect":
			inspect = call
		case len(call) >= 2 && call[0] == "image" && call[1] == "pull":
			pull = call
		case len(call) > 0 && call[0] == "run":
			run = call
		}
	}
	if inspect == nil || pull == nil || run == nil {
		t.Fatalf("inspect/pull/run calls missing: %v", f.calls)
	}
	// Apple image inspect has no --platform option; imageExists receives the
	// effective platform and applies it while parsing returned variants.
	if hasPlatformArg(inspect, "linux/arm64") {
		t.Fatalf("Apple image inspect unexpectedly used --platform: %v", inspect)
	}
	if !hasPlatformArg(pull, "linux/arm64") || !hasPlatformArg(run, "linux/arm64") {
		t.Fatalf("effective platform missing from pull/run: %v", f.calls)
	}
}

func TestApplePlatformNormalizationPreservesPullSelector(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = false
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPlatform("linux/aarch64"), withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.pullCalls != 1 {
		t.Fatalf("pulls = %d, want 1", f.pullCalls)
	}
	var pull []string
	for _, call := range f.calls {
		if len(call) >= 2 && call[0] == "image" && call[1] == "pull" {
			pull = call
		}
	}
	if !hasPlatformArg(pull, "linux/aarch64") {
		t.Errorf("pull did not retain caller platform: %v", f.calls)
	}
	if !hasPlatformArg(f.callWith("run"), "linux/aarch64") {
		t.Errorf("run did not retain caller platform: %v", f.calls)
	}
}

func TestExplicitPlatformOverridesDefaultPlatform(t *testing.T) {
	t.Setenv(defaultPlatformEnv, "linux/arm64")
	f := newTestRunner()
	f.imagePresent = true
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPlatform("linux/amd64"), withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, call := range f.calls {
		if hasPlatformArg(call, "linux/arm64") {
			t.Fatalf("default platform overrode explicit platform: %v", call)
		}
	}
	if !hasPlatformArg(f.callWith("run"), "linux/amd64") {
		t.Fatalf("run args do not use explicit platform: %v", f.callWith("run"))
	}
}

func TestPullWithResolvesDefaultPlatform(t *testing.T) {
	t.Setenv(defaultPlatformEnv, "linux/arm64")
	f := newTestRunner()
	if err := pullWith(context.Background(), f, appleEngine{}, "redis:7-alpine"); err != nil {
		t.Fatalf("pullWith: %v", err)
	}
	var pull []string
	for _, call := range f.calls {
		if len(call) >= 2 && call[0] == "image" && call[1] == "pull" {
			pull = call
		}
	}
	if f.pullCalls != 1 || !hasPlatformArg(pull, "linux/arm64") {
		t.Fatalf("pull did not use effective platform: calls=%v", f.calls)
	}
}

func TestPullWithAppliesAppleCapabilityValidation(t *testing.T) {
	for _, platform := range []string{"linux", "windows/amd64", "linux/arm64/v7"} {
		t.Run(platform, func(t *testing.T) {
			t.Setenv(defaultPlatformEnv, platform)
			f := newTestRunner()
			err := pullWith(context.Background(), f, appleEngine{}, "redis:7-alpine")
			if err == nil {
				t.Fatalf("pullWith accepted Apple default platform %q", platform)
			}
			if len(f.calls) != 0 {
				t.Fatalf("invalid Apple default reached CLI: %v", f.calls)
			}
		})
	}
}

func TestExplicitPlatformIgnoresInvalidAppleDefault(t *testing.T) {
	t.Setenv(defaultPlatformEnv, "not-a-platform")
	f := newTestRunner()
	f.imagePresent = true
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPlatform("linux/amd64"), withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("explicit platform should take precedence over invalid default: %v", err)
	}
}

func TestDockerIgnoresAppleDefaultPlatform(t *testing.T) {
	t.Setenv(defaultPlatformEnv, "linux/arm64")
	f := newTestRunner()
	f.imagePresent = true
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(f), withEngine(dockerEngine{})); err != nil {
		t.Fatalf("Docker unexpectedly consumed Apple default platform: %v", err)
	}
	for _, call := range f.calls {
		if hasPlatformArg(call, "linux/arm64") {
			t.Fatalf("Docker unexpectedly used Apple default platform: %v", call)
		}
	}
}

func TestDockerKeepsBarePlatformCompatible(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = true
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPlatform("linux"), withRunner(f), withEngine(dockerEngine{})); err != nil {
		t.Fatalf("Docker rejected bare platform: %v", err)
	}
	if !hasPlatformArg(f.callWith("run"), "linux") {
		t.Fatalf("run args missing bare platform: %v", f.callWith("run"))
	}
}

func TestDockerKeepsGenericVariantPlatforms(t *testing.T) {
	for _, platform := range []string{"linux/arm64/v7", "linux/amd64/v2", "linux/unknown"} {
		t.Run(platform, func(t *testing.T) {
			f := newTestRunner()
			f.imagePresent = true
			if _, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), WithPlatform(platform), withRunner(f), withEngine(dockerEngine{})); err != nil {
				t.Fatalf("Docker rejected generic platform %q: %v", platform, err)
			}
			if !hasPlatformArg(f.callWith("run"), platform) {
				t.Fatalf("run args missing platform %q: %v", platform, f.callWith("run"))
			}
		})
	}
}

func TestAppleParseImageIdentityPlatform(t *testing.T) {
	t.Parallel()
	data := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":"linux","architecture":"arm64"}}]}]`, testImageIdentityOld, testImageIdentityNew))
	for _, tc := range []struct {
		platform  string
		wantLocal bool
	}{
		{platform: "linux/arm64", wantLocal: true},
		{platform: "linux/amd64", wantLocal: false},
		{platform: "linux", wantLocal: true},
		{platform: "darwin", wantLocal: false},
		{platform: "", wantLocal: true},
	} {
		lookup := (appleEngine{}).parseImageIdentity(data, "", tc.platform)
		if !lookup.found() {
			t.Fatalf("platform %q: parser must report a record for a non-empty inspect", tc.platform)
		}
		if gotLocal := lookup.availability != imageNotLocal; gotLocal != tc.wantLocal {
			t.Errorf("platform %q local = %v, want %v (availability=%v)", tc.platform, gotLocal, tc.wantLocal, lookup.availability)
		}
	}
}

func TestApplePlatformVariantMatchingNormalizesAliases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		actual    string
		requested string
	}{
		{name: "aarch64 to arm64", actual: "linux/aarch64", requested: "linux/arm64"},
		{name: "arm64 nil to v8", actual: "linux/arm64", requested: "linux/arm64/v8"},
		{name: "armhf default to arm v7", actual: "linux/arm/v7", requested: "linux/armhf"},
		{name: "armel default to v6", actual: "linux/armel/v6", requested: "linux/armel"},
		{name: "amd64 v1 to amd64", actual: "linux/x86_64/v1", requested: "linux/amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := strings.Split(tc.actual, "/")
			variant := ""
			if len(parts) == 3 {
				variant = fmt.Sprintf(`,"variant":%q`, parts[2])
			}
			data := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":%q,"architecture":%q%s}}]}]`, testImageIdentityOld, testImageIdentityNew, parts[0], parts[1], variant))
			lookup := (appleEngine{}).parseImageIdentity(data, "", tc.requested)
			if !lookup.found() {
				t.Fatalf("platform %q: parser must report a record", tc.requested)
			}
			if lookup.availability == imageNotLocal {
				t.Fatalf("platform %q did not match inspected %q", tc.requested, tc.actual)
			}
		})
	}
}

func TestAppleParseImageIdentityVariantMismatch(t *testing.T) {
	t.Parallel()
	// Variant-less image must not satisfy a variant-pinned request.
	data := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":"linux","architecture":"arm"}}]}]`, testImageIdentityOld, testImageIdentityNew))
	lookup := (appleEngine{}).parseImageIdentity(data, "", "linux/arm/v7")
	if !lookup.found() {
		t.Fatal("variant-less arm inspect must report a record")
	}
	if lookup.availability != imageNotLocal {
		t.Error("variant-less arm must not match linux/arm/v7")
	}
	dataV7 := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":"linux","architecture":"arm","variant":"v7"}}]}]`, testImageIdentityOld, testImageIdentityNew))
	lookup = (appleEngine{}).parseImageIdentity(dataV7, "", "linux/arm/v7")
	if !lookup.found() || lookup.availability == imageNotLocal {
		t.Error("v7 must match linux/arm/v7")
	}
}

func TestAppleBareArmelSelectorDefaultsToV6(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		selector  string
		actual    string
		wantMatch bool
	}{
		{name: "armel matches arm v6", selector: "linux/armel", actual: "linux/arm/v6", wantMatch: true},
		{name: "armel matches explicit armel v6", selector: "linux/armel", actual: "linux/armel/v6", wantMatch: true},
		{name: "armel does not match arm v7", selector: "linux/armel", actual: "linux/arm/v7"},
		{name: "arm still defaults to v7", selector: "linux/arm", actual: "linux/arm/v7", wantMatch: true},
		{name: "armhf still defaults to v7", selector: "linux/armhf", actual: "linux/arm/v7", wantMatch: true},
		{name: "armhf does not match arm v6", selector: "linux/armhf", actual: "linux/arm/v6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := strings.Split(tc.actual, "/")
			data := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":%q,"architecture":%q,"variant":%q}}]}]`, testImageIdentityOld, testImageIdentityNew, parts[0], parts[1], parts[2]))
			lookup := (appleEngine{}).parseImageIdentity(data, "", tc.selector)
			if !lookup.found() {
				t.Fatalf("parseImageIdentity(%q) against %q reported no record", tc.selector, tc.actual)
			}
			if got := lookup.availability != imageNotLocal; got != tc.wantMatch {
				t.Errorf("parseImageIdentity(%q) against %q match = %v, want %v", tc.selector, tc.actual, got, tc.wantMatch)
			}
		})
	}

	want, ok := parseApplePlatformSelector("linux/armel")
	explicit, explicitOK := parseApplePlatformSelector("linux/armel/v6")
	if !ok || !explicitOK || want != explicit || want.variant != "v6" {
		t.Errorf("bare armel = %+v (ok=%v), want same as explicit v6 %+v (ok=%v)", want, ok, explicit, explicitOK)
	}
	for _, selector := range []string{"linux/arm", "linux/armhf"} {
		got, ok := parseApplePlatformSelector(selector)
		if !ok || got.variant != "v7" {
			t.Errorf("%s = %+v (ok=%v), want variant v7", selector, got, ok)
		}
	}
}

func TestAppleParseImageIdentityNotLocalReasons(t *testing.T) {
	t.Parallel()
	// An old ID-only record proves local content but not an addressable
	// platform variant.
	idOnly := []byte(fmt.Sprintf(`[{"id":%q,"configuration":{"name":"redis:7-alpine"}}]`, strings.Repeat("a", 64)))
	lookup := (appleEngine{}).parseImageIdentity(idOnly, "redis:7-alpine", "linux/arm64")
	if lookup.availability != imageNotLocal {
		t.Fatalf("id-only availability = %v, want not local", lookup.availability)
	}
	if want := "Apple image inspect has no platform variant metadata"; lookup.reason != want {
		t.Errorf("id-only reason = %q, want %q", lookup.reason, want)
	}

	// A variant list without the requested platform cannot satisfy the
	// request even when the root descriptor is known.
	variantless := []byte(fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":"linux","architecture":"arm"}}]}]`, testImageIdentityOld, testImageIdentityNew))
	lookup = (appleEngine{}).parseImageIdentity(variantless, "", "linux/arm/v7")
	if lookup.availability != imageNotLocal {
		t.Fatalf("variantless availability = %v, want not local", lookup.availability)
	}
	if want := "Apple image inspect has no complete matching platform variant"; lookup.reason != want {
		t.Errorf("variantless reason = %q, want %q", lookup.reason, want)
	}
}

func TestImageExistsRejectsUnreadableInspectOutput(t *testing.T) {
	t.Parallel()
	for _, eng := range []engine{appleEngine{}, dockerEngine{}} {
		t.Run(eng.name(), func(t *testing.T) {
			runner := &contextRaceRunner{stdout: []byte("{not json")}
			exists, err := imageExists(context.Background(), runner, eng, "redis:7-alpine", "")
			if err != nil {
				t.Fatalf("imageExists: %v", err)
			}
			if exists {
				t.Fatal("imageExists = true for unreadable inspect output")
			}
		})
	}
}

// TestImageExistsReportsAvailabilityStates pins how each lookup availability
// maps to imageExists. A known-different identity still proves the reference
// is present; an unreadable payload and a not-local variant do not.
func TestImageExistsReportsAvailabilityStates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		eng      engine
		image    string
		platform string
		stdout   string
		want     bool
	}{
		{
			name:   "available",
			eng:    dockerEngine{},
			image:  "redis:7-alpine",
			stdout: `[{"Id":"` + testImageIdentityOld + `","RepoDigests":["docker.io/library/redis@` + testImageIdentityNew + `"]}]`,
			want:   true,
		},
		{
			name:   "mismatch",
			eng:    dockerEngine{},
			image:  testImageIdentityOld,
			stdout: `[{"Id":"` + testImageIdentityNew + `"}]`,
			want:   true,
		},
		{
			name:     "not local",
			eng:      appleEngine{},
			image:    "redis:7-alpine",
			platform: "linux/arm/v7",
			stdout:   fmt.Sprintf(`[{"configuration":{"descriptor":{"digest":%q}},"variants":[{"digest":%q,"platform":{"os":"linux","architecture":"arm"}}]}]`, testImageIdentityOld, testImageIdentityNew),
			want:     false,
		},
		{
			name:   "unreadable",
			eng:    dockerEngine{},
			image:  "redis:7-alpine",
			stdout: `{not json`,
			want:   false,
		},
		{
			name:   "absent",
			eng:    dockerEngine{},
			image:  "redis:7-alpine",
			stdout: `[]`,
			want:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &contextRaceRunner{stdout: []byte(tc.stdout)}
			got, err := imageExists(context.Background(), runner, tc.eng, tc.image, tc.platform)
			if err != nil {
				t.Fatalf("imageExists: %v", err)
			}
			if got != tc.want {
				t.Errorf("imageExists = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppleParseImageIdentityRejectsNullInspectEntry(t *testing.T) {
	t.Parallel()
	for _, data := range []string{`null`, `[null]`} {
		lookup := (appleEngine{}).parseImageIdentity([]byte(data), "redis:7-alpine", "")
		if lookup.availability != imageUnreadable {
			t.Errorf("parseImageIdentity(%q) availability = %v, want unreadable", data, lookup.availability)
		}
	}
}
