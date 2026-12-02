package hosts

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
)

func hostService(t *testing.T) (*Service, auth.Actor, func()) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	authService := auth.New(db, strings.Repeat("h", 32), time.Minute, time.Hour)
	ctx := context.Background()
	if err := authService.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := authService.Bootstrap(ctx, "admin", "a-strong-password"); err != nil {
		t.Fatal(err)
	}
	var actor auth.Actor
	if err := db.QueryRow(`SELECT id,tenant_id,username,role FROM auth_users WHERE username='admin'`).Scan(&actor.ID, &actor.TenantID, &actor.Username, &actor.Role); err != nil {
		t.Fatal(err)
	}
	return New(db), actor, func() { _ = db.Close() }
}

func TestHostServiceEnrollmentHeartbeatAndCommands(t *testing.T) {
	service, actor, cleanup := hostService(t)
	defer cleanup()
	ctx := context.Background()
	token, err := service.CreateEnrollmentToken(ctx, actor, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if token.ID == "" || token.Token == "" {
		t.Fatalf("token = %+v", token)
	}
	enrolled, err := service.Enroll(ctx, EnrollInput{
		Token: token.Token, Name: "edge-01", Hostname: "edge-01.local", OS: "linux", Arch: "amd64", AgentVersion: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.HostID == "" || enrolled.AgentToken == "" || enrolled.HeartbeatIntervalSeconds <= 0 {
		t.Fatalf("enrollment = %+v", enrolled)
	}
	if _, err = service.Enroll(ctx, EnrollInput{Token: token.Token, Name: "replay"}); err == nil {
		t.Fatal("enrollment token replay was accepted")
	}
	agent, err := service.AuthenticateAgent(ctx, enrolled.AgentToken)
	if err != nil || agent.HostID != enrolled.HostID || agent.TenantID != actor.TenantID {
		t.Fatalf("authenticate = %+v, %v", agent, err)
	}
	heartbeat, err := service.Heartbeat(ctx, agent, HeartbeatInput{
		AgentVersion: "test-2",
		Metrics:      json.RawMessage(`{"cpu":{"percent":10}}`),
		Inventory:    json.RawMessage(`{"processes":[{"pid":1,"name":"init"}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(heartbeat.Commands) != 0 {
		t.Fatalf("unexpected commands = %+v", heartbeat.Commands)
	}
	queued, err := service.QueueCommand(ctx, actor, enrolled.HostID, "process.list", json.RawMessage(`{}`), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	heartbeat, err = service.Heartbeat(ctx, agent, HeartbeatInput{AgentVersion: "test-3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(heartbeat.Commands) != 1 || heartbeat.Commands[0].ID != queued.ID || heartbeat.Commands[0].Status != "running" {
		t.Fatalf("delivered = %+v", heartbeat.Commands)
	}
	if err = service.CompleteCommand(ctx, agent, queued.ID, CommandResultInput{Status: "succeeded", Result: json.RawMessage(`{"processes":[]}`)}); err != nil {
		t.Fatal(err)
	}
	if err = service.CompleteCommand(ctx, agent, queued.ID, CommandResultInput{Status: "succeeded"}); err == nil {
		t.Fatal("completed command accepted a second result")
	}
	hosts, err := service.ListHosts(ctx, actor)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("list hosts = %+v, %v", hosts, err)
	}
	if !hosts[0].Online || hosts[0].AgentVersion != "test-3" {
		t.Fatalf("host = %+v", hosts[0])
	}
	host, err := service.GetHost(ctx, actor, enrolled.HostID)
	if err != nil || host.ID != enrolled.HostID {
		t.Fatalf("get host = %+v, %v", host, err)
	}
	commands, err := service.ListCommands(ctx, actor, enrolled.HostID)
	if err != nil || len(commands) != 1 || commands[0].Status != "succeeded" {
		t.Fatalf("commands = %+v, %v", commands, err)
	}
	if _, err = service.GetHost(ctx, actor, "missing"); err == nil {
		t.Fatal("missing host was found")
	}
	var auditRows int
	if err = service.db.QueryRow(`SELECT COUNT(*) FROM auth_audit WHERE tenant_id=$1 AND action IN ($2,$3,$4)`, actor.TenantID, ActionEnrollmentTokenCreate, ActionHostEnroll, ActionHostCommandComplete).Scan(&auditRows); err != nil {
		t.Fatal(err)
	}
	if auditRows < 3 {
		t.Fatalf("audit rows = %d", auditRows)
	}
}
