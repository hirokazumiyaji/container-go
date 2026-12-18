package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

const defaultTestDockerVersion = `{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0","Os":"linux"}}`

// cpRunner serves container-to-stdout tar archives for copy-out tests.
type cpRunner struct {
	*fakeRunner
	fileContent   string
	tarStream     []byte
	containerID   string
	versionOutput string
	versionErr    error
}

func (c *cpRunner) isContainerSpec(arg string) bool {
	id := c.containerID
	if id == "" {
		id = strings.Repeat("a", 64)
	}
	return strings.HasPrefix(arg, id+":/")
}

func (c *cpRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "version" {
		c.mu.Lock()
		c.calls = append(c.calls, args)
		c.mu.Unlock()
		if c.versionErr != nil {
			return nil, nil, c.versionErr
		}
		output := c.versionOutput
		if output == "" {
			output = defaultTestDockerVersion
		}
		return []byte(output), nil, nil
	}
	if args[0] == "cp" {
		c.mu.Lock()
		c.calls = append(c.calls, args)
		c.mu.Unlock()
		if c.failPrefix == "cp" {
			return nil, nil, &cli.CLIError{Args: args, ExitCode: 1, Stderr: "injected failure"}
		}
		// A container spec (id:/path) is not a host path. Match the
		// known container ID rather than looking for a colon, since a
		// Windows host path can also contain a drive-letter colon.
		if len(args) >= 3 && c.isContainerSpec(args[1]) && args[2] == "-" {
			archive, err := c.tarOutput()
			if err != nil {
				return nil, nil, err
			}
			return archive, nil, nil
		}
		return nil, nil, nil
	}
	return c.fakeRunner.Run(ctx, args...)
}

func (c *cpRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	out, errOut, err := c.Run(ctx, args...)
	return writeTestRunnerOutput(stdout, stderr, out, errOut, err)
}

func (c *cpRunner) setBinary(b string) { //nolint:unparam // satisfies the runner capability; the test always pins docker
	if c != nil && c.fakeRunner != nil {
		c.binary = b
	}
}

func runCopyDockerTestContainer(t *testing.T, f cli.Runner) *Container {
	t.Helper()
	if cr, ok := f.(interface{ setBinary(string) }); ok {
		cr.setBinary("docker")
	}
	if fr, ok := f.(*fakeRunner); ok {
		fr.binary = "docker"
	}
	return runTestContainer(t, f, withEngine(dockerEngine{}))
}

func skipIfCopyFileOpenUnsupported(t *testing.T) {
	t.Helper()
	if err := checkCopyFileOpenCapability(); err != nil {
		t.Skipf("copy-out is not supported on this host: %v", err)
	}
}

// copyStagingTestRoot redirects copy staging to a per-test cache base on
// platforms that honor an environment override and returns the verified
// staging root either way.
func copyStagingTestRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, "Library"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
	} else if runtime.GOOS != "windows" {
		// LocalAppData on Windows is resolved through KnownFolderPath,
		// which ignores environment overrides.
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
	}
	root, _, err := prepareCopyStagingRoot()
	if err != nil {
		t.Fatalf("prepareCopyStagingRoot: %v", err)
	}
	return root
}

func copyStagingEntryCount(t *testing.T, root string) int {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read staging root %q: %v", root, err)
	}
	return len(entries)
}

