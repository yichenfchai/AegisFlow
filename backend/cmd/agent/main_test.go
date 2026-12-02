package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.json")
	cfg := config{ServerURL: "http://127.0.0.1:8080", HostID: "host-1", AgentToken: "secret", Name: "edge"}
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadConfig(path)
	if err != nil || loaded != cfg {
		t.Fatalf("loadConfig = %+v, %v", loaded, err)
	}
	info, _ := os.Stat(path)
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("config permissions = %v", info.Mode().Perm())
	}
	if _, err = loadConfig(filepath.Join(t.TempDir(), "missing.json")); !os.IsNotExist(err) {
		t.Fatalf("missing config = %v", err)
	}
	if err = os.WriteFile(path, []byte(`{"serverUrl":"http://127.0.0.1:8080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadConfig(path); err == nil {
		t.Fatal("incomplete config was accepted")
	}
}

func TestNewClientURLRules(t *testing.T) {
	if _, err := newClient("http://example.com", false, false); err == nil {
		t.Fatal("non-loopback http was accepted")
	}
	if _, err := newClient("http://example.com", false, true); err != nil {
		t.Fatal(err)
	}
	if _, err := newClient("http://127.0.0.1:8080", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := newClient("https://aegis.example.com", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := newClient("://bad", false, true); err == nil {
		t.Fatal("invalid URL was accepted")
	}
}

func TestPostJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"hostId":"h1"}}`))
	}))
	defer server.Close()
	var result struct {
		Data struct {
			HostID string `json:"hostId"`
		} `json:"data"`
	}
	client, _ := newClient(server.URL, false, true)
	if err := postJSON(client, server.URL+"/path", "token", map[string]string{"x": "y"}, &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.HostID != "h1" {
		t.Fatalf("decoded = %+v", result)
	}
	failure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer failure.Close()
	if err := postJSON(client, failure.URL, "", map[string]string{}, nil); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("status error = %v", err)
	}
	invalid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer invalid.Close()
	if err := postJSON(client, invalid.URL, "", map[string]string{}, &result); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
}

func TestEnrollAndHeartbeat(t *testing.T) {
	var resultBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/enroll":
			var request enrollRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.Token != "enrollment-token" || request.Name != "edge" || request.AgentVersion != version {
				http.Error(w, "unexpected enrollment", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"hostId":"host-1","agentToken":"agent-token","heartbeatIntervalSeconds":15}}`))
		case "/api/v1/agent/heartbeat":
			if r.Header.Get("Authorization") != "Bearer agent-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"commands":[{"id":"cmd-1","kind":"shell.exec","payload":{}}]}}`))
		case "/api/v1/agent/commands/cmd-1/result":
			resultBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"data":{"status":"ok"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg, err := enroll(server.URL, "enrollment-token", "edge", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostID != "host-1" || cfg.AgentToken != "agent-token" || cfg.Name != "edge" {
		t.Fatalf("enroll config = %+v", cfg)
	}
	client, _ := newClient(server.URL, false, true)
	if err = heartbeat(context.Background(), client, cfg, new(time.Duration)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resultBody), `"status":"failed"`) {
		t.Fatalf("unsupported command result = %s", resultBody)
	}
	if _, err = enroll(server.URL, "", "edge", false, true); err == nil {
		t.Fatal("empty enrollment token was accepted")
	}
}

func TestExecuteCommandRejectsInvalidPayload(t *testing.T) {
	result := executeCommand(context.Background(), hostCommand{Kind: "shell.exec", Payload: json.RawMessage(`{}`)})
	if result.Status != "failed" || result.Error == "" {
		t.Fatalf("unknown kind result = %+v", result)
	}
	result = executeCommand(context.Background(), hostCommand{Kind: "service.start", Payload: json.RawMessage(`{"name":"bad;name"}`)})
	if result.Status != "failed" {
		t.Fatalf("invalid service name result = %+v", result)
	}
	if got := trimError("  bad\nname\t", 20); got != "bad name" {
		t.Fatalf("trimError = %q", got)
	}
	if len(trimError(strings.Repeat("a", 20), 5)) != 5 {
		t.Fatal("trimError did not bound output")
	}
}

func TestCollectMetricsShape(t *testing.T) {
	metrics := collectMetrics()
	if metrics == nil {
		t.Fatal("nil metrics")
	}
	if _, ok := metrics["collectedAt"]; !ok {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestResolveConfigPath(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "agent.json")
	if got, err := resolveConfigPath(" " + explicit + " "); err != nil || got != " "+explicit+" " {
		t.Fatalf("explicit path = %q, %v", got, err)
	}
	if got, err := resolveConfigPath(""); err != nil || got == "" {
		t.Fatalf("default path = %q, %v", got, err)
	}
}

func TestExecuteListAndActionCommands(t *testing.T) {
	ctx := context.Background()
	// process.list works on every supported platform and exercises the /proc or
	// Toolhelp path.
	if result := executeCommand(ctx, hostCommand{Kind: "process.list", Payload: json.RawMessage(`{}`)}); result.Status != "succeeded" || result.Result == nil {
		t.Fatalf("process.list = %+v", result)
	}
	// These may fail because the host lacks permission or the docker CLI, but
	// they must return a structured failure instead of panicking.
	for _, command := range []hostCommand{
		{Kind: "service.list", Payload: json.RawMessage(`{}`)},
		{Kind: "container.list", Payload: json.RawMessage(`{}`)},
		{Kind: "container.logs", Payload: json.RawMessage(`{"id":"missing","tail":10}`)},
	} {
		result := executeCommand(ctx, command)
		if result.Status != "succeeded" && result.Status != "failed" {
			t.Fatalf("%s result = %+v", command.Kind, result)
		}
	}
	if _, err := serviceAction(ctx, "service.list", "nginx"); err == nil {
		t.Fatal("invalid service action was accepted")
	}
	if _, err := containerAction(ctx, "container.list", "web"); err == nil {
		t.Fatal("invalid container action was accepted")
	}
	if _, err := runDockerCLI(ctx, "ps"); err == nil {
		t.Skip("docker CLI is installed; missing-CLI path not covered")
	}
	if result := executeCommand(ctx, hostCommand{Kind: "process.kill", Payload: json.RawMessage(`{"pid":1}`)}); result.Status != "failed" {
		t.Fatalf("pid 1 kill = %+v", result)
	}
}

func TestHeartbeatExecutesSupportedCommand(t *testing.T) {
	var resultBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			_, _ = w.Write([]byte(`{"data":{"commands":[{"id":"cmd-2","kind":"process.list","payload":{}}]}}`))
		case "/api/v1/agent/commands/cmd-2/result":
			resultBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"data":{"status":"ok"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := config{ServerURL: server.URL, HostID: "host-1", AgentToken: "token"}
	client, _ := newClient(server.URL, false, true)
	if err := heartbeat(context.Background(), client, cfg, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(resultBody), `"status":"succeeded"`) {
		t.Fatalf("supported command result = %s", resultBody)
	}
}
