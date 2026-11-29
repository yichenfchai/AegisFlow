package builds

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
)

// createStagedProject registers a project with an ordered stage list. A legacy
// buildCommand may be passed alongside to prove stages win when both exist.
func createStagedProject(t *testing.T, registry *projects.Service, name, command string, stages []projects.ProjectStage) *projects.Project {
	t.Helper()
	project, err := registry.Create(context.Background(), testActor, projects.Input{
		Name:          name,
		BuildCommand:  command,
		DefaultBranch: "main",
		Stages:        stages,
	})
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// TestTriggerSnapshotsProjectStages covers the trigger-time snapshot: the build
// row and its queued stage rows commit together, the legacy command column keeps
// the first stage's command for old clients, later project edits never rewrite a
// historical build, and a project with only buildCommand still snapshots the one
// implicit stage.
func TestTriggerSnapshotsProjectStages(t *testing.T) {
	s, registry := testService(t)
	ctx := context.Background()
	project := createStagedProject(t, registry, "staged-trigger", "echo legacy-command", []projects.ProjectStage{
		{Name: "build", Command: "echo one"},
		{Name: "test", Command: "echo two"},
	})
	build, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if build.Status != StatusQueued || len(build.Stages) != 2 {
		t.Fatalf("trigger = status %s stages %+v", build.Status, build.Stages)
	}
	if build.Command != "echo one" {
		t.Fatalf("legacy command snapshot = %q, want the first stage command", build.Command)
	}
	for index, stage := range build.Stages {
		if stage.Position != index || stage.Status != StageQueued {
			t.Fatalf("stage %d = %+v", index, stage)
		}
		if stage.StartedAt != nil || stage.FinishedAt != nil || stage.ExitCode != nil {
			t.Fatalf("queued stage %d already has timing/exit data: %+v", index, stage)
		}
	}
	if got, err := s.Get(ctx, testActor, build.ID); err != nil || len(got.Stages) != 2 || got.Stages[0].Command != "echo one" || got.Stages[1].Name != "test" {
		t.Fatalf("detail stages = %+v err=%v", got.Stages, err)
	}

	// Editing the project after the trigger must not rewrite the snapshot, and a
	// second trigger snapshots the new list.
	changed := []projects.ProjectStage{{Name: "changed", Command: "echo changed"}}
	if _, err = registry.Update(ctx, testActor, project.ID, projects.Patch{Stages: &changed}); err != nil {
		t.Fatal(err)
	}
	if old, err := s.Get(ctx, testActor, build.ID); err != nil || len(old.Stages) != 2 || old.Stages[0].Command != "echo one" {
		t.Fatalf("historical snapshot was rewritten: %+v err=%v", old.Stages, err)
	}
	second, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Stages) != 1 || second.Stages[0].Name != "changed" || second.Stages[0].Command != "echo changed" || second.Command != "echo changed" {
		t.Fatalf("second snapshot = %+v (command %q)", second.Stages, second.Command)
	}

	// Legacy single-command project: exactly one implicit stage named "build"
	// whose command is the whole build, so execution/log semantics are unchanged.
	legacy := createProject(t, registry, "legacy-trigger", "echo legacy")
	legacyBuild, err := s.Trigger(ctx, testActor, legacy.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyBuild.Stages) != 1 || legacyBuild.Stages[0].Name != "build" || legacyBuild.Stages[0].Command != "echo legacy" || legacyBuild.Command != "echo legacy" {
		t.Fatalf("legacy snapshot = %+v (command %q)", legacyBuild.Stages, legacyBuild.Command)
	}

	// The snapshot rows really exist and cascade-delete with the build.
	if _, err = s.db.ExecContext(ctx, `DELETE FROM builds WHERE id=$1`, build.ID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_stages WHERE build_id=$1`, build.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("stage rows after build delete = %d err=%v", remaining, err)
	}
}

// TestWorkerRunsStagesInOrder is the happy path: three stages execute in
// position order in one workspace, each gets running/succeeded state with
// timestamps and exit code 0, and the pipeline logs the stage boundaries.
func TestWorkerRunsStagesInOrder(t *testing.T) {
	s, registry := testService(t)
	startWorker(t, s)
	project := createStagedProject(t, registry, "staged-run", "", []projects.ProjectStage{
		{Name: "compile", Command: "echo stage-one"},
		{Name: "test", Command: "echo stage-two"},
		{Name: "package", Command: "echo stage-three"},
	})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, s, build.ID, StatusSucceeded)
	if len(done.Stages) != 3 {
		t.Fatalf("stage count = %d", len(done.Stages))
	}
	for index, stage := range done.Stages {
		if stage.Position != index || stage.Status != StageSucceeded {
			t.Fatalf("stage %d = %+v", index, stage)
		}
		if stage.StartedAt == nil || stage.FinishedAt == nil || stage.ExitCode == nil || *stage.ExitCode != 0 {
			t.Fatalf("stage %d timing/exit = %+v", index, stage)
		}
		if *stage.FinishedAt < *stage.StartedAt {
			t.Fatalf("stage %d finished before it started: %+v", index, stage)
		}
	}
	text := waitForLog(t, s, build.ID, "build succeeded")
	for _, want := range []string{
		`stage 1/3 "compile" started`,
		`stage 2/3 "test" started`,
		`stage 3/3 "package" started`,
		`stage 1/3 "compile" succeeded`,
		`stage 3/3 "package" succeeded`,
		"stage-one",
		"stage-two",
		"stage-three",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("logs missing %q: %s", want, text)
		}
	}
	// The first stage's output is flushed before the second stage starts; a
	// worker that ran the commands concurrently could reorder them.
	outputIndex := strings.Index(text, "stage-one")
	secondStart := strings.Index(text, `stage 2/3 "test" started`)
	if outputIndex < 0 || secondStart < 0 || outputIndex > secondStart {
		t.Fatalf("stage output/order mismatch: %s", text)
	}
}

// TestWorkerStopsAfterFailingStage proves the first failure ends the build: the
// failing stage records its exit code, the remaining stages are skipped and the
// later commands never run (no marker output, no stage log line).
func TestWorkerStopsAfterFailingStage(t *testing.T) {
	s, registry := testService(t)
	startWorker(t, s)
	project := createStagedProject(t, registry, "staged-fail", "", []projects.ProjectStage{
		{Name: "one", Command: "echo stage-one"},
		{Name: "two", Command: "exit 3"},
		{Name: "three", Command: "echo stage-three-marker"},
	})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, s, build.ID, StatusFailed)
	if len(done.Stages) != 3 {
		t.Fatalf("stage count = %d", len(done.Stages))
	}
	first, second, third := done.Stages[0], done.Stages[1], done.Stages[2]
	if first.Status != StageSucceeded || first.ExitCode == nil || *first.ExitCode != 0 {
		t.Fatalf("first stage = %+v", first)
	}
	if second.Status != StageFailed || second.ExitCode == nil || *second.ExitCode != 3 {
		t.Fatalf("second stage = %+v", second)
	}
	if third.Status != StageSkipped || third.StartedAt != nil || third.FinishedAt != nil || third.ExitCode != nil {
		t.Fatalf("third stage = %+v", third)
	}
	text := waitForLog(t, s, build.ID, "build failed: exit status 3")
	if !strings.Contains(text, `stage 2/3 "two" failed: exit status 3`) {
		t.Fatalf("logs missing the failing stage line: %s", text)
	}
	for _, unwanted := range []string{"stage-three-marker", `stage 3/3 "three" started`} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("skipped stage executed but logs contain %q: %s", unwanted, text)
		}
	}
}

// TestWorkerImplicitStagePreservesLegacyPipeline pins the upgrade path: a
// project with no stages (every pre-v22 project) executes one implicit stage,
// records it as succeeded with exit code 0, and still emits the legacy terminal
// system line.
func TestWorkerImplicitStagePreservesLegacyPipeline(t *testing.T) {
	s, registry := testService(t)
	startWorker(t, s)
	project := createProject(t, registry, "implicit-stage", "echo implicit-ok")
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, s, build.ID, StatusSucceeded)
	if len(done.Stages) != 1 || done.Stages[0].Name != "build" || done.Stages[0].Status != StageSucceeded {
		t.Fatalf("implicit stage = %+v", done.Stages)
	}
	text := waitForLog(t, s, build.ID, "build succeeded")
	for _, want := range []string{`stage 1/1 "build" started`, "implicit-ok"} {
		if !strings.Contains(text, want) {
			t.Fatalf("logs missing %q: %s", want, text)
		}
	}
}

// TestWorkerRunsLegacyBuildWithoutStageRows is the rolling-upgrade regression: a
// build enqueued by a pre-v22 binary has no build_stages rows at all, so the
// worker must synthesize the implicit stage from the legacy command snapshot,
// run it, and finalize the build with the old log/terminal semantics.
func TestWorkerRunsLegacyBuildWithoutStageRows(t *testing.T) {
	s, registry := testService(t)
	ctx := context.Background()
	project := createProject(t, registry, "legacy-no-stage-rows", "echo legacy-no-rows")
	build, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a queued row created before schema v22: the trigger path of the
	// current code always writes stage rows, so remove them explicitly.
	if _, err = s.db.ExecContext(ctx, `DELETE FROM build_stages WHERE build_id=$1`, build.ID); err != nil {
		t.Fatal(err)
	}
	startWorker(t, s)
	done := waitForStatus(t, s, build.ID, StatusSucceeded)
	if len(done.Stages) != 0 {
		t.Fatalf("legacy build gained stage rows: %+v", done.Stages)
	}
	text := waitForLog(t, s, build.ID, "build succeeded")
	for _, want := range []string{`stage 1/1 "build" started`, "legacy-no-rows"} {
		if !strings.Contains(text, want) {
			t.Fatalf("legacy fallback logs missing %q: %s", want, text)
		}
	}
}

// TestRetryResnapshotsStages proves a retry uses the project's current stage
// list (the same rule as the legacy command) instead of copying the original
// build's snapshot.
func TestRetryResnapshotsStages(t *testing.T) {
	s, registry := testService(t)
	startWorker(t, s)
	ctx := context.Background()
	project := createStagedProject(t, registry, "staged-retry", "", []projects.ProjectStage{
		{Name: "build", Command: "echo retry-old"},
	})
	build, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	changed := []projects.ProjectStage{{Name: "new", Command: "echo retry-new"}}
	if _, err = registry.Update(ctx, testActor, project.ID, projects.Patch{Stages: &changed}); err != nil {
		t.Fatal(err)
	}
	retried, err := s.Retry(ctx, testActor, build.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(retried.Stages) != 1 || retried.Stages[0].Name != "new" || retried.Stages[0].Command != "echo retry-new" || retried.Command != "echo retry-new" {
		t.Fatalf("retry snapshot = %+v (command %q)", retried.Stages, retried.Command)
	}
	waitForStatus(t, s, retried.ID, StatusSucceeded)
}

// TestCancelStopsRemainingStages covers an operator cancellation mid-stage: the
// running stage is cancelled, the remaining stages are skipped without running,
// and the parent build keeps the existing cancelled terminal state.
func TestCancelStopsRemainingStages(t *testing.T) {
	s, registry := testService(t)
	startWorker(t, s)
	project := createStagedProject(t, registry, "staged-cancel", "", []projects.ProjectStage{
		{Name: "long", Command: sleepCommand(30)},
		{Name: "after", Command: "echo stage-after-marker"},
	})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusRunning)
	if _, err = s.Cancel(context.Background(), testActor, build.ID); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusCancelled)
	// The API commits the parent cancelled state; the worker propagates the
	// stop to the stage rows asynchronously, so poll for the final stage state.
	deadline := time.Now().Add(20 * time.Second)
	var done *Build
	for {
		done, err = s.Get(context.Background(), testActor, build.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(done.Stages) == 2 && done.Stages[0].Status == StageCancelled && done.Stages[1].Status == StageSkipped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled build stages = %+v", done.Stages)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if done.Stages[1].StartedAt != nil {
		t.Fatalf("skipped stage has a start time: %+v", done.Stages[1])
	}
	text := waitForLog(t, s, build.ID, "build cancelled")
	if strings.Contains(text, "stage-after-marker") {
		t.Fatalf("skipped stage command ran: %s", text)
	}
}

// TestStageTimeoutStopsRemainingStages pins the overall-build timeout: the
// timeout budget covers all stages, the in-flight stage is recorded cancelled,
// the remaining stages are skipped and the build fails with the legacy timeout
// system line.
func TestStageTimeoutStopsRemainingStages(t *testing.T) {
	db, registry := testService(t)
	s := newWithLimits(db.db, registry, time.Second, maxLogEvents)
	startWorker(t, s)
	project := createStagedProject(t, registry, "staged-timeout", "", []projects.ProjectStage{
		{Name: "long", Command: sleepCommand(10)},
		{Name: "after", Command: "echo stage-after-marker"},
	})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, s, build.ID, StatusFailed)
	if len(done.Stages) != 2 || done.Stages[0].Status != StageCancelled || done.Stages[1].Status != StageSkipped {
		t.Fatalf("timed-out build stages = %+v", done.Stages)
	}
	text := waitForLog(t, s, build.ID, "timed out")
	if strings.Contains(text, "stage-after-marker") {
		t.Fatalf("skipped stage command ran after the timeout: %s", text)
	}
}

// TestRecoverInterruptedFinalizesStageStates covers a crash mid-stage: startup
// recovery marks the parent interrupted, the in-flight stage cancelled and the
// stages that never started skipped, so no stage stays "running" forever.
func TestRecoverInterruptedFinalizesStageStates(t *testing.T) {
	s, registry := testService(t)
	ctx := context.Background()
	project := createStagedProject(t, registry, "staged-recover", "", []projects.ProjectStage{
		{Name: "one", Command: "echo one"},
		{Name: "two", Command: "echo two"},
	})
	build, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE builds SET status=$1 WHERE id=$2`, StatusRunning, build.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE build_stages SET status=$1, started_at=$2 WHERE build_id=$3 AND position=0`, StageRunning, time.Now().Unix(), build.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.RecoverInterrupted(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("recovered=%d err=%v", recovered, err)
	}
	got, err := s.Get(ctx, testActor, build.ID)
	if err != nil || got.Status != StatusInterrupted {
		t.Fatalf("build after recovery = %+v err=%v", got, err)
	}
	if len(got.Stages) != 2 || got.Stages[0].Status != StageCancelled || got.Stages[1].Status != StageSkipped {
		t.Fatalf("stage states after recovery = %+v", got.Stages)
	}
	if got.Stages[0].FinishedAt == nil {
		t.Fatalf("recovered running stage has no finishedAt: %+v", got.Stages[0])
	}
}
