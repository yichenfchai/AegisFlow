package httpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
)

type projectStageJSON struct {
	Name    string `json:"name"`
	Command string `json:"command"`
}

type buildStageJSON struct {
	Position   int    `json:"position"`
	Name       string `json:"name"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	StartedAt  *int64 `json:"startedAt"`
	FinishedAt *int64 `json:"finishedAt"`
	ExitCode   *int   `json:"exitCode"`
}

// TestProjectStageRoutes covers the batch H2 project JSON contract: create with
// stages (and no buildCommand), get/list ordered stage reads, a stage-only PATCH
// replacement, validation errors from the service, strict-JSON rejection, and the
// trigger response carrying the queued stage snapshot.
func TestProjectStageRoutes(t *testing.T) {
	h, _ := testServer(t)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")

	w := request(h, "POST", "/api/v1/projects", `{"name":"http-staged","stages":[
		{"name":"build","command":"echo http-stage-one"},
		{"name":"test","command":"echo http-stage-two"}]}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create staged project: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			ID           string             `json:"id"`
			BuildCommand string             `json:"buildCommand"`
			Stages       []projectStageJSON `json:"stages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Data.ID == "" || created.Data.BuildCommand != "" || len(created.Data.Stages) != 2 {
		t.Fatalf("created project payload = %s", w.Body.String())
	}
	projectID := created.Data.ID

	// Detail and list reads both return the stages in position order.
	for _, path := range []string{"/api/v1/projects/" + projectID, "/api/v1/projects?limit=100&offset=0"} {
		w = request(h, "GET", path, "", adminToken)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"stages":[{"name":"build","command":"echo http-stage-one"},{"name":"test","command":"echo http-stage-two"}]`) {
			t.Fatalf("%s stages payload: %d %s", path, w.Code, w.Body.String())
		}
	}

	// A PATCH containing only stages replaces the whole ordered list.
	w = request(h, "PATCH", "/api/v1/projects/"+projectID, `{"stages":[{"name":"only","command":"echo only"}]}`, adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"stages":[{"name":"only","command":"echo only"}]`) {
		t.Fatalf("stage-only patch: %d %s", w.Code, w.Body.String())
	}
	// [] clears the configuration (back to the legacy single-command mode).
	w = request(h, "PATCH", "/api/v1/projects/"+projectID, `{"stages":[]}`, adminToken)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"stages":[]`) {
		t.Fatalf("clear stages: %d %s", w.Code, w.Body.String())
	}
	// Then stages can be configured again.
	if w = request(h, "PATCH", "/api/v1/projects/"+projectID, `{"stages":[{"name":"build","command":"echo http-stage-one"},{"name":"test","command":"echo http-stage-two"}]}`, adminToken); w.Code != 200 {
		t.Fatalf("restore stages: %d %s", w.Code, w.Body.String())
	}

	// Validation errors carry the shared validation_failed envelope.
	for _, body := range []string{
		`{"stages":[{"name":"dup","command":"echo one"},{"name":"dup","command":"echo two"}]}`,
		`{"stages":[{"name":"","command":"echo one"}]}`,
		`{"stages":[{"name":"build","command":"   "}]}`,
		`{"stages":[{"name":"` + strings.Repeat("n", 65) + `","command":"echo one"}]}`,
	} {
		if w = request(h, "PATCH", "/api/v1/projects/"+projectID, body, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
			t.Fatalf("invalid stages body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	// More than 20 stages is rejected by the service, not the JSON decoder.
	var tooMany []projectStageJSON
	for i := 0; i < 21; i++ {
		tooMany = append(tooMany, projectStageJSON{Name: "stage-" + string(rune('a'+i)), Command: "echo x"})
	}
	tooManyBody, err := json.Marshal(map[string]any{"stages": tooMany})
	if err != nil {
		t.Fatal(err)
	}
	if w = request(h, "PATCH", "/api/v1/projects/"+projectID, string(tooManyBody), adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
		t.Fatalf("21 stages: %d %s", w.Code, w.Body.String())
	}
	// Strict JSON: an unknown field inside a stage is rejected instead of ignored.
	if w = request(h, "PATCH", "/api/v1/projects/"+projectID, `{"stages":[{"name":"build","command":"echo one","extra":true}]}`, adminToken); w.Code != 400 {
		t.Fatalf("unknown stage field: %d %s", w.Code, w.Body.String())
	}

	// Trigger snapshots the stages; the returned build carries them as queued.
	w = request(h, "POST", "/api/v1/projects/"+projectID+"/builds", `{}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("trigger: %d %s", w.Code, w.Body.String())
	}
	var triggered struct {
		Data struct {
			ID     string           `json:"id"`
			Status string           `json:"status"`
			Stages []buildStageJSON `json:"stages"`
		} `json:"data"`
	}
	if err = json.Unmarshal(w.Body.Bytes(), &triggered); err != nil {
		t.Fatal(err)
	}
	if triggered.Data.Status != builds.StatusQueued || len(triggered.Data.Stages) != 2 {
		t.Fatalf("trigger payload = %s", w.Body.String())
	}
	for index, stage := range triggered.Data.Stages {
		if stage.Position != index || stage.Status != builds.StageQueued || stage.StartedAt != nil || stage.ExitCode != nil {
			t.Fatalf("queued stage %d = %+v", index, stage)
		}
	}
	buildID := triggered.Data.ID

	// The worker executes both stages; the detail response exposes the outcome.
	done := waitForHTTPBuild(t, h, adminToken, buildID, builds.StatusSucceeded)
	rawStages, ok := done["stages"].([]any)
	if !ok || len(rawStages) != 2 {
		t.Fatalf("detail stages = %+v", done["stages"])
	}
	for index, raw := range rawStages {
		stage, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("stage %d = %+v", index, raw)
		}
		if stage["status"] != builds.StageSucceeded || stage["exitCode"] != float64(0) {
			t.Fatalf("finished stage %d = %+v", index, stage)
		}
		if _, ok := stage["startedAt"].(float64); !ok {
			t.Fatalf("finished stage %d has no startedAt: %+v", index, stage)
		}
	}

	// Trigger response build.list pages omit stages to keep the payload small.
	w = request(h, "GET", "/api/v1/builds?projectId="+projectID+"&limit=10&offset=0", "", adminToken)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"stages"`) {
		t.Fatalf("build list leaked stages: %d %s", w.Code, w.Body.String())
	}
	// Retry re-snapshots from the project; the response also carries stages.
	w = request(h, "POST", "/api/v1/builds/"+buildID+"/retry", `{}`, adminToken)
	if w.Code != 201 || !strings.Contains(w.Body.String(), `"stages":[{"position":0,"name":"build","command":"echo http-stage-one","status":"queued"},{"position":1,"name":"test","command":"echo http-stage-two","status":"queued"}]`) {
		t.Fatalf("retry stages: %d %s", w.Code, w.Body.String())
	}
}

// TestStagedProjectWithoutBuildCommandTriggers proves the trigger validation
// relaxation: stages are enough, while a project with neither stages nor a
// buildCommand still answers 400 validation_failed.
func TestStagedProjectWithoutBuildCommandTriggers(t *testing.T) {
	h, _ := testServer(t)
	adminToken, _, _ := loginHTTP(t, h, "admin", "a-strong-password")
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	w := request(h, "POST", "/api/v1/projects", `{"name":"http-commandless","buildCommand":""}`, adminToken)
	if w.Code != 201 {
		t.Fatalf("create commandless project: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if w = request(h, "POST", "/api/v1/projects/"+created.Data.ID+"/builds", `{}`, adminToken); w.Code != 400 || errorCode(t, w) != "validation_failed" {
		t.Fatalf("commandless trigger: %d %s", w.Code, w.Body.String())
	}
	// With stages the same project triggers successfully even though
	// buildCommand stayed empty.
	if w = request(h, "PATCH", "/api/v1/projects/"+created.Data.ID, `{"stages":[{"name":"build","command":"echo staged-only"}]}`, adminToken); w.Code != 200 {
		t.Fatalf("add stages: %d %s", w.Code, w.Body.String())
	}
	if w = request(h, "POST", "/api/v1/projects/"+created.Data.ID+"/builds", `{}`, adminToken); w.Code != 201 {
		t.Fatalf("staged trigger: %d %s", w.Code, w.Body.String())
	}
}
