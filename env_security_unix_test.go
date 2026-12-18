//go:build !windows

package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/wait"
)

func TestEnvFileOwnershipValidation(t *testing.T) {
	root := isolateEnvFileRoot(t)
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	uid := currentEnvFileUID()
	if err := validateEnvOwnership(info, uid, envDirMode); err != nil {
		t.Fatalf("current owner rejected: %v", err)
	}
	if err := validateEnvOwnership(info, uid+1, envDirMode); err == nil {
		t.Fatal("directory with a different owner was accepted")
	}
}

type envSecurityPathInfo struct {
	os.FileInfo
	uid  uint32
	mode os.FileMode
}

func (i envSecurityPathInfo) Sys() any {
	stat := *(i.FileInfo.Sys().(*syscall.Stat_t))
	stat.Uid = i.uid
	return &stat
}

func (i envSecurityPathInfo) Mode() os.FileMode { return i.mode }

func TestTrustedEnvPathAncestorsRequireRootOrCurrentOwner(t *testing.T) {
	t.Parallel()
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	uid := currentEnvFileUID()
	foreign := uid + 1
	if foreign == 0 {
		foreign = uid + 2
	}
	for _, mode := range []os.FileMode{0o755, 0o777 | os.ModeSticky} {
		if !trustedEnvPathComponent(envSecurityPathInfo{FileInfo: info, uid: 0, mode: mode}) {
			t.Errorf("root-owned mode %04o was rejected", mode)
		}
		if !trustedEnvPathComponent(envSecurityPathInfo{FileInfo: info, uid: uid, mode: mode}) {
			t.Errorf("current-user-owned mode %04o was rejected", mode)
		}
		if trustedEnvPathComponent(envSecurityPathInfo{FileInfo: info, uid: foreign, mode: mode}) {
			t.Errorf("foreign-owned mode %04o was trusted", mode)
		}
	}
}

func TestRunEnvPreflightHonorsContextWhileRootLocked(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	markerPath := filepath.Join(root, envFileRootMarkerName)
	marker, err := openEnvFileNoFollow(markerPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireEnvFileRootLock(marker); err != nil {
		_ = marker.Close()
		t.Fatal(err)
	}
	defer closeEnvFileLock(marker)

	f := newTestRunner()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = Run(ctx, "redis:7-alpine",
		WithName("locked-root"), WithEnv(map[string]string{"TOKEN": "secret"}),
		withRunner(f), withEngine(appleEngine{}))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context deadline", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("Run reached backend while root preflight was blocked: %v", f.calls)
	}
}

func TestRootMarkerWaiterAcceptsCompletedCreatorChild(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, envFileRootName)
	markerPath := filepath.Join(root, envFileRootMarkerName)
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	partial := envFileRootLockMarker[:len(envFileRootLockMarker)/2]
	if err := os.WriteFile(markerPath, []byte(partial), envFileMode); err != nil {
		t.Fatal(err)
	}
	marker, err := openEnvFileNoFollow(markerPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := acquireEnvFileRootLock(marker); err != nil {
		_ = marker.Close()
		t.Fatal(err)
	}
	if err := marker.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := marker.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if err := writeAll(marker, envFileRootLockMarker); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, envFileDirPrefix+"creator-child")
	if err := os.Mkdir(child, envDirMode); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(child)

	result := make(chan error, 1)
	go func() {
		result <- withEnvFileRoot(base, func(string) error { return nil })
	}()
	// Give the waiter a chance to observe the partial marker and block on
	// the creator's lock before the creator completes.
	time.Sleep(20 * time.Millisecond)
	if err := closeEnvFileLock(marker); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("completed creator marker was rejected: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("root marker waiter did not finish")
	}
}

type envCleanupGateRunner struct {
	*fakeRunner
	envPath string
}

func (r *envCleanupGateRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "run" {
		for i, arg := range args {
			if arg == "--env-file" && i+1 < len(args) {
				r.envPath = args[i+1]
				_ = os.Remove(filepath.Join(filepath.Dir(r.envPath), envFileDirMarkerName))
			}
		}
	}
	return r.fakeRunner.Run(ctx, args...)
}

type envCleanupGateWait struct {
	called *bool
}

func (w envCleanupGateWait) WaitUntilReady(context.Context, wait.Target) error {
	*w.called = true
	return nil
}

