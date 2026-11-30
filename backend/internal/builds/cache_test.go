package builds

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
)

// cacheTestService returns a service with build-cache storage wired to a fresh
// temporary root. The registry is returned with cache-path configuration enabled
// so tests can create projects through it.
func cacheTestService(t *testing.T, maxBytes int64, maxFiles int) (*Service, string) {
	t.Helper()
	s, registry := testService(t)
	root := t.TempDir()
	s.WithBuildCache(root, maxBytes, maxFiles)
	registry.WithCachePathsEnabled(true)
	// Keep lock contention tests fast: the production defaults are 30s/100ms.
	s.cacheLockRetry = 20 * time.Millisecond
	return s, root
}

// createCacheProject registers a project with a build command and cache globs.
func createCacheProject(t *testing.T, s *Service, name, command string, paths []string) *projects.Project {
	t.Helper()
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{
		Name:          name,
		BuildCommand:  command,
		DefaultBranch: "main",
		CachePaths:    paths,
	})
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// updateCacheProjectCommand replaces the project build command (the cache globs
// stay as configured).
func updateCacheProjectCommand(t *testing.T, s *Service, projectID, command string) {
	t.Helper()
	if _, err := s.projects.Update(context.Background(), testActor, projectID, projects.Patch{BuildCommand: &command}); err != nil {
		t.Fatal(err)
	}
}

// triggerCacheBuild enqueues one build on the given branch.
func triggerCacheBuild(t *testing.T, s *Service, projectID, branch string) *Build {
	t.Helper()
	build, err := s.Trigger(context.Background(), testActor, projectID, branch)
	if err != nil {
		t.Fatal(err)
	}
	return build
}

// cacheBranchDir is the on-disk cache entry directory for a project/branch.
func cacheBranchDir(root, projectID, branch string) string {
	return filepath.Join(root, projectID, buildCacheBranchKey(branch))
}

// cacheCurrentDir is the active (readable) cache entry directory.
func cacheCurrentDir(root, projectID, branch string) string {
	return filepath.Join(cacheBranchDir(root, projectID, branch), "current")
}

// readCachedFile reads one stored cache file of a project/branch.
func readCachedFile(t *testing.T, root, projectID, branch, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cacheCurrentDir(root, projectID, branch), buildCacheFilesDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read cached file %q: %v", rel, err)
	}
	return string(data)
}

// cacheWriteCommand writes one cacheable file under cache/.
func cacheWriteCommand() string {
	if runtime.GOOS == "windows" {
		return `mkdir cache 2>nul & echo cache-first> cache\payload.txt`
	}
	return "mkdir -p cache && echo cache-first > cache/payload.txt"
}

// cacheReadCommand prints the restored payload, or cache-miss when the restore
// did not happen. It never creates the file, so a hit is real restored content.
func cacheReadCommand() string {
	if runtime.GOOS == "windows" {
		return `if exist cache\payload.txt (type cache\payload.txt) else (echo cache-miss)`
	}
	return `if [ -f cache/payload.txt ]; then cat cache/payload.txt; else echo cache-miss; fi`
}

// cacheSlowWriteCommand writes the marker and then stays busy long enough for a
// second parallel worker to overlap this build's restore/save.
func cacheSlowWriteCommand() string {
	if runtime.GOOS == "windows" {
		return cacheWriteCommand() + " & ping -n 2 127.0.0.1 >nul"
	}
	return cacheWriteCommand() + " && sleep 1"
}

// cacheFailCommand writes a new marker and fails, so the test can prove a failed
// build never replaces the previous cache.
func cacheFailCommand() string {
	if runtime.GOOS == "windows" {
		return `mkdir cache 2>nul & echo cache-second> cache\payload.txt & exit /b 7`
	}
	return "mkdir -p cache && echo cache-second > cache/payload.txt && exit 7"
}

