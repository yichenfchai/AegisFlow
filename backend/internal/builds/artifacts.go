package builds

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

// Build artifacts (batch H3, storage backends in batch 5): a successful build
// copies the files matched by the project's artifactPaths globs out of its
// temporary workspace into a deployment-wide artifact storage backend, stores one
// row per file, and serves authenticated downloads. Storage is selected by
// configuration (local directory or S3-compatible bucket) behind the
// artifactStore interface; the local backend is the default, and an unset
// AEGIS_ARTIFACT_DIR with the default backend disables the whole feature, so an
// upgrade that does not configure it behaves exactly as before.
const (
	// DefaultArtifactMaxBytes caps the bytes collected from one build (512 MiB).
	DefaultArtifactMaxBytes int64 = 512 << 20
	// DefaultArtifactMaxFiles caps the number of files collected from one build.
	DefaultArtifactMaxFiles = 1000
	// maxArtifactList bounds one artifact list response.
	maxArtifactList = 100
	// artifactTempPrefix marks the partially written copy inside the build's
	// artifact directory; a crashed worker may leave one behind (there is no GC
	// in this batch), but it is never served: only renamed files have rows.
	artifactTempPrefix = ".tmp-artifact-"
	// maxArtifactBaseBytes bounds the sanitized base name embedded in a storage
	// key, keeping paths well inside common filesystem limits.
	maxArtifactBaseBytes = 120
)

// Artifact is one stored build artifact as the API returns it. StorageKey is the
// server-side relative location and is deliberately not serialized: clients
// download by id, so the storage layout never leaks through the contract.
type Artifact struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	CreatedAt   int64  `json:"createdAt"`
	DownloadURL string `json:"downloadUrl"`
	StorageKey  string `json:"-"`
}

// buildArtifactColumns is the shared SELECT list of artifact reads.
const buildArtifactColumns = `id,name,path,size,sha256,storage_key,created_at`

// WithArtifacts configures local build-artifact storage. An empty root disables
// the feature (the default); non-positive limits fall back to the documented
// defaults so a partially wired deployment cannot collect without bounds. The
// local backend keeps the pre-S3 behavior: files below root with 0700/0600
// permissions and an atomic temp-file rename.
func (s *Service) WithArtifacts(root string, maxBytes int64, maxFiles int) *Service {
	s.artifactStore = nil
	s.artifactRoot = root
	if root != "" {
		s.artifactStore = newLocalArtifactStore(root)
	}
	return s.withArtifactLimits(maxBytes, maxFiles)
}

// WithArtifactStore configures build-artifact storage with an explicit backend
// (the S3-compatible store in production, a fake store in tests). A nil store
// disables the feature exactly like an empty local root does. artifactRoot stays
// empty: only the local backend has a host path to redact from build logs.
func (s *Service) WithArtifactStore(store artifactStore, maxBytes int64, maxFiles int) *Service {
	s.artifactStore = store
	s.artifactRoot = ""
	return s.withArtifactLimits(maxBytes, maxFiles)
}

// withArtifactLimits applies the per-build artifact limits, replacing
// non-positive values with the documented defaults.
func (s *Service) withArtifactLimits(maxBytes int64, maxFiles int) *Service {
	if maxBytes <= 0 {
		maxBytes = DefaultArtifactMaxBytes
	}
	if maxFiles <= 0 {
		maxFiles = DefaultArtifactMaxFiles
	}
	s.artifactMaxBytes = maxBytes
	s.artifactMaxFiles = maxFiles
	return s
}

// artifactsEnabled reports whether this deployment stores build artifacts.
func (s *Service) artifactsEnabled() bool { return s.artifactStore != nil }

// artifactDownloadURL is the authenticated download path of one artifact. The
// token is never part of a URL; the HTTP layer streams the bytes to a fetch.
func artifactDownloadURL(buildID, artifactID string) string {
	return "/api/v1/builds/" + url.PathEscape(buildID) + "/artifacts/" + url.PathEscape(artifactID)
}