func TestCopyFileFromContainerRejectsAppleBackendBeforeCLI(t *testing.T) {
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	f := &cpRunner{fakeRunner: newTestRunner(), fileContent: "must not be copied"}
	ctr := runTestContainer(t, f)

	_, err := ctr.CopyFileFromContainer(context.Background(), "/out/result.txt")
	if !errors.Is(err, ErrCopyFileFromContainerUnsupported) {
		t.Fatalf("error = %v, want ErrCopyFileFromContainerUnsupported", err)
	}
	if call := f.callWith("cp"); call != nil {
		t.Fatalf("Apple copy-out invoked CLI: %v", call)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after Apple copy-out rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsUnsupportedDockerVersionBeforeCopy(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	cases := []struct {
		name   string
		output string
		err    error
	}{
		{
			name:   "client",
			output: `{"Client":{"Version":"29.6.9"},"Server":{"Version":"29.7.0"}}`,
		},
		{
			name:   "server",
			output: `{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.6.9"}}`,
		},
		{
			name:   "client development suffix",
			output: `{"Client":{"Version":"29.7.0-dev"},"Server":{"Version":"29.7.0"}}`,
		},
		{
			name:   "server git describe suffix",
			output: `{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0-10-gdeadbee"}}`,
		},
		{
			name:   "client numeric suffix",
			output: `{"Client":{"Version":"29.7.0-0.1"},"Server":{"Version":"29.7.0"}}`,
		},
		{
			name:   "server empty suffix",
			output: `{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0-"}}`,
		},
		{
			name:   "client unknown build metadata",
			output: `{"Client":{"Version":"29.7.0+garbage"},"Server":{"Version":"29.7.0"}}`,
		},
		{
			name:   "malformed",
			output: `{"Client":{"Version":"29.7.0"}}`,
		},
		{
			name: "probe failure",
			err:  errors.New("version unavailable"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyStagingTestRoot(t)
			before := copyStagingEntryCount(t, root)

			f := &cpRunner{
				fakeRunner:    newTestRunner(),
				versionOutput: tc.output,
				versionErr:    tc.err,
			}
			ctr := runCopyDockerTestContainer(t, f)

			rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/result.txt")
			if rc != nil {
				_ = rc.Close()
				t.Fatal("unsupported Docker version returned a reader")
			}
			if !errors.Is(err, ErrCopyFileFromContainerUnsupported) {
				t.Fatalf("error = %v, want ErrCopyFileFromContainerUnsupported", err)
			}
			if call := f.callWith("cp"); call != nil {
				t.Fatalf("unsupported Docker version invoked copy: %v", call)
			}
			if call := f.callWith("version"); call == nil {
				t.Fatal("Docker version was not checked")
			}
			if after := copyStagingEntryCount(t, root); after != before {
				t.Fatalf("unsupported Docker version left staging entries: %d before, %d after", before, after)
			}
		})
	}
}

func TestCopyFileFromContainerAcceptsMinimumDockerVersion(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	f := &cpRunner{
		fakeRunner:    newTestRunner(),
		fileContent:   "minimum version",
		versionOutput: `{"Client":{"Version":"29.7.0"},"Server":{"Version":"29.7.0"}}`,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/result.txt")
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read copied file: %v", err)
	}
	if string(data) != "minimum version" {
		t.Errorf("copied content = %q", data)
	}
}

func TestCpRunnerRecognizesDriveLikeContainerID(t *testing.T) {
	t.Parallel()
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		containerID: "C",
		fileContent: "copied",
	}
	stdout, _, err := f.Run(context.Background(), "cp", "C:/out/file", "-")
	if err != nil {
		t.Fatalf("cp: %v", err)
	}
	archive, err := singleFileTarArchive("payload", []byte("copied"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stdout, archive) {
		t.Fatalf("cp stdout = %d bytes, want archive of %d bytes", len(stdout), len(archive))
	}
}

func TestCopyToContainerBuildsCpArgs(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	src := filepath.Join(t.TempDir(), "init.sql")
	if err := os.WriteFile(src, []byte("SELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ctr.CopyToContainer(context.Background(), src, "/docker-entrypoint-initdb.d/init.sql"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	call := f.callWith("cp")
	if call == nil {
		t.Fatal("no `cp` call recorded")
	}
	if len(call) != 3 || call[0] != "cp" {
		t.Fatalf("cp args = %v", call)
	}
	if call[1] == src {
		t.Fatal("CLI received the mutable source path")
	}
	if !filepath.IsAbs(call[1]) {
		t.Fatalf("staged source path is not absolute: %q", call[1])
	}
	if got := filepath.Base(call[1]); got != filepath.Base(src) {
		t.Errorf("staged source basename = %q, want %q", got, filepath.Base(src))
	}
	if got, want := call[2], "myctr:/docker-entrypoint-initdb.d/init.sql"; got != want {
		t.Errorf("cp destination = %q, want %q", got, want)
	}
}

func TestCopyToContainerRejectsRelativeContainerPath(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	src := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(src, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ctr.CopyToContainer(context.Background(), src, "relative/path"); err == nil {
		t.Fatal("want error for relative container path")
	}
}

func TestValidateContainerPathRejectsBackslash(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"/out/literal\\name", "/out/dir\\..\\secret"} {
		err := validateContainerPath(p)
		if err == nil || !strings.Contains(err.Error(), "path separator") {
			t.Errorf("validateContainerPath(%q) = %v, want separator error", p, err)
		}
	}
}

func TestCopyToContainerRejectsMissingHostPath(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	err := ctr.CopyToContainer(context.Background(), filepath.Join(t.TempDir(), "nope"), "/x")
	if err == nil {
		t.Fatal("want error for missing host path")
	}
}

func TestCopyFileFromContainerReadsAndCleansUp(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	f := &cpRunner{fakeRunner: newTestRunner(), fileContent: "result data"}
	ctr := runCopyDockerTestContainer(t, f)

	var tmpPath string
	rc, err := ctr.copyFileFromContainer(context.Background(), "/out/result.txt", copyOutHooks{
		openFile: func(dst string) (*os.File, error) {
			tmpPath = dst
			return openCopyFile(dst)
		},
	})
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	data, _ := io.ReadAll(rc)
	if string(data) != "result data" {
		t.Errorf("content = %q", data)
	}

	call := f.callWith("cp")
	if call[1] != strings.Repeat("a", 64)+":/out/result.txt" {
		t.Errorf("cp src = %q", call[1])
	}
	if call[2] != "-" {
		t.Errorf("cp destination = %q, want -", call[2])
	}
	if tmpPath == "" {
		t.Fatal("staging path was not opened")
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Errorf("temp copy %q still exists after Close", tmpPath)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after reader close", after, before)
	}
}

func TestCopyFileFromContainerRejectsFileReplacedBetweenInspectAndOpen(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	f := &cpRunner{fakeRunner: newTestRunner(), fileContent: "inspected"}
	ctr := runCopyDockerTestContainer(t, f)

	// Rename a different regular file over the inspected path before the
	// real no-follow open. On Windows this catches an identity that is
	// resolved from the path after the swap rather than at inspection.
	rc, err := ctr.copyFileFromContainer(context.Background(), "/out/file", copyOutHooks{
		openFile: func(dst string) (*os.File, error) {
			replacement := filepath.Join(filepath.Dir(dst), "replacement")
			if err := os.WriteFile(replacement, []byte("replacement"), 0o600); err != nil {
				return nil, err
			}
			if err := os.Rename(replacement, dst); err != nil {
				return nil, err
			}
			return openCopyFile(dst)
		},
	})
	if rc != nil {
		_ = rc.Close()
		t.Fatal("replaced file returned a reader")
	}
	if !errors.Is(err, errCopyFileFromContainerChanged) {
		t.Fatalf("error = %v, want errCopyFileFromContainerChanged", err)
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Fatalf("error = %v, want ErrCopyFileNotRegular", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after identity mismatch", after, before)
	}
}

func TestCopyFileFromContainerBoundsReadsAfterFileGrowth(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	var dst string
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		fileContent: "initial",
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.copyFileFromContainer(context.Background(), "/out/file", copyOutHooks{
		openFile: func(path string) (*os.File, error) {
			dst = path
			return openCopyFile(path)
		},
	})
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	if dst == "" {
		_ = rc.Close()
		t.Fatal("copy destination was not recorded")
	}
	if err := os.Truncate(dst, MaxCopyFileFromContainerSize+1); err != nil {
		_ = rc.Close()
		t.Fatal(err)
	}
	n, readErr := io.Copy(io.Discard, rc)
	if !errors.Is(readErr, ErrCopyFileFromContainerTooLarge) {
		_ = rc.Close()
		t.Fatalf("read error = %v after %d bytes, want ErrCopyFileFromContainerTooLarge", readErr, n)
	}
	if n != MaxCopyFileFromContainerSize {
		t.Errorf("read %d bytes, want %d before the limit error", n, MaxCopyFileFromContainerSize)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(dst)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging directory remains after reader close: %v", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after reader close", after, before)
	}
}

func TestTempFileReaderRejectsGrowthBeyondLimit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	reader := newTempFileReader(file, func() error { return nil }, "/out/file", 4)
	data, err := io.ReadAll(reader)
	if !errors.Is(err, ErrCopyFileFromContainerTooLarge) {
		t.Fatalf("read error = %v, want ErrCopyFileFromContainerTooLarge", err)
	}
	if !strings.Contains(err.Error(), `"/out/file"`) {
		t.Errorf("read error = %v, want the container path", err)
	}
	if string(data) != "1234" {
		t.Errorf("read = %q, want the first 4 bytes", data)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTempFileReaderReadsAtLimitToEOF(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	reader := newTempFileReader(file, func() error { return nil }, "/out/file", 4)
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(data) != "1234" {
		t.Errorf("read = %q, want all 4 bytes", data)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWithFilesCopiesAfterStart(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	src := filepath.Join(t.TempDir(), "schema.sql")
	if err := os.WriteFile(src, []byte("CREATE TABLE t();"), 0o600); err != nil {
		t.Fatal(err)
	}

	runTestContainer(t, f, WithFiles(File{HostPath: src, ContainerPath: "/init/schema.sql"}))

	call := f.callWith("cp")
	if call == nil || call[2] != "myctr:/init/schema.sql" {
		t.Errorf("cp call = %v", call)
	}
}

func TestWithFilesFailureRollsBack(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	f.failPrefix = "cp"
	src := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(src, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(f), withEngine(appleEngine{}),
		WithFiles(File{HostPath: src, ContainerPath: "/x"}))
	if err == nil {
		t.Fatal("want error when file copy fails")
	}
	if f.callWith("delete") == nil {
		t.Error("rollback delete not issued")
	}
}

func TestCopyFileFromContainerRejectsRootAndDirectory(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runCopyDockerTestContainer(t, f)

	for _, path := range []string{"/", "/etc/", "/foo/bar/"} {
		if _, err := ctr.CopyFileFromContainer(context.Background(), path); err == nil {
			t.Errorf("path %q: want error for root or directory path", path)
		}
	}
}

func TestCopyFileFromContainerUsesCleanPOSIXPathAndFixedDestination(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)

	uid := strings.Repeat("a", 64)
	f := &cpRunner{fakeRunner: newTestRunner(), fileContent: "safe", containerID: uid}
	ctr := runCopyDockerTestContainer(t, f)

	var dst string
	rc, err := ctr.copyFileFromContainer(context.Background(), "/a/b/..", copyOutHooks{
		openFile: func(path string) (*os.File, error) {
			dst = path
			return openCopyFile(path)
		},
	})
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	defer rc.Close()

	call := f.callWith("cp")
	if call == nil {
		t.Fatal("cp call not recorded")
	}
	if call[1] != uid+":/a" {
		t.Errorf("cp source = %q, want cleaned POSIX path", call[1])
	}
	if call[2] != "-" {
		t.Errorf("cp destination = %q, want streaming stdout marker -", call[2])
	}
	if filepath.Base(dst) != "payload" {
		t.Errorf("copy destination = %q, want fixed payload name", dst)
	}
	rel, err := filepath.Rel(root, dst)
	if err != nil {
		t.Fatalf("filepath.Rel: %v", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Errorf("copy destination %q escaped temp root %q", dst, root)
	}
	if filepath.Dir(dst) == root {
		t.Errorf("copy destination %q is not inside a private directory", dst)
	}
}

func TestCopyFileFromContainerRejectsSymlinkWithoutReadingTarget(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "link",
		Typeflag: tar.TypeSymlink,
		Linkname: "/host-secret",
	}})
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		containerID: strings.Repeat("a", 64),
		tarStream:   archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/container/link")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("symlink target returned a reader")
	}
	if err == nil {
		t.Fatal("symlink target was accepted")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Errorf("symlink error = %v, want ErrCopyFileNotRegular", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after symlink rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsCopiedDirectory(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "container/dir",
		Typeflag: tar.TypeDir,
	}})
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		containerID: strings.Repeat("a", 64),
		tarStream:   archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	_, err := ctr.CopyFileFromContainer(context.Background(), "/container/dir")
	if err == nil {
		t.Fatal("copied directory was accepted")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Errorf("directory error = %v, want ErrCopyFileNotRegular", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after directory rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsOversizedFileAndCleansUp(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	archive := tarHeaderOnlyArchive(t, tar.Header{
		Name:     "large",
		Mode:     0o600,
		Typeflag: tar.TypeReg,
		Size:     MaxCopyFileFromContainerSize + 1,
	})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/large")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("oversized file returned a reader")
	}
	if !errors.Is(err, ErrCopyFileFromContainerTooLarge) {
		t.Fatalf("error = %v, want ErrCopyFileFromContainerTooLarge", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after size rejection", after, before)
	}
}

func TestCopyFileFromContainerCleansPrivateDirectoryAfterRejectedDirectory(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "container/dir",
		Typeflag: tar.TypeDir,
	}})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/container/dir")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("copied directory returned a reader")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Fatalf("error = %v, want ErrCopyFileNotRegular", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after directory rejection", after, before)
	}
}

type copyOutFailureRunner struct {
	*cpRunner
	target string
}

func (r *copyOutFailureRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "cp" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return nil, nil, &cli.CLIError{
			Binary:   "docker",
			Args:     args,
			ExitCode: 1,
			Stderr:   "Error response from daemon: No such container: " + r.target,
		}
	}
	return r.cpRunner.Run(ctx, args...)
}