func TestRunStopsPostCreateWorkWhenEnvCleanupFails(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	hostFile := filepath.Join(root, "host.txt")
	if err := os.WriteFile(hostFile, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &envCleanupGateRunner{fakeRunner: newTestRunner()}
	waitCalled := false
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("cleanup-gate"), WithEnv(map[string]string{"TOKEN": "secret"}),
		WithFiles(File{HostPath: hostFile, ContainerPath: "/tmp/host"}),
		WithWaitStrategy(envCleanupGateWait{called: &waitCalled}),
		withRunner(runner), withEngine(appleEngine{}))
	if ctr == nil || ctr.ID() != "cleanup-gate" {
		t.Fatalf("Run handle = %v, error = %v; want usable handle", ctr, err)
	}
	if err == nil {
		t.Fatal("want env cleanup error")
	}
	if runner.callWith("cp") != nil {
		t.Fatal("file copy ran while env cleanup was unresolved")
	}
	if waitCalled {
		t.Fatal("readiness wait ran while env cleanup was unresolved")
	}
	dir := filepath.Dir(runner.envPath)
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("cleanup ownership was lost")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

// envCleanupAttachRunner adds streaming to the cleanup-gate fixture so a test
// can observe whether WithAttachOutput started on that path.
type envCleanupAttachRunner struct {
	*envCleanupGateRunner
}

func (r *envCleanupAttachRunner) Stream(context.Context, ...string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestRunStartsAttachedStreamBeforeEnvCleanupReturn(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	runner := &envCleanupAttachRunner{envCleanupGateRunner: &envCleanupGateRunner{fakeRunner: newTestRunner()}}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("cleanup-attach"), WithEnv(map[string]string{"TOKEN": "secret"}),
		WithAttachOutput(io.Discard),
		withRunner(runner), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("want env cleanup error")
	}
	if ctr == nil || ctr.ID() != "cleanup-attach" {
		t.Fatalf("Run handle = %v, error = %v; want usable handle", ctr, err)
	}
	done := ctr.AttachedDone()
	if done == nil {
		t.Fatal("AttachedDone() = nil: the attached stream did not start before the env-cleanup return")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("attached stream did not finish")
	}

	dir := filepath.Dir(runner.envPath)
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("cleanup ownership was lost")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

func TestLateWriteErrorRetainsPublishedEnvOwnership(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	lateErr := errors.New("injected late root error")
	var path, dir string
	path, dir, err := writeEnvFileAtWithRoot(base, map[string]string{"TOKEN": "secret"}, func(base string, fn func(string) error) error {
		err := withEnvFileRoot(base, func(root string) error {
			if err := fn(root); err != nil {
				return err
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil {
				return readErr
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), envFileDirPrefix) {
					return os.Remove(filepath.Join(root, entry.Name(), envFileDirMarkerName))
				}
			}
			return nil
		})
		return errors.Join(err, lateErr)
	})
	if !errors.Is(err, lateErr) || path == "" || dir == "" {
		t.Fatalf("write result = (%q, %q, %v), want published path plus late error", path, dir, err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("late write error dropped env ownership")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

type rootReplacementRunner struct {
	*fakeRunner
	envPath string
	root    string
	oldRoot string
}

func (r *rootReplacementRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	stdout, stderr, err := r.fakeRunner.Run(ctx, args...)
	if err != nil || len(args) == 0 || args[0] != "run" {
		return stdout, stderr, err
	}
	for i, arg := range args {
		if arg == "--env-file" && i+1 < len(args) {
			r.envPath = args[i+1]
			break
		}
	}
	if r.envPath == "" {
		return stdout, stderr, errors.New("root replacement runner did not receive an env file")
	}
	dir := filepath.Dir(r.envPath)
	r.root = filepath.Dir(dir)
	r.oldRoot = r.root + "-old"
	if renameErr := os.Rename(r.root, r.oldRoot); renameErr != nil {
		return nil, nil, renameErr
	}
	return stdout, stderr, nil
}

func TestRunRetainsEnvOwnershipWhenCacheRootReplaced(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	runner := &rootReplacementRunner{fakeRunner: newTestRunner()}
	defer func() {
		if runner.envPath != "" {
			dir := filepath.Dir(runner.envPath)
			if state := loadEnvCleanupState(dir); state != nil {
				state.mu.Lock()
				lock := state.lock
				state.lock = nil
				state.mu.Unlock()
				if lock != nil {
					_ = closeEnvFileLock(lock)
				}
				clearEnvCleanupState(state)
			}
			_ = os.RemoveAll(dir)
		}
		if runner.oldRoot != "" {
			_ = os.RemoveAll(runner.oldRoot)
		}
		if runner.root != "" {
			_ = os.RemoveAll(runner.root)
		}
	}()

	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("root-replaced"), WithEnv(map[string]string{"TOKEN": "secret"}),
		withRunner(runner), withEngine(appleEngine{}))
	if ctr == nil || ctr.ID() != "root-replaced" {
		t.Fatalf("Run handle = %v, error = %v; want usable handle", ctr, err)
	}
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("Run error = %v, want root replacement safety error", err)
	}
	if runner.oldRoot == "" {
		t.Fatal("runner did not rename the cache root")
	}

	dir := filepath.Dir(runner.envPath)
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("root replacement dropped env cleanup ownership")
	}
	state.mu.Lock()
	lock, recordedRoot := state.lock, state.rootInfo
	state.mu.Unlock()
	if lock == nil {
		t.Fatal("root replacement released the owned env lock")
	}
	if recordedRoot == nil {
		t.Fatal("env ownership did not persist the cache-root identity")
	}
	currentRoot, statErr := os.Lstat(runner.root)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if os.SameFile(recordedRoot, currentRoot) {
		t.Fatal("replacement root unexpectedly retained the old inode")
	}
	oldEnvDir := filepath.Join(runner.oldRoot, filepath.Base(dir))
	if _, statErr := os.Stat(oldEnvDir); statErr != nil {
		t.Fatalf("renamed env directory was lost: %v", statErr)
	}
}

func TestPublishesOwnershipBeforeRootReplacement(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	root := filepath.Join(base, envFileRootName)
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	oldHook := envFileAfterRenameHook
	oldRoot := root + "-old"
	var hookErr error
	envFileAfterRenameHook = func() {
		if err := os.Rename(root, oldRoot); err != nil {
			hookErr = err
			return
		}
		hookErr = os.Mkdir(root, envDirMode)
	}
	defer func() { envFileAfterRenameHook = oldHook }()

	path, dir, err := createEnvFile(root, map[string]string{"TOKEN": "secret"})
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("create error = %v, want root replacement safety error", err)
	}
	if path == "" || dir == "" {
		t.Fatalf("create result = (%q, %q), want retained published ownership", path, dir)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("rename/publication replacement dropped env ownership")
	}
	state.mu.Lock()
	lock, recordedRoot := state.lock, state.rootInfo
	state.mu.Unlock()
	if lock == nil || recordedRoot == nil {
		t.Fatal("rename/publication replacement did not retain lock and root identity")
	}
	state.mu.Lock()
	state.lock = nil
	state.mu.Unlock()
	_ = closeEnvFileLock(lock)
	clearEnvCleanupState(state)
	_ = os.RemoveAll(oldRoot)
	_ = os.RemoveAll(root)
}

func TestPublishesStagingOwnershipBeforeValidationFailure(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	root := filepath.Join(base, envFileRootName)
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	oldHook := envFileAfterStagingPublishHook
	var moved string
	envFileAfterStagingPublishHook = func(staging string) {
		moved = staging + "-moved"
		_ = os.Rename(staging, moved)
	}
	defer func() { envFileAfterStagingPublishHook = oldHook }()

	path, dir, err := createEnvFile(root, map[string]string{"TOKEN": "secret"})
	if err == nil {
		t.Fatal("create unexpectedly succeeded after staging path replacement")
	}
	if path == "" || dir == "" {
		t.Fatalf("create result = (%q, %q), want actual staging path for retry", path, dir)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("pre-publication failure dropped staging ownership")
	}
	if err := cleanupEnvFile(dir); err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("missing unpublished staging path error = %v, want unsafe error", err)
	}
	if loadEnvCleanupState(dir) == nil {
		t.Fatal("missing unpublished staging path cleared ownership")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(moved)
	_ = os.RemoveAll(dir)
}

