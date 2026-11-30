package builds

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Worker loop timing. A worker drains the queue before waiting, then wakes on
// a trigger or this fallback poll (which also picks up builds created on a
// replica whose trigger signal this instance never saw).
const (
	workerPollInterval = 2 * time.Second
	// workerClaimRetry is the backoff after a claim error; a transient database
	// problem must not spin the worker.
	workerClaimRetry = time.Second
	// defaultWorkerShutdownGrace bounds how long run waits for its execution
	// goroutines after the context is cancelled. A cancelled execution kills its
	// process tree and finalizes its build, which normally finishes well inside
	// this window (command wait itself has a 10s WaitDelay). The Service field
	// exists so tests can shrink it without touching global state.
	defaultWorkerShutdownGrace = 15 * time.Second
)

// run is the in-process worker: it starts N execution goroutines (one by
// default) inside the lease holder. Every goroutine waits for a wake signal (or
// a slow poll), claims queued builds one at a time with FOR UPDATE SKIP LOCKED,
// and executes them until the queue is empty. The deployment-wide lease (see
// RunWorker) still allows only one replica to run these goroutines: concurrency
// is per replica, never a second worker. The goroutines share only read-side
// configuration and the wake channels; each build gets its own workspace, log
// writer, contexts, watchdogs and output pipes (see execute), so builds cannot
// interleave state or log lines.
//
// Cancel the context to stop: no worker claims another build, a running build
// is interrupted and finalized by the existing execute path, and run waits for
// every goroutine to exit before returning. A standby replica must never call
// it (see RunWorker): a standby would recover another replica's builds.
func (s *Service) run(ctx context.Context) {
	workers, wakes := s.workerState()
	var wait sync.WaitGroup
	wait.Add(workers)
	for index := 0; index < workers; index++ {
		wake := wakes[index]
		go func() {
			defer wait.Done()
			s.runWorker(ctx, wake)
		}()
	}
	exited := make(chan struct{})
	go func() {
		wait.Wait()
		close(exited)
	}()
	// Execution goroutines only end when the context is cancelled: a healthy
	// worker waits here for the whole lifetime of the lease. The bounded grace
	// starts only after the cancellation, so an idle worker is never mistaken
	// for a stuck shutdown.
	select {
	case <-exited:
		return
	case <-ctx.Done():
	}
	grace := s.shutdownGrace
	if grace <= 0 {
		grace = defaultWorkerShutdownGrace
	}
	select {
	case <-exited:
	case <-time.After(grace):
		// A command that ignores its kill for the full WaitDelay (or a wedged
		// log flush) must not hold shutdown forever. The process is about to
		// exit; any row still running is recovered as interrupted by the next
		// lease holder, which is the existing crash semantics.
		slog.Default().Error("build worker executions did not exit in time after shutdown", "workers", workers, "grace", grace)
	}
}

// runWorker is one execution goroutine: claim, execute, repeat until the queue
// is empty, then wait for a trigger, the fallback poll or shutdown. This is the
// previous single-worker loop with a per-worker wake channel and with claim
// errors logged and retried instead of ending the worker.
func (s *Service) runWorker(ctx context.Context, wake <-chan struct{}) {
	for {
		// Drain everything claimable before waiting. Starting with a drain also
		// picks up builds queued before the worker started (or before a
		// re-acquired lease), which a buffered wake could otherwise lose.
		wait := workerPollInterval
		for {
			if ctx.Err() != nil {
				return
			}
			build, err := s.claimNext(ctx)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				// Failure isolation: one failed claim (a transient database
				// error, a cancelled statement) must not end the worker; retry
				// after a short backoff. execute reports its own failures: it
				// always finalizes the build before returning.
				slog.Default().Error("build claim failed; retrying", "error", err)
				wait = workerClaimRetry
				break
			}
			s.execute(ctx, build)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(wait):
		}
	}
}

