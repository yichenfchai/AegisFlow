package builds

import (
	"context"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// streamOnlyWriter returns a logWriter that records in memory only: the flush
// loop is not started because these unit tests inspect the captured batch.
func streamOnlyWriter() *logWriter {
	return &logWriter{buildID: "build", max: maxLogEvents, done: make(chan struct{})}
}

// TestLogStreamKeepsReadingAfterOverlongLine is the regression for a scanner
// that stopped at the first line over its buffer limit: every later line was
// lost and the child could block on a full pipe. The scanner's effective token
// cap is max(maxLineBytes+1024, the 64KiB buffer cap), so the line must be
// larger than 64 KiB to reproduce the stop. The reader must truncate it, keep
// reading, and record the lines that follow as-is.
func TestLogStreamKeepsReadingAfterOverlongLine(t *testing.T) {
	w := streamOnlyWriter()
	long := strings.Repeat("界", 30000) // 90000 bytes: over the scanner's 64 KiB cap
	w.stream(strings.NewReader(long+"\n"+"after-long-line\n"+"tail-without-newline"), "stdout")

	if len(w.pending) != 3 {
		t.Fatalf("captured %d events, want 3: %+v", len(w.pending), w.pending)
	}
	first := w.pending[0].Message
	if !strings.HasSuffix(first, "…[truncated]") {
		t.Fatalf("overlong line was not marked as truncated: %q", first)
	}
	if !utf8.ValidString(first) {
		t.Fatalf("truncated line is not valid UTF-8: %q", first)
	}
	// 4096 bytes is 4095 bytes of whole 3-byte runes plus a split rune, so the
	// safe cut keeps exactly 1365 runes.
	if prefix := strings.Repeat("界", 1365); !strings.HasPrefix(first, prefix) {
		t.Fatalf("truncated line lost its valid prefix: %q", first)
	}
	if len(first) > maxLineBytes+len(" …[truncated]") {
		t.Fatalf("truncated line is %d bytes, want at most %d", len(first), maxLineBytes+len(" …[truncated]"))
	}
	if w.pending[1].Message != "after-long-line" {
		t.Fatalf("line after the overlong one = %q, want %q", w.pending[1].Message, "after-long-line")
	}
	if w.pending[2].Message != "tail-without-newline" {
		t.Fatalf("final partial line = %q, want %q", w.pending[2].Message, "tail-without-newline")
	}
}

// TestLogStreamKeepsLineAtLimit pins the boundary: exactly maxLineBytes is not
// a truncation, one byte more is.
func TestLogStreamKeepsLineAtLimit(t *testing.T) {
	atLimit := strings.Repeat("x", maxLineBytes)
	w := streamOnlyWriter()
	w.stream(strings.NewReader(atLimit+"\nnext"), "stdout")
	if len(w.pending) != 2 || w.pending[0].Message != atLimit || w.pending[1].Message != "next" {
		t.Fatalf("line at the limit was not preserved: %+v", w.pending)
	}
}

// TestTruncateBytesKeepsValidUTF8 covers the rune-boundary cut directly; the
// old byte loop could leave a dangling multi-byte lead byte at the cut.
func TestTruncateBytesKeepsValidUTF8(t *testing.T) {
	out := truncateBytes(strings.Repeat("界", 2000), maxLineBytes)
	if !utf8.ValidString(out) {
		t.Fatalf("truncateBytes returned invalid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, "…[truncated]") {
		t.Fatalf("truncateBytes did not mark the cut: %q", out)
	}
	if short := "short"; truncateBytes(short, maxLineBytes) != short {
		t.Fatalf("truncateBytes changed a value below the limit")
	}
}

// overlongOutputCommand prints one 80 KiB line, then enough output that a
// reader which stopped at that line would fill the pipe and block the shell,
// then a final marker line. The line has to exceed 64 KiB because that is the
// old scanner's effective token cap (the larger of its max and buffer cap).
// The command must stay under the 512-byte project command limit and must not
// embed quotes: os/exec escapes them for cmd.exe, whose parser does not
// understand the escape.
func overlongOutputCommand(t *testing.T) string {
	t.Helper()
	long := strings.Repeat("A", 100)
	flood := strings.Repeat("B", 100)
	if runtime.GOOS == "windows" {
		// Parenthesized groups keep each loop inside one command; an ungrouped
		// `&` would become part of the for body.
		return "(for /l %i in (1,1,800) do @<nul set /p =" + long + ") & echo. & " +
			"(for /l %i in (1,1,700) do @echo " + flood + ") & echo after-long-line"
	}
	return "i=0; while [ $i -lt 800 ]; do printf '" + long + "'; i=$((i+1)); done; echo; " +
		"i=0; while [ $i -lt 700 ]; do echo " + flood + "; i=$((i+1)); done; echo after-long-line"
}

// startWorkerTracked is startWorker plus a done channel: shutdown tests need to
// observe that every execution goroutine has exited, not just that the loop
// stopped claiming.
func startWorkerTracked(t *testing.T, s *Service) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(ctx)
	}()
	t.Cleanup(cancel)
	return cancel, done
}