// TestBuildCacheSaveAndRestore is the core worker path: a successful build saves
// the matched files, the next build of the same project/branch restores them
// before its command runs, and a different branch has its own key (no restore).
func TestBuildCacheSaveAndRestore(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-roundtrip", cacheWriteCommand(), []string{"cache/**"})

	first := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, first.ID, StatusSucceeded)
	waitForLog(t, s, first.ID, "saved 1 build cache file(s)")
	if content := readCachedFile(t, root, project.ID, "main", "cache/payload.txt"); !strings.Contains(content, "cache-first") {
		t.Fatalf("cached payload = %q", content)
	}

	// The second build only reports the restored content; it must not create it.
	updateCacheProjectCommand(t, s, project.ID, cacheReadCommand())
	second := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, second.ID, StatusSucceeded)
	text := waitForLog(t, s, second.ID, "restored 1 build cache file(s)")
	if !strings.Contains(text, "cache-first") {
		t.Fatalf("restored content missing from the build log: %s", text)
	}

	// A different branch derives a different key and sees no entry.
	other := triggerCacheBuild(t, s, project.ID, "feature/isolated")
	waitForStatus(t, s, other.ID, StatusSucceeded)
	text = waitForLog(t, s, other.ID, "no build cache entry for this project/branch")
	if !strings.Contains(text, "cache-miss") {
		t.Fatalf("different branch unexpectedly restored a cache: %s", text)
	}
	if strings.Contains(text, "restored 1 build cache file(s)") {
		t.Fatalf("different branch restored main's cache: %s", text)
	}
}

// TestBuildCacheFailedBuildKeepsPreviousCache proves the save only happens on a
// succeeded build: a failing build that rewrites the same cache path must not
// touch the existing entry, and a later successful build still restores the old
// content.
func TestBuildCacheFailedBuildKeepsPreviousCache(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-failure", cacheWriteCommand(), []string{"cache/**"})

	first := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, first.ID, StatusSucceeded)
	waitForLog(t, s, first.ID, "saved 1 build cache file(s)")
	if content := readCachedFile(t, root, project.ID, "main", "cache/payload.txt"); !strings.Contains(content, "cache-first") {
		t.Fatalf("initial cached payload = %q", content)
	}

	// The failed build rewrites the cache path with different content, then exits
	// non-zero. No save may run.
	updateCacheProjectCommand(t, s, project.ID, cacheFailCommand())
	failed := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, failed.ID, StatusFailed)
	failedText := waitForLog(t, s, failed.ID, "build failed")
	if strings.Contains(failedText, "saved 1 build cache file(s)") {
		t.Fatalf("failed build saved a cache: %s", failedText)
	}
	if content := readCachedFile(t, root, project.ID, "main", "cache/payload.txt"); !strings.Contains(content, "cache-first") {
		t.Fatalf("failed build replaced the cache with %q", content)
	}

	// A later successful build still restores the previous cache content.
	updateCacheProjectCommand(t, s, project.ID, cacheReadCommand())
	third := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, third.ID, StatusSucceeded)
	text := waitForLog(t, s, third.ID, "restored 1 build cache file(s)")
	if !strings.Contains(text, "cache-first") || strings.Contains(text, "cache-second") {
		t.Fatalf("later build restored the failed build's content: %s", text)
	}
}

// TestBuildCacheFileCountLimitSkipsSave proves a file-count limit breach skips
// the save with a warning but keeps the build successful and leaves no entry.
func TestBuildCacheFileCountLimitSkipsSave(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, 2)
	startWorker(t, s)
	var command string
	if runtime.GOOS == "windows" {
		command = `mkdir cache 2>nul & echo a> cache\a.txt & echo b> cache\b.txt & echo c> cache\c.txt`
	} else {
		command = "mkdir -p cache && echo a > cache/a.txt && echo b > cache/b.txt && echo c > cache/c.txt"
	}
	project := createCacheProject(t, s, "cache-file-limit", command, []string{"cache/**"})
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build cache save skipped")
	if !strings.Contains(text, "3 files exceed the limit of 2") {
		t.Fatalf("file-count limit warning = %s", text)
	}
	if _, err := os.Stat(filepath.Join(cacheBranchDir(root, project.ID, "main"), "current")); !os.IsNotExist(err) {
		t.Fatalf("cache entry exists after a skipped save (stat err=%v)", err)
	}
}

// TestBuildCacheSizeLimitSkipsSave proves a byte-limit breach skips the save with
// a warning but keeps the build successful and leaves no entry.
func TestBuildCacheSizeLimitSkipsSave(t *testing.T) {
	s, root := cacheTestService(t, 8, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	var command string
	if runtime.GOOS == "windows" {
		command = `mkdir cache 2>nul & echo 0123456789> cache\payload.bin`
	} else {
		command = "mkdir -p cache && echo 0123456789 > cache/payload.bin"
	}
	project := createCacheProject(t, s, "cache-size-limit", command, []string{"cache/**"})
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build cache save skipped")
	if !strings.Contains(text, "exceed the size limit") {
		t.Fatalf("size limit warning = %s", text)
	}
	if _, err := os.Stat(filepath.Join(cacheBranchDir(root, project.ID, "main"), "current")); !os.IsNotExist(err) {
		t.Fatalf("cache entry exists after a skipped save (stat err=%v)", err)
	}
}

// TestBuildCacheSaveSkipsLinkedFiles proves the cache collection never follows a
// directory junction/symlink: a linked directory under a matched glob is skipped
// while the regular file is stored. (The matcher is shared with artifact
// collection, whose unit tests cover the full symlink matrix.)
func TestBuildCacheSaveSkipsLinkedFiles(t *testing.T) {
	outside := t.TempDir()
	writeArtifactWorkspaceFile(t, outside, "secret.txt", "outside-secret")
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	var command string
	if runtime.GOOS == "windows" {
		command = `mkdir cache 2>nul & echo regular> cache\regular.txt & mklink /J cache\outlink "` + outside + `"`
	} else {
		command = "mkdir -p cache && echo regular > cache/regular.txt && ln -s '" + outside + "' cache/outlink"
	}
	project := createCacheProject(t, s, "cache-links", command, []string{"cache/**"})
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	waitForLog(t, s, build.ID, "saved 1 build cache file(s)")
	manifest, err := readBuildCacheManifest(cacheCurrentDir(root, project.ID, "main"), DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Path != "cache/regular.txt" {
		t.Fatalf("cached link set = %+v", manifest.Files)
	}
}

// writeCacheManifest seeds a cache entry manually (for restore-security tests).
func writeCacheManifest(t *testing.T, dir string, manifest buildCacheManifest) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, buildCacheFilesDir), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, buildCacheManifestName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestBuildCacheRestoreRejectsTraversalAndLinks proves a tampered or corrupt
// cache entry can never write outside the workspace: manifest paths escape the
// root, symlinked cache files are refused, and the build continues successfully
// with only a warning.
func TestBuildCacheRestoreRejectsTraversalAndLinks(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-malicious", cacheReadCommand(), []string{"cache/**"})
	branchKey := buildCacheBranchKey("main")
	dir := cacheCurrentDir(root, project.ID, "main")

	// 1. A manifest path that escapes the workspace is rejected.
	writeCacheManifest(t, dir, buildCacheManifest{
		Version: buildCacheManifestVersion, ProjectID: project.ID, BranchHash: branchKey,
		Files: []buildCacheManifestFile{{Path: "../escape.txt", Size: 4}}, TotalBytes: 4,
	})
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build cache restore skipped")
	if !strings.Contains(text, "cache-miss") {
		t.Fatalf("tampered cache was not skipped: %s", text)
	}

	// 2. A cache file that is a symlink pointing outside the cache root is
	// refused by the rooted open. Creating symlinks may fail on Windows without
	// the privilege; the case is skipped there.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCacheManifest(t, dir, buildCacheManifest{
		Version: buildCacheManifestVersion, ProjectID: project.ID, BranchHash: branchKey,
		Files: []buildCacheManifestFile{{Path: "cache/payload.txt", Size: 6}}, TotalBytes: 6,
	})
	linkParent := filepath.Join(dir, buildCacheFilesDir, "cache")
	if err := os.MkdirAll(linkParent, 0o700); err != nil {
		t.Fatal(err)
	}
	linkCreated := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(linkParent, "payload.txt")) == nil
	if !linkCreated {
		t.Logf("cache symlink case skipped: OS refused to create a symlink")
		if err := os.WriteFile(filepath.Join(linkParent, "payload.txt"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	build = triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	if linkCreated {
		text = waitForLog(t, s, build.ID, "build cache restore skipped")
		if !strings.Contains(text, "cache-miss") {
			t.Fatalf("symlinked cache file was restored: %s", text)
		}
	}
}

// TestEnsureRestoreDestinationSafeRejectsLinks unit-tests the restore destination
// guard: an existing symlink component (or a file where a directory is needed)
// is refused, missing components and regular files are allowed.
func TestEnsureRestoreDestinationSafeRejectsLinks(t *testing.T) {
	root := t.TempDir()
	writeArtifactWorkspaceFile(t, root, "cache/regular.txt", "ok")
	if err := ensureRestoreDestinationSafe(root, "cache/regular.txt"); err != nil {
		t.Fatalf("regular destination rejected: %v", err)
	}
	if err := ensureRestoreDestinationSafe(root, "missing/nested.txt"); err != nil {
		t.Fatalf("missing destination rejected: %v", err)
	}
	// A file where the manifest needs a directory parent is refused.
	if err := ensureRestoreDestinationSafe(root, "cache/regular.txt/nested.txt"); err == nil {
		t.Fatal("destination with a file parent accepted")
	}
	outside := t.TempDir()
	linkPath := filepath.Join(root, "linked")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Logf("symlink destination case skipped: %v", err)
		return
	}
	if err := ensureRestoreDestinationSafe(root, "linked/payload.txt"); err == nil {
		t.Fatal("destination through a symlink accepted")
	}
}

// TestBuildCacheEmptyMatchKeepsPreviousCache proves the documented empty-match
// choice: a successful build whose cache globs match nothing keeps the previous
// cache entry (one empty build must not throw away a usable cache) and only
// writes a warning.
func TestBuildCacheEmptyMatchKeepsPreviousCache(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-empty-match", cacheWriteCommand(), []string{"cache/**"})
	first := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, first.ID, StatusSucceeded)
	waitForLog(t, s, first.ID, "saved 1 build cache file(s)")

	// A successful build that removes the restored file produces no matching file
	// and must keep the old cache entry.
	var removeCommand string
	if runtime.GOOS == "windows" {
		removeCommand = `del cache\payload.txt`
	} else {
		removeCommand = "rm -f cache/payload.txt"
	}
	updateCacheProjectCommand(t, s, project.ID, removeCommand)
	second := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, second.ID, StatusSucceeded)
	text := waitForLog(t, s, second.ID, "no files matched the build cache paths; keeping the existing cache")
	if !strings.Contains(text, "build succeeded") {
		t.Fatalf("empty-match build did not succeed: %s", text)
	}
	if content := readCachedFile(t, root, project.ID, "main", "cache/payload.txt"); !strings.Contains(content, "cache-first") {
		t.Fatalf("empty-match build replaced the cache with %q", content)
	}
}

// TestBuildCacheParallelWorkersSameKey runs two builds of the same
// project/branch on two parallel workers: the advisory lock serializes
// restore/save without failing either build, the final cache is complete and a
// later build restores it.
func TestBuildCacheParallelWorkersSameKey(t *testing.T) {
	s, root := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	s.WithWorkers(2)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-parallel", cacheSlowWriteCommand(), []string{"cache/**"})

	first := triggerCacheBuild(t, s, project.ID, "main")
	second := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, first.ID, StatusSucceeded)
	waitForStatus(t, s, second.ID, StatusSucceeded)
	for _, build := range []*Build{first, second} {
		text := waitForLog(t, s, build.ID, "build succeeded")
		if strings.Contains(text, "lock wait timed out") {
			t.Fatalf("parallel build of the same key timed out on its cache lock: %s", text)
		}
	}
	// The surviving cache entry is complete and restorable.
	manifest, err := readBuildCacheManifest(cacheCurrentDir(root, project.ID, "main"), DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].Path != "cache/payload.txt" {
		t.Fatalf("final cache manifest = %+v", manifest.Files)
	}
	updateCacheProjectCommand(t, s, project.ID, cacheReadCommand())
	third := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, third.ID, StatusSucceeded)
	text := waitForLog(t, s, third.ID, "restored 1 build cache file(s)")
	if !strings.Contains(text, "cache-first") {
		t.Fatalf("final cache is not usable: %s", text)
	}
}

// TestBuildCacheDifferentProjectsDoNotBlock proves the lock is keyed by
// (project, branch): holding project A's cache lock does not delay project B's
// build. A collision would make B wait for the lock timeout (the test shrinks the
// timeout to 2s), which the elapsed-time assertion and the log check would catch.
func TestBuildCacheDifferentProjectsDoNotBlock(t *testing.T) {
	s, _ := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	s.cacheLockTimeout = 2 * time.Second
	startWorker(t, s)
	held := createCacheProject(t, s, "cache-lock-holder", cacheWriteCommand(), []string{"cache/**"})
	other := createCacheProject(t, s, "cache-lock-other", cacheWriteCommand(), []string{"cache/**"})

	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var acquired bool
	key := held.ID + ":" + buildCacheBranchKey("main")
	if err = conn.QueryRowContext(ctx, buildCacheLockQuery, key).Scan(&acquired); err != nil || !acquired {
		t.Fatalf("hold project A cache lock: acquired=%v err=%v", acquired, err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock_all()`) }()

	start := time.Now()
	build := triggerCacheBuild(t, s, other.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	elapsed := time.Since(start)
	text := waitForLog(t, s, build.ID, "saved 1 build cache file(s)")
	if strings.Contains(text, "lock wait timed out") {
		t.Fatalf("project B waited on project A's cache lock: %s", text)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("project B build took %s while another project's cache lock was held; locks are not keyed per project", elapsed)
	}
}

// TestBuildCacheLockTimeoutKeepsBuildSuccessful proves a held same-key lock is a
// best-effort skip: restore and save each wait up to the (test-shrunk) timeout,
// log a warning, and the build still succeeds with its artifacts unaffected.
func TestBuildCacheLockTimeoutKeepsBuildSuccessful(t *testing.T) {
	s, _ := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	s.cacheLockTimeout = 300 * time.Millisecond
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-locked", cacheWriteCommand(), []string{"cache/**"})

	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var acquired bool
	key := project.ID + ":" + buildCacheBranchKey("main")
	if err = conn.QueryRowContext(ctx, buildCacheLockQuery, key).Scan(&acquired); err != nil || !acquired {
		t.Fatalf("hold cache lock: acquired=%v err=%v", acquired, err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock_all()`) }()

	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build cache lock wait timed out")
	if !strings.Contains(text, "continuing without cache") {
		t.Fatalf("lock-timeout warning = %s", text)
	}
	if !strings.Contains(text, "build succeeded") {
		t.Fatalf("build did not succeed after a cache lock timeout: %s", text)
	}
}

// TestBuildCacheUnwritableRootKeepsBuildSuccessful proves a broken cache root
// (here a regular file, so the per-key directory cannot be created) only writes
// sanitized warnings: the build succeeds, and the build log never contains the
// host cache root.
func TestBuildCacheUnwritableRootKeepsBuildSuccessful(t *testing.T) {
	s, _ := testService(t)
	s.projects.WithCachePathsEnabled(true)
	root := filepath.Join(t.TempDir(), "cache-root-file")
	if err := os.WriteFile(root, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.WithBuildCache(root, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-unwritable", cacheWriteCommand(), []string{"cache/**"})
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build cache save skipped")
	if strings.Contains(text, root) {
		t.Fatalf("build log leaked the host cache root: %s", text)
	}
	if !strings.Contains(text, "<cache root>") {
		t.Fatalf("build log is missing the cache-root placeholder: %s", text)
	}
}

// TestBuildCacheLockFailureSkipsGracefully unit-tests the lock helper: a service
// whose database connection is unusable must return no lock (best-effort) instead
// of panicking or blocking.
func TestBuildCacheLockFailureSkipsGracefully(t *testing.T) {
	s, _ := testService(t)
	s.WithBuildCache(t.TempDir(), DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	_ = s.db.Close()
	if lock := s.acquireBuildCacheLock(context.Background(), "project", "branchkey", nil); lock != nil {
		t.Fatal("acquired a cache lock on a closed database")
	}
}

// TestBuildCacheNoProjectPathsIsNoop proves a project without cachePaths never
// reads or writes a cache directory: the build succeeds with no cache log lines.
func TestBuildCacheNoProjectPathsIsNoop(t *testing.T) {
	s, _ := cacheTestService(t, DefaultBuildCacheMaxBytes, DefaultBuildCacheMaxFiles)
	startWorker(t, s)
	project := createCacheProject(t, s, "cache-none", cacheWriteCommand(), nil)
	build := triggerCacheBuild(t, s, project.ID, "main")
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "build succeeded")
	for _, unexpected := range []string{"restored", "saved 1 build cache", "build cache"} {
		if strings.Contains(text, unexpected) {
			t.Fatalf("project without cachePaths wrote cache log %q: %s", unexpected, text)
		}
	}
}

// TestBuildCacheBranchKeyIsSafe pins the cache directory naming: different
// branches get different fixed-size hex keys and no git ref character reaches the
// filesystem path.
func TestBuildCacheBranchKeyIsSafe(t *testing.T) {
	key := buildCacheBranchKey("feature/../../etc")
	if len(key) != 16 {
		t.Fatalf("branch key length = %d, want 16", len(key))
	}
	for _, char := range key {
		if !strings.ContainsRune("0123456789abcdef", char) {
			t.Fatalf("branch key %q is not lowercase hex", key)
		}
	}
	if buildCacheBranchKey("main") == buildCacheBranchKey("feature/x") {
		t.Fatal("different branches share a cache key")
	}
	if got, want := cacheBranchDir("/root", "project", "main"), filepath.Join("/root", "project", buildCacheBranchKey("main")); got != want {
		t.Fatalf("cache dir = %q, want %q", got, want)
	}
}