// claimNext atomically flips the oldest queued build to running. SKIP LOCKED
// means concurrent instances never take the same build. The claimed row carries
// tenant_id so the worker never has to guess a tenant: the single deployment-wide
// worker executes builds of every tenant, but every follow-up read/write stays
// keyed by the claimed build id (a global unique key) and the tenant travels with
// the row for log writes and future tenant-scoped side effects.
func (s *Service) claimNext(ctx context.Context) (*Build, error) {
	row := s.db.QueryRowContext(ctx, `
	WITH next AS (SELECT id FROM builds WHERE status=$1 ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
	UPDATE builds b SET status=$2, started_at=$3 FROM next WHERE b.id=next.id
	RETURNING b.id,b.tenant_id,b.project_id,b.build_number,b.status,b.branch,b.command,b.repo_url,b.triggered_by,b.created_at,b.started_at,b.finished_at`, StatusQueued, StatusRunning, time.Now().Unix())
	build, err := scanBuild(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	return build, err
}

// stageStop classifies why a build must stop before its stage list completes.
// The order of the checks matters: a disk breach or the overall deadline is the
// reason the process was killed, not whatever signal the kill happened to
// surface. The build-level terminal state (cancelled/timeout/failed/interrupted)
// still follows the existing single-command semantics.
type stageStop int

const (
	stopNone stageStop = iota
	stopDisk
	stopTimeout
	stopShutdown
	stopCancelled
)

// stopReason reports why the build must stop now (stopNone means keep going). It
// is consulted before every stage and again after every stage command exits, so
// a cancellation, timeout, shutdown or disk breach that lands between two
// commands aborts the loop instead of starting the next command.
func (s *Service) stopReason(ctx context.Context, execCtx context.Context, buildID string, disk *atomic.Pointer[diskStopReason]) stageStop {
	switch {
	case disk.Load() != nil:
		return stopDisk
	case execCtx.Err() == context.DeadlineExceeded:
		return stopTimeout
	case ctx.Err() != nil:
		return stopShutdown
	case s.cancelled(buildID):
		return stopCancelled
	default:
		return stopNone
	}
}

// abortBuild logs the external stop reason, records the terminal stage states
// and finalizes the parent build. The operator-cancel path has already moved the
// parent row to cancelled (the API owns that transition), so it only writes the
// stage rows and returns; the other stops fail/interrupt the build as before.
func (s *Service) abortBuild(build *Build, writer *logWriter, stop stageStop, disk *diskStopReason) {
	switch stop {
	case stopDisk:
		writer.systemf("%s", diskStopMessage(disk, s.diskLimit, ""))
		s.stopStages(build.ID)
		s.finish(build, StatusFailed)
	case stopTimeout:
		writer.systemf("build timed out after %s", s.timeout)
		s.stopStages(build.ID)
		s.finish(build, StatusFailed)
	case stopShutdown:
		writer.systemf("interrupted by server shutdown")
		s.stopStages(build.ID)
		s.finish(build, StatusInterrupted)
	case stopCancelled:
		writer.systemf("build cancelled")
		s.stopStages(build.ID)
	}
}

// stageUpdate applies one stage state change with a fresh short-lived context:
// bookkeeping must land even when the build's own context is cancelled, and a
// database hiccup is logged rather than allowed to wedge the worker.
func (s *Service) stageUpdate(query string, args ...any) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		slog.Default().Error("build stage state update failed", "error", err)
	}
}

// markStageRunning records the stage start before its command is launched, so
// the timeline shows which stage was executing even if the process dies.
func (s *Service) markStageRunning(buildID string, position int) {
	s.stageUpdate(`UPDATE build_stages SET status=$3, started_at=$4 WHERE build_id=$1 AND position=$2`,
		buildID, position, StageRunning, time.Now().Unix())
}

// succeedStage records a stage that exited zero.
func (s *Service) succeedStage(buildID string, position int) {
	s.stageUpdate(`UPDATE build_stages SET status=$3, finished_at=$4, exit_code=0 WHERE build_id=$1 AND position=$2`,
		buildID, position, StageSucceeded, time.Now().Unix())
}

// failStage records a stage whose command failed or could not start. exitCode is
// nil when no process exit status exists (start failure).
func (s *Service) failStage(buildID string, position int, exitCode *int) {
	var code any
	if exitCode != nil {
		code = *exitCode
	}
	s.stageUpdate(`UPDATE build_stages SET status=$3, finished_at=$4, exit_code=$5 WHERE build_id=$1 AND position=$2`,
		buildID, position, StageFailed, time.Now().Unix(), code)
}

// skipQueuedStages marks every stage that never started as skipped after the
// build already failed/was stopped.
func (s *Service) skipQueuedStages(buildID string) {
	s.stageUpdate(`UPDATE build_stages SET status=$2 WHERE build_id=$1 AND status=$3`, buildID, StageSkipped, StageQueued)
}

// stopStages marks the in-flight stage cancelled (its process was killed from
// outside: cancel, timeout, shutdown or disk watchdog) and every stage that
// never started skipped. Finished stages keep their outcome.
func (s *Service) stopStages(buildID string) {
	s.stageUpdate(`UPDATE build_stages SET status=$2, finished_at=$3 WHERE build_id=$1 AND status=$4`,
		buildID, StageCancelled, time.Now().Unix(), StageRunning)
	s.skipQueuedStages(buildID)
}