func TestRejectsStagingSamePathReplacementBeforePublication(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	root := filepath.Join(base, envFileRootName)
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	oldHook := envFileAfterStagingPublishHook
	var original, replacement string
	envFileAfterStagingPublishHook = func(staging string) {
		original = staging
		replacement = staging
		old := staging + "-old"
		if err := os.Rename(staging, old); err != nil {
			t.Errorf("move staging directory: %v", err)
			return
		}
		if err := os.Mkdir(staging, envDirMode); err != nil {
			t.Errorf("create replacement staging directory: %v", err)
		}
	}
	defer func() { envFileAfterStagingPublishHook = oldHook }()
	_, dir, err := createEnvFile(root, map[string]string{"TOKEN": "secret"})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("same-path staging replacement error = %v, want safety error", err)
	}
	if original == "" || replacement == "" {
		t.Fatal("staging replacement hook did not run")
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("same-path staging replacement dropped ownership")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.lockAcquired = false
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(original + "-old")
	_ = os.RemoveAll(replacement)
}

func TestRejectsRootReplacementAfterCallback(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	var oldRoot string
	err := withEnvFileRootContextWithCallback(context.Background(), base, func(_ context.Context, root string) error {
		oldRoot = root + "-old"
		if err := os.Rename(root, oldRoot); err != nil {
			return err
		}
		return os.Mkdir(root, envDirMode)
	})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("callback root replacement error = %v, want safety error", err)
	}
	_ = os.RemoveAll(oldRoot)
	_ = os.RemoveAll(filepath.Join(base, envFileRootName))
}

func TestLateRootCleanupUsesDetachedContext(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	lateErr := errors.New("injected late root close error")
	callbackCanceled := false
	path, dir, err := writeEnvFileAtWithRootContextRunner(context.Background(), base,
		map[string]string{"TOKEN": "secret"},
		func(ctx context.Context, base string, fn func(context.Context, string) error) error {
			return withEnvFileRootContextWithCloseCallback(ctx, base, func(rootCtx context.Context, root string) error {
				childCtx, cancel := context.WithCancel(rootCtx)
				callbackErr := fn(childCtx, root)
				cancel()
				callbackCanceled = true
				return callbackErr
			}, func(marker *os.File) error {
				_ = closeEnvFileLock(marker)
				return lateErr
			})
		})
	if !callbackCanceled {
		t.Fatal("test did not cancel the root callback context")
	}
	if !errors.Is(err, lateErr) {
		t.Fatalf("write error = %v, want late root error", err)
	}
	if path != "" || dir != "" {
		t.Fatalf("write returned live path after detached cleanup: path=%q dir=%q", path, dir)
	}
	entries, readErr := os.ReadDir(filepath.Join(base, envFileRootName))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), envFileDirPrefix) ||
			strings.HasPrefix(entry.Name(), envFileStagingPrefix) ||
			strings.HasPrefix(entry.Name(), envFileTombstonePrefix) {
			t.Fatalf("environment artifact %q remained after detached cleanup", entry.Name())
		}
	}
}

func TestRejectsRootMarkerReplacementAfterCallback(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	var oldMarker string
	err := withEnvFileRootContextWithCallback(context.Background(), base, func(_ context.Context, root string) error {
		marker := filepath.Join(root, envFileRootMarkerName)
		oldMarker = marker + "-old"
		if err := os.Rename(marker, oldMarker); err != nil {
			return err
		}
		if err := os.WriteFile(marker, []byte(envFileRootLockMarker), envFileMode); err != nil {
			return err
		}
		return os.Chmod(marker, envFileMode)
	})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("marker replacement error = %v, want safety error", err)
	}
	_ = os.RemoveAll(oldMarker)
	_ = os.RemoveAll(filepath.Join(base, envFileRootName))
}

func TestRejectsRootAncestorModeChangeAfterCallback(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	parent := base
	oldInfo, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	err = withEnvFileRootContextWithCallback(context.Background(), base, func(context.Context, string) error {
		return os.Chmod(parent, 0o750)
	})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("ancestor mode change error = %v, want safety error", err)
	}
	if err := os.Chmod(parent, oldInfo.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(base, envFileRootName))
}

func TestRejectsRootAncestorSymlinkAfterCallback(t *testing.T) {
	t.Parallel()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	base := t.TempDir()
	oldBase := base + "-old"
	err := withEnvFileRootContextWithCallback(context.Background(), base, func(context.Context, string) error {
		if err := os.Rename(base, oldBase); err != nil {
			return err
		}
		return os.Symlink(oldBase, base)
	})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("ancestor symlink change error = %v, want safety error", err)
	}
	_ = os.Remove(base)
	_ = os.Rename(oldBase, base)
	_ = os.RemoveAll(filepath.Join(base, envFileRootName))
}

func TestRootCallbackUsesBoundedContext(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	oldTimeout := envFileSecurityTimeout
	envFileSecurityTimeout = 20 * time.Millisecond
	t.Cleanup(func() { envFileSecurityTimeout = oldTimeout })
	base := t.TempDir()
	release := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- withEnvFileRootContextWithCallback(context.Background(), base, func(ctx context.Context, _ string) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return errors.New("callback released before timeout")
			}
		})
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("bounded callback error = %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		close(release)
		<-result
		t.Fatal("root callback did not receive the bounded child context")
	}
}

func TestCleanupMissingOwnedPathRemainsUnsafe(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("write did not publish env ownership")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := cleanupEnvFile(dir); err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("cleanup error = %v, want unsafe missing-path error", err)
	}
	state = loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("missing owned path cleared cleanup ownership")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if lock == nil {
		t.Fatal("missing owned path released the lock")
	}
	if err := closeEnvFileLock(lock); err != nil {
		t.Logf("closing retained lock: %v", err)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
	_ = os.RemoveAll(root)
}

func TestChildReplacementSurvivesRemoval(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	for _, replacementDirectory := range []bool{false, true} {
		name := "file"
		if replacementDirectory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			isolateEnvFileRoot(t)
			_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
			if err != nil {
				t.Fatal(err)
			}
			oldHook := envFileBeforeChildUnlinkHook
			replaced := false
			var replacementPath string
			envFileBeforeChildUnlinkHook = func(path string) {
				if replaced || filepath.Base(path) != envFileName {
					return
				}
				replaced = true
				replacementPath = path
				_ = os.Remove(path)
				if replacementDirectory {
					_ = os.Mkdir(path, envDirMode)
				} else {
					_ = os.WriteFile(path, []byte("replacement"), envFileMode)
				}
			}
			defer func() { envFileBeforeChildUnlinkHook = oldHook }()
			err = cleanupEnvFile(dir)
			if err == nil || !errors.Is(err, errUnsafeEnvFile) {
				t.Fatalf("cleanup error = %v, want replacement safety error", err)
			}
			if _, statErr := os.Lstat(replacementPath); statErr != nil {
				t.Fatalf("replacement child was removed: %v", statErr)
			}
			state := loadEnvCleanupState(dir)
			if state == nil {
				t.Fatal("replacement failure dropped cleanup ownership")
			}
			state.mu.Lock()
			lock := state.lock
			state.lock = nil
			state.mu.Unlock()
			if lock != nil {
				_ = closeEnvFileLock(lock)
			}
			clearEnvCleanupState(state)
			_ = os.RemoveAll(dir)
		})
	}
}

