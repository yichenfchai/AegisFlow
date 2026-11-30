package builds

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Build cache (batch 2): a successful build saves the files matched by the
// project's cachePaths into a per-project/branch directory under
// AEGIS_BUILD_CACHE_DIR, and the next build of the same project/branch restores
// them before its first stage. The cache is a pure optimization:
//
//   - AEGIS_BUILD_CACHE_DIR is the master switch; unset disables restore and
//     save entirely (the pre-cache behavior, byte for byte).
//   - A project without cachePaths never touches a cache directory.
//   - Every restore/save failure only writes a build system line and a server
//     warning; it never changes the build status, artifacts or exit codes, and a
//     failed save never replaces the previous cache.
//   - Restore and save of one (project, branch) key are serialized with a
//     PostgreSQL session advisory lock on a dedicated connection, so parallel
//     workers on one replica and replicas sharing the directory cannot corrupt
//     the same cache. Different keys use different lock hashes and different
//     directories and never block each other.
//
// The cache content is never served by the API and never executed: it is only
// copied back into a build workspace, with the same path/symlink/size security
// rules as artifact collection.
const (
	// DefaultBuildCacheMaxBytes caps one project/branch cache entry (1 GiB).
	DefaultBuildCacheMaxBytes int64 = 1 << 30
	// DefaultBuildCacheMaxFiles caps one project/branch cache entry.
	DefaultBuildCacheMaxFiles = 10000
	// defaultBuildCacheLockTimeout bounds how long restore/save waits for the
	// per-key advisory lock. On timeout the build continues without the cache.
	defaultBuildCacheLockTimeout = 30 * time.Second
	// defaultBuildCacheLockRetry is the try-lock poll interval. A try-lock poll
	// (instead of a blocking pg_advisory_lock) makes cancellation unambiguous:
	// the attempt either returns the lock or not, so a cancelled context can
	// never leave a lock acquired behind.
	defaultBuildCacheLockRetry = 100 * time.Millisecond
	// buildCacheManifestVersion is the on-disk format version. A different
	// version is treated as a cache miss, never as an error that affects the
	// build.
	buildCacheManifestVersion = 1
	// buildCacheManifestName and buildCacheFilesDir define the cache layout:
	// <root>/<projectID>/<branchHash>/current/{manifest.json,files/<rel>}.
	// `current` is only ever replaced by a directory rename, so a reader under
	// the lock sees either the whole old or the whole new cache.
	buildCacheManifestName = "manifest.json"
	buildCacheFilesDir     = "files"
	// buildCacheStagingPrefix and buildCachePreviousPrefix mark the in-progress
	// and being-replaced directories inside one key's directory. They are never
	// read as a cache; leftover ones are removed by the next save (or restore)
	// under the same lock.
	buildCacheStagingPrefix  = ".staging-"
	buildCachePreviousPrefix = ".previous-"
	// maxBuildCacheManifestBytes bounds the manifest read: a corrupt or hostile
	// file must not make the worker allocate without limit.
	maxBuildCacheManifestBytes = 8 << 20
	// maxBuildCacheEntryPathBytes bounds one manifest path. The configured globs
	// are at most 256 bytes, but a match can be deeper; the bound keeps a
	// manifest entry well inside filesystem/buffer limits.
	maxBuildCacheEntryPathBytes = 4096
)

// WithBuildCache configures per-project/branch build caching. An empty root
// disables restore and save (the default); non-positive limits fall back to the
// documented defaults so a partially wired deployment cannot read or write a
// cache without bounds.
func (s *Service) WithBuildCache(root string, maxBytes int64, maxFiles int) *Service {
	s.buildCacheRoot = root
	if maxBytes <= 0 {
		maxBytes = DefaultBuildCacheMaxBytes
	}
	if maxFiles <= 0 {
		maxFiles = DefaultBuildCacheMaxFiles
	}
	s.buildCacheMaxBytes = maxBytes
	s.buildCacheMaxFiles = maxFiles
	return s
}

// buildCacheEnabled reports whether this deployment persists build caches.
func (s *Service) buildCacheEnabled() bool { return s.buildCacheRoot != "" }

// buildCacheBranchKey turns a branch name into a safe, fixed-size directory
// component. Hashing (rather than sanitizing) keeps arbitrary git ref names
// from creating nested paths, and the 16 hex chars give 64 bits of separation
// between branches while keeping paths short.
func buildCacheBranchKey(branch string) string {
	sum := sha256.Sum256([]byte(branch))
	return hex.EncodeToString(sum[:])[:16]
}