// execute runs one claimed build to a terminal state. The workspace is prepared
// once (sandbox ownership and, when configured, the repository clone) and the
// build's stage snapshots then execute in position order in it. Stage state plus
// system log lines make the timeline readable; the first failing stage stops the
// build and marks the remaining stages skipped. A project without stages runs
// one implicit stage named "build" built from the legacy command snapshot, so
// the pre-v22 single-command behavior (logs, timings, terminal states, audit)
// is preserved.
//
// The execution deadline (AEGIS_BUILD_TIMEOUT) stays the budget of the whole
// build: all stages share it, and it is checked between stages, so one slow
// stage cannot extend the run past the configured limit.
func (s *Service) execute(ctx context.Context, build *Build) {
	execCtx, stopTimeout := context.WithTimeout(ctx, s.timeout)
	defer stopTimeout()

	workDir, err := newBuildWorkDir()
	if err != nil {
		s.skipQueuedStages(build.ID)
		s.finish(build, StatusFailed)
		return
	}
	defer func() {
		if err := os.RemoveAll(workDir); err != nil {
			slog.Default().Warn("build workspace cleanup failed", "build_id", build.ID, "path", workDir, "error", err)
		}
	}()

	writer := newLogWriter(s, build.ID, s.maxEvents)
	defer writer.close()
	writer.systemf("build #%d started (branch=%q)", build.BuildNumber, build.Branch)

	// A shutdown that landed between the claim and this point must settle the
	// claimed row as interrupted, not fail it on a cancelled bookkeeping read:
	// the build never got to execute anything. With several workers claiming
	// concurrently this window is no longer a single goroutine's millisecond
	// race, so it is checked before the stage snapshot load too.
	if ctx.Err() != nil {
		writer.systemf("interrupted by server shutdown")
		s.skipQueuedStages(build.ID)
		s.finish(build, StatusInterrupted)
		return
	}

	// Read the snapshot written by the trigger in the same transaction as the
	// build row. A build created before schema v22 (for example one queued when
	// the server was upgraded) has no rows; it runs as the implicit single stage
	// derived from the legacy command snapshot.
	stages, err := loadBuildStages(ctx, s.db, build.ID)
	if err != nil {
		if ctx.Err() != nil {
			writer.systemf("interrupted by server shutdown")
			s.skipQueuedStages(build.ID)
			s.finish(build, StatusInterrupted)
			return
		}
		writer.systemf("load build stages failed: %v", err)
		s.skipQueuedStages(build.ID)
		s.finish(build, StatusFailed)
		return
	}
	if len(stages) == 0 {
		stages = []BuildStage{{Position: 0, Name: "build", Command: build.Command, Status: StageQueued}}
	}

	// runCtx ends on the wall-clock timeout, server shutdown, a cancelling
	// operator, or a disk-limit breach; the watchdog and clone share it.
	runCtx, cancelRun := context.WithCancel(execCtx)
	defer cancelRun()
	// diskStopped records the watchdog's verdict so the terminal path can log a
	// reason: a measured breach and an unverifiable workspace fail the build
	// for different reasons.
	var diskStopped atomic.Pointer[diskStopReason]
	if s.diskLimit > 0 {
		go watchDiskUsage(runCtx, workDir, s.diskLimit, func(reason diskStopReason) {
			diskStopped.Store(&reason)
			cancelRun()
		})
	}

	execDir := workDir
	// A cancel or shutdown must also interrupt a long clone: the per-stage
	// command watchdog below only starts once a shell has been launched. This
	// clone watchdog is stopped as soon as the clone finishes (or when there is
	// no repository to clone).
	cloneWatchDone := make(chan struct{})
	var cloneWatchOnce sync.Once
	stopCloneWatch := func() { cloneWatchOnce.Do(func() { close(cloneWatchDone) }) }
	defer stopCloneWatch()
	go func() {
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-cloneWatchDone:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if current, err := s.getByID(context.Background(), build.ID); err == nil && current.Status != StatusRunning {
					cancelRun()
					return
				}
			}
		}
	}()
	if s.sandbox.Mode == SandboxUser {
		if err = s.sandbox.prepareUserWorkspace(workDir); err != nil {
			writer.systemf("execution sandbox unavailable: %v", err)
			s.skipQueuedStages(build.ID)
			s.finish(build, StatusFailed)
			return
		}
	}
	if build.RepoURL != "" {
		if !s.cloneEnabled {
			writer.systemf("repository configured but cloning is disabled (AEGIS_BUILD_CLONE=false); running in an empty workspace")
		} else {
			// Resolve the private-repository credential before cloning. A load or
			// decrypt failure must fail the build with a generic system line: the
			// underlying error never contains the token, but the worker does not
			// forward it either (no silent retry without credentials). A
			// cancellation/deadline during the lookup is still reported as such.
			credential, credentialErr := s.repositoryCredential(runCtx, build)
			if credentialErr != nil {
				switch {
				case execCtx.Err() == context.DeadlineExceeded:
					writer.systemf("build timed out after %s during clone", s.timeout)
				case ctx.Err() != nil:
					writer.systemf("interrupted by server shutdown")
					s.skipQueuedStages(build.ID)
					s.finish(build, StatusInterrupted)
					return
				case s.cancelled(build.ID):
					writer.systemf("build cancelled")
					s.skipQueuedStages(build.ID)
					return
				case errors.Is(credentialErr, ErrRepoCredentialURLMismatch):
					// The stored credential is bound to a different URL than this
					// build's repo_url snapshot (or to no URL at all). Fail
					// closed without any credential-bearing network request; the
					// message never contains key material.
					slog.Default().Error("repository credential bound to a different repository URL", "build_id", build.ID, "project_id", build.ProjectID)
					writer.systemf("%s", ErrRepoCredentialURLMismatch)
				case errors.Is(credentialErr, ErrRepoCredentialTransportMismatch):
					// The stored kind does not match this build's repository
					// transport (an SSH key for an http URL or a token for an SSH
					// one). Fail closed without sending anything; re-saving the
					// credential for the current repository is the fix.
					slog.Default().Error("repository credential kind does not match the repository transport", "build_id", build.ID, "project_id", build.ProjectID)
					writer.systemf("%s", ErrRepoCredentialTransportMismatch)
				default:
					slog.Default().Error("repository credential unavailable", "build_id", build.ID, "project_id", build.ProjectID, "error", credentialErr)
					writer.systemf("repository credential unavailable; the private repository cannot be cloned without it")
				}
				s.skipQueuedStages(build.ID)
				s.finish(build, StatusFailed)
				return
			}
			writer.systemf("cloning %s (branch %q)", displayRepoURL(build.RepoURL), build.Branch)
			if err = s.cloneRepositoryWithCredential(runCtx, build.RepoURL, build.Branch, workDir, credential); err != nil {
				switch {
				case diskStopped.Load() != nil:
					writer.systemf("%s", diskStopMessage(diskStopped.Load(), s.diskLimit, " during clone"))
				case execCtx.Err() == context.DeadlineExceeded:
					writer.systemf("build timed out after %s during clone", s.timeout)
				case ctx.Err() != nil:
					writer.systemf("interrupted by server shutdown")
					s.skipQueuedStages(build.ID)
					s.finish(build, StatusInterrupted)
					return
				case s.cancelled(build.ID):
					writer.systemf("build cancelled")
					s.skipQueuedStages(build.ID)
					return
				default:
					writer.systemf("git clone failed: %v", err)
				}
				s.skipQueuedStages(build.ID)
				s.finish(build, StatusFailed)
				return
			}
			execDir = filepath.Join(workDir, "repo")
			writer.systemf("repository cloned; running the build command in repo/")
		}
	}
	stopCloneWatch()

	// Build-cache restore (batch 2): the workspace is now what this build starts
	// from (the clone when configured, the empty workspace otherwise), so the
	// cached files matched by the project's cachePaths are copied in before the
	// first stage. It is strictly best-effort: a disabled cache, a project
	// without cachePaths, a lock timeout or a cache read error only adds a system
	// line and the build continues. A stop that landed during the clone is
	// classified before the restore so a cancelled/timed-out build does not copy
	// a cache it will never use.
	if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
		s.abortBuild(build, writer, stop, diskStopped.Load())
		return
	}
	s.restoreBuildCache(runCtx, build, execDir, writer)

	for index, stage := range stages {
		if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
			s.abortBuild(build, writer, stop, diskStopped.Load())
			return
		}
		writer.systemf("stage %d/%d %q started", index+1, len(stages), stage.Name)
		s.markStageRunning(build.ID, stage.Position)
		exitCode, hasExit, startErr, waitErr := s.runStage(runCtx, build, writer, workDir, execDir, stage)
		// Terminal classification wins over the command outcome, exactly like the
		// single-command pipeline: a timeout/shutdown/cancel/disk breach that
		// raced the exit decides the build status.
		if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
			s.abortBuild(build, writer, stop, diskStopped.Load())
			return
		}
		if startErr != nil {
			writer.systemf("stage %d/%d %q start failed: %v", index+1, len(stages), stage.Name, startErr)
			s.failStage(build.ID, stage.Position, nil)
			writer.systemf("build failed: %v", startErr)
			s.skipQueuedStages(build.ID)
			s.finish(build, StatusFailed)
			return
		}
		if waitErr != nil {
			var exitCodeValue *int
			if hasExit {
				exitCodeValue = &exitCode
			}
			writer.systemf("stage %d/%d %q failed: %v", index+1, len(stages), stage.Name, waitErr)
			s.failStage(build.ID, stage.Position, exitCodeValue)
			writer.systemf("build failed: %v", waitErr)
			s.skipQueuedStages(build.ID)
			s.finish(build, StatusFailed)
			return
		}
		s.succeedStage(build.ID, stage.Position)
		writer.systemf("stage %d/%d %q succeeded", index+1, len(stages), stage.Name)
	}
	// Every stage succeeded. Collect the configured build artifacts before the
	// terminal succeeded state (a successful build whose artifacts were silently
	// not recorded would present an incomplete result): stage success -> collect
	// -> one artifact transaction -> succeeded. Cancellation/shutdown/timeout
	// that raced the collection still decides the terminal state; any other
	// collection failure fails the build and leaves no rows behind.
	if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
		s.abortBuild(build, writer, stop, diskStopped.Load())
		return
	}
	files, artifactDir, collectionErr := s.collectBuildArtifacts(build, execDir, writer)
	if collectionErr != nil {
		if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
			removeStoredArtifacts(artifactDir, files)
			s.abortBuild(build, writer, stop, diskStopped.Load())
			return
		}
		writer.systemf("build artifacts could not be collected: %s", artifactCollectionFailureText(collectionErr, s.artifactRoot, workDir))
		s.finish(build, StatusFailed)
		return
	}
	if stop := s.stopReason(ctx, execCtx, build.ID, &diskStopped); stop != stopNone {
		removeStoredArtifacts(artifactDir, files)
		s.abortBuild(build, writer, stop, diskStopped.Load())
		return
	}
	if len(files) > 0 {
		var total int64
		for _, file := range files {
			total += file.size
		}
		writer.systemf("collected %d build artifact(s) (%s)", len(files), formatBytes(total))
		// The terminal succeeded state and the artifact rows commit together: a
		// cancel or shutdown that won the race leaves no rows and removes the
		// copied files, so "only succeeded builds have artifacts" holds even
		// between the final stop check and this write.
		applied, finalizeErr := s.finalizeSucceeded(build.ID, artifactDir, files)
		if finalizeErr != nil {
			// The artifact transaction rolled back: the files have no rows, so
			// finalizeSucceeded removed them (the storage directory never keeps
			// an unreferenced, never-served copy) and the build keeps the
			// existing failure semantics.
			writer.systemf("build artifacts could not be recorded: %v", finalizeErr)
			s.finish(build, StatusFailed)
			return
		}
		if !applied {
			// The build reached cancelled/interrupted while the artifacts were
			// collected; the status is authoritative and the files are gone.
			writer.systemf("build left the running state before artifact collection settled; collected artifacts were discarded")
			return
		}
		writer.systemf("build succeeded")
		// Save the build cache after the succeeded state is committed: a cache
		// is only ever written for a build that really succeeded, and a save
		// failure (or a shutdown during the copy) never changes that status.
		s.saveBuildCache(ctx, build, execDir, writer)
		return
	}
	applied := s.finish(build, StatusSucceeded)
	writer.systemf("build succeeded")
	if applied {
		s.saveBuildCache(ctx, build, execDir, writer)
	}
}