func (r *copyOutFailureRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	if len(args) > 0 && args[0] == "cp" {
		_, _, err := r.Run(ctx, args...)
		return cli.OutputStats{}, err
	}
	return r.cpRunner.RunTo(ctx, stdout, stderr, args...)
}

func TestCopyFileFromContainerClassifiesAndRedactsCpFailure(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	runner := &copyOutFailureRunner{cpRunner: &cpRunner{fakeRunner: newTestRunner()}}
	ctr := runCopyDockerTestContainer(t, runner)
	target := ctr.operationTarget()
	runner.target = target

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/missing")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("failed copy returned a reader")
	}
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("error = %v, want ErrContainerNotFound", err)
	}
	if strings.Contains(err.Error(), target) {
		t.Errorf("error %q exposes the immutable handle %q", err, target)
	}
	call := runner.callWith("cp")
	if call == nil {
		t.Fatal("cp call not recorded")
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after cp failure", after, before)
	}
}

// dockerCopyRunner serves Docker-shaped responses and streams a tar archive
// from a container-to-stdout cp so CopyFileFromContainer can read it back.
// The container UID is the one `docker run --detach` printed, so the handle
// is bound to a real full container ID rather than a hand-injected one.
type dockerCopyRunner struct {
	*dockerRunner
	fileContent string
}

func (c *dockerCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "cp" {
		c.calls = append(c.calls, args)
		// Stream only for container-to-stdout copies. Container paths are
		// POSIX and always appear as id:/path.
		if len(args) >= 3 && strings.Contains(args[1], ":/") && args[2] == "-" {
			archive, err := singleFileTarArchive("payload", []byte(c.fileContent))
			if err != nil {
				return nil, nil, err
			}
			return archive, nil, nil
		}
		return nil, nil, nil
	}
	return c.dockerRunner.Run(ctx, args...)
}

func (c *dockerCopyRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	out, errOut, err := c.Run(ctx, args...)
	return writeTestRunnerOutput(stdout, stderr, out, errOut, err)
}

func newDockerCopyRunner(t *testing.T, fileContent string) *dockerCopyRunner {
	t.Helper()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	return &dockerCopyRunner{
		dockerRunner: &dockerRunner{fakeRunner: newTestRunner(), inspectJSON: data},
		fileContent:  fileContent,
	}
}