func scanArtifact(row rowScanner, buildID string) (*Artifact, error) {
	var artifact Artifact
	if err := row.Scan(&artifact.ID, &artifact.Name, &artifact.Path, &artifact.Size, &artifact.SHA256, &artifact.StorageKey, &artifact.CreatedAt); err != nil {
		return nil, err
	}
	artifact.DownloadURL = artifactDownloadURL(buildID, artifact.ID)
	return &artifact, nil
}

// Artifacts lists one build's collected artifacts, oldest first (created_at,
// then id) and capped at maxArtifactList. The build is resolved through Get, so
// an invisible project and a foreign tenant both answer ErrNotFound.
func (s *Service) Artifacts(ctx context.Context, actor auth.Actor, buildID string) ([]Artifact, error) {
	if !auth.ValidID(buildID) {
		return nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	if _, err := s.Get(ctx, actor, buildID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+buildArtifactColumns+` FROM build_artifacts
	 WHERE build_id=$1 ORDER BY created_at,id LIMIT $2`, buildID, maxArtifactList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := make([]Artifact, 0)
	for rows.Next() {
		artifact, err := scanArtifact(rows, buildID)
		if err != nil {
			return nil, err
		}
		list = append(list, *artifact)
	}
	return list, rows.Err()
}

// OpenArtifact resolves one artifact of a build the actor may see and opens its
// stored bytes for streaming. A database row whose object is missing is reported
// as ErrNotFound (404), never as an internal error: an operator may have cleaned
// the storage directory or bucket out from under the rows. The caller owns the
// returned reader.
func (s *Service) OpenArtifact(ctx context.Context, actor auth.Actor, buildID, artifactID string) (*Artifact, io.ReadCloser, error) {
	if !auth.ValidID(buildID) {
		return nil, nil, fmt.Errorf("%w: invalid build id", ErrValidation)
	}
	if !auth.ValidID(artifactID) {
		return nil, nil, fmt.Errorf("%w: invalid artifact id", ErrValidation)
	}
	if _, err := s.Get(ctx, actor, buildID); err != nil {
		return nil, nil, err
	}
	artifact, err := scanArtifact(s.db.QueryRowContext(ctx, `SELECT `+buildArtifactColumns+` FROM build_artifacts
	 WHERE id=$1 AND build_id=$2`, artifactID, buildID), buildID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if !s.artifactsEnabled() {
		return nil, nil, ErrNotFound
	}
	reader, err := s.openStoredArtifact(ctx, artifact)
	if err != nil {
		return nil, nil, err
	}
	return artifact, reader, nil
}

// artifactPathsForBuild resolves the project's configured artifact globs for the
// build worker. A read failure fails the build (fail closed: silently collecting
// nothing would present an incomplete result as success).
func (s *Service) artifactPathsForBuild(projectID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.projects.ArtifactPaths(ctx, projectID)
}

// artifactCandidate is one matched file inside the build workspace.
type artifactCandidate struct {
	rel  string // '/'-separated workspace-relative path
	abs  string // host path used for diagnostics and defensive checks
	size int64
}

// matchArtifacts expands the project globs under root and returns the matching
// regular files, unique and sorted by relative path. Security properties:
//   - every match is confined to root (glob runs on an os.DirFS rooted there,
//     and the resolved host path is re-checked with filepath.Rel);
//   - symlinks, junctions and other reparse points are never followed or
//     collected: doublestar's WithNoFollow covers wildcard traversal, but a
//     documented caveat follows a literal symlink prefix before the first
//     wildcard (out/** where out is a symlink), so every path component is
//     Lstat'ed and a linked component rejects the match;
//   - only regular files are candidates: directories, devices and sockets are
//     skipped;
//   - a file matched by several patterns is collected once.
func matchArtifacts(root string, patterns []string) ([]artifactCandidate, error) {
	fsys := os.DirFS(root)
	seen := make(map[string]struct{})
	candidates := make([]artifactCandidate, 0)
	for _, pattern := range patterns {
		// WithNoFollow stops traversal through symlinked directories and
		// WithFailOnIOErrors turns "cannot read a directory" into a failure
		// instead of silently collecting a partial set.
		matches, err := doublestar.Glob(fsys, pattern, doublestar.WithNoFollow(), doublestar.WithFilesOnly(), doublestar.WithFailOnIOErrors())
		if err != nil {
			return nil, fmt.Errorf("match artifact pattern: %w", err)
		}
		for _, match := range matches {
			rel := path.Clean(match)
			if rel == "." || rel == "" || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
				continue
			}
			if _, duplicate := seen[rel]; duplicate {
				continue
			}
			abs := filepath.Join(root, filepath.FromSlash(rel))
			if err := ensureWithinRoot(root, abs); err != nil {
				return nil, err
			}
			linked, err := traversesLink(root, rel)
			if err != nil {
				return nil, err
			}
			if linked {
				continue
			}
			// WithFilesOnly describes the target of a symlink; Lstat is the
			// authority on what will actually be read.
			info, err := os.Lstat(abs)
			if err != nil {
				return nil, fmt.Errorf("inspect matched artifact: %w", err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			seen[rel] = struct{}{}
			candidates = append(candidates, artifactCandidate{rel: rel, abs: abs, size: info.Size()})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].rel < candidates[j].rel })
	return candidates, nil
}

// traversesLink reports whether rel, joined under root, has a symbolic link,
// junction or other irregular reparse point as one of its components (the
// final component included). Such a match is skipped: a build must not turn a
// link inside its workspace into reads outside it, and the documented artifact
// contract is "regular files, symlinks are not followed". A vanished path is
// treated as linked so the caller skips it instead of failing the build after a
// concurrent cleanup.
func traversesLink(root, rel string) (bool, error) {
	current := root
	parts := strings.Split(rel, "/")
	for index, part := range parts {
		current = filepath.Join(current, filepath.FromSlash(part))
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return true, nil
			}
			return false, fmt.Errorf("inspect artifact path: %w", err)
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return true, nil
		}
		if index < len(parts)-1 && !info.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

// ensureWithinRoot proves target resolves inside root. It is the defensive
// barrier between glob results (already rooted, but cheap to re-check) and the
// filesystem calls.
func ensureWithinRoot(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("resolve artifact path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errors.New("artifact path escapes the build workspace")
	}
	return nil
}

// storedArtifact is one stored object before its DB row exists.
type storedArtifact struct {
	name       string
	path       string
	size       int64
	sha256     string
	storageKey string
}

// collectArtifacts matches patterns under root and stores every matched file
// through the configured artifact backend, hashing the bytes while they are
// written so the row's sha256 always describes the stored object. It is
// all-or-nothing: any failure removes the objects stored so far and the caller
// fails the build, so a partial artifact set never reaches the database.
func (s *Service) collectArtifacts(ctx context.Context, root, buildID string, patterns []string) ([]storedArtifact, error) {
	candidates, err := matchArtifacts(root, patterns)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if len(candidates) > s.artifactMaxFiles {
		return nil, fmt.Errorf("artifact file count %d exceeds the limit of %d", len(candidates), s.artifactMaxFiles)
	}
	stored := make([]storedArtifact, 0, len(candidates))
	cleanup := func() {
		s.discardStoredArtifacts(stored)
	}
	// The match already refused linked components, but the workspace is built by
	// an untrusted command: a hostile background process could swap a matched
	// path for a link between the match and the copy. os.Root refuses to open
	// anything that resolves outside the workspace (absolute links and links
	// leaving the tree), so the copy cannot read host files either way.
	workRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open the build workspace: %w", err)
	}
	defer workRoot.Close()
	var total int64
	for position, candidate := range candidates {
		if total+candidate.size > s.artifactMaxBytes {
			cleanup()
			return nil, fmt.Errorf("artifact %q would exceed the total size limit of %s", candidate.rel, formatBytes(s.artifactMaxBytes))
		}
		file, err := s.storeArtifact(ctx, workRoot, candidate, position, buildID)
		if err != nil {
			cleanup()
			return nil, err
		}
		total += file.size
		stored = append(stored, file)
	}
	return stored, nil
}

// storeArtifact streams one regular file into the artifact backend. The source is
// opened through the workspace Root so a link swapped in after the match cannot
// escape it, and the reader is hashed while the backend consumes it. The declared
// size comes from the match: a file whose size changed since then fails the
// build instead of producing a database row that disagrees with the object.
func (s *Service) storeArtifact(ctx context.Context, workRoot *os.Root, candidate artifactCandidate, position int, buildID string) (storedArtifact, error) {
	source, err := workRoot.Open(filepath.FromSlash(candidate.rel))
	if err != nil {
		return storedArtifact{}, fmt.Errorf("open artifact %q: %w", candidate.rel, err)
	}
	defer source.Close()
	// The match only accepted regular files, but a malicious build could have
	// swapped the path for a symlink after Lstat. The opened handle is what is
	// read, so re-check that it still names a regular file.
	info, err := source.Stat()
	if err != nil {
		return storedArtifact{}, fmt.Errorf("inspect artifact %q: %w", candidate.rel, err)
	}
	if !info.Mode().IsRegular() {
		return storedArtifact{}, fmt.Errorf("artifact %q is no longer a regular file", candidate.rel)
	}
	storageKey := path.Join(buildID, artifactObjectName(position, candidate.rel))
	hasher := sha256.New()
	reader := &hashingReader{r: source, h: hasher}
	if err = s.artifactStore.Put(ctx, storageKey, reader, candidate.size); err != nil {
		return storedArtifact{}, fmt.Errorf("store artifact %q: %w", candidate.rel, err)
	}
	if reader.n != candidate.size {
		// Defense in depth: the store promises to consume exactly size bytes, and
		// a row must never describe bytes that were not stored.
		s.deleteStoredArtifact(storageKey)
		return storedArtifact{}, fmt.Errorf("artifact %q changed size while it was read", candidate.rel)
	}
	return storedArtifact{
		name:       displayArtifactName(candidate.rel),
		path:       candidate.rel,
		size:       reader.n,
		sha256:     hex.EncodeToString(hasher.Sum(nil)),
		storageKey: storageKey,
	}, nil
}

// displayArtifactName is the API-facing base name: the original workspace file
// name (which may be non-ASCII), with control characters and Unicode format
// characters replaced so a hostile name cannot break a client's rendering.
// Format characters (category Cf) include the bidirectional overrides and
// isolates (U+202A-U+202E, U+2066-U+2069, U+200E/U+200F, U+061C): keeping them
// would let a name visually reorder around a trusted extension in a download
// list or an OS save dialog.
func displayArtifactName(rel string) string {
	base := path.Base(rel)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '_'
		}
		return r
	}, base)
}