// runStage launches one stage command and waits for it to finish. It is the
// single-command executor extracted for the stage loop: fresh process group,
// whole-tree cancellation policy, bounded pipe drain and a 300ms status watchdog
// that kills the tree when the API cancelled the build. startErr reports a
// command that could not be constructed or started (no exit status exists);
// waitErr reports a launched command that did not exit zero.
func (s *Service) runStage(runCtx context.Context, build *Build, writer *logWriter, workDir, execDir string, stage BuildStage) (exitCode int, hasExit bool, startErr, waitErr error) {
	// A distinct container name per stage keeps cleanup precise: the sandbox
	// stop below only ever targets the container of the current stage.
	containerName := fmt.Sprintf("aegis-build-%s-%d", build.ID, stage.Position)
	cmd, err := s.sandbox.commandForBuild(runCtx, containerName, workDir, execDir, stage.Command)
	if err != nil {
		return 0, false, err, nil
	}
	// The command owns a fresh process group and a cancellation policy that
	// kills the whole group: a shell can background grandchildren that a plain
	// Process.Kill would orphan. WaitDelay bounds how long Wait keeps waiting
	// for output pipes inherited by a process it could not reap.
	startProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 10 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, false, err, nil
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 0, false, err, nil
	}
	if err = cmd.Start(); err != nil {
		return 0, false, err, nil
	}
	// Closing the parent read ends unblocks the stream readers. Cancelling a
	// shell command may leave grandchildren (on Windows `cmd /c ping` does)
	// holding the pipes open, so shutdown must not wait for them.
	var closeOnce sync.Once
	closeStreams := func() {
		closeOnce.Do(func() {
			_ = stdout.Close()
			_ = stderr.Close()
		})
	}
	ctxWatch := make(chan struct{})
	defer close(ctxWatch)
	go func() {
		select {
		case <-runCtx.Done():
			closeStreams()
		case <-ctxWatch:
		}
	}()
	// The watchdog terminates the process tree when the API cancels the build,
	// the execution deadline expires, the server shuts down or the disk limit
	// trips. A status read failure is not a cancellation: it is logged and the
	// next tick retries, so a transient database outage does not kill builds.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-runCtx.Done():
				// Timeout, server shutdown, disk limit or a stop of the worker:
				// the command-side context cancellation also calls
				// cmd.Cancel; kill again so the group is addressed explicitly.
				_ = killProcessGroup(cmd)
				return
			case <-ticker.C:
				// Bound the read: a hung database must not wedge the watchdog
				// that also carries the cancel/timeout kills.
				readCtx, readCancel := context.WithTimeout(context.Background(), 3*time.Second)
				current, err := s.getByID(readCtx, build.ID)
				readCancel()
				if err != nil {
					slog.Default().Error("build status watchdog read failed; retrying", "build_id", build.ID, "error", err)
					continue
				}
				if current.Status == StatusRunning {
					continue
				}
				_ = killProcessGroup(cmd)
				// Killing the attached docker client does not stop the
				// container, so remove it explicitly.
				s.sandbox.stop(containerName)
				closeStreams()
				return
			}
		}
	}()

	var streamWG sync.WaitGroup
	streamWG.Add(2)
	go func() { defer streamWG.Done(); writer.stream(stdout, "stdout") }()
	go func() { defer streamWG.Done(); writer.stream(stderr, "stderr") }()
	// Drain both pipes before Wait: Wait closes the parent ends of the pipes,
	// so reaping first would drop output that a fast command already wrote.
	streamWG.Wait()
	waitErr = cmd.Wait()
	stopWatch()
	watchWG.Wait()
	if waitErr == nil {
		return 0, false, nil, nil
	}
	// A command killed because the deadline/shutdown/disk watchdog cancelled
	// runCtx leaves the docker CLI client dead but the container alive; stop it
	// explicitly. An operator cancellation is already cleaned up by the status
	// watchdog above.
	if runCtx.Err() != nil {
		s.sandbox.stop(containerName)
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode(), true, nil, waitErr
	}
	return 0, false, nil, waitErr
}