// buildCacheDir returns the per-(project, branch) cache directory.
func (s *Service) buildCacheDir(projectID, branchKey string) string {
	return filepath.Join(s.buildCacheRoot, projectID, branchKey)
}

// buildCacheManifest is the on-disk index of one cache entry. The manifest is
// the authority for both restore and the limit checks: only listed regular files
// with the recorded size are copied, and a listed file missing from disk makes
// the whole entry a cache miss instead of a partial restore of unknown content.
type buildCacheManifest struct {
	Version    int                      `json:"version"`
	ProjectID  string                   `json:"projectId"`
	BranchHash string                   `json:"branchHash"`
	CreatedAt  int64                    `json:"createdAt"`
	TotalBytes int64                    `json:"totalBytes"`
	Files      []buildCacheManifestFile `json:"files"`
}

type buildCacheManifestFile struct {
	// Path is the '/'-separated path relative to the build workspace root; the
	// stored bytes live at <entry>/files/<Path>.
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// buildCacheLock is one held per-key advisory lock. The lock lives on a
// dedicated connection (session-scoped) so it is independent of the pool
// transactions; release unlocks and returns the connection.
type buildCacheLock struct {
	conn *sql.Conn
	once sync.Once
}

// buildCacheLockQuery is the try-lock statement. The key is namespaced by
// database and schema like the worker lease, so independent test schemas and
// deployments sharing one PostgreSQL do not contend.
const buildCacheLockQuery = `SELECT pg_try_advisory_lock(hashtextextended(current_database() || ':' || current_schema() || ':aegisflow:builds:cache:' || $1, 0))`

// acquireBuildCacheLock waits up to the configured timeout for the (project,
// branch) lock. A nil result means the caller must skip the cache operation:
// the build continues exactly as if caching were disabled. The function never
// returns an error because every failure is best-effort by design.
func (s *Service) acquireBuildCacheLock(ctx context.Context, projectID, branchKey string, writer *logWriter) *buildCacheLock {
	if s.db == nil {
		return nil
	}
	timeout := s.cacheLockTimeout
	if timeout <= 0 {
		timeout = defaultBuildCacheLockTimeout
	}
	retry := s.cacheLockRetry
	if retry <= 0 {
		retry = defaultBuildCacheLockRetry
	}
	lockCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := s.db.Conn(lockCtx)
	if err != nil {
		if ctx.Err() == nil {
			s.buildCacheWarning(writer, "build cache lock unavailable; continuing without cache", err, "")
		}
		return nil
	}
	key := projectID + ":" + branchKey
	for {
		var acquired bool
		if err = conn.QueryRowContext(lockCtx, buildCacheLockQuery, key).Scan(&acquired); err != nil {
			_ = conn.Close()
			if ctx.Err() == nil {
				s.buildCacheWarning(writer, "build cache lock unavailable; continuing without cache", err, "")
			}
			return nil
		}
		if acquired {
			return &buildCacheLock{conn: conn}
		}
		select {
		case <-lockCtx.Done():
			_ = conn.Close()
			// A build that is being cancelled/timed out must not report a cache
			// warning; the stage loop classifies the stop reason itself.
			if ctx.Err() == nil {
				s.buildCacheWarning(writer, fmt.Sprintf("build cache lock wait timed out after %s; continuing without cache", timeout), nil, "")
			}
			return nil
		case <-time.After(retry):
		}
	}
}

// release unlocks the session advisory lock and returns the dedicated
// connection to the pool. Safe to call on a nil lock.
func (l *buildCacheLock) release() {
	if l == nil || l.conn == nil {
		return
	}
	l.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// This connection only ever holds the cache lock, so unlock_all is exact.
		_, _ = l.conn.ExecContext(ctx, `SELECT pg_advisory_unlock_all()`)
		_ = l.conn.Close()
	})
}

// cachePathsForBuild resolves the project's configured cache globs for the
// worker. A read failure is a warning, not a build failure: the cache is an
// optimization and must never change the build outcome.
func (s *Service) cachePathsForBuild(projectID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.projects.CachePaths(ctx, projectID)
}

