// Command artifact-gc deletes build artifacts older than the configured
// retention window.
//
// It is a maintenance command, not a server: it connects to the same PostgreSQL
// database as the API and reads the artifact storage backend from
// AEGIS_ARTIFACT_STORAGE (local by default, s3 for an S3-compatible bucket) with
// the same validation the server uses. The retention window comes from
// AEGIS_ARTIFACT_RETENTION_DAYS (0 = keep everything, in which case the command
// refuses to run and the reason is printed). The default is a dry run that only
// reports what it would delete; re-run with -apply to perform the deletion. Rows
// still referenced by a deployment are skipped unless -include-referenced is
// passed (their deployment snapshot survives, but artifact_id becomes NULL and
// the download then 404s).
//
// The row/object pass works for both backends. -prune-orphans (local files and
// empty directories under the storage root with no build_artifacts row) is only
// supported by the local backend and is rejected with an explanation in s3 mode:
// an object store must use its bucket lifecycle policy or an object inventory.
//
// Single failures are reported and the pass continues; the command exits
// non-zero when any entry failed so a cron job notices. Logs use
// "<artifact root>" instead of the host path.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
	"github.com/yichenfchai/AegisFlow/backend/internal/config"
)

// Build metadata injected by the release pipeline (-X main.version/commit/date).
// The defaults describe an unversioned development build.
var (
	version = "0.0.0-dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Printf("aegisflow-artifact-gc %s (commit %s, built %s)\n", version, commit, date)
		return
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "artifact-gc:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("artifact-gc", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "delete the selected rows and files (default is a dry run)")
	retention := flags.Int("retention-days", -1, "override AEGIS_ARTIFACT_RETENTION_DAYS (0-3650); 0 keeps everything and refuses to run")
	batch := flags.Int("batch", builds.DefaultArtifactGCBatch, "rows examined per database page (1-10000)")
	includeReferenced := flags.Bool("include-referenced", false, "also delete artifacts still referenced by a deployment (the deployment snapshot stays, its download 404s)")
	pruneOrphans := flags.Bool("prune-orphans", false, "also delete files and empty directories under AEGIS_ARTIFACT_DIR with no build_artifacts row")
	timeout := flags.Duration("timeout", 30*time.Minute, "overall deadline for the pass")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if remaining := flags.Args(); len(remaining) > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(remaining, " "))
	}
	// Validate every flag before reading the environment so a typo never looks
	// like "retention is disabled".
	if *retention < -1 || *retention > config.MaxArtifactRetentionDays {
		return fmt.Errorf("-retention-days must be between 0 and %d", config.MaxArtifactRetentionDays)
	}
	if *batch < 1 || *batch > builds.MaxArtifactGCBatch {
		return fmt.Errorf("-batch must be between 1 and %d", builds.MaxArtifactGCBatch)
	}
	if *timeout <= 0 {
		return errors.New("-timeout must be a positive duration")
	}

	databaseURL, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	storage, err := config.ArtifactStorage()
	if err != nil {
		return err
	}
	retentionDays := storage.RetentionDays
	if *retention >= 0 {
		retentionDays = *retention
	}
	if retentionDays == 0 {
		return errors.New("artifact retention is disabled (AEGIS_ARTIFACT_RETENTION_DAYS=0); set a window of 1-3650 days or pass -retention-days")
	}
	if retentionDays > config.MaxArtifactRetentionDays {
		return fmt.Errorf("retention must be between 1 and %d days", config.MaxArtifactRetentionDays)
	}
	options := builds.ArtifactGCOptions{
		RetentionDays:     retentionDays,
		Batch:             *batch,
		IncludeReferenced: *includeReferenced,
		PruneOrphans:      *pruneOrphans,
		Apply:             *apply,
	}
	switch storage.Mode {
	case config.ArtifactStorageS3:
		// An object store has no directory to walk for unreferenced objects and no
		// list/scan in this batch: the bucket lifecycle policy (or an inventory)
		// is the documented answer, so the flag fails before any row is touched.
		if *pruneOrphans {
			return errors.New("-prune-orphans is only supported when AEGIS_ARTIFACT_STORAGE=local; with S3-compatible storage use the bucket lifecycle policy or an object inventory to remove unreferenced objects")
		}
		store, storeErr := builds.NewS3ArtifactStore(builds.S3ArtifactOptions{
			Endpoint:           storage.S3.Endpoint,
			Bucket:             storage.S3.Bucket,
			AccessKey:          storage.S3.AccessKey,
			SecretKey:          storage.S3.SecretKey,
			Region:             storage.S3.Region,
			PathStyle:          storage.S3.PathStyle,
			Prefix:             storage.S3.Prefix,
			InsecureSkipVerify: storage.S3.InsecureSkipVerify,
			TLSConfig:          storage.TLS.ClientConfig,
		})
		if storeErr != nil {
			return storeErr
		}
		if storage.S3.InsecureSkipVerify || storage.TLS.InsecureSkipVerify {
			fmt.Fprintln(os.Stderr, "warning: artifact storage TLS certificate verification is disabled")
		}
		options.Store = store
	default:
		store, storeErr := builds.NewLocalArtifactStore(storage.LocalDir)
		if storeErr != nil {
			return storeErr
		}
		options.Root = storage.LocalDir
		options.Store = store
	}

	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return errors.New("invalid PostgreSQL connection configuration")
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return errors.New("PostgreSQL is unavailable")
	}

	report, err := builds.GCArtifacts(ctx, db, options)
	printReport(report, retentionDays, *pruneOrphans, storage.Mode)
	if err != nil {
		return err
	}
	if report.Failed > 0 {
		return fmt.Errorf("%d artifact(s) could not be processed and were left for the next run", report.Failed)
	}
	return nil
}

// printReport renders the pass result. It never prints a host path or a URL:
// every row-level error the engine records has already replaced the storage root
// with "<artifact root>".
func printReport(report builds.ArtifactGCReport, retentionDays int, pruneOrphans bool, storageMode string) {
	mode := "dry run"
	rowsLabel, filesLabel := "would_delete_rows", "would_delete_files"
	if report.Applied {
		mode = "applied"
		rowsLabel, filesLabel = "deleted_rows", "deleted_files"
	}
	fmt.Printf("%s: storage=%s retention_days=%d cutoff=%d scanned=%d %s=%d %s=%d bytes=%d missing_files=%d skipped_referenced=%d skipped_concurrent=%d failed=%d\n",
		mode, storageMode, retentionDays, report.Cutoff, report.Scanned, rowsLabel, report.Rows, filesLabel, report.Files,
		report.Bytes, report.MissingFiles, report.ReferencedSkipped, report.ConcurrentSkipped, report.Failed)
	if pruneOrphans {
		if report.Applied {
			fmt.Printf("orphans: deleted_files=%d deleted_bytes=%d deleted_dirs=%d\n",
				report.OrphanFilesDeleted, report.OrphanBytesDeleted, report.OrphanDirsDeleted)
		} else {
			fmt.Printf("orphans: files=%d bytes=%d dirs=%d\n", report.OrphanFiles, report.OrphanBytes, report.OrphanDirs)
		}
	}
	for _, message := range report.Errors {
		fmt.Fprintln(os.Stderr, "error:", message)
	}
	if report.Failed > len(report.Errors) {
		fmt.Fprintf(os.Stderr, "error: %d more failure(s) were not shown\n", report.Failed-len(report.Errors))
	}
	if !report.Applied && (report.Rows > 0 || report.OrphanFiles > 0 || report.OrphanDirs > 0) {
		fmt.Println("nothing was written; re-run with -apply to delete these rows and files")
	}
}