// finish writes the terminal state; it uses a fresh context so the final
// update lands even during shutdown races. A failure is reported: an
// unrecovered running row is exactly what the next lease holder will mark
// interrupted, and silent loss of the terminal state hides that. The boolean
// reports whether the compare-and-set on the running state matched; the success
// path uses it to decide whether a build cache may be saved.
func (s *Service) finish(build *Build, status string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := s.db.ExecContext(ctx, `UPDATE builds SET status=$2, finished_at=$3 WHERE id=$1 AND status=$4`,
		build.ID, status, time.Now().Unix(), StatusRunning)
	if err != nil {
		slog.Default().Error("finalize build status failed", "build_id", build.ID, "status", status, "error", err)
		return false
	}
	affected, err := result.RowsAffected()
	if err != nil {
		slog.Default().Error("finalize build status failed", "build_id", build.ID, "status", status, "error", err)
		return false
	}
	return affected > 0
}

// repositoryCredential resolves the stored credential for a build's project.
// A nil result means "no credential": the clone proceeds unauthenticated (the
// pre-H1 behavior for public repositories). Only http(s) and SSH repositories
// can carry a credential; a project whose repoUrl is file:/// or a local path
// clones without one. The returned credential lives in memory for the clone
// only.
//
// The credential is bound to the project repo_url it was saved for: when the
// stored snapshot (or the build snapshot) differs after trimming, or the binding
// is empty, the build must fail closed instead of sending the credential to the
// new URL. The stored Kind must also match the build repository transport (an
// https_token only for http(s), an ssh_key only for SSH); a mismatch fails
// closed without sending anything. This is the defense-in-depth layer behind the
// HTTP layer, which clears the credential when a project repoUrl changes.
func (s *Service) repositoryCredential(ctx context.Context, build *Build) (*RepoCredential, error) {
	if s.repoCredentials == nil || (!httpRepoURL(build.RepoURL) && !sshRepoURL(build.RepoURL)) {
		return nil, nil
	}
	credential, ok, err := s.repoCredentials.ForBuild(ctx, build.ProjectID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	boundRepoURL := strings.TrimSpace(credential.RepoURL)
	if boundRepoURL == "" || boundRepoURL != strings.TrimSpace(build.RepoURL) {
		return nil, ErrRepoCredentialURLMismatch
	}
	switch {
	case credentialKindHTTPSTokenOrLegacy(credential.Kind) && httpRepoURL(build.RepoURL):
		if credential.Token == "" {
			return nil, errors.New("stored repository credential is empty")
		}
		if credential.Username == "" {
			credential.Username = defaultCredentialUsername
		}
	case credential.Kind == credentialKindSSHKey && sshRepoURL(build.RepoURL):
		if credential.PrivateKey == "" || credential.KnownHosts == "" {
			return nil, errors.New("stored repository credential is empty")
		}
	default:
		return nil, ErrRepoCredentialTransportMismatch
	}
	return &credential, nil
}

// cancelled reports whether an operator moved the build out of running while a
// clone was in flight; the status is authoritative, not the clone error.
func (s *Service) cancelled(id string) bool {
	current, err := s.getByID(context.Background(), id)
	return err == nil && current.Status == StatusCancelled
}

// logWriter batches output lines into the log table and caps the volume.
type logWriter struct {
	s         *Service
	buildID   string
	max       int
	count     int
	truncated bool
	// redacted counts credential-shaped values (and multi-line private-key
	// block lines) replaced in output; dropped counts lines withheld because a
	// matched value survived redaction.
	redacted int
	dropped  int
	done     chan struct{}
	mu       sync.Mutex
	pending  []LogEvent
	// pemOpen tracks, per stream, whether a PEM private-key block is open. The
	// block has no per-line credential shape, so every line until the matching
	// END marker must be withheld; per-stream state keeps one pipe's block from
	// swallowing the other pipe's output. Guarded by mu; nil means no block.
	pemOpen map[string]bool
}

// redactMessage applies the cross-line private-key state machine and then the
// single-line rules. It returns the message to store, the stream it belongs to
// (block lines become system events), the number of redacted values and the
// fail-closed flag. The caller must hold w.mu.
func (w *logWriter) redactMessage(stream, message string) (string, string, int, bool) {
	begin := privateKeyBeginPattern.MatchString(message)
	end := privateKeyEndPattern.MatchString(message)
	if w.pemOpen == nil {
		w.pemOpen = make(map[string]bool)
	}
	switch {
	case w.pemOpen[stream]:
		// Stay inside the block until the END marker; a missing END keeps
		// redacting to the end of the stream (fail closed).
		if end {
			delete(w.pemOpen, stream)
		}
		return pemRedactedMessage, "system", 1, true
	case begin:
		// A complete single-line block never opens the state, and a stray BEGIN
		// without END keeps the rest of that stream redacted.
		if !end {
			w.pemOpen[stream] = true
		}
		return pemRedactedMessage, "system", 1, true
	default:
		redacted, hits, ok := redactOutputLine(message)
		return redacted, stream, hits, ok
	}
}

func newLogWriter(s *Service, buildID string, max int) *logWriter {
	w := &logWriter{s: s, buildID: buildID, max: max, done: make(chan struct{})}
	go w.flushLoop()
	return w
}

func (w *logWriter) flushLoop() {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			w.flush()
		}
	}
}