// runDockerCopyContainer starts a real container with r and returns the
// handle, asserting that its immutable UID came from Run's parseRunID
// publication path rather than being injected by the test.
func runDockerCopyContainer(t *testing.T, r cli.Runner) *Container {
	t.Helper()
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(dockerEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !domain.IsImmutableContainerID(ctr.immutableID()) {
		t.Fatalf("published uid = %q, want a full 64-hex container ID", ctr.immutableID())
	}
	if ctr.immutableID() == ctr.ID() {
		t.Fatal("handle UID is the logical name, not a published immutable ID")
	}
	return ctr
}

func TestDockerCopyUsesPublishedImmutableContainerID(t *testing.T) {
	r := newDockerCopyRunner(t, "result data")
	ctr := runDockerCopyContainer(t, r)
	uid := ctr.immutableID()
	if uid == "myctr" {
		t.Fatal("copy target is the logical name, not the published immutable ID")
	}

	src := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(src, []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ctr.CopyToContainer(context.Background(), src, "/tmp/input.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	call := r.callWith("cp")
	if len(call) != 3 || call[0] != "cp" || call[1] == src || call[2] != uid+":/tmp/input.txt" {
		t.Fatalf("copy-to args = %v, want staged source and immutable target %q", call, uid)
	}

	r.calls = nil
	rc, err := ctr.CopyFileFromContainer(context.Background(), "/tmp/output.txt")
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "result data" {
		t.Errorf("content = %q, want %q", data, "result data")
	}
	call = r.callWith("cp")
	if len(call) != 3 || call[1] != uid+":/tmp/output.txt" {
		t.Fatalf("copy-from args = %v, want immutable target %q", call, uid)
	}
}

// TestDockerCopyIgnoresSameNameReplacement proves the immutable UID is
// binding: a same-name replacement cannot receive the copy, and the stale
// handle never re-resolves the name to the replacement's ID.
func TestDockerCopyIgnoresSameNameReplacement(t *testing.T) {
	const replacementID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	r := newDockerCopyRunner(t, "replacement bytes")
	ctr := runDockerCopyContainer(t, r)
	uid := ctr.immutableID()

	// The name now resolves to a different container. Copies must still
	// address the UID the handle was published with.
	r.inspectJSON = []byte(`[{"Id":"` + replacementID + `","Name":"/myctr","State":{"Status":"running"},"Config":{"Image":"redis:7-alpine","Labels":{}},"NetworkSettings":{}}]`)
	r.calls = nil

	src := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(src, []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ctr.CopyToContainer(context.Background(), src, "/tmp/input.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	call := r.callWith("cp")
	if len(call) != 3 || call[2] != uid+":/tmp/input.txt" {
		t.Fatalf("copy-to wrote to %v, want the bound UID %q", call, uid)
	}
	if strings.Contains(strings.Join(call, " "), replacementID) {
		t.Fatalf("copy-to targeted the same-name replacement: %v", call)
	}

	r.calls = nil
	rc, err := ctr.CopyFileFromContainer(context.Background(), "/tmp/output.txt")
	if err != nil {
		t.Fatalf("CopyFileFromContainer: %v", err)
	}
	_ = rc.Close()
	call = r.callWith("cp")
	if len(call) != 3 || call[1] != uid+":/tmp/output.txt" {
		t.Fatalf("copy-from read from %v, want the bound UID %q", call, uid)
	}
	if strings.Contains(strings.Join(call, " "), replacementID) {
		t.Fatalf("copy-from read the same-name replacement: %v", call)
	}
}

func TestDockerCopyFailsClosedWithoutImmutableContainerID(t *testing.T) {
	cases := []struct {
		name string
		uid  string
	}{
		{"missing", ""},
		{"short", "0f1e2d3c"},
		{"nonhex", strings.Repeat("z", 64)},
		{"uppercase", strings.ToUpper(dockerFixtureID)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newDockerCopyRunner(t, "")
			ctr := runDockerCopyContainer(t, r)
			// Corrupt only the published identity; the handle, runner, and
			// engine are otherwise exactly what Run returned.
			ctr.pack().uid = tc.uid
			r.calls = nil

			src := filepath.Join(t.TempDir(), "input.txt")
			if err := os.WriteFile(src, []byte("input"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ctr.CopyToContainer(context.Background(), src, "/tmp/input.txt")
			if !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("copy-to error = %v, want ErrGenerationReplaced", err)
			}
			if len(r.calls) != 0 {
				t.Fatalf("copy-to issued CLI calls with uid %q: %v", tc.uid, r.calls)
			}

			if _, err := ctr.CopyFileFromContainer(context.Background(), "/tmp/output.txt"); !errors.Is(err, ErrGenerationReplaced) {
				t.Fatalf("copy-from error = %v, want ErrGenerationReplaced", err)
			}
			if len(r.calls) != 0 {
				t.Fatalf("copy-from issued CLI calls with uid %q: %v", tc.uid, r.calls)
			}
		})
	}
}

// blockingInspectCopyRunner holds the first inspect open so inspectMu stays
// locked across the whole backend call, reproducing a slow daemon.
type blockingInspectCopyRunner struct {
	*dockerCopyRunner
	started  chan struct{}
	release  chan struct{}
	mu       sync.Mutex
	blocked  bool
	released bool
}

func (r *blockingInspectCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" && r.blockInspect() {
		close(r.started)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return r.dockerCopyRunner.Run(ctx, args...)
}

func (r *blockingInspectCopyRunner) blockInspect() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blocked
}

func (r *blockingInspectCopyRunner) unblock() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released {
		return
	}
	r.released = true
	close(r.release)
}

// TestDockerCopyDoesNotWaitBehindBlockedInspect is the regression for the
// cancellable identity lock: a copy must honor its own context even while
// another caller holds inspectMu inside a long inspect.
func TestDockerCopyDoesNotWaitBehindBlockedInspect(t *testing.T) {
	r := &blockingInspectCopyRunner{
		dockerCopyRunner: newDockerCopyRunner(t, "data"),
		started:          make(chan struct{}),
		release:          make(chan struct{}),
	}
	ctr := runDockerCopyContainer(t, r)
	// Only now block, so Run's own setup is unaffected.
	r.mu.Lock()
	r.blocked = true
	r.mu.Unlock()
	defer r.unblock()

	inspectDone := make(chan error, 1)
	go func() {
		_, err := ctr.State(context.Background())
		inspectDone <- err
	}()

	src := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(src, []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		call func(context.Context) error
	}{
		{"copy-to", func(ctx context.Context) error {
			return ctr.CopyToContainer(ctx, src, "/tmp/input.txt")
		}},
		{"copy-from", func(ctx context.Context) error {
			rc, err := ctr.CopyFileFromContainer(ctx, "/tmp/output.txt")
			if rc != nil {
				_ = rc.Close()
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			done := make(chan error, 1)
			go func() { done <- tc.call(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want context.Canceled", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled copy waited behind the blocked inspect lock")
			}
		})
	}

	r.unblock()
	if err := <-inspectDone; err != nil {
		t.Fatalf("State: %v", err)
	}
}

type mutatingCopyRunner struct {
	*fakeRunner
	source     string
	copiedPath string
	copied     []byte
}

func (r *mutatingCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) >= 3 && args[0] == "cp" && strings.Contains(args[2], ":") {
		r.copiedPath = args[1]
		if err := os.WriteFile(r.source, []byte("attacker data"), 0o600); err != nil {
			return nil, nil, err
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return nil, nil, err
		}
		r.copied = data
	}
	return r.fakeRunner.Run(ctx, args...)
}
func TestCopyToContainerSnapshotsSourceBeforeCLI(t *testing.T) {
	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("trusted data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &mutatingCopyRunner{fakeRunner: newTestRunner(), source: source}
	ctr := runTestContainer(t, f)

	if err := ctr.CopyToContainer(context.Background(), source, "/tmp/input.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if string(f.copied) != "trusted data" {
		t.Fatalf("copied data = %q, want trusted data", f.copied)
	}
	if f.copiedPath == source {
		t.Fatal("CLI received the mutable source path")
	}
	if _, err := os.Stat(f.copiedPath); !os.IsNotExist(err) {
		t.Errorf("staged source %q still exists after copy: %v", f.copiedPath, err)
	}
}

type directoryCopyRunner struct {
	*fakeRunner
	copiedPath string
	isDir      bool
	contents   []byte
}

func (r *directoryCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) >= 3 && args[0] == "cp" && strings.Contains(args[2], ":") {
		r.copiedPath = args[1]
		info, err := os.Stat(r.copiedPath)
		if err != nil {
			return nil, nil, err
		}
		r.isDir = info.IsDir()
		r.contents, err = os.ReadFile(filepath.Join(r.copiedPath, "nested", "data.txt"))
		if err != nil {
			return nil, nil, err
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}
func TestCopyToContainerPreservesDirectorySemantics(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "data.txt"), []byte("tree data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &directoryCopyRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	if err := ctr.CopyToContainer(context.Background(), source, "/tmp/tree"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if f.copiedPath == source {
		t.Fatal("CLI received the mutable directory path")
	}
	if got := filepath.Base(f.copiedPath); got != filepath.Base(source) {
		t.Fatalf("staged directory basename = %q, want %q", got, filepath.Base(source))
	}
	if !f.isDir {
		t.Fatal("staged source is not a directory")
	}
	if string(f.contents) != "tree data" {
		t.Errorf("copied directory contents = %q, want tree data", f.contents)
	}
}
func TestCopyToContainerKeepsStagingOutsideSource(t *testing.T) {
	source := t.TempDir()
	t.Setenv("TMPDIR", source)
	runner := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	if err := ctr.CopyToContainer(context.Background(), source, "/tmp/tree"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	call := runner.callWith("cp")
	if call == nil || call[1] == source {
		t.Fatalf("cp source = %v, want a staging path outside %q", call, source)
	}
}
func TestCopyToContainerRejectsSymlinkSource(t *testing.T) {
	target := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	err := ctr.CopyToContainer(context.Background(), link, "/tmp/secret")
	if err == nil {
		t.Fatal("want error for symlink source")
	}
	if !errors.Is(err, ErrCopySourceUnsupported) {
		t.Errorf("error = %v, want ErrCopySourceUnsupported", err)
	}
	if f.callWith("cp") != nil {
		t.Error("CLI was called for a symlink source")
	}
}
func TestCopyToContainerRejectsSymlinkInDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "tree")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(source, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runner := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	err := ctr.CopyToContainer(context.Background(), source, "/tmp/tree")
	if !errors.Is(err, ErrCopySourceUnsupported) {
		t.Fatalf("error = %v, want ErrCopySourceUnsupported", err)
	}
	if runner.callWith("cp") != nil {
		t.Error("CLI was called for a directory containing a symlink")
	}
}
func TestCopyToContainerRejectsOversizedSource(t *testing.T) {
	source := filepath.Join(t.TempDir(), "large")
	f, err := os.Create(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxCopyToContainerSize + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	runner := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	err = ctr.CopyToContainer(context.Background(), source, "/tmp/large")
	if !errors.Is(err, ErrCopySourceTooLarge) {
		t.Fatalf("error = %v, want ErrCopySourceTooLarge", err)
	}
	if runner.callWith("cp") != nil {
		t.Error("CLI was called for an oversized source")
	}
}
func TestCopyToContainerClassifiesDisappearanceAndPreservesCause(t *testing.T) {
	runner := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	err := ctr.CopyToContainer(context.Background(), filepath.Join(t.TempDir(), "gone"), "/tmp/gone")
	if !errors.Is(err, ErrCopySourceChanged) {
		t.Fatalf("error = %v, want ErrCopySourceChanged", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want preserved fs.ErrNotExist cause", err)
	}
	if runner.callWith("cp") != nil {
		t.Error("CLI was called after the source disappeared")
	}
}
func TestSnapshotCopySourceClassifiesPostOpenDisappearance(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	openers := defaultCopySourceOpeners
	openers.open = func(path string) (*os.File, bool, error) {
		file, reparse, err := openCopySource(path)
		if err != nil {
			return nil, false, err
		}
		if err := os.Remove(path); err != nil {
			_ = file.Close()
			return nil, false, err
		}
		return file, reparse, nil
	}

	_, _, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, defaultCopySnapshotLimits, openers)
	if !errors.Is(err, ErrCopySourceChanged) {
		t.Fatalf("error = %v, want ErrCopySourceChanged", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want preserved fs.ErrNotExist cause", err)
	}
}
func TestWithFilesAcceptsDirectory(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "data.txt"), []byte("tree data"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &directoryCopyRunner{fakeRunner: newTestRunner()}

	runTestContainer(t, runner, WithFiles(File{HostPath: source, ContainerPath: "/tmp/tree"}))

	if !runner.isDir {
		t.Fatal("staged WithFiles source is not a directory")
	}
	if string(runner.contents) != "tree data" {
		t.Errorf("copied directory contents = %q, want tree data", runner.contents)
	}
	if !strings.HasSuffix(runner.copiedPath, string(filepath.Separator)+".") {
		t.Errorf("copied source = %q, want a directory-contents source ending in %q", runner.copiedPath, string(filepath.Separator)+".")
	}
}

func TestWithFilesDirectoryUsesContentsSourceForDocker(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "data.txt"), []byte("tree data"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &dockerRunner{fakeRunner: newTestRunner()}

	runDockerTestContainer(t, d, WithFiles(File{HostPath: source, ContainerPath: "/tmp/tree"}))

	cp := d.callWith("cp")
	if len(cp) < 3 {
		t.Fatalf("cp call = %v, want source and destination", cp)
	}
	if !strings.HasSuffix(cp[1], string(filepath.Separator)+".") {
		t.Errorf("cp source = %q, want directory contents", cp[1])
	}
	if cp[2] != dockerFixtureID+":/tmp/tree" {
		t.Errorf("cp destination = %q, want %s:/tmp/tree", cp[2], dockerFixtureID)
	}
}

func TestWithReuseDirectoryCopiesContentsOnEveryAttach(t *testing.T) {
	source := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "001_init.sql"), []byte("select 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newReuseCreateRunner()
	opts := []Option{
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}),
		WithFiles(File{HostPath: source, ContainerPath: "/tmp/migrations"}),
	}
	if _, err := Run(context.Background(), "redis:7-alpine", opts...); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if _, err := Run(context.Background(), "redis:7-alpine", opts...); err != nil {
		t.Fatalf("second Run: %v", err)
	}

	var sources, destinations []string
	for _, call := range f.calls {
		if call[0] == "cp" && len(call) >= 3 {
			sources = append(sources, call[1])
			destinations = append(destinations, call[2])
		}
	}
	if len(sources) != 2 {
		t.Fatalf("cp calls = %v, want one per reuse caller", sources)
	}
	for i, sourceArg := range sources {
		if !strings.HasSuffix(sourceArg, string(filepath.Separator)+".") {
			t.Errorf("cp source %d = %q, want directory contents", i, sourceArg)
		}
		if destinations[i] != "myctr:/tmp/migrations" {
			t.Errorf("cp destination %d = %q, want myctr:/tmp/migrations", i, destinations[i])
		}
	}
}

func TestWithFilesDirectoryRejectsSymlinkDuringCopy(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "tree")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(source, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runner := newCountingRunner(newTestRunner())

	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(File{HostPath: source, ContainerPath: "/tmp/tree"}))
	if ctr != nil {
		t.Fatalf("Run returned handle %v for a directory containing a symlink", ctr)
	}
	if !errors.Is(err, ErrCopySourceUnsupported) {
		t.Fatalf("error = %v, want ErrCopySourceUnsupported", err)
	}
	if got := runner.count(); got == 0 {
		t.Fatal("backend CLI was not invoked for the directory snapshot")
	}
}

func TestWithFilesRejectsSymlinkBeforeBackend(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "link.txt")
	if err := os.Symlink(target, source); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	runner := newCountingRunner(newTestRunner())

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(File{HostPath: source, ContainerPath: "/tmp/link.txt"}))
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || validationErr.Option != "WithFiles" || validationErr.Field != "hostPath" {
		t.Fatalf("error = %v, want ValidationError for WithFiles/hostPath", err)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("error = %v, want regular-file rejection", err)
	}
	if got := runner.count(); got != 0 {
		t.Fatalf("backend CLI calls = %d, want 0: %v", got, runner.args)
	}
}

func TestWithFilesAcceptsRegularFile(t *testing.T) {
	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := newCountingRunner(newTestRunner())

	runTestContainer(t, runner, WithFiles(File{HostPath: source, ContainerPath: "/tmp/input.txt"}))

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.calls.Load() == 0 {
		t.Fatal("backend CLI was not invoked for a regular file")
	}
	for _, args := range runner.args {
		if len(args) == 3 && args[0] == "cp" && args[2] == "myctr:/tmp/input.txt" {
			return
		}
	}
	t.Fatalf("no cp call for the regular file: %v", runner.args)
}
func TestCopyToContainerCleansNonEmptyReadOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not meaningful on Windows")
	}
	source := filepath.Join(t.TempDir(), "readonly-tree")
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(source, "nested"), 0o700)
		_ = os.Chmod(source, 0o700)
	})
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "data.txt"), []byte("tree data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(source, "nested"), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0o555); err != nil {
		t.Fatal(err)
	}
	runner := &directoryCopyRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	if err := ctr.CopyToContainer(context.Background(), source, "/tmp/tree"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if _, err := os.Lstat(runner.copiedPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read-only staged tree %q was not removed: %v", runner.copiedPath, err)
	}
}
func TestSnapshotCopySourceUsesOpenedRootAfterSameMetadataReplacement(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("trusted"), 0o600); err != nil {
		t.Fatal(err)
	}
	openers := defaultCopySourceOpeners
	openers.open = func(path string) (*os.File, bool, error) {
		file, reparse, err := openCopySource(path)
		if err != nil {
			return nil, false, err
		}
		if err := replaceCopyPathWithSameMetadata(t, file, path); err != nil {
			_ = file.Close()
			return nil, false, err
		}
		return file, reparse, nil
	}

	staged, cleanup, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, defaultCopySnapshotLimits, openers)
	if err != nil {
		t.Fatalf("snapshotCopySourceWith: %v", err)
	}
	defer cleanup()
	data, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "trusted" {
		t.Fatalf("snapshot opened replacement path: got %q, want trusted", data)
	}
}
func TestSnapshotCopyDirectoryUsesOpenedChildAfterSameMetadataReplacement(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "tree")
	childPath := filepath.Join(source, "data.txt")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte("trusted"), 0o600); err != nil {
		t.Fatal(err)
	}
	parentInfo, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	openers := defaultCopySourceOpeners
	openers.openAt = func(parent *os.File, name string) (*os.File, bool, error) {
		file, reparse, err := openCopySourceAt(parent, name)
		if err != nil {
			return nil, false, err
		}
		if name == "data.txt" {
			if err := replaceCopyPathWithSameMetadata(t, file, childPath); err != nil {
				_ = file.Close()
				return nil, false, err
			}
			if err := os.Chtimes(source, parentInfo.ModTime(), parentInfo.ModTime()); err != nil {
				_ = file.Close()
				return nil, false, err
			}
		}
		return file, reparse, nil
	}

	staged, cleanup, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, defaultCopySnapshotLimits, openers)
	if err != nil {
		t.Fatalf("snapshotCopySourceWith: %v", err)
	}
	defer cleanup()
	data, err := os.ReadFile(filepath.Join(staged, "data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "trusted" {
		t.Fatalf("snapshot opened replacement child: got %q, want trusted", data)
	}
}
func replaceCopyPathWithSameMetadata(t *testing.T, opened *os.File, path string) error {
	t.Helper()
	before, err := opened.Stat()
	if err != nil {
		return err
	}
	replacement := path + ".replacement"
	data := strings.Repeat("x", int(before.Size()))
	if err := os.WriteFile(replacement, []byte(data), before.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chtimes(replacement, before.ModTime(), before.ModTime()); err != nil {
		return err
	}
	if err := os.Rename(replacement, path); err != nil {
		// Windows denies a replace-over-open-file even when the handle
		// was opened with FILE_SHARE_DELETE. Remove unlinks the name
		// while the snapshot handle keeps the trusted contents.
		if removeErr := os.Remove(path); removeErr != nil {
			return err
		}
		if err := os.Rename(replacement, path); err != nil {
			return err
		}
	}
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !sameOpenCopyInfo(before, after) {
		t.Fatalf("replacement metadata = (%d, %v, %v), want (%d, %v, %v)",
			after.Size(), after.Mode(), after.ModTime(), before.Size(), before.Mode(), before.ModTime())
	}
	return nil
}
func TestSnapshotCopySourceRejectsTooManyEmptyEntries(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(source, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	limits := defaultCopySnapshotLimits
	limits.maxEntries = 3 // source root plus two empty entries

	_, _, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, limits, defaultCopySourceOpeners)
	if !errors.Is(err, ErrCopySourceTooManyEntries) {
		t.Fatalf("error = %v, want ErrCopySourceTooManyEntries", err)
	}
}
func TestSnapshotCopySourceRejectsTreeBeyondDepthLimit(t *testing.T) {
	t.Parallel()
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "one", "two", "three", "four"), 0o700); err != nil {
		t.Fatal(err)
	}
	limits := defaultCopySnapshotLimits
	limits.maxDepth = 3

	_, _, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, limits, defaultCopySourceOpeners)
	if !errors.Is(err, ErrCopySourceTooDeep) {
		t.Fatalf("error = %v, want ErrCopySourceTooDeep", err)
	}
}
func TestSnapshotCopySourceRejectsMetadataBudget(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "entry"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	limits := defaultCopySnapshotLimits
	limits.maxMetadataBytes = int64(len(source)) // admits only the source root path

	_, _, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, limits, defaultCopySourceOpeners)
	if !errors.Is(err, ErrCopySourceMetadataTooLarge) {
		t.Fatalf("error = %v, want ErrCopySourceMetadataTooLarge", err)
	}
}
func TestSnapshotCopyDirectoryClassifiesChildDisappearance(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "disappears"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	openers := defaultCopySourceOpeners
	openers.openAt = func(*os.File, string) (*os.File, bool, error) {
		return nil, false, fs.ErrNotExist
	}

	_, _, err := snapshotCopySourceWith(context.Background(), source, copySourceOptions{allowDirectory: true}, defaultCopySnapshotLimits, openers)
	if !errors.Is(err, ErrCopySourceChanged) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want ErrCopySourceChanged and fs.ErrNotExist", err)
	}
}

