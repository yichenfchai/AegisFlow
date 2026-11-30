package builds

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

// Build-artifact retention GC (batch "产物 GC"; storage backends in batch 5). The
// server itself never deletes artifacts: an operator runs cmd/artifact-gc, which
// is a dry run unless -apply is passed. The pass talks to the configured
// artifactStore backend (local directory or S3-compatible bucket) for the object
// bytes; the local backend additionally supports empty-directory cleanup and the
// explicit -prune-orphans pass, while an object store relies on its bucket
// lifecycle policy / object inventory instead. The pass is deliberately
// conservative:
//   - it only considers rows whose created_at is older than the configured
//     retention window, so recent artifacts (including ones being written by a
//     running worker) are never touched;
//   - rows still referenced by a deployment are skipped by default, because
//     deleting them would break the deployment's artifact download (the
//     deployment snapshot survives, but artifact_id becomes NULL and the file is
//     gone); -include-referenced opts into that documented trade-off;
//   - a missing object is not an error: the row is still cleaned up, and an
//     object the database no longer references is only removed by the explicit
//     local -prune-orphans pass (the S3 backend has no list/scan in this batch);
//   - one failing row is recorded and the pass continues, so a transient storage
//     error does not abort the whole retention run. A row is never deleted when
//     its object could not be removed, so a retry can finish the job;
//   - the row DELETE is additionally guarded with NOT EXISTS(...) unless
//     -include-referenced was passed, so a deployment created between the scan
//     and the delete keeps its artifact live.
//
// The pass is safe against concurrent readers and the worker: an object deleted
// before a download opens it yields 404, a row deleted before a lookup yields
// 404, and an open local file handle keeps streaming on POSIX. On Windows a file
// held open by a download cannot be deleted; that row is reported as a failure
// and retried on the next run. No metric or error message contains a host
// storage root: absolute paths are rendered as "<artifact root>".

const (
	// DefaultArtifactGCBatch is how many candidates one page reads.
	DefaultArtifactGCBatch = 1000
	// MaxArtifactGCBatch caps one page so a GC run cannot hold one huge result
	// set (and its row sizes) in memory.
	MaxArtifactGCBatch = 10000
	// maxArtifactGCErrors bounds the detailed errors a report keeps; Failed still
	// counts every failure.
	maxArtifactGCErrors = 50
)

// ArtifactGCOptions configures one retention pass. Store and RetentionDays are
// required; Root is the local storage root (local backend only) and enables
// empty-build-directory cleanup and -prune-orphans, while an S3-compatible
// backend leaves it empty. Batch<=0 uses DefaultArtifactGCBatch; Now<=0 uses
// time.Now (tests pass a fixed clock to exercise the retention boundary).
type ArtifactGCOptions struct {
	Store             artifactStore
	Root              string
	RetentionDays     int
	Batch             int
	IncludeReferenced bool
	PruneOrphans      bool
	Apply             bool
	Now               time.Time
}

// ArtifactGCReport is the machine-readable outcome of one pass. Row/file/byte
// fields describe both modes: the dry run reports what would be deleted, -apply
// reports what was actually deleted. Failed counts single-row failures that did
// not abort the pass; Errors holds up to maxArtifactGCErrors redacted messages.
type ArtifactGCReport struct {
	Applied            bool
	Cutoff             int64
	Scanned            int
	Rows               int
	Files              int
	MissingFiles       int
	Bytes              int64
	ReferencedSkipped  int
	ConcurrentSkipped  int
	Failed             int
	Errors             []string
	OrphanFiles        int
	OrphanDirs         int
	OrphanBytes        int64
	OrphanFilesDeleted int
	OrphanDirsDeleted  int
	OrphanBytesDeleted int64
}

// artifactGCCandidate is one old row read in a database page.
type artifactGCCandidate struct {
	id         string
	buildID    string
	storageKey string
	size       int64
	createdAt  int64
	referenced bool
}