// stream reads newline-delimited output from a build pipe. A line longer than
// maxLineBytes is truncated by append (on a rune boundary) and its remainder
// discarded, but reading continues to EOF: stopping at the first overlong line
// used to lose every later line and left the child blocked on a full pipe
// until the build timed out. ReadSlice keeps the consumed buffer bounded no
// matter how long a single line grows.
func (w *logWriter) stream(reader io.Reader, stream string) {
	buffered := bufio.NewReaderSize(reader, 32*1024)
	line := make([]byte, 0, 256)
	overlong := false
	appendChunk := func(chunk []byte) {
		if overlong || len(chunk) == 0 {
			return
		}
		// Keep one byte over the limit so append can tell the line was cut;
		// any further bytes of the same line are drained and dropped.
		room := maxLineBytes + 1 - len(line)
		if len(chunk) > room {
			line = append(line, chunk[:room]...)
			overlong = true
			return
		}
		line = append(line, chunk...)
	}
	emit := func(complete bool) {
		message := string(line)
		if complete {
			message = strings.TrimSuffix(message, "\n")
		}
		// bufio.ScanLines also dropped a trailing CR; keep that behaviour for
		// the final line without a newline too.
		message = strings.TrimSuffix(message, "\r")
		w.append(stream, message)
		line = line[:0]
		overlong = false
	}
	for {
		chunk, err := buffered.ReadSlice('\n')
		appendChunk(chunk)
		switch {
		case err == nil:
			emit(true)
		case errors.Is(err, bufio.ErrBufferFull):
			// The line is longer than the read buffer; keep draining it.
		default:
			// EOF, or the pipe was closed on cancellation: emit the final
			// partial line, if any, and stop.
			if len(line) > 0 || overlong {
				emit(false)
			}
			return
		}
	}
}