// sanitizeArtifactBase turns a file base name into a storage-key component:
// ASCII letters, digits, dot, hyphen and underscore survive, everything else
// becomes '_'. The result is non-empty, never '.'/'..' and bounded in length, so
// a hostile file name cannot create a path or blow past filesystem limits.
func sanitizeArtifactBase(name string) string {
	var builder strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('_')
		}
	}
	result := builder.String()
	if result == "" || result == "." || result == ".." {
		result = "artifact"
	}
	if len(result) > maxArtifactBaseBytes {
		result = result[:maxArtifactBaseBytes]
	}
	return result
}

// discardStoredArtifacts deletes the objects of a failed collection or a
// discarded finalize. Errors are ignored: the build is already failing and there
// is no second place to report them; an object without a DB row is never served
// and the local backend removes its now-empty build directory while the S3
// backend leaves an orphan the documented bucket lifecycle/GC can reap.
func (s *Service) discardStoredArtifacts(files []storedArtifact) {
	for _, file := range files {
		s.deleteStoredArtifact(file.storageKey)
	}
}

// deleteStoredArtifact removes one object with a fresh short-lived context, so a
// cleanup is not skipped just because the build context was cancelled. The
// returned error is deliberately not surfaced: cleanup runs on paths that already
// have a failure to report, and a leftover object has no database row.
func (s *Service) deleteStoredArtifact(storageKey string) error {
	if s.artifactStore == nil || storageKey == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.artifactStore.Delete(ctx, storageKey)
}