// restoreBuildCache copies every file of the (project, branch) cache entry into
// root (the post-clone exec directory, or the workspace root without a clone).
// It runs after the workspace is ready and before the first stage. Results:
//   - hit: `restored N build cache file(s) (size)` system line;
//   - miss/disabled: nothing (a miss is the normal first-build state);
//   - any anomaly: a `build cache restore skipped: ...` system line and a
//     server warning, then the build continues with whatever was restored.
func (s *Service) restoreBuildCache(ctx context.Context, build *Build, root string, writer *logWriter) {
	if !s.buildCacheEnabled() {
		return
	}
	patterns, err := s.cachePathsForBuild(build.ProjectID)
	if err != nil {
		s.buildCacheWarning(writer, "build cache configuration unavailable; continuing without cache", err, "")
		return
	}
	if len(patterns) == 0 {
		return
	}
	branchKey := buildCacheBranchKey(build.Branch)
	lock := s.acquireBuildCacheLock(ctx, build.ProjectID, branchKey, writer)
	if lock == nil {
		return
	}
	defer lock.release()

	dir := s.buildCacheDir(build.ProjectID, branchKey)
	removeStaleBuildCacheDirs(dir)
	// The entry's `current` directory is the only readable copy: a staged save
	// or a replaced backup is never treated as a cache.
	currentDir := filepath.Join(dir, "current")
	manifest, err := readBuildCacheManifest(currentDir, s.buildCacheMaxBytes, s.buildCacheMaxFiles)
	if errors.Is(err, fs.ErrNotExist) {
		writer.systemf("no build cache entry for this project/branch")
		return
	}
	if err != nil {
		s.buildCacheWarning(writer, "build cache restore skipped", err, root)
		return
	}
	cacheFilesRoot := filepath.Join(currentDir, buildCacheFilesDir)
	cacheRoot, err := os.OpenRoot(cacheFilesRoot)
	if err != nil {
		s.buildCacheWarning(writer, "build cache restore skipped", fmt.Errorf("open cache files: %w", err), root)
		return
	}
	defer cacheRoot.Close()
	workRoot, err := os.OpenRoot(root)
	if err != nil {
		s.buildCacheWarning(writer, "build cache restore skipped", fmt.Errorf("open build workspace: %w", err), root)
		return
	}
	defer workRoot.Close()

	restored := 0
	var restoredBytes int64
	for _, entry := range manifest.Files {
		if ctx.Err() != nil {
			// Cancelled/timed-out/shutting down: keep what was restored and let
			// the stage loop classify the stop; no warning is warranted.
			return
		}
		if err = restoreBuildCacheFile(cacheRoot, workRoot, root, entry); err != nil {
			s.buildCacheWarning(writer, "build cache restore skipped", err, root)
			return
		}
		restored++
		restoredBytes += entry.Size
	}
	if err = ctx.Err(); err != nil {
		return
	}
	writer.systemf("restored %d build cache file(s) (%s)", restored, formatBytes(restoredBytes))
}