func (w *logWriter) systemf(format string, args ...any) {
	w.append("system", fmt.Sprintf(format, args...))
}

// append caps total events and per-line length; output past the cap drops.
// Every message is redacted before it is stored, including system lines: a line
// whose credential value survives redaction is dropped entirely rather than
// persisted (fail closed), and a multi-line private-key block is replaced with
// one marker per line until its END delimiter.
func (w *logWriter) append(stream, message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	message, stream, hits, ok := w.redactMessage(stream, message)
	w.redacted += hits
	if !ok {
		w.dropped++
		return
	}
	if w.count >= w.max {
		if !w.truncated {
			w.truncated = true
			w.count++
			w.pending = append(w.pending, LogEvent{BuildID: w.buildID, Stream: "system", Message: "log truncated: output past the event cap is dropped", CreatedAt: time.Now().Unix()})
		}
		return
	}
	if len(message) > maxLineBytes {
		message = truncateBytes(message, maxLineBytes)
	}
	w.count++
	w.pending = append(w.pending, LogEvent{BuildID: w.buildID, Stream: stream, Message: message, CreatedAt: time.Now().Unix()})
}

// flush persists the pending batch; failures are dropped rather than killing
// a running build for log-storage hiccups.
func (w *logWriter) flush() {
	w.mu.Lock()
	batch := w.pending
	w.pending = nil
	w.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	_ = w.s.appendEvents(batch)
}