type copyDeadlineRunner struct {
	*fakeRunner
	deadline time.Time
	ctxErr   error
}

func (r *copyDeadlineRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) >= 3 && args[0] == "cp" && strings.Contains(args[2], ":") {
		r.deadline, _ = ctx.Deadline()
		r.ctxErr = ctx.Err()
	}
	return r.fakeRunner.Run(ctx, args...)
}
func TestCleanupCopyStagingDirPropagatesFailure(t *testing.T) {
	t.Parallel()
	var dir string
	if runtime.GOOS == "windows" {
		// Walking a file-as-parent is "not exist" on Windows, which cleanup
		// treats as success. An illegal name still produces a walk error.
		dir = filepath.Join(t.TempDir(), "staging*")
	} else {
		parentFile := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(parentFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(parentFile, "staging")
	}
	if err := cleanupCopyStagingDir(dir); err == nil {
		t.Fatal("cleanup error was discarded")
	}
}
func TestCopyToContainerUsesSeparateStagingAndCLIBudgets(t *testing.T) {
	oldTimeout := copyStagingTimeout
	copyStagingTimeout = 5 * time.Second
	defer func() { copyStagingTimeout = oldTimeout }()

	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &copyDeadlineRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)
	started := time.Now()

	if err := ctr.CopyToContainer(context.Background(), source, "/tmp/input.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if runner.ctxErr != nil {
		t.Fatalf("CLI context error = %v", runner.ctxErr)
	}
	if remaining := runner.deadline.Sub(started); remaining < queryTimeout/2 {
		t.Fatalf("CLI deadline has only %v remaining; staging reused its %v budget", remaining, copyStagingTimeout)
	}
}
func TestCopyToContainerPreservesCallerDeadlineForCLI(t *testing.T) {
	source := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wantDeadline, _ := ctx.Deadline()
	runner := &copyDeadlineRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, runner)

	if err := ctr.CopyToContainer(ctx, source, "/tmp/input.txt"); err != nil {
		t.Fatalf("CopyToContainer: %v", err)
	}
	if !runner.deadline.Equal(wantDeadline) {
		t.Fatalf("CLI deadline = %v, want caller deadline %v", runner.deadline, wantDeadline)
	}
}