func TestRejectsChildReplacementBeforePublication(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	oldHook := envFileBeforePublicationHook
	var replacementPath string
	envFileBeforePublicationHook = func(staging string) {
		replacementPath = filepath.Join(staging, envFileName)
		_ = os.Remove(replacementPath)
		_ = os.WriteFile(replacementPath, []byte("replacement"), envFileMode)
	}
	defer func() { envFileBeforePublicationHook = oldHook }()
	_, dir, err := createEnvFile(root, map[string]string{"TOKEN": "secret"})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("pre-publication child replacement error = %v, want safety error", err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("pre-publication child replacement dropped ownership")
	}
	state.mu.Lock()
	recorded := state.childInfos[envFileName]
	lock := state.lock
	state.lock = nil
	state.lockAcquired = false
	state.mu.Unlock()
	replacementInfo, statErr := os.Lstat(replacementPath)
	if statErr != nil {
		t.Fatalf("replacement child missing: %v", statErr)
	}
	if recorded == nil || os.SameFile(recorded, replacementInfo) {
		t.Fatal("pre-publication check adopted replacement child identity")
	}
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

func TestRejectsChildReplacementAfterPublication(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	oldHook := envFileAfterRenameHook
	var replacementPath string
	envFileAfterRenameHook = func() {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Errorf("read root after rename: %v", err)
			return
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), envFileDirPrefix) {
				replacementPath = filepath.Join(root, entry.Name(), envFileName)
				_ = os.Remove(replacementPath)
				_ = os.WriteFile(replacementPath, []byte("replacement"), envFileMode)
				return
			}
		}
		t.Errorf("published env directory not found")
	}
	defer func() { envFileAfterRenameHook = oldHook }()

	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("write error = %v, want child replacement safety error", err)
	}
	if replacementPath == "" {
		t.Fatal("child replacement hook did not run")
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("child replacement dropped cleanup ownership")
	}
	state.mu.Lock()
	recorded := state.childInfos[envFileName]
	lock := state.lock
	state.lock = nil
	state.lockAcquired = false
	state.mu.Unlock()
	replacementInfo, statErr := os.Lstat(replacementPath)
	if statErr != nil {
		t.Fatalf("replacement child missing: %v", statErr)
	}
	if recorded == nil || os.SameFile(recorded, replacementInfo) {
		t.Fatal("creation adopted the replacement child identity")
	}
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

func TestCleanupDoesNotAdoptReplacedDirectory(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("write did not publish env ownership")
	}
	state.mu.Lock()
	oldDirInfo := state.dirInfo
	state.mu.Unlock()
	if oldDirInfo == nil {
		t.Fatal("published state has no directory identity")
	}
	oldHook := envFileBeforeChildUnlinkHook
	var replacementPath, movedPath string
	envFileBeforeChildUnlinkHook = func(path string) {
		if filepath.Base(path) != envFileName || replacementPath != "" {
			return
		}
		parent := filepath.Dir(path)
		movedPath = parent + "-old"
		if err := os.Rename(parent, movedPath); err != nil {
			t.Fatalf("move original cleanup directory: %v", err)
		}
		if err := os.Mkdir(parent, envDirMode); err != nil {
			t.Fatalf("create replacement cleanup directory: %v", err)
		}
		replacementPath = parent
	}
	defer func() { envFileBeforeChildUnlinkHook = oldHook }()
	if err := cleanupEnvFile(dir); err == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("cleanup error = %v, want directory replacement safety error", err)
	}
	if replacementPath == "" {
		t.Fatal("directory replacement hook did not run")
	}
	if _, err := os.Lstat(replacementPath); err != nil {
		t.Fatalf("replacement directory was removed: %v", err)
	}
	state = loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("directory replacement failure dropped cleanup ownership")
	}
	state.mu.Lock()
	retainedInfo := state.dirInfo
	lock := state.lock
	state.lock = nil
	state.mu.Unlock()
	if retainedInfo == nil || !os.SameFile(oldDirInfo, retainedInfo) {
		t.Fatal("cleanup adopted the replacement directory identity")
	}
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(movedPath)
	_ = os.RemoveAll(replacementPath)
}

func TestCleanupAcquiresOpenLockBeforeRemoval(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("write did not publish env ownership")
	}
	state.mu.Lock()
	original := state.lock
	state.lock = nil
	state.lockAcquired = false
	state.mu.Unlock()
	if original == nil {
		t.Fatal("published state has no lock descriptor")
	}
	if err := closeEnvFileLock(original); err != nil {
		t.Fatal(err)
	}
	unlocked, err := openEnvFileNoFollow(filepath.Join(dir, envFileLockName), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	state.mu.Lock()
	state.lock = unlocked
	state.lockAcquired = false
	state.mu.Unlock()

	observedAcquired := false
	stop := errors.New("stop after lock observation")
	err = cleanupEnvFileAt(context.Background(), dir, envFileCleanupOptions{
		base: filepath.Dir(root),
		removeAll: func(string) error {
			observedAcquired = state.lockAcquired
			return stop
		},
		closeLock: closeEnvFileLock,
	})
	if !observedAcquired {
		t.Fatal("cleanup reached removal without acquiring the writer lock")
	}
	if !errors.Is(err, stop) {
		t.Fatalf("cleanup error = %v, want injected stop", err)
	}
	state = loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("lock acquisition test dropped cleanup ownership")
	}
	state.mu.Lock()
	lock := state.lock
	state.lock = nil
	state.lockAcquired = false
	state.mu.Unlock()
	if lock != nil {
		_ = closeEnvFileLock(lock)
	}
	clearEnvCleanupState(state)
	_ = os.RemoveAll(dir)
}