// close reports the redaction tally, then stops the flush loop and flushes the
// tail. The tally records counts only, never the replaced values.
func (w *logWriter) close() {
	w.mu.Lock()
	redacted, dropped := w.redacted, w.dropped
	w.mu.Unlock()
	if redacted > 0 {
		w.systemf("redacted %d sensitive value(s) from build output and system lines", redacted)
	}
	if dropped > 0 {
		w.systemf("dropped %d output line(s) that still matched a sensitive pattern", dropped)
	}
	close(w.done)
	w.flush()
}

// appendEvents persists one batch of log lines. build_log_events deliberately
// has no tenant column: a row is only written for a claimed build id and only
// read through builds.Logs, which joins builds -> projects and applies the
// tenant+visibility predicate, so the parent build id is the complete isolation
// boundary here.
func (s *Service) appendEvents(events []LogEvent) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range events {
		if _, err = tx.ExecContext(ctx, `INSERT INTO build_log_events(build_id,stream,message,created_at) VALUES($1,$2,$3,$4)`, e.BuildID, e.Stream, e.Message, e.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// truncateBytes cuts at the byte limit on a rune boundary and marks the cut.
func truncateBytes(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := value[:limit]
	// Drop a trailing incomplete UTF-8 sequence. DecodeLastRuneInString
	// reports RuneError with size 1 for both an incomplete and an invalid
	// trailing byte, while a real U+FFFD has size 3.
	for len(cut) > 0 {
		if r, size := utf8.DecodeLastRuneInString(cut); r != utf8.RuneError || size > 1 {
			break
		}
		cut = cut[:len(cut)-1]
	}
	return cut + " …[truncated]"
}