// restoreBuildCacheFile validates and copies one manifest entry from the cache
// into the workspace. Both sides are opened through os.Root so a symlink
// swapped in after the checks cannot make either read or write escape its root;
// the manifest size is enforced byte-for-byte so a truncated or tampered cache
// file aborts the restore instead of injecting unknown content.
func restoreBuildCacheFile(cacheRoot, workRoot *os.Root, root string, entry buildCacheManifestFile) error {
	if err := validateBuildCacheEntryPath(entry.Path); err != nil {
		return err
	}
	if err := ensureRestoreDestinationSafe(root, entry.Path); err != nil {
		return err
	}
	source, err := cacheRoot.Open(filepath.FromSlash(entry.Path))
	if err != nil {
		return fmt.Errorf("open cached file %q: %w", entry.Path, err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("inspect cached file %q: %w", entry.Path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cached entry %q is not a regular file", entry.Path)
	}
	if info.Size() != entry.Size {
		return fmt.Errorf("cached entry %q has size %d, manifest says %d", entry.Path, info.Size(), entry.Size)
	}
	// Create the (missing) parent directories through the workspace Root; an
	// existing symlink component is rejected above.
	if parent := path.Dir(entry.Path); parent != "." {
		if err = workRoot.MkdirAll(filepath.FromSlash(parent), 0o700); err != nil {
			return fmt.Errorf("create restore directory for %q: %w", entry.Path, err)
		}
	}
	dest, err := workRoot.OpenFile(filepath.FromSlash(entry.Path), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open restore target %q: %w", entry.Path, err)
	}
	written, copyErr := io.Copy(dest, io.LimitReader(source, entry.Size+1))
	closeErr := dest.Close()
	if copyErr != nil {
		return fmt.Errorf("restore cached file %q: %w", entry.Path, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close restored file %q: %w", entry.Path, closeErr)
	}
	if written != entry.Size {
		return fmt.Errorf("cached entry %q changed while restoring (%d of %d bytes)", entry.Path, written, entry.Size)
	}
	return nil
}

// saveBuildCache collects the files matched by the project's cachePaths from
// the workspace and atomically replaces the (project, branch) cache entry. It
// runs only after the build reached the succeeded terminal state, so a failed,
// cancelled or interrupted build never writes a cache. The new entry is staged
// as a separate directory, completed (files + manifest), and only then renamed
// over `current`; any failure removes the staging directory and leaves the old
// cache untouched. An empty match keeps the old cache (one empty build must not
// throw away a usable cache) with a system warning. Limit breaches skip the save
// with a warning and keep the previous cache; the build stays succeeded.
func (s *Service) saveBuildCache(ctx context.Context, build *Build, root string, writer *logWriter) {
	if !s.buildCacheEnabled() {
		return
	}
	patterns, err := s.cachePathsForBuild(build.ProjectID)
	if err != nil {
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("load project cache paths: %w", err), root)
		return
	}
	if len(patterns) == 0 {
		return
	}
	branchKey := buildCacheBranchKey(build.Branch)
	lock := s.acquireBuildCacheLock(ctx, build.ProjectID, branchKey, writer)
	if lock == nil {
		return
	}
	defer lock.release()

	candidates, err := matchArtifacts(root, patterns)
	if err != nil {
		s.buildCacheWarning(writer, "build cache save skipped", err, root)
		return
	}
	if len(candidates) == 0 {
		writer.systemf("no files matched the build cache paths; keeping the existing cache")
		return
	}
	if len(candidates) > s.buildCacheMaxFiles {
		writer.systemf("build cache save skipped: %d files exceed the limit of %d; the existing cache is kept", len(candidates), s.buildCacheMaxFiles)
		return
	}
	var total int64
	for _, candidate := range candidates {
		total += candidate.size
		if total > s.buildCacheMaxBytes {
			writer.systemf("build cache save skipped: matched files exceed the size limit of %s; the existing cache is kept", formatBytes(s.buildCacheMaxBytes))
			return
		}
	}

	dir := s.buildCacheDir(build.ProjectID, branchKey)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("create cache directory: %w", err), root)
		return
	}
	if err = os.Chmod(dir, 0o700); err != nil {
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("secure cache directory: %w", err), root)
		return
	}
	removeStaleBuildCacheDirs(dir)
	staging, err := os.MkdirTemp(dir, buildCacheStagingPrefix)
	if err != nil {
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("create staging directory: %w", err), root)
		return
	}
	cleanup := func() { _ = os.RemoveAll(staging) }
	filesDir := filepath.Join(staging, buildCacheFilesDir)
	if err = os.MkdirAll(filesDir, 0o700); err != nil {
		cleanup()
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("create cache files directory: %w", err), root)
		return
	}
	workRoot, err := os.OpenRoot(root)
	if err != nil {
		cleanup()
		s.buildCacheWarning(writer, "build cache save skipped", fmt.Errorf("open build workspace: %w", err), root)
		return
	}
	defer workRoot.Close()
	stored := make([]buildCacheManifestFile, 0, len(candidates))
	var savedBytes int64
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			cleanup()
			return
		}
		size, copyErr := copyBuildCacheFile(workRoot, candidate, filesDir, s.buildCacheMaxBytes-savedBytes)
		if copyErr != nil {
			cleanup()
			s.buildCacheWarning(writer, "build cache save skipped", copyErr, root)
			return
		}
		savedBytes += size
		stored = append(stored, buildCacheManifestFile{Path: candidate.rel, Size: size})
	}
	manifest := buildCacheManifest{
		Version:    buildCacheManifestVersion,
		ProjectID:  build.ProjectID,
		BranchHash: branchKey,
		CreatedAt:  time.Now().Unix(),
		TotalBytes: savedBytes,
		Files:      stored,
	}
	if err = writeBuildCacheManifest(staging, manifest); err != nil {
		cleanup()
		s.buildCacheWarning(writer, "build cache save skipped", err, root)
		return
	}
	if err = activateBuildCache(staging, dir); err != nil {
		cleanup()
		s.buildCacheWarning(writer, "build cache save skipped", err, root)
		return
	}
	writer.systemf("saved %d build cache file(s) (%s)", len(stored), formatBytes(savedBytes))
}