func TestWithFilesRejectsDuplicateContainerPath(t *testing.T) {
	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "f1.txt")
	f2 := filepath.Join(tmp, "f2.txt")
	if err := os.WriteFile(f1, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Within single WithFiles
	runner := &cpRunner{fakeRunner: newTestRunner()}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(
			File{HostPath: f1, ContainerPath: "/etc/app.conf"},
			File{HostPath: f2, ContainerPath: "/etc/app.conf"},
		),
	)
	if err == nil {
		t.Fatal("Run succeeded with duplicate container paths in single WithFiles, want error")
	}
	var valErr *ValidationError
	if !errors.As(err, &valErr) || valErr.Option != "WithFiles" || valErr.Field != "containerPath" {
		t.Fatalf("err = %v, want ValidationError for WithFiles/containerPath", err)
	}

	// Across multiple WithFiles
	_, err = Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(File{HostPath: f1, ContainerPath: "/etc/app.conf"}),
		WithFiles(File{HostPath: f2, ContainerPath: "/etc/app.conf"}),
	)
	if err == nil {
		t.Fatal("Run succeeded with duplicate container paths across multiple WithFiles, want error")
	}
	if !errors.As(err, &valErr) || valErr.Option != "WithFiles" || valErr.Field != "containerPath" {
		t.Fatalf("err = %v, want ValidationError for WithFiles/containerPath", err)
	}
}