// waitForStageRunning waits until the worker has actually started the build's
// first command. The build row turns running at claim time, before execute has
// read the snapshot, so tests that must interrupt/cancel an executing build have
// to wait one step further than waitForStatus.
func waitForStageRunning(t *testing.T, s *Service, buildID string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var status string
	for {
		err := s.db.QueryRow(`SELECT status FROM build_stages WHERE build_id=$1 ORDER BY position LIMIT 1`, buildID).Scan(&status)
		if err == nil && status == StageRunning {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("build %s never reached a running stage (status=%q err=%v)", buildID, status, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestWorkerRunsBuildsConcurrently proves AEGIS_BUILD_WORKERS>1 actually
// executes queued builds at the same time: three ~1s builds must finish well
// inside the serial ~3s, each build succeeds, and each build log holds exactly
// its own output (no writer or state interleaving between concurrent builds).
func TestWorkerRunsBuildsConcurrently(t *testing.T) {
	s, registry := testService(t)
	s.WithWorkers(3)
	startWorker(t, s)

	labels := []string{"parallel-alpha", "parallel-bravo", "parallel-charlie"}
	builds := make([]*Build, len(labels))
	start := time.Now()
	for index, label := range labels {
		project := createProject(t, registry, label, labeledSleepCommand(label, 1))
		build, err := s.Trigger(context.Background(), testActor, project.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		builds[index] = build
	}
	for _, build := range builds {
		waitForStatus(t, s, build.ID, StatusSucceeded)
	}
	if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
		t.Fatalf("three 1s builds took %s; AEGIS_BUILD_WORKERS=3 did not run them concurrently (serial is about 3s)", elapsed)
	}
	for index, build := range builds {
		text := waitForLog(t, s, build.ID, "build succeeded")
		if !strings.Contains(text, labels[index]) {
			t.Fatalf("build log lost its own output %q: %s", labels[index], text)
		}
		for otherIndex, other := range labels {
			if otherIndex != index && strings.Contains(text, other) {
				t.Fatalf("build log for %q contains another build's output %q: %s", labels[index], other, text)
			}
		}
	}
}

// TestCancelOneOfConcurrentBuilds is the isolation regression for the cancel
// path: cancelling one of three concurrently running builds must stop only that
// build (cancelled, its own log) while the other two run to success.
func TestCancelOneOfConcurrentBuilds(t *testing.T) {
	s, registry := testService(t)
	s.WithWorkers(3)
	startWorker(t, s)

	labels := []string{"cancel-alpha", "cancel-bravo", "cancel-charlie"}
	builds := make([]*Build, len(labels))
	for index, label := range labels {
		project := createProject(t, registry, label, labeledSleepCommand(label, 3))
		build, err := s.Trigger(context.Background(), testActor, project.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		builds[index] = build
	}
	// All three must be executing before one is cancelled: otherwise the test
	// could pass on a serial worker that simply cancelled a queued build.
	for _, build := range builds {
		waitForStatus(t, s, build.ID, StatusRunning)
		waitForStageRunning(t, s, build.ID)
	}
	cancelled, err := s.Cancel(context.Background(), testActor, builds[1].ID)
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("cancel = %+v err=%v", cancelled, err)
	}
	waitForStatus(t, s, builds[1].ID, StatusCancelled)
	waitForStatus(t, s, builds[0].ID, StatusSucceeded)
	waitForStatus(t, s, builds[2].ID, StatusSucceeded)

	cancelledText := waitForLog(t, s, builds[1].ID, "build cancelled")
	if strings.Contains(cancelledText, "build succeeded") {
		t.Fatalf("cancelled build logged success: %s", cancelledText)
	}
	for index, build := range builds {
		if index == 1 {
			continue
		}
		text := waitForLog(t, s, build.ID, "build succeeded")
		if !strings.Contains(text, labels[index]) {
			t.Fatalf("surviving build lost its own output %q: %s", labels[index], text)
		}
		if strings.Contains(text, labels[1]) {
			t.Fatalf("cancelling one build leaked its output into another build: %s", text)
		}
	}
}

// TestWorkerStaysAliveUntilCancelled is the regression for a graceful-wait
// timeout that used to fire on a healthy, idle worker: run must wait for the
// context (no matter how long the lease lasts) and only bound the drain after
// the cancellation.
func TestWorkerStaysAliveUntilCancelled(t *testing.T) {
	s, _ := testService(t)
	// A short grace makes the regression observable: before the fix the
	// timeout fired on a healthy idle worker, so run returned after exactly
	// this long instead of waiting for the context.
	s.shutdownGrace = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(ctx)
	}()
	select {
	case <-done:
		t.Fatal("worker returned while its context was still active")
	case <-time.After(600 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not return after cancellation")
	}
}

// TestWorkerShutdownSettlesConcurrentBuilds proves the graceful-stop contract
// with several executions in flight: cancelling the worker context makes every
// execution goroutine exit, each running build is finalized as interrupted once
// (stage cancelled, no success line), and a later RecoverInterrupted finds
// nothing left to recover (no duplicate finalize).
func TestWorkerShutdownSettlesConcurrentBuilds(t *testing.T) {
	s, registry := testService(t)
	s.WithWorkers(3)
	stop, done := startWorkerTracked(t, s)

	labels := []string{"shutdown-alpha", "shutdown-bravo", "shutdown-charlie"}
	builds := make([]*Build, len(labels))
	for index, label := range labels {
		project := createProject(t, registry, label, labeledSleepCommand(label, 30))
		build, err := s.Trigger(context.Background(), testActor, project.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		builds[index] = build
	}
	for _, build := range builds {
		waitForStatus(t, s, build.ID, StatusRunning)
		waitForStageRunning(t, s, build.ID)
	}

	stop()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("worker goroutines did not exit after the worker context was cancelled")
	}

	for _, build := range builds {
		got, err := s.Get(context.Background(), testActor, build.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusInterrupted {
			t.Fatalf("build after shutdown = %s, want %s", got.Status, StatusInterrupted)
		}
		if got.FinishedAt < got.StartedAt || got.StartedAt == 0 {
			t.Fatalf("build timestamps after shutdown = started %d finished %d", got.StartedAt, got.FinishedAt)
		}
		var shutdownLines, successLines int
		if err := s.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FILTER (WHERE message='interrupted by server shutdown'),
			        COUNT(*) FILTER (WHERE message='build succeeded')
			   FROM build_log_events WHERE build_id=$1`, build.ID).Scan(&shutdownLines, &successLines); err != nil {
			t.Fatal(err)
		}
		if shutdownLines != 1 || successLines != 0 {
			t.Fatalf("shutdown log lines = %d, success lines = %d, want 1/0", shutdownLines, successLines)
		}
		var stageStatus string
		if err := s.db.QueryRowContext(context.Background(),
			`SELECT status FROM build_stages WHERE build_id=$1 AND position=0`, build.ID).Scan(&stageStatus); err != nil {
			t.Fatal(err)
		}
		if stageStatus != StageCancelled {
			t.Fatalf("stage after shutdown = %q, want %q", stageStatus, StageCancelled)
		}
	}
	// A later recovery finds nothing: every running row was already settled by
	// the shutdown path, so a second holder must not finalize it again.
	recovered, err := s.RecoverInterrupted(context.Background())
	if err != nil || recovered != 0 {
		t.Fatalf("RecoverInterrupted after shutdown = %d, %v; want 0", recovered, err)
	}
	// Give any stray watchdog a chance to write a second terminal line; none of
	// the builds may change status or log again.
	time.Sleep(300 * time.Millisecond)
	for _, build := range builds {
		var shutdownLines int
		if err := s.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM build_log_events WHERE build_id=$1 AND message='interrupted by server shutdown'`,
			build.ID).Scan(&shutdownLines); err != nil {
			t.Fatal(err)
		}
		if shutdownLines != 1 {
			t.Fatalf("build %s shut down %d times, want exactly 1", build.ID, shutdownLines)
		}
	}
}

// TestBuildKeepsReadingAfterOverlongLine is the end-to-end regression: before
// the fix the build timed out with the later output lost.
func TestBuildKeepsReadingAfterOverlongLine(t *testing.T) {
	s, registry := testService(t)
	// Also exercises the public timeout setter: a blocking read must surface as
	// a successful build well inside this deadline. The deadline is deliberately
	// well above the command's runtime so a loaded CI runner cannot trip it.
	s.WithTimeout(15 * time.Second)
	startWorker(t, s)
	project := createProject(t, registry, "overlong-line", overlongOutputCommand(t))
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	text := waitForLog(t, s, build.ID, "after-long-line")
	if !strings.Contains(text, "…[truncated]") {
		t.Fatalf("overlong line missing its truncation marker: %s", text)
	}
}

// TestBuildSurvivesDatabaseErrorInStatusWatchdog is the P2-12 regression: a
// failed status read must be retried on the next tick instead of being treated
// as an operator cancellation, and the failed finalize must be reported.
//
// The outage is simulated by renaming the builds table from an independent
// pool: the worker's status reads fail, while build_log_events stays readable
// so the test can observe whether the command was allowed to finish.
func TestBuildSurvivesDatabaseErrorInStatusWatchdog(t *testing.T) {
	s, registry := testService(t)
	previous := slog.Default()
	capture := &logRecorder{}
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(previous) })
	observer := testutil.ClonePostgres(t, s.db)
	startWorker(t, s)

	project := createProject(t, registry, "watchdog-db-error", sleepCommand(2))
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusRunning)
	if _, err := observer.Exec(`ALTER TABLE builds RENAME TO builds_status_offline`); err != nil {
		t.Fatal(err)
	}
	capture.waitFor(t, "build status watchdog read failed", 5*time.Second)

	// The command needs about two seconds. A watchdog that killed on the read
	// error would do so within 300ms and record a failure instead.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var succeeded int
		if err = observer.QueryRow(`SELECT COUNT(*) FROM build_log_events WHERE build_id=$1 AND message='build succeeded'`, build.ID).Scan(&succeeded); err != nil {
			t.Fatal(err)
		}
		if succeeded > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("build did not run to completion after the status read failed; the watchdog treated the database error as cancellation")
		}
		time.Sleep(100 * time.Millisecond)
	}
	capture.waitFor(t, "finalize build status failed", 5*time.Second)
}