func TestPendingCleanupDrainsOnNextSecurityScan(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	root := isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	lateErr := errors.New("injected late close failure")
	err = cleanupEnvFileAt(context.Background(), dir, envFileCleanupOptions{
		base: filepath.Dir(root),
		closeLock: func(lock *os.File) error {
			_ = closeEnvFileLock(lock)
			return lateErr
		},
	})
	if !errors.Is(err, lateErr) {
		t.Fatalf("cleanup error = %v, want late close error", err)
	}
	state := loadEnvCleanupState(dir)
	if state == nil || !state.pending {
		t.Fatalf("pending cleanup state = %#v, want retained ownership", state)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatalf("pending cleanup drain: %v", err)
	}
	if state := loadEnvCleanupState(dir); state != nil {
		t.Fatalf("pending cleanup state remains after drain: %#v", state)
	}
}

func TestCleanupStaleEnvFilesRequiresMarker(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "missing-marker")
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, envFileDirMarkerName)); err != nil {
		t.Fatal(err)
	}

	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err == nil {
		t.Fatal("unmarked directory was eligible for deletion")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unmarked directory was removed: %v", err)
	}
	if _, _, err := writeEnvFileAt(filepath.Dir(root), map[string]string{"TOKEN": "secret"}); err == nil {
		t.Fatal("unsafe stale entry did not block a new environment file")
	}
}

func TestCleanupStaleEnvFilesRejectsWrongDirectoryMode(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "wrong-mode")
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err == nil {
		t.Fatal("directory with non-private mode was eligible for deletion")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("wrong-mode directory was removed: %v", err)
	}
}

func TestCleanupStaleEnvFilesRejectsMarkerSymlink(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "marker-symlink")
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside-marker")
	if err := os.WriteFile(target, []byte(envFileDirMarker), envFileMode); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, envFileDirMarkerName)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, marker); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err == nil {
		t.Fatal("directory with a marker symlink was eligible for deletion")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("marker target was removed: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("directory with marker symlink was removed: %v", err)
	}
}

func TestCleanupStaleEnvFilesRejectsUnexpectedChildren(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "unexpected-child")
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "not-created-by-containergo"), []byte("keep"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err == nil {
		t.Fatal("directory with an unexpected child was removed recursively")
	}
	if _, err := os.Stat(filepath.Join(dir, "not-created-by-containergo")); err != nil {
		t.Fatalf("unexpected child was removed: %v", err)
	}
}