// finalizeSucceeded commits the terminal succeeded state and every artifact row
// in one transaction. The status update is a compare-and-set on the running
// state: the same statement the other terminal paths use, kept in the artifact
// transaction so a cancel/interrupt that raced the collection can never observe
// "succeeded with artifacts". When the CAS does not match (the build was already
// cancelled or interrupted) nothing is inserted; when the transaction fails the
// rollback also undoes the status change. In both cases the stored objects are
// removed, so a build that is not succeeded never keeps artifact objects or rows;
// the caller keeps only the logging/terminal-state semantics it already had.
func (s *Service) finalizeSucceeded(buildID string, files []storedArtifact) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.discardStoredArtifacts(files)
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE builds SET status=$2, finished_at=$3 WHERE id=$1 AND status=$4`,
		buildID, StatusSucceeded, time.Now().Unix(), StatusRunning)
	if err != nil {
		s.discardStoredArtifacts(files)
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		s.discardStoredArtifacts(files)
		return false, err
	}
	if affected == 0 {
		// The build already reached a terminal state (cancel, shutdown
		// interrupt or the lease recovery): its status is authoritative, so the
		// collected objects must not become servable artifacts.
		s.discardStoredArtifacts(files)
		return false, nil
	}
	now := time.Now().Unix()
	for _, file := range files {
		id, err := newID()
		if err != nil {
			s.discardStoredArtifacts(files)
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO build_artifacts(id,build_id,name,path,size,sha256,storage_key,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, buildID, file.name, file.path, file.size, file.sha256, file.storageKey, now); err != nil {
			s.discardStoredArtifacts(files)
			return false, err
		}
	}
	if err = tx.Commit(); err != nil {
		s.discardStoredArtifacts(files)
		return false, err
	}
	return true, nil
}

// collectBuildArtifacts is the worker's post-success step: it resolves the
// project's configured globs and stores the matched files. A project without
// globs or a deployment without storage collects nothing; a project with globs
// but no storage writes one system hint and keeps the build successful (the
// project configuration may predate the switch being turned off). The context is
// the build's run context, so a cancel/shutdown aborts a slow upload instead of
// finalizing a build the operator already stopped.
func (s *Service) collectBuildArtifacts(ctx context.Context, build *Build, root string, writer *logWriter) ([]storedArtifact, error) {
	patterns, err := s.artifactPathsForBuild(build.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load project artifact paths: %w", err)
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	if !s.artifactsEnabled() {
		writer.systemf("artifact paths are configured but artifact storage is disabled on this server (AEGIS_ARTIFACT_DIR is unset)")
		return nil, nil
	}
	files, err := s.collectArtifacts(ctx, root, build.ID, patterns)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		writer.systemf("no artifacts matched the configured artifact paths")
		return nil, nil
	}
	return files, nil
}

// artifactEndpointPattern matches one absolute http(s) URL in a storage-backend
// error. SDK transport failures include the full request URL (endpoint, bucket
// and object key), and build logs are readable by every project viewer, so the
// log boundary replaces the URL with a fixed placeholder instead of exposing the
// deployment's object-storage topology.
var artifactEndpointPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// artifactCollectionFailureText renders a collection failure for the build log
// without host absolute paths. Build logs are readable by everyone who can see
// the project (including viewers), so the server's artifact root and the
// build's temporary workspace are replaced by placeholders while the relative
// artifact path and the operating-system reason stay available for
// troubleshooting. The substitution happens at the log boundary on purpose: any
// future error wrapping that mentions a path is covered without changing the
// low-level error values other callers (and tests) inspect. S3 SDK errors are
// covered too: their transport errors embed the request URL
// (endpoint/bucket/object key), which is replaced by "<artifact endpoint>".
func artifactCollectionFailureText(err error, artifactRoot, workDir string) string {
	message := err.Error()
	for _, item := range []struct{ root, placeholder string }{
		{artifactRoot, "<artifact root>"},
		{workDir, "<build workspace>"},
	} {
		if item.root == "" {
			continue
		}
		message = strings.ReplaceAll(message, item.root, item.placeholder)
		// Some os errors report an absolute, cleaned spelling of the same
		// directory (for example after a relative AEGIS_ARTIFACT_DIR is
		// resolved), so redact that too when it differs.
		if absolute, absErr := filepath.Abs(item.root); absErr == nil && absolute != item.root {
			message = strings.ReplaceAll(message, absolute, item.placeholder)
		}
	}
	return artifactEndpointPattern.ReplaceAllString(message, "<artifact endpoint>")
}