// GCArtifacts runs one retention pass. An invalid configuration is returned as
// an error (nothing is touched); per-row failures are counted in the report and
// leave the overall pass running. The only fatal mid-pass errors are a lost
// database connection and a cancelled context.
func GCArtifacts(ctx context.Context, db *sql.DB, opts ArtifactGCOptions) (ArtifactGCReport, error) {
	report := ArtifactGCReport{Applied: opts.Apply}
	if db == nil {
		return report, errors.New("database is required")
	}
	if opts.Store == nil {
		return report, errors.New("artifact storage backend is required")
	}
	if strings.TrimSpace(opts.Root) != "" {
		info, statErr := os.Stat(opts.Root)
		if statErr != nil || !info.IsDir() {
			return report, errors.New("artifact storage root must be an existing directory")
		}
	}
	if opts.PruneOrphans && strings.TrimSpace(opts.Root) == "" {
		return report, errors.New("orphan pruning is only supported by the local artifact backend; with S3-compatible storage use the bucket lifecycle policy or an object inventory")
	}
	if opts.RetentionDays < 1 || opts.RetentionDays > 3650 {
		return report, errors.New("retention days must be between 1 and 3650")
	}
	root := ""
	if strings.TrimSpace(opts.Root) != "" {
		root = filepath.Clean(opts.Root)
	}
	batch := opts.Batch
	if batch <= 0 {
		batch = DefaultArtifactGCBatch
	}
	if batch > MaxArtifactGCBatch {
		return report, fmt.Errorf("batch must be between 1 and %d", MaxArtifactGCBatch)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	report.Cutoff = now.Add(-time.Duration(opts.RetentionDays) * 24 * time.Hour).Unix()

	touchedBuildDirs := make(map[string]struct{})
	var cursorCreated int64
	var cursorID string
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		page, err := gcScanPage(ctx, db, report.Cutoff, batch, cursorCreated, cursorID)
		if err != nil {
			return report, err
		}
		if len(page) == 0 {
			break
		}
		for _, candidate := range page {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			report.Scanned++
			cursorCreated, cursorID = candidate.createdAt, candidate.id
			if candidate.referenced && !opts.IncludeReferenced {
				report.ReferencedSkipped++
				continue
			}
			if err := gcDeleteCandidate(ctx, db, opts.Store, candidate, opts.Apply, opts.IncludeReferenced, &report); err != nil {
				report.recordError(err, root)
				continue
			}
			if candidate.buildID != "" {
				touchedBuildDirs[candidate.buildID] = struct{}{}
			}
		}
		if len(page) < batch {
			break
		}
	}
	// Empty build directories only exist in the local backend; an object store has
	// no directory to clean up (and no list/scan in this batch).
	if opts.Apply && root != "" {
		gcRemoveEmptyBuildDirs(root, touchedBuildDirs)
	}
	if opts.PruneOrphans {
		if err := gcPruneOrphans(ctx, db, root, opts.Apply, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

// gcScanPage reads up to batch candidates older than cutoff, using the
// (created_at, id) keyset so deleting rows mid-pass cannot shift the cursor and
// skip entries (the same pattern the build list uses). The EXISTS subquery folds
// the deployment-reference check into the page query, so the pass does not issue
// one query per candidate.
func gcScanPage(ctx context.Context, db *sql.DB, cutoff int64, batch int, afterCreated int64, afterID string) ([]artifactGCCandidate, error) {
	query := `SELECT a.id,a.build_id,a.storage_key,a.size,a.created_at,
	 EXISTS(SELECT 1 FROM deployments d WHERE d.artifact_id=a.id)
	 FROM build_artifacts a WHERE a.created_at < $1`
	var rows *sql.Rows
	var err error
	if afterID == "" {
		rows, err = db.QueryContext(ctx, query+` ORDER BY a.created_at,a.id LIMIT $2`, cutoff, batch)
	} else {
		rows, err = db.QueryContext(ctx, query+` AND (a.created_at,a.id) > ($2,$3) ORDER BY a.created_at,a.id LIMIT $4`,
			cutoff, afterCreated, afterID, batch)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]artifactGCCandidate, 0, batch)
	for rows.Next() {
		var candidate artifactGCCandidate
		if err := rows.Scan(&candidate.id, &candidate.buildID, &candidate.storageKey, &candidate.size, &candidate.createdAt, &candidate.referenced); err != nil {
			return nil, err
		}
		page = append(page, candidate)
	}
	return page, rows.Err()
}

// gcDeleteCandidate removes one old artifact's object and row through the
// configured backend. The object is removed first (per the documented order) and
// a row whose object cannot be removed is kept, so the next pass retries instead
// of leaving an untracked object behind. The row delete repeats the reference
// check inside the statement unless -include-referenced was passed, closing the
// scan-to-delete race with a concurrent deployment creation. A dry run only
// proves the object exists (Open then Close) and reports the row size, so it
// never downloads a large object from an object store.
func gcDeleteCandidate(ctx context.Context, db *sql.DB, store artifactStore, candidate artifactGCCandidate, apply, includeReferenced bool, report *ArtifactGCReport) error {
	if err := validateArtifactStorageKey(candidate.storageKey); err != nil {
		return fmt.Errorf("artifact %q: invalid storage key: %w", candidate.id, err)
	}
	if !apply {
		reader, err := store.Open(ctx, candidate.storageKey)
		switch {
		case errors.Is(err, errArtifactNotFound):
			report.Rows++
			report.MissingFiles++
			return nil
		case err != nil:
			return fmt.Errorf("artifact %q: inspect object: %w", candidate.id, err)
		}
		_ = reader.Close()
		report.Rows++
		report.Files++
		report.Bytes += candidate.size
		return nil
	}
	if err := store.Delete(ctx, candidate.storageKey); err != nil {
		if !errors.Is(err, errArtifactNotFound) {
			return fmt.Errorf("artifact %q: remove object: %w", candidate.id, err)
		}
		report.MissingFiles++
	} else {
		report.Files++
		report.Bytes += candidate.size
	}
	deleteQuery := `DELETE FROM build_artifacts WHERE id=$1`
	if !includeReferenced {
		deleteQuery = `DELETE FROM build_artifacts WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM deployments d WHERE d.artifact_id=build_artifacts.id)`
	}
	result, err := db.ExecContext(ctx, deleteQuery, candidate.id)
	if err != nil {
		return fmt.Errorf("artifact %q: delete row: %w", candidate.id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("artifact %q: delete row: %w", candidate.id, err)
	}
	if affected == 0 {
		// A deployment started referencing the artifact after the page scan (or
		// another process already deleted the row). The object is already gone, so
		// the live reference now 404s; the documented trade-off is to prefer a
		// retryable no-op over deleting a row a deployment just linked.
		report.ConcurrentSkipped++
		return nil
	}
	report.Rows++
	return nil
}

// gcRemoveEmptyBuildDirs best-effort removes the build directories that became
// empty after their last artifact row was deleted. Failures are ignored: a
// non-empty directory still holds a live artifact of that build, and a leftover
// empty directory is harmless (the explicit -prune-orphans pass removes it).
func gcRemoveEmptyBuildDirs(root string, buildIDs map[string]struct{}) {
	for buildID := range buildIDs {
		if !auth.ValidID(buildID) {
			continue
		}
		dir := filepath.Join(root, buildID)
		if ensureWithinRoot(root, dir) != nil {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			continue
		}
		_ = os.Remove(dir)
	}
}

// gcPruneOrphans deletes entries under the artifact root that no build_artifacts
// row references, plus directories that are empty after that cleanup. It only
// runs when the operator explicitly asked (-prune-orphans), and the dry run
// reports the counts without touching anything. The reference set is read once:
// a candidate file missing from it is an orphan by definition, and the tree walk
// never follows symlinks (links themselves are unlinked, never their targets).
func gcPruneOrphans(ctx context.Context, db *sql.DB, root string, apply bool, report *ArtifactGCReport) error {
	referenced := make(map[string]struct{})
	rows, err := db.QueryContext(ctx, `SELECT storage_key FROM build_artifacts`)
	if err != nil {
		return fmt.Errorf("list referenced artifact keys: %w", err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		referenced[key] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	directories := make([]string, 0)
	walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			report.recordError(fmt.Errorf("inspect orphan candidate: %w", walkErr), root)
			return nil
		}
		if path == root {
			return nil
		}
		if entry.IsDir() {
			directories = append(directories, path)
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			report.recordError(fmt.Errorf("inspect orphan candidate: %w", err), root)
			return nil
		}
		if _, ok := referenced[filepath.ToSlash(relative)]; ok {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			report.recordError(fmt.Errorf("inspect orphan candidate: %w", err), root)
			return nil
		}
		size := info.Size()
		if entry.Type()&fs.ModeSymlink != 0 {
			size = 0
		}
		if !apply {
			report.OrphanFiles++
			report.OrphanBytes += size
			return nil
		}
		if err := os.Remove(path); err != nil {
			report.recordError(fmt.Errorf("remove orphan file: %w", err), root)
			return nil
		}
		report.OrphanFilesDeleted++
		report.OrphanBytesDeleted += size
		return nil
	})
	if walkErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return walkErr
	}
	// Deepest first: a child that becomes empty is removed before its parent is
	// inspected, so a whole leftover build directory can disappear in one pass.
	for index := len(directories) - 1; index >= 0; index-- {
		entries, err := os.ReadDir(directories[index])
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report.recordError(fmt.Errorf("inspect orphan directory: %w", err), root)
			}
			continue
		}
		if len(entries) > 0 {
			continue
		}
		if !apply {
			report.OrphanDirs++
			continue
		}
		if err := os.Remove(directories[index]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			report.recordError(fmt.Errorf("remove orphan directory: %w", err), root)
			continue
		}
		report.OrphanDirsDeleted++
	}
	return nil
}

// recordError counts one non-fatal failure and keeps a bounded, path-free
// message. The retention window means one bad file must not abort all cleanup.
func (r *ArtifactGCReport) recordError(err error, root string) {
	r.Failed++
	if len(r.Errors) >= maxArtifactGCErrors {
		return
	}
	message := err.Error()
	for _, item := range []struct{ from, to string }{
		{root, "<artifact root>"},
		{filepath.ToSlash(root), "<artifact root>"},
	} {
		if item.from == "" {
			continue
		}
		message = strings.ReplaceAll(message, item.from, item.to)
		if absolute, absErr := filepath.Abs(root); absErr == nil {
			message = strings.ReplaceAll(message, absolute, "<artifact root>")
		}
	}
	r.Errors = append(r.Errors, message)
}