func TestEnvPathCanonicalizesTrustedSymlinkAncestor(t *testing.T) {
	t.Parallel()
	realParent := t.TempDir()
	realParent, err := filepath.EvalSymlinks(realParent)
	if err != nil {
		t.Fatal(err)
	}
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "cache-link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	base := filepath.Join(link, "cache")
	path, dir, err := writeEnvFileAt(base, map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatalf("write through trusted symlink ancestor: %v", err)
	}
	if !strings.HasPrefix(path, filepath.Join(realParent, "cache")+string(filepath.Separator)) {
		t.Fatalf("returned path %q was not canonicalized under %q", path, realParent)
	}
	if err := cleanupEnvFileAt(context.Background(), dir, envFileCleanupOptions{base: filepath.Dir(filepath.Dir(dir))}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvPathRejectsParentTraversalAndWritableAncestor(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	traversal := base + string(filepath.Separator) + "child" + string(filepath.Separator) + ".."
	if _, _, err := writeEnvFileAt(traversal, map[string]string{"TOKEN": "secret"}); !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("parent-traversal path error = %v, want unsafe storage error", err)
	}
	writable := filepath.Join(base, "writable")
	if err := os.Mkdir(writable, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writable, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, _, err := writeEnvFileAt(filepath.Join(writable, "cache"), map[string]string{"TOKEN": "secret"}); !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("writable-ancestor path error = %v, want unsafe storage error", err)
	}
}

func TestCleanupStaleEnvFilesRootSymlinkFailsClosed(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	victim := t.TempDir()
	victimFile := filepath.Join(victim, "keep")
	if err := os.WriteFile(victimFile, []byte("keep"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(base, envFileRootName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, _, err := writeEnvFileAt(base, map[string]string{"TOKEN": "secret"}); !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("writeEnvFileAt error = %v, want unsafe storage error", err)
	}
	if data, err := os.ReadFile(victimFile); err != nil || string(data) != "keep" {
		t.Fatalf("symlink target changed: data=%q err=%v", data, err)
	}
}

type reuseEnvCleanupFailureRunner struct {
	*reuseCreateRunner
	envPath string
}

func (r *reuseEnvCleanupFailureRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "run" {
		for i, arg := range args {
			if arg == "--env-file" && i+1 < len(args) {
				r.envPath = args[i+1]
				// Simulate a process losing the marker just before the
				// backend returns. The create itself succeeds, but the
				// first cleanup must not turn the successful reuse result
				// into an unowned container.
				_ = os.Remove(filepath.Join(filepath.Dir(r.envPath), envFileDirMarkerName))
			}
		}
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseCleanupFailureReturnsIncompleteBeforeFiles(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	hostFile := filepath.Join(t.TempDir(), "host.txt")
	if err := os.WriteFile(hostFile, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &blockingReuseCleanupRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		started:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	leaderWait := &recordingStrategy{}
	waiterWait := &recordingStrategy{}
	leaderResult := make(chan struct {
		ctr *Container
		err error
	}, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("incomplete-files"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
			WithFiles(File{HostPath: hostFile, ContainerPath: "/tmp/host"}),
			WithWaitStrategy(leaderWait),
			withRunner(runner), withEngine(appleEngine{}))
		leaderResult <- struct {
			ctr *Container
			err error
		}{ctr, err}
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("reuse leader did not reach create")
	}

	oldJoin := reuseFlights.onJoin
	joined := make(chan struct{})
	var joinOnce sync.Once
	reuseFlights.onJoin = func(string) { joinOnce.Do(func() { close(joined) }) }
	defer func() { reuseFlights.onJoin = oldJoin }()
	waiterResult := make(chan struct {
		ctr *Container
		err error
	}, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("incomplete-files"), WithReuse(), WithWaitStrategy(waiterWait),
			withRunner(runner), withEngine(appleEngine{}))
		waiterResult <- struct {
			ctr *Container
			err error
		}{ctr, err}
	}()
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("reuse waiter did not join the incomplete flight")
	}
	close(runner.release)

	leader := <-leaderResult
	var incomplete *reuseIncompleteSetupError
	if leader.ctr != nil || leader.err == nil || !errors.As(leader.err, &incomplete) {
		t.Fatalf("leader result = (%v, %v), want incomplete setup error without ready handle", leader.ctr, leader.err)
	}
	waiter := <-waiterResult
	if waiter.ctr != nil || waiter.err == nil {
		t.Fatalf("waiter result = (%v, %v), want incomplete setup error without ready handle", waiter.ctr, waiter.err)
	}
	if calls := runner.copyCalls.Load(); calls != 0 {
		t.Fatalf("WithFiles copies = %d, want none before cleanup completes", calls)
	}
	if leaderWait.called || waiterWait.called {
		t.Fatal("readiness ran for an incomplete reuse setup")
	}

	dir := filepath.Dir(runner.envPath)
	if state := loadEnvCleanupState(dir); state != nil {
		state.mu.Lock()
		lock := state.lock
		state.lock = nil
		state.lockAcquired = false
		state.mu.Unlock()
		if lock != nil {
			_ = closeEnvFileLock(lock)
		}
		clearEnvCleanupState(state)
	}
	_ = os.RemoveAll(dir)
}

type reuseRetryRunner struct {
	*reuseCreateRunner
	root       string
	envPath    string
	copySawEnv atomic.Bool
}

func (r *reuseRetryRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "run" {
		for i, arg := range args {
			if arg == "--env-file" && i+1 < len(args) {
				r.envPath = args[i+1]
				envDir := filepath.Dir(r.envPath)
				r.root = filepath.Dir(envDir)
				break
			}
		}
	}
	if args[0] == "cp" {
		r.copySawEnv.Store(len(envDirsIn(r.root)) > 0)
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseRetriesCleanupBeforeFileSetup(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	hostFile := filepath.Join(t.TempDir(), "host.txt")
	if err := os.WriteFile(hostFile, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &reuseRetryRunner{reuseCreateRunner: newReuseCreateRunner()}
	oldHook := envCleanupBeforeAttemptHook
	var attempts atomic.Int32
	transient := errors.New("injected transient cleanup failure")
	envCleanupBeforeAttemptHook = func(string) error {
		if attempts.Add(1) == 1 {
			return transient
		}
		return nil
	}
	defer func() { envCleanupBeforeAttemptHook = oldHook }()

	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("retry-before-files"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
		WithFiles(File{HostPath: hostFile, ContainerPath: "/tmp/host"}),
		withRunner(runner), withEngine(appleEngine{}))
	if ctr == nil || err != nil {
		t.Fatalf("reuse result = (%v, %v), want successful setup after retry", ctr, err)
	}
	if attempts.Load() < 2 {
		t.Fatalf("cleanup retry hook did not run before file setup (env=%q attempts=%d)", runner.envPath, attempts.Load())
	}
	if runner.copySawEnv.Load() {
		t.Fatal("file copy ran before environment cleanup retry completed")
	}
}

type conflictCleanupRunner struct {
	*reuseCreateRunner
	envPath       string
	conflict      atomic.Bool
	attachInspect atomic.Int32
}

func (r *conflictCleanupRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "inspect" {
		if r.conflict.Load() {
			r.attachInspect.Add(1)
			return []byte(reuseInspectJSON(args[len(args)-1], "running", "redis:7-alpine")), nil, nil
		}
		return nil, nil, &cli.CLIError{Args: args, ExitCode: 1, Stderr: fmt.Sprintf(`Error: container not found: %q`, args[len(args)-1])}
	}
	if args[0] == "run" {
		for i, arg := range args {
			if arg == "--env-file" && i+1 < len(args) {
				r.envPath = args[i+1]
				_ = os.Remove(filepath.Join(filepath.Dir(r.envPath), envFileDirMarkerName))
				break
			}
		}
		r.conflict.Store(true)
		return nil, nil, &cli.CLIError{
			Args: args, ExitCode: 1,
			Stderr: `Error: already exists: container "myctr"`,
		}
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseConflictPreservesCleanupAndDoesNotAttach(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	runner := &conflictCleanupRunner{reuseCreateRunner: newReuseCreateRunner()}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
		withRunner(runner), withEngine(appleEngine{}))
	if ctr != nil {
		t.Fatalf("conflict cleanup returned a ready handle: %v", ctr)
	}
	if err == nil || reuseCreateCleanupError(err) == nil || !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("conflict error = %v, want separately preserved cleanup failure", err)
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("conflict cause was not preserved: %v", err)
	}
	if runner.attachInspect.Load() != 0 {
		t.Fatal("reuse attached while environment cleanup was pending")
	}

	dir := filepath.Dir(runner.envPath)
	if state := loadEnvCleanupState(dir); state != nil {
		state.mu.Lock()
		lock := state.lock
		state.lock = nil
		state.lockAcquired = false
		state.mu.Unlock()
		if lock != nil {
			_ = closeEnvFileLock(lock)
		}
		clearEnvCleanupState(state)
	}
	_ = os.RemoveAll(dir)
}

func TestPublicReuseReturnsHandleWhenEnvCleanupFails(t *testing.T) {
	isolateEnvFileRoot(t)
	runner := &reuseEnvCleanupFailureRunner{reuseCreateRunner: newReuseCreateRunner()}
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("env-reuse"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
		withRunner(runner), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("expected the injected env cleanup error")
	}
	if ctr == nil || ctr.ID() != "env-reuse" {
		t.Fatalf("Run returned handle %v, error %v; want usable reuse handle", ctr, err)
	}
	if !errors.Is(err, errUnsafeEnvFile) && !strings.Contains(err.Error(), envFileDirMarkerName) {
		t.Fatalf("cleanup error = %v, want marker safety error", err)
	}
	if runner.envPath == "" {
		t.Fatal("runner did not observe env-file path")
	}
	dir := filepath.Dir(runner.envPath)
	if state := loadEnvCleanupState(dir); state != nil {
		state.mu.Lock()
		lock := state.lock
		state.lock = nil
		state.mu.Unlock()
		if lock != nil {
			_ = closeEnvFileLock(lock)
		}
		clearEnvCleanupState(state)
	}
	_ = os.RemoveAll(dir)
}

type blockingReuseCleanupRunner struct {
	*reuseCreateRunner
	started   chan struct{}
	release   chan struct{}
	once      atomic.Bool
	copyCalls atomic.Int32
	envPath   string
}

func (r *blockingReuseCleanupRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "cp" {
		r.copyCalls.Add(1)
	}
	if args[0] == "run" && r.once.CompareAndSwap(false, true) {
		for i, arg := range args {
			if arg == "--env-file" && i+1 < len(args) {
				r.envPath = args[i+1]
				_ = os.Remove(filepath.Join(filepath.Dir(r.envPath), envFileDirMarkerName))
			}
		}
		close(r.started)
		<-r.release
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseCleanupWarningWaitersStillCheckCompatibilityAndReadiness(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
	isolateEnvFileRoot(t)
	runner := &blockingReuseCleanupRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		started:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	leaderResult := make(chan struct {
		ctr *Container
		err error
	}, 1)
	leaderWait := &recordingStrategy{}
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("warning-reuse"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
			WithWaitStrategy(leaderWait), withRunner(runner), withEngine(appleEngine{}))
		leaderResult <- struct {
			ctr *Container
			err error
		}{ctr, err}
	}()
	select {
	case <-runner.started:
	case <-time.After(time.Second):
		t.Fatal("reuse leader did not reach create")
	}

	var joins atomic.Int32
	joined := make(chan struct{})
	oldJoin := reuseFlights.onJoin
	reuseFlights.onJoin = func(string) {
		if joins.Add(1) == 1 {
			close(joined)
		}
	}
	defer func() { reuseFlights.onJoin = oldJoin }()

	compatibleWait := &recordingStrategy{}
	compatibleResult := make(chan struct {
		ctr *Container
		err error
	}, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("warning-reuse"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}),
			WithWaitStrategy(compatibleWait), withRunner(runner), withEngine(appleEngine{}))
		compatibleResult <- struct {
			ctr *Container
			err error
		}{ctr, err}
	}()

	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("reuse waiters did not join the in-flight create")
	}
	close(runner.release)

	leader := <-leaderResult
	if leader.ctr == nil || leader.err == nil {
		t.Fatalf("leader result = (%v, %v), want handle plus cleanup warning", leader.ctr, leader.err)
	}
	if leaderWait.called {
		t.Fatal("cleanup-warning leader performed readiness work")
	}
	compatible := <-compatibleResult
	if compatible.err != nil || compatible.ctr == nil {
		t.Fatalf("compatible waiter result = (%v, %v), want successful handle", compatible.ctr, compatible.err)
	}
	if !compatibleWait.called {
		t.Fatal("compatible waiter skipped its readiness strategy")
	}
	mismatchResult := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "nginx:alpine",
			WithName("warning-reuse"), WithReuse(),
			withRunner(runner), withEngine(appleEngine{}))
		mismatchResult <- err
	}()
	if err := <-mismatchResult; err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched waiter error = %v, want compatibility failure", err)
	}
	var runCalls int
	runner.mu.Lock()
	for _, call := range runner.calls {
		if len(call) > 0 && call[0] == "run" {
			runCalls++
		}
	}
	runner.mu.Unlock()
	if runCalls != 1 {
		t.Fatalf("run calls = %d, want 1 shared create", runCalls)
	}

	dir := filepath.Dir(runner.envPath)
	if state := loadEnvCleanupState(dir); state != nil {
		state.mu.Lock()
		lock := state.lock
		state.lock = nil
		state.mu.Unlock()
		if lock != nil {
			_ = closeEnvFileLock(lock)
		}
		clearEnvCleanupState(state)
	}
	_ = os.RemoveAll(dir)
}

func TestRunRejectsReplacedEnvRootBeforeBackend(t *testing.T) {
	root := isolateEnvFileRoot(t)
	realRoot := root + "-real"
	if err := os.Rename(root, realRoot); err != nil {
		t.Fatal(err)
	}
	victim := t.TempDir()
	victimFile := filepath.Join(victim, "keep")
	if err := os.WriteFile(victimFile, []byte("keep"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, root); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithEnv(map[string]string{"TOKEN": "secret"}),
		withRunner(f), withEngine(appleEngine{}))
	if !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("Run error = %v, want unsafe storage error", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("Run invoked the backend with an unsafe environment root: %v", f.calls)
	}
	if data, err := os.ReadFile(victimFile); err != nil || string(data) != "keep" {
		t.Fatalf("symlink target changed: data=%q err=%v", data, err)
	}
}

func TestCleanupStaleEnvFilesStagesByAgeAndChildren(t *testing.T) {
	root := isolateEnvFileRoot(t)
	old := filepath.Join(root, envFileStagingPrefix+"old")
	if err := os.Mkdir(old, envDirMode); err != nil {
		t.Fatal(err)
	}
	recent := filepath.Join(root, envFileStagingPrefix+"recent")
	if err := os.Mkdir(recent, envDirMode); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * envFileStagingStaleAfter)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old empty staging directory remains: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent staging directory was removed: %v", err)
	}

	unexpected := filepath.Join(root, envFileStagingPrefix+"unexpected")
	if err := os.Mkdir(unexpected, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unexpected, "unexpected"), []byte("keep"), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(unexpected, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err == nil {
		t.Fatal("old unmarked staging directory with a child was removed")
	}
	if _, err := os.Stat(filepath.Join(unexpected, "unexpected")); err != nil {
		t.Fatalf("old staging child was removed: %v", err)
	}
}

func TestRootMarkerCreationIsRaceSafe(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	const workers = 32
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- withEnvFileRoot(base, func(string) error { return nil })
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent root initialization: %v", err)
		}
	}
	marker, err := os.ReadFile(filepath.Join(base, envFileRootName, envFileRootMarkerName))
	if err != nil {
		t.Fatal(err)
	}
	if string(marker) != envFileRootLockMarker {
		t.Fatalf("root marker = %q, want %q", marker, envFileRootLockMarker)
	}
}

