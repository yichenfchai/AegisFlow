package builds

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

// testTwoInstances builds two independent pools over one schema, the way two
// replicas of the same deployment see the same database but different sessions.
func testTwoInstances(t *testing.T) (*Service, *Service, *projects.Service) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	registry := projects.New(db)
	first := New(db, registry)
	second := New(testutil.ClonePostgres(t, db), registry)
	second.leaseRetry = 25 * time.Millisecond
	return first, second, registry
}

// logRecorder captures worker log messages so standby behaviour is observable
// instead of inferred from timing.
type logRecorder struct {
	mu       sync.Mutex
	messages []string
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, record.Message)
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

func (r *logRecorder) waitFor(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if r.contains(substr) {
			return
		}
		if time.Now().After(deadline) {
			r.mu.Lock()
			joined := strings.Join(r.messages, " | ")
			r.mu.Unlock()
			t.Fatalf("log %q not seen within %v; messages: %s", substr, timeout, joined)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// contains reports whether any captured message contains substr.
func (r *logRecorder) contains(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, message := range r.messages {
		if strings.Contains(message, substr) {
			return true
		}
	}
	return false
}

func TestWorkerLeaseIsExclusiveAcrossInstances(t *testing.T) {
	first, second, _ := testTwoInstances(t)
	ctx := context.Background()

	lease, held, err := first.AcquireWorkerLease(ctx)
	if err != nil || !held {
		t.Fatalf("first acquire: held=%v err=%v", held, err)
	}
	if other, held, err := second.AcquireWorkerLease(ctx); err != nil || held {
		if other != nil {
			other.Release()
		}
		t.Fatalf("second acquire while held: held=%v err=%v", held, err)
	}

	lease.Release()
	next, held, err := second.AcquireWorkerLease(ctx)
	if err != nil || !held {
		t.Fatalf("acquire after release: held=%v err=%v", held, err)
	}
	next.Release()

	again, held, err := first.AcquireWorkerLease(ctx)
	if err != nil || !held {
		t.Fatalf("re-acquire after release: held=%v err=%v", held, err)
	}
	again.Release()
}

func TestStandbyDoesNotRecoverAnotherInstancesBuild(t *testing.T) {
	first, second, registry := testTwoInstances(t)
	ctx := context.Background()
	project := createProject(t, registry, "lease-project", sleepCommand(60))
	build, err := first.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the first instance executing the build when the second starts.
	if _, err := first.db.Exec(`UPDATE builds SET status=$1 WHERE id=$2`, StatusRunning, build.ID); err != nil {
		t.Fatal(err)
	}
	lease, held, err := first.AcquireWorkerLease(ctx)
	if err != nil || !held {
		t.Fatalf("holder acquire: held=%v err=%v", held, err)
	}
	defer lease.Release()

	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	recorder := &logRecorder{}
	go second.RunWorker(workerCtx, slog.New(recorder))
	recorder.waitFor(t, "stand-by", 5*time.Second)

	if got, err := first.Get(ctx, testActor, build.ID); err != nil || got.Status != StatusRunning {
		t.Fatalf("standby touched a running build: %+v err=%v", got, err)
	}

	// When the holder stops, the standby takes over and only then recovers.
	lease.Release()
	waitForStatus(t, first, build.ID, StatusInterrupted)
	recorder.waitFor(t, "interrupted builds recovered", 5*time.Second)
}

// TestParallelWorkersStayBehindTheLease proves that per-replica concurrency does
// not weaken the deployment-wide single-worker rule: the lease holder executes
// queued builds in parallel while a second replica stays on stand-by (it never
// takes the lease), and stopping the holder hands the lease to the standby.
func TestParallelWorkersStayBehindTheLease(t *testing.T) {
	first, second, registry := testTwoInstances(t)
	first.WithWorkers(2)
	holderCtx, stopHolder := context.WithCancel(context.Background())
	defer stopHolder()
	standbyCtx, stopStandby := context.WithCancel(context.Background())
	defer stopStandby()

	holderLog := &logRecorder{}
	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		first.RunWorker(holderCtx, slog.New(holderLog))
	}()
	holderLog.waitFor(t, "lease acquired", 5*time.Second)

	standbyLog := &logRecorder{}
	standbyDone := make(chan struct{})
	go func() {
		defer close(standbyDone)
		second.RunWorker(standbyCtx, slog.New(standbyLog))
	}()
	standbyLog.waitFor(t, "stand-by", 5*time.Second)

	labels := []string{"lease-alpha", "lease-bravo"}
	builds := make([]*Build, len(labels))
	start := time.Now()
	for index, label := range labels {
		project := createProject(t, registry, label, labeledSleepCommand(label, 1))
		build, err := first.Trigger(context.Background(), testActor, project.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		builds[index] = build
	}
	for _, build := range builds {
		waitForStatus(t, first, build.ID, StatusSucceeded)
	}
	if elapsed := time.Since(start); elapsed >= 1900*time.Millisecond {
		t.Fatalf("two 1s builds took %s under the lease holder; AEGIS_BUILD_WORKERS=2 did not run them concurrently", elapsed)
	}
	// Only one replica may execute builds: the standby must not have taken the
	// lease while the holder kept it.
	if standbyLog.contains("lease acquired") {
		t.Fatal("standby replica acquired the build worker lease while the holder was running")
	}

	// Stopping the holder releases the lease; the waiting replica takes over.
	stopHolder()
	select {
	case <-holderDone:
	case <-time.After(5 * time.Second):
		t.Fatal("lease holder worker did not return after cancellation")
	}
	standbyLog.waitFor(t, "lease acquired", 5*time.Second)
	stopStandby()
	select {
	case <-standbyDone:
	case <-time.After(5 * time.Second):
		t.Fatal("standby worker did not return after cancellation")
	}
}

// TestWorkerLeaseAlive is the P1-06 regression: holding the lease must expose
// a liveness check that fails once the dedicated connection is gone.
func TestWorkerLeaseAlive(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	lease, held, err := s.AcquireWorkerLease(ctx)
	if err != nil || !held {
		t.Fatalf("acquire: held=%v err=%v", held, err)
	}
	defer lease.Release()
	if err := lease.Alive(ctx); err != nil {
		t.Fatalf("Alive on a held lease = %v, want nil", err)
	}
	if err := lease.conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Alive(ctx); err == nil {
		t.Fatal("Alive after the lease connection closed = nil, want an error")
	}
}

// TestLeaseHolderReturnsToStandbyWhenConnectionDies proves the holder observes
// the lost lease within one probe interval instead of keeping the worker loop
// alive while a standby replica may already have taken over.
func TestLeaseHolderReturnsToStandbyWhenConnectionDies(t *testing.T) {
	s, _ := testService(t)
	previous := leaseProbeInterval
	leaseProbeInterval = 20 * time.Millisecond
	defer func() { leaseProbeInterval = previous }()

	lease, held, err := s.AcquireWorkerLease(context.Background())
	if err != nil || !held {
		t.Fatalf("acquire: held=%v err=%v", held, err)
	}
	recorder := &logRecorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runAsLeaseHolder(context.Background(), lease, slog.New(recorder))
	}()
	// Let the holder finish recovery and enter the worker loop before the
	// connection is cut; otherwise the recovery error path would mask the probe.
	time.Sleep(200 * time.Millisecond)
	if err := lease.conn.Close(); err != nil {
		t.Fatal(err)
	}
	recorder.waitFor(t, "lease lost", 5*time.Second)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lease holder did not return to stand-by within one probe interval")
	}
}