// copyBuildCacheFile copies one matched workspace file into the staging files
// directory, hashing nothing (the cache is not content-addressed): the manifest
// records the collected path and size. The source is read through the workspace
// Root and re-checked as a regular file, so a path swapped for a link after the
// match cannot read outside the workspace. remaining is the byte budget left;
// a file that grew past it aborts the save (keeping the old cache).
func copyBuildCacheFile(workRoot *os.Root, candidate artifactCandidate, filesDir string, remaining int64) (int64, error) {
	source, err := workRoot.Open(filepath.FromSlash(candidate.rel))
	if err != nil {
		return 0, fmt.Errorf("open cache source %q: %w", candidate.rel, err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return 0, fmt.Errorf("inspect cache source %q: %w", candidate.rel, err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("cache source %q is no longer a regular file", candidate.rel)
	}
	target := filepath.Join(filesDir, filepath.FromSlash(candidate.rel))
	if err = ensureWithinRoot(filesDir, target); err != nil {
		return 0, err
	}
	if parent := filepath.Dir(target); parent != filesDir {
		if err = os.MkdirAll(parent, 0o700); err != nil {
			return 0, fmt.Errorf("create cache directory for %q: %w", candidate.rel, err)
		}
	}
	dest, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create cache file %q: %w", candidate.rel, err)
	}
	written, copyErr := io.Copy(dest, io.LimitReader(source, remaining+1))
	closeErr := dest.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("copy cache file %q: %w", candidate.rel, copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close cache file %q: %w", candidate.rel, closeErr)
	}
	if written > remaining {
		return 0, fmt.Errorf("cache file %q exceeds the remaining size limit", candidate.rel)
	}
	return written, nil
}

// writeBuildCacheManifest writes the manifest inside the staging directory and
// syncs it before activation, so an activated entry always has a complete
// index. The file is 0600 like every other cache file.
func writeBuildCacheManifest(staging string, manifest buildCacheManifest) error {
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode cache manifest: %w", err)
	}
	target := filepath.Join(staging, buildCacheManifestName)
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create cache manifest: %w", err)
	}
	if _, err = file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write cache manifest: %w", err)
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync cache manifest: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close cache manifest: %w", err)
	}
	return nil
}

// activateBuildCache makes a completed staging directory the entry's `current`
// via directory renames. The old cache is preserved until the new one is fully
// written (staging is complete before this function runs) and is restored if
// the final rename fails; the reader always sees a whole directory. Only one
// process can be here for a key because the caller holds the advisory lock.
func activateBuildCache(staging, dir string) error {
	current := filepath.Join(dir, "current")
	previous := filepath.Join(dir, buildCachePreviousPrefix+"swap")
	if err := os.RemoveAll(previous); err != nil {
		return fmt.Errorf("remove stale cache backup: %w", err)
	}
	hadPrevious := false
	if _, err := os.Lstat(current); err == nil {
		if err = os.Rename(current, previous); err != nil {
			return fmt.Errorf("set aside the previous cache: %w", err)
		}
		hadPrevious = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect the previous cache: %w", err)
	}
	if err := os.Rename(staging, current); err != nil {
		if hadPrevious {
			_ = os.Rename(previous, current)
		}
		return fmt.Errorf("activate the new cache: %w", err)
	}
	if hadPrevious {
		_ = os.RemoveAll(previous)
	}
	return nil
}

// readBuildCacheManifest loads and validates one entry's manifest. A missing
// manifest is fs.ErrNotExist (cache miss); every other problem is returned as a
// generic error; callers skip the cache without failing the build. The
// configured limits and the layout version are enforced here, so an entry
// written under a larger limit cannot be restored silently.
func readBuildCacheManifest(dir string, maxBytes int64, maxFiles int) (*buildCacheManifest, error) {
	manifestPath := filepath.Join(dir, buildCacheManifestName)
	file, err := os.Open(manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("open cache manifest: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect cache manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("cache manifest is not a regular file")
	}
	if info.Size() > maxBuildCacheManifestBytes {
		return nil, fmt.Errorf("cache manifest is larger than %s", formatBytes(maxBuildCacheManifestBytes))
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBuildCacheManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read cache manifest: %w", err)
	}
	var manifest buildCacheManifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("decode cache manifest: %w", err)
	}
	if manifest.Version != buildCacheManifestVersion {
		return nil, fmt.Errorf("unsupported cache manifest version %d", manifest.Version)
	}
	if len(manifest.Files) > maxFiles {
		return nil, fmt.Errorf("cache entry lists %d files, above the limit of %d", len(manifest.Files), maxFiles)
	}
	seen := make(map[string]struct{}, len(manifest.Files))
	var total int64
	for _, entry := range manifest.Files {
		if err = validateBuildCacheEntryPath(entry.Path); err != nil {
			return nil, err
		}
		if _, duplicate := seen[entry.Path]; duplicate {
			return nil, fmt.Errorf("cache manifest lists %q more than once", entry.Path)
		}
		seen[entry.Path] = struct{}{}
		if entry.Size < 0 {
			return nil, fmt.Errorf("cache manifest entry %q has a negative size", entry.Path)
		}
		total += entry.Size
		if total > maxBytes {
			return nil, fmt.Errorf("cache entry exceeds the size limit of %s", formatBytes(maxBytes))
		}
	}
	if manifest.TotalBytes != total {
		return nil, errors.New("cache manifest total does not match its file list")
	}
	return &manifest, nil
}