func TestRootMarkerCrashIsRecoverableOnlyWhenRootIsEmpty(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, envFileRootName)
	markerPath := filepath.Join(root, envFileRootMarkerName)
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	partial := envFileRootLockMarker[:len(envFileRootLockMarker)/2]
	if err := os.WriteFile(markerPath, []byte(partial), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(markerPath, envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := withEnvFileRoot(base, func(string) error { return nil }); err != nil {
		t.Fatalf("recover root marker: %v", err)
	}
	marker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(marker) != envFileRootLockMarker {
		t.Fatalf("recovered marker = %q, want %q", marker, envFileRootLockMarker)
	}

	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, envFileDirPrefix+"manual")
	if err := os.Mkdir(child, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := withEnvFileRoot(base, func(string) error { return nil }); !errors.Is(err, errUnsafeEnvFile) {
		t.Fatalf("root with child and missing marker error = %v, want unsafe storage error", err)
	}
	if _, err := os.Stat(child); err != nil {
		t.Fatalf("manual child was removed: %v", err)
	}
}

func TestCleanupStaleEnvFilesRepairsMarkerBeforeLock(t *testing.T) {
	root := isolateEnvFileRoot(t)
	staging := filepath.Join(root, envFileStagingPrefix+"marker-before-lock")
	if err := os.Mkdir(staging, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staging, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := writeEnvMarker(filepath.Join(staging, envFileDirMarkerName)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * envFileStagingStaleAfter)
	if err := os.Chtimes(staging, old, old); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatalf("cleanup marker-before-lock staging: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("marker-before-lock staging directory remains: %v", err)
	}
}

func TestCleanupStaleEnvFilesRepairsPartialStagingMarker(t *testing.T) {
	root := isolateEnvFileRoot(t)
	staging := filepath.Join(root, envFileStagingPrefix+"partial-marker")
	if err := os.Mkdir(staging, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staging, envDirMode); err != nil {
		t.Fatal(err)
	}
	partial := envFileDirMarker[:len(envFileDirMarker)/2]
	if err := os.WriteFile(filepath.Join(staging, envFileDirMarkerName), []byte(partial), envFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(staging, envFileDirMarkerName), envFileMode); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * envFileStagingStaleAfter)
	if err := os.Chtimes(staging, old, old); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatalf("cleanup partial staging marker: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("partial staging directory remains: %v", err)
	}
}

func TestCleanupStaleEnvFilesRepairsTombstoneAfterPartialRemoval(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "tombstone-partial")
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	tombstone := filepath.Join(root, envFileTombstonePrefix+"tombstone-partial")
	if err := os.Rename(dir, tombstone); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(tombstone, envFileName)); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatalf("cleanup partial tombstone: %v", err)
	}
	if _, err := os.Stat(tombstone); !os.IsNotExist(err) {
		t.Fatalf("partial tombstone remains: %v", err)
	}
}

