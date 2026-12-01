package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(Config{
		BaseURL:       server.URL + "/v1",
		APIKey:        "test-key",
		Model:         "test-model",
		Timeout:       5 * time.Second,
		MaxInputBytes: 8 << 10,
	}, nil)
}

func writeChat(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDiagnoseValidatesAnchors(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		writeChat(t, w, "```json\n{\"summary\":\"编译失败\",\"likelyCause\":\"缺少依赖\",\"confidence\":\"high\",\"suggestions\":[\"安装依赖\"],\"anchors\":[{\"seq\":7,\"reason\":\"模块解析错误\"},{\"seq\":999,\"reason\":\"不存在\"}]}\n```")
	})
	got, err := client.Diagnose(context.Background(), BuildInfo{
		Number: 3,
		Status: "failed",
		Logs:   []LogLine{{Seq: 7, Stream: "stderr", Message: "cannot find module"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "编译失败" || got.LikelyCause != "缺少依赖" || got.Confidence != "high" {
		t.Fatalf("unexpected diagnosis: %+v", got)
	}
	if len(got.Anchors) != 1 || got.Anchors[0].Seq != 7 {
		t.Fatalf("anchors = %+v, want only seq 7", got.Anchors)
	}
	if got.Model != "test-model" || got.PromptVersion != PromptVersion || got.CreatedAt == 0 {
		t.Fatalf("metadata missing: %+v", got)
	}
}

func TestDiagnoseRejectsInvalidJSON(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, "not json")
	})
	_, err := client.Diagnose(context.Background(), BuildInfo{})
	if !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("err = %v, want ErrInvalidResponse", err)
	}
}

func TestDiagnoseProviderError(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	_, err := client.Diagnose(context.Background(), BuildInfo{})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestAssess(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, `{"riskLevel":"high","reasons":["缺少扫描结论"],"missingEvidence":["扫描结果"]}`)
	})
	got, err := client.Assess(context.Background(), DeployInfo{Environment: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if got.RiskLevel != "high" || len(got.Reasons) != 1 || len(got.MissingEvidence) != 1 {
		t.Fatalf("unexpected assessment: %+v", got)
	}
}

func TestAssessRejectsUnknownRisk(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, `{"riskLevel":"critical","reasons":["x"]}`)
	})
	if _, err := client.Assess(context.Background(), DeployInfo{}); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("err = %v, want ErrInvalidResponse", err)
	}
}

func TestBoundBuildDropsOldestAndScrubs(t *testing.T) {
	build := BuildInfo{Logs: []LogLine{
		{Seq: 1, Message: "old"},
		{Seq: 2, Message: "AEGIS_JWT_SECRET=super-secret"},
		{Seq: 3, Message: "Bearer abc.def.ghi"},
	}}
	got := boundBuild(build, 8<<10)
	for _, line := range got.Logs {
		if strings.Contains(line.Message, "super-secret") || strings.Contains(line.Message, "abc.def.ghi") {
			t.Fatalf("secret survived scrub: %q", line.Message)
		}
	}

	long := BuildInfo{Logs: []LogLine{
		{Seq: 1, Message: strings.Repeat("a", 300)},
		{Seq: 2, Message: strings.Repeat("b", 300)},
		{Seq: 3, Message: strings.Repeat("c", 300)},
	}}
	truncated := boundBuild(long, 500)
	if !truncated.Truncated || len(truncated.Logs) == 0 || len(truncated.Logs) >= len(long.Logs) {
		t.Fatalf("expected truncation, got %d logs", len(truncated.Logs))
	}
	if truncated.Logs[len(truncated.Logs)-1].Seq != 3 {
		t.Fatalf("newest log line was dropped: %+v", truncated.Logs)
	}
}

func TestDisabledClient(t *testing.T) {
	if New(Config{}, nil) != nil {
		t.Fatal("empty config must yield a nil client")
	}
	var client *Client
	if _, err := client.Diagnose(context.Background(), BuildInfo{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}