// validateBuildCacheEntryPath enforces the documented cache path contract on a
// manifest entry: a '/'-separated path strictly inside the workspace root.
func validateBuildCacheEntryPath(value string) error {
	if value == "" || len(value) > maxBuildCacheEntryPathBytes {
		return fmt.Errorf("cache path must be 1-%d bytes", maxBuildCacheEntryPathBytes)
	}
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return errors.New("cache path must not contain control characters")
	}
	if strings.Contains(value, "\\") {
		return errors.New("cache path must use '/' separators")
	}
	if strings.HasPrefix(value, "/") || (len(value) >= 2 && value[1] == ':') {
		return errors.New("cache path must be relative to the build workspace")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" {
			return errors.New("cache path must not contain empty segments")
		}
		if segment == "." || segment == ".." {
			return errors.New("cache path must not contain '.' or '..' segments")
		}
	}
	return nil
}

// ensureRestoreDestinationSafe rejects an existing destination whose components
// include a symbolic link, junction or other irregular reparse point, or whose
// parent is not a directory. A missing component is fine: the restore creates
// it through the workspace Root. This keeps a hostile cloned repository (or a
// concurrent build process) from redirecting a cache write through a link.
func ensureRestoreDestinationSafe(root, rel string) error {
	current := root
	parts := strings.Split(rel, "/")
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect restore destination: %w", err)
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Errorf("restore destination %q is a symbolic link or irregular file", rel)
		}
		if index < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("restore destination %q has a non-directory parent", rel)
		}
		if index == len(parts)-1 && info.IsDir() {
			return fmt.Errorf("restore destination %q is a directory", rel)
		}
	}
	return nil
}

// removeStaleBuildCacheDirs removes leftover staging/backup directories of a
// failed save. It only runs while the caller holds the key's advisory lock, so
// any such directory belongs to a crashed process, never to a live save.
func removeStaleBuildCacheDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, buildCacheStagingPrefix) || strings.HasPrefix(name, buildCachePreviousPrefix) {
			_ = os.RemoveAll(filepath.Join(dir, name))
		}
	}
}

// buildCacheWarning reports a best-effort cache failure in the build log and the
// server log. Both messages are sanitized: build logs are visible to every
// project viewer, so the host cache root and workspace are replaced with
// placeholders and the cache path never appears in an absolute form.
func (s *Service) buildCacheWarning(writer *logWriter, message string, err error, workDir string) {
	detail := ""
	if err != nil {
		detail = buildCacheFailureText(err, s.buildCacheRoot, workDir)
	}
	if writer != nil {
		if detail != "" {
			writer.systemf("%s: %s", message, detail)
		} else {
			writer.systemf("%s", message)
		}
	}
	if detail != "" {
		slog.Default().Warn(message, "error", detail)
	} else {
		slog.Default().Warn(message)
	}
}

// buildCacheFailureText renders a cache error for logs without host absolute
// paths. The substitution happens at the log boundary so any future error
// wrapping is covered without changing the low-level error values other callers
// (and tests) inspect.
func buildCacheFailureText(err error, cacheRoot, workDir string) string {
	candidates := []struct{ root, placeholder string }{
		{cacheRoot, "<cache root>"},
		{workDir, "<build workspace>"},
	}
	message := err.Error()
	for _, item := range candidates {
		if item.root == "" {
			continue
		}
		message = strings.ReplaceAll(message, item.root, item.placeholder)
		if absolute, absErr := filepath.Abs(item.root); absErr == nil && absolute != item.root {
			message = strings.ReplaceAll(message, absolute, item.placeholder)
		}
	}
	return message
}