func TestWithFilesRejectsOverlappingContainerPaths(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "config.json")
	if err := os.WriteFile(base, []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(tmp, "override.json")
	if err := os.WriteFile(override, []byte("override"), 0o600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(tmp, "other.txt")
	if err := os.WriteFile(sibling, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}

	assertOverlapRejected := func(t *testing.T, opts ...Option) {
		t.Helper()
		runner := &cpRunner{fakeRunner: newTestRunner()}
		args := append([]Option{
			WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		}, opts...)
		_, err := Run(context.Background(), "redis:7-alpine", args...)
		if err == nil {
			t.Fatal("Run succeeded with overlapping WithFiles destinations, want error")
		}
		var valErr *ValidationError
		if !errors.As(err, &valErr) || valErr.Option != "WithFiles" || valErr.Field != "containerPath" {
			t.Fatalf("err = %v, want ValidationError for WithFiles/containerPath", err)
		}
		if !strings.Contains(err.Error(), "overlapping container path") {
			t.Fatalf("err = %v, want overlapping container path detail", err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("backend was called for overlapping WithFiles: %v", runner.calls)
		}
	}

	t.Run("directory then nested file", func(t *testing.T) {
		assertOverlapRejected(t, WithFiles(
			File{HostPath: dir, ContainerPath: "/config"},
			File{HostPath: override, ContainerPath: "/config/config.json"},
		))
	})
	t.Run("nested file then directory", func(t *testing.T) {
		assertOverlapRejected(t, WithFiles(
			File{HostPath: override, ContainerPath: "/config/config.json"},
			File{HostPath: dir, ContainerPath: "/config"},
		))
	})
	t.Run("across multiple WithFiles", func(t *testing.T) {
		assertOverlapRejected(t,
			WithFiles(File{HostPath: dir, ContainerPath: "/config"}),
			WithFiles(File{HostPath: override, ContainerPath: "/config/config.json"}),
		)
	})
	t.Run("root destination overlaps everything", func(t *testing.T) {
		assertOverlapRejected(t, WithFiles(
			File{HostPath: dir, ContainerPath: "/"},
			File{HostPath: sibling, ContainerPath: "/tmp/other.txt"},
		))
	})

	// Non-overlapping destinations must still be accepted and copied in parallel.
	runner := &cpRunner{fakeRunner: newTestRunner()}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(
			File{HostPath: dir, ContainerPath: "/config"},
			File{HostPath: sibling, ContainerPath: "/configs/other.txt"},
			File{HostPath: override, ContainerPath: "/etc/app.json"},
		),
	)
	if err != nil {
		t.Fatalf("Run with non-overlapping WithFiles failed: %v", err)
	}
}

func TestContainerPathIsPrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		parent, child string
		want          bool
	}{
		{parent: "/config", child: "/config/config.json", want: true},
		{parent: "/config/", child: "/config/a/b", want: false}, // callers must Clean first
		{parent: path.Clean("/config/"), child: "/config/a/b", want: true},
		{parent: "/config", child: "/configs/x", want: false},
		{parent: "/config/a", child: "/config/b", want: false},
		{parent: "/", child: "/tmp/x", want: true},
		{parent: "/", child: "/", want: false},
		{parent: "/a", child: "/a", want: false},
	}
	for _, tc := range cases {
		if got := containerPathIsPrefix(tc.parent, tc.child); got != tc.want {
			t.Errorf("containerPathIsPrefix(%q, %q) = %t, want %t", tc.parent, tc.child, got, tc.want)
		}
	}
}