func TestConcurrentEnvCleanupRetainsSingleOwner(t *testing.T) {
	isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- cleanupEnvFile(dir)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent cleanup: %v", err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("environment directory remains: %v", err)
	}
	if state := loadEnvCleanupState(dir); state != nil {
		t.Fatalf("cleanup ownership remains after all retries: %#v", state)
	}
}

func TestCleanupStaleEnvFilesConcurrentWithLiveWriter(t *testing.T) {
	root := isolateEnvFileRoot(t)
	dir, lock := newMarkedStaleEnvDir(t, root, "concurrent")
	if err := acquireEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- cleanupStaleEnvFilesAt(filepath.Dir(root))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent stale cleanup: %v", err)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("live writer directory was removed: %v", err)
	}
	if err := closeEnvFileLock(lock); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStaleEnvFilesAt(filepath.Dir(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("crashed writer directory remains: %v", err)
	}
}

func newMarkedStaleEnvDir(t *testing.T, root, suffix string) (string, *os.File) {
	t.Helper()
	dir := filepath.Join(root, envFileDirPrefix+suffix)
	if err := os.Mkdir(dir, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, envDirMode); err != nil {
		t.Fatal(err)
	}
	if err := writeEnvMarker(filepath.Join(dir, envFileDirMarkerName)); err != nil {
		t.Fatal(err)
	}
	lock, err := openEnvFileNoFollow(filepath.Join(dir, envFileLockName), os.O_CREATE|os.O_RDWR, envFileMode)
	if err != nil {
		t.Fatal(err)
	}
	envFile, err := openEnvFileNoFollow(filepath.Join(dir, envFileName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, envFileMode)
	if err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	if _, err := envFile.WriteString("TOKEN=secret\n"); err != nil {
		_ = envFile.Close()
		_ = lock.Close()
		t.Fatal(err)
	}
	if err := envFile.Close(); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	return dir, lock
}

type cleanupWarningInvalidRunner struct {
	*reuseEnvCleanupFailureRunner
	labels map[string]string
}

func (r *cleanupWarningInvalidRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	out, stderr, err := r.reuseEnvCleanupFailureRunner.Run(ctx, args...)
	if err == nil && args[0] == "inspect" && r.created.Load() {
		out = reuseInspectWithLabels(out, r.labels)
	}
	return out, stderr, err
}

func TestReuseCleanupWarningDoesNotReturnInvalidHandle(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks unavailable")
	}
	for name, labels := range map[string]map[string]string{
		"fingerprint": {reuseConfigLabel: "incompatible-fingerprint"},
		"ownership":   {managedLabel: "false"},
		"generation":  {creationLabel: "invalid-generation"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnvFileRoot(t)
			runner := &cleanupWarningInvalidRunner{reuseEnvCleanupFailureRunner: &reuseEnvCleanupFailureRunner{reuseCreateRunner: newReuseCreateRunner()}, labels: labels}
			t.Cleanup(func() {
				if runner.envPath == "" {
					return
				}
				dir := filepath.Dir(runner.envPath)
				if state := loadEnvCleanupState(dir); state != nil {
					state.mu.Lock()
					lock := state.lock
					state.lock = nil
					state.lockAcquired = false
					state.mu.Unlock()
					if lock != nil {
						_ = closeEnvFileLock(lock)
					}
					clearEnvCleanupState(state)
				}
				_ = os.RemoveAll(dir)
			})
			ctr, err := Run(context.Background(), "redis:7-alpine", WithName("warning-mismatch"), WithReuse(), WithEnv(map[string]string{"TOKEN": "secret"}), withRunner(runner), withEngine(appleEngine{}))
			if ctr != nil || err == nil || !errors.Is(err, errUnsafeEnvFile) {
				t.Fatalf("got (%v,%v), want no invalid handle and preserved warning", ctr, err)
			}
			if errors.Is(err, ErrReuseMismatch) != (name == "fingerprint") {
				t.Fatalf("wrong mismatch classification: %v", err)
			}
		})
	}
}

func TestOpenEnvFileNoFollowMarksDescriptorNonInheritable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte("A=B\n"), envFileMode); err != nil {
		t.Fatal(err)
	}
	f, err := openEnvFileNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("descriptor flags = %#x, want FD_CLOEXEC", flags)
	}
}

func TestOpenEnvFileNoFollowDoesNotBlockOnFIFO(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fifo")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	type opened struct {
		file *os.File
		err  error
	}
	done := make(chan opened, 1)
	go func() {
		f, err := openEnvFileNoFollow(path, os.O_RDONLY, 0)
		done <- opened{file: f, err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("openEnvFileNoFollow: %v", got.err)
		}
		defer got.file.Close()
		info, err := got.file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().IsRegular() {
			t.Fatal("FIFO was reported as a regular file")
		}
	case <-time.After(5 * time.Second):
		// Opening the write end releases the blocked open so the goroutine
		// does not outlive the test.
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("openEnvFileNoFollow blocked on a FIFO")
	}
}