func TestWithFilesParallelCopiesMultipleFiles(t *testing.T) {
	tmp := t.TempDir()
	var files []File
	for i := 0; i < 6; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("file%d.txt", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("content%d", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, File{HostPath: p, ContainerPath: fmt.Sprintf("/data/file%d.txt", i)})
	}

	runner := &cpRunner{fakeRunner: newTestRunner()}
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(files...),
	)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	cpCalls := 0
	for _, call := range runner.calls {
		if len(call) > 0 && call[0] == "cp" {
			cpCalls++
		}
	}
	if cpCalls != len(files) {
		t.Fatalf("cp calls = %d, want %d", cpCalls, len(files))
	}
}

type concurrentCPRunner struct {
	*fakeRunner
	active    atomic.Int32
	maxActive atomic.Int32
	barrier   chan struct{}
	entered   chan struct{}
	enterOnce sync.Once
}

func (c *concurrentCPRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "cp" {
		cur := c.active.Add(1)
		for {
			oldMax := c.maxActive.Load()
			if cur <= oldMax || c.maxActive.CompareAndSwap(oldMax, cur) {
				break
			}
		}
		c.enterOnce.Do(func() {
			close(c.entered)
		})
		select {
		case <-c.barrier:
		case <-ctx.Done():
			c.active.Add(-1)
			return nil, nil, ctx.Err()
		}
		c.active.Add(-1)
		c.mu.Lock()
		c.calls = append(c.calls, args)
		c.mu.Unlock()
		return nil, nil, nil
	}
	return c.fakeRunner.Run(ctx, args...)
}

func TestWithFilesExecutesConcurrently(t *testing.T) {
	tmp := t.TempDir()
	var files []File
	for i := 0; i < 4; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("file%d.txt", i))
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, File{HostPath: p, ContainerPath: fmt.Sprintf("/data/file%d.txt", i)})
	}

	runner := &concurrentCPRunner{
		fakeRunner: newTestRunner(),
		barrier:    make(chan struct{}),
		entered:    make(chan struct{}),
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
			WithFiles(files...),
		)
		errCh <- err
	}()

	// Wait until at least one copy enters
	<-runner.entered

	// Give goroutines time to reach the barrier concurrently
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runner.maxActive.Load() > 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Release all workers
	close(runner.barrier)

	if err := <-errCh; err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if max := runner.maxActive.Load(); max < 2 {
		t.Fatalf("max concurrent cp operations = %d, want >= 2", max)
	}
}

func TestWithFilesParallelFailureRollsBack(t *testing.T) {
	tmp := t.TempDir()
	var files []File
	for i := 0; i < 4; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("file%d.txt", i))
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, File{HostPath: p, ContainerPath: fmt.Sprintf("/data/file%d.txt", i)})
	}

	runner := &cpRunner{fakeRunner: newTestRunner()}
	runner.failPrefix = "cp"

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(files...),
	)
	if err == nil {
		t.Fatal("Run succeeded despite copy failure, want error")
	}

	if runner.callWith("delete") == nil {
		t.Error("container was not rolled back after copy failure")
	}
}

// TestCopyFilesConcurrentlyReportsCancellationBetweenCopies pins the contract
// that a run cancelled while no worker is inside a copy must not report
// success. Every worker leaves through the pre-copy guard without recording an
// error, so the helper has to surface the context itself: returning nil there
// would claim an incomplete copy set was fully applied and skip the rollback
// the sequential loop used to trigger.
func TestCopyFilesConcurrentlyReportsCancellationBetweenCopies(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	files := make([]File, 0, defaultCopyFilesParallelism+1)
	for i := 0; i < defaultCopyFilesParallelism+1; i++ {
		files = append(files, File{
			HostPath:      fmt.Sprintf("/host/file%d", i),
			ContainerPath: fmt.Sprintf("/data/file%d", i),
		})
	}

	release := make(chan struct{})
	var started, copied atomic.Int32
	err := copyFilesConcurrently(ctx, files, func(context.Context, File) error {
		// Cancel while the first copy is in flight and hold every worker until
		// it is released, so the file still queued is dropped by the guard on
		// the next iteration instead of being copied.
		if started.Add(1) == 1 {
			cancel()
			close(release)
		}
		<-release
		copied.Add(1)
		return nil
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("copyFilesConcurrently error = %v, want context.Canceled", err)
	}
	if got, total := copied.Load(), int32(len(files)); got >= total {
		t.Fatalf("copied = %d of %d, want fewer: the test no longer models an incomplete copy set", got, total)
	}
}

func TestWithFilesRejectsModeForDirectoryRoot(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := newCountingRunner(newTestRunner())

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithFiles(File{HostPath: source, ContainerPath: "/tmp/tree", Mode: 0o755}))
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || validationErr.Option != "WithFiles" || validationErr.Field != "mode" {
		t.Fatalf("error = %v, want ValidationError for WithFiles/mode", err)
	}
	if got := runner.count(); got != 0 {
		t.Fatalf("backend CLI calls = %d, want 0", got)
	}
}
