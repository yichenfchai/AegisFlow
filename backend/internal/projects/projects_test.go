package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
	"github.com/yichenfchai/AegisFlow/backend/internal/dbmigrate"
	"github.com/yichenfchai/AegisFlow/backend/internal/tenants"
	"github.com/yichenfchai/AegisFlow/backend/internal/testutil"
	"strings"
	"testing"
	"time"
)

var testActor = auth.Actor{TenantID: tenants.DefaultID, ID: "actor-000000000000001", Username: "tester", Role: "member", RequestID: "req-projects"}

func testService(t *testing.T) (*Service, *sql.DB) {
	t.Helper()
	db := testutil.OpenPostgres(t)
	if err := dbmigrate.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return New(db), db
}

func str(value string) *string { return &value }
func boolPtr(value bool) *bool { return &value }

func TestCreateValidationAndUniqueness(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	for _, input := range []Input{
		{Name: "ab"}, {Name: " leading-space"}, {Name: "trailing "}, {Name: ".hidden"}, {Name: "-dash"},
		{Name: "has/slash"}, {Name: "has:colon"}, {Name: strings.Repeat("n", 65)},
		{Name: "valid-name", RepoURL: "ftp://example.com/repo.git"},
		{Name: "valid-name", RepoURL: "relative/path"},
		{Name: "valid-name", RepoURL: "https://example.com/has space.git"},
		// http(s) URLs must not embed credentials: the API echoes repoUrl and the
		// build snapshots it, so private repositories use the credential store.
		{Name: "valid-name", RepoURL: "https://user:pass@example.com/repo.git"},
		{Name: "valid-name", RepoURL: "https://user@example.com/repo.git"},
		{Name: "valid-name", RepoURL: "http://user:pass@127.0.0.1:8080/repo.git"},
		// ssh:// URLs may carry a login name but never a password (the deploy key
		// is the SSH secret), and the URL must have a host.
		{Name: "valid-name", RepoURL: "ssh://git:secret@git.example.com/team/app.git"},
		{Name: "valid-name", RepoURL: "ssh://git@/team/app.git"},
		{Name: "valid-name", RepoURL: "ssh://"},
		// Commands reject control characters (tab is legitimate whitespace; a
		// NUL or ESC would corrupt the log row or exec).
		{Name: "valid-name", BuildCommand: "echo\x00bad"},
		{Name: "valid-name", BuildCommand: "echo\x1bbad"},
		{Name: "valid-name", DefaultBranch: "-main"},
		{Name: "valid-name", DefaultBranch: "feature..break"},
		{Name: "valid-name", DefaultBranch: "feature//dup"},
		{Name: "valid-name", DefaultBranch: "refs/heads/x.lock"},
		{Name: "valid-name", Description: strings.Repeat("d", 513)},
	} {
		if _, err := s.Create(ctx, testActor, input); !errors.Is(err, ErrValidation) {
			t.Fatalf("Create(%q, %q, %q) error = %v", input.Name, input.RepoURL, input.DefaultBranch, err)
		}
	}
	for _, input := range []Input{
		{Name: "alpha", RepoURL: "https://github.com/example/alpha.git", DefaultBranch: "main"},
		{Name: "贝塔项目", RepoURL: "git@github.com:example/beta.git"},
		{Name: "gamma-local", RepoURL: `D:\repos\gamma`},
		{Name: "delta-local", RepoURL: "/srv/repos/delta"},
		{Name: "epsilon-file", RepoURL: "file:///srv/repos/epsilon", DefaultBranch: "release/1.0.x"},
		// Plain http is accepted for a trusted internal git server (and for the
		// local smart-HTTP clone test); https stays the recommended form.
		{Name: "zeta-http", RepoURL: "http://git.internal.example/team/zeta.git"},
		// Tab is the one control character a single-line command may contain.
		{Name: "tab-command", BuildCommand: "echo\tok"},
		// SSH repositories: both the ssh:// form (with an optional port) and the
		// scp-like git@host:path form are accepted; the login name is transport
		// syntax, not an inline credential. These can carry a deploy-key
		// credential.
		{Name: "eta-ssh", RepoURL: "ssh://git@github.com/example/eta.git"},
		{Name: "theta-ssh-port", RepoURL: "ssh://git@git.example.com:2222/team/theta.git"},
	} {
		if _, err := s.Create(ctx, testActor, input); err != nil {
			t.Fatalf("Create(%q) error = %v", input.Name, err)
		}
	}
	if _, err := s.Create(ctx, testActor, Input{Name: "ALPHA"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("case-insensitive duplicate error = %v", err)
	}
}

func TestListPaginationAndStatusFilter(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	for _, name := range []string{"curie", "ada", "grace"} {
		if _, err := s.Create(ctx, testActor, Input{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Update(ctx, testActor, mustID(t, s, "grace"), Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	projects, total, err := s.List(ctx, testActor, "", 20, 0)
	if err != nil || total != 3 || len(projects) != 3 || projects[0].Name != "ada" || projects[2].Name != "grace" {
		t.Fatalf("list=%+v total=%d err=%v", projects, total, err)
	}
	if projects, total, err = s.List(ctx, testActor, StatusActive, 20, 0); err != nil || total != 2 || len(projects) != 2 {
		t.Fatalf("active filter: %d %d %v", len(projects), total, err)
	}
	if _, total, err = s.List(ctx, testActor, StatusArchived, 20, 0); err != nil || total != 1 {
		t.Fatalf("archived filter: %d %v", total, err)
	}
	if _, _, err = s.List(ctx, testActor, "deleted", 20, 0); !errors.Is(err, ErrValidation) {
		t.Fatalf("bad status error = %v", err)
	}
	if _, _, err = s.List(ctx, testActor, "", 0, 0); !errors.Is(err, ErrValidation) {
		t.Fatalf("bad bounds error = %v", err)
	}
}

func mustID(t *testing.T, s *Service, name string) string {
	t.Helper()
	projects, _, err := s.List(context.Background(), testActor, "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range projects {
		if project.Name == name {
			return project.ID
		}
	}
	t.Fatalf("project %s not found", name)
	return ""
}

func TestUpdateRenameAndArchiveRules(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	alpha, err := s.Create(ctx, testActor, Input{Name: "alpha", RepoURL: "https://example.com/a.git"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(ctx, testActor, Input{Name: "beta"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, testActor, alpha.ID, Patch{}); !errors.Is(err, ErrValidation) {
		t.Fatalf("empty patch error = %v", err)
	}
	if _, err = s.Update(ctx, testActor, "missing-0000000000000001", Patch{Name: str("x")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project error = %v", err)
	}
	if _, err = s.Update(ctx, testActor, alpha.ID, Patch{Name: str("BETA")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename conflict error = %v", err)
	}
	updated, err := s.Update(ctx, testActor, alpha.ID, Patch{Name: str("alpha-two"), Description: str("renamed")})
	if err != nil || updated.Name != "alpha-two" || updated.Description != "renamed" || updated.UpdatedAt < updated.CreatedAt {
		t.Fatalf("update = %+v err=%v", updated, err)
	}
	archived, err := s.Update(ctx, testActor, alpha.ID, Patch{Archived: boolPtr(true)})
	if err != nil || archived.Status != StatusArchived {
		t.Fatalf("archive = %+v err=%v", archived, err)
	}
	// Repeating the archive is an idempotent no-op.
	if _, err = s.Update(ctx, testActor, alpha.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatalf("idempotent archive error = %v", err)
	}
	if _, err = s.Update(ctx, testActor, alpha.ID, Patch{Description: str("nope")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived field edit error = %v", err)
	}
	restored, err := s.Update(ctx, testActor, alpha.ID, Patch{Archived: boolPtr(false)})
	if err != nil || restored.Status != StatusActive {
		t.Fatalf("unarchive = %+v err=%v", restored, err)
	}
}

func TestAuditTrail(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	project, err := s.Create(ctx, testActor, Input{Name: "audited"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	// No-op update writes no audit row.
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT action, object_type, result, actor_username FROM auth_audit ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var action, objectType, result, actor string
		if err = rows.Scan(&action, &objectType, &result, &actor); err != nil {
			t.Fatal(err)
		}
		if objectType != "project" || result != "success" || actor != "tester" {
			t.Fatalf("bad audit row: %s %s %s %s", action, objectType, result, actor)
		}
		seen[action]++
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen[ActionCreate] != 1 || seen[ActionArchive] != 1 || len(seen) != 2 {
		t.Fatalf("audit actions = %v", seen)
	}
}

// Actors covering the global roles plus one project outsider. IDs must satisfy
// auth.ValidID so the registry treats them like real accounts.
var (
	adminActor    = auth.Actor{TenantID: tenants.DefaultID, ID: "admin-0000000000000001", Username: "root", Role: "admin", RequestID: "req-admin"}
	memberActor   = auth.Actor{TenantID: tenants.DefaultID, ID: "member-000000000000001", Username: "mia", Role: "member", RequestID: "req-member"}
	viewerActor   = auth.Actor{TenantID: tenants.DefaultID, ID: "viewer-000000000000001", Username: "vic", Role: "viewer", RequestID: "req-viewer"}
	outsiderActor = auth.Actor{TenantID: tenants.DefaultID, ID: "outsider-0000000000001", Username: "otto", Role: "member", RequestID: "req-outsider"}
)

// seedUser inserts an auth account so membership can reference a real user.
func seedUser(t *testing.T, db *sql.DB, id, username string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO auth_users(id,username,password_hash,display_name,role,tenant_id)
	 VALUES($1,$2,'unused',$2,'member',$3)`, id, username, tenants.DefaultID); err != nil {
		t.Fatal(err)
	}
}

func TestVisibilityFiltersProjectReads(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	seedUser(t, db, memberActor.ID, memberActor.Username)
	seedUser(t, db, viewerActor.ID, viewerActor.Username)
	public, err := s.Create(ctx, adminActor, Input{Name: "public-one"})
	if err != nil {
		t.Fatal(err)
	}
	if public.Visibility != VisibilityPublic {
		t.Fatalf("default visibility = %q", public.Visibility)
	}
	private, err := s.Create(ctx, adminActor, Input{Name: "private-one", Visibility: VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Create(ctx, adminActor, Input{Name: "bogus", Visibility: "secret"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid visibility error = %v", err)
	}
	// Global admin sees every project regardless of visibility.
	if _, total, err := s.List(ctx, adminActor, "", 20, 0); err != nil || total != 2 {
		t.Fatalf("admin list total=%d err=%v", total, err)
	}
	// A non-member reads the public project only, and the private one is not found.
	list, total, err := s.List(ctx, memberActor, "", 20, 0)
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != public.ID {
		t.Fatalf("member list = %+v total=%d err=%v", list, total, err)
	}
	if _, err = s.Get(ctx, memberActor, private.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invisible private project error = %v", err)
	}
	if _, err = s.Update(ctx, outsiderActor, private.ID, Patch{Description: str("hijack")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invisible update error = %v", err)
	}
	// Viewer membership grants read access without any global write role.
	if _, err = s.AddMember(ctx, adminActor, private.ID, memberActor.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, memberActor, private.ID); err != nil || got.ID != private.ID {
		t.Fatalf("member read after add = %+v err=%v", got, err)
	}
	if _, total, err = s.List(ctx, memberActor, "", 20, 0); err != nil || total != 2 {
		t.Fatalf("member list after add total=%d err=%v", total, err)
	}
	// Switching a project back to public restores the old behaviour.
	if _, err = s.Update(ctx, adminActor, private.ID, Patch{Visibility: str(VisibilityPublic)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(ctx, outsiderActor, private.ID); err != nil {
		t.Fatalf("public read after flip err=%v", err)
	}
}

func TestMemberLifecycle(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	seedUser(t, db, memberActor.ID, memberActor.Username)
	seedUser(t, db, viewerActor.ID, viewerActor.Username)
	project, err := s.Create(ctx, adminActor, Input{Name: "team", Visibility: VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	// The creator is the first maintainer.
	members, err := s.ListMembers(ctx, adminActor, project.ID)
	if err != nil || len(members) != 1 || members[0].UserID != adminActor.ID || members[0].Role != RoleMaintainer {
		t.Fatalf("initial members = %+v err=%v", members, err)
	}
	member, err := s.AddMember(ctx, adminActor, project.ID, memberActor.ID, RoleViewer)
	if err != nil || member.Username != memberActor.Username || member.Role != RoleViewer {
		t.Fatalf("add member = %+v err=%v", member, err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, memberActor.ID, RoleViewer); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate member error = %v", err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, "absent-00000000000001", RoleViewer); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user error = %v", err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, viewerActor.ID, "owner"); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid role error = %v", err)
	}
	promoted, err := s.UpdateMemberRole(ctx, adminActor, project.ID, memberActor.ID, RoleMaintainer)
	if err != nil || promoted.Role != RoleMaintainer {
		t.Fatalf("promote = %+v err=%v", promoted, err)
	}
	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, viewerActor.ID, RoleViewer); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown membership error = %v", err)
	}
	// The creator keeps owner access and cannot be removed.
	if err = s.RemoveMember(ctx, adminActor, project.ID, adminActor.ID); !errors.Is(err, ErrValidation) {
		t.Fatalf("creator removal error = %v", err)
	}
	if err = s.RemoveMember(ctx, adminActor, project.ID, memberActor.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RemoveMember(ctx, adminActor, project.ID, memberActor.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat removal error = %v", err)
	}
	// Removal also removes visibility.
	if _, err = s.Get(ctx, memberActor, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("visibility after removal error = %v", err)
	}
	// A non-member cannot probe a private project's member list.
	if _, err = s.ListMembers(ctx, outsiderActor, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("member list enumeration error = %v", err)
	}
}

func TestPrivateProjectWritesNeedMaintainer(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	seedUser(t, db, memberActor.ID, memberActor.Username)
	seedUser(t, db, viewerActor.ID, viewerActor.Username)
	private, err := s.Create(ctx, adminActor, Input{Name: "private-writes", Visibility: VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	public, err := s.Create(ctx, adminActor, Input{Name: "public-writes"})
	if err != nil {
		t.Fatal(err)
	}

	// A member who is not on the project cannot even see it.
	if _, err = s.Update(ctx, outsiderActor, private.ID, Patch{Description: str("nope")}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invisible update error = %v", err)
	}
	// Viewer membership grants reads but not writes, including membership edits.
	if _, err = s.AddMember(ctx, adminActor, private.ID, memberActor.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, memberActor, private.ID, Patch{Description: str("viewer-write")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer update error = %v", err)
	}
	if _, err = s.AddMember(ctx, memberActor, private.ID, viewerActor.ID, RoleViewer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer add member error = %v", err)
	}
	// A global viewer can never write, even when added as a maintainer.
	if _, err = s.AddMember(ctx, adminActor, private.ID, viewerActor.ID, RoleMaintainer); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, viewerActor, private.ID, Patch{Description: str("viewer-role")}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("global viewer update error = %v", err)
	}
	// Promotion to maintainer allows the write.
	if _, err = s.UpdateMemberRole(ctx, adminActor, private.ID, memberActor.ID, RoleMaintainer); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, memberActor, private.ID, Patch{Description: str("maintainer-write")}); err != nil {
		t.Fatalf("maintainer update error = %v", err)
	}
	// Public projects keep the pre-membership rule: any member may write.
	if _, err = s.Update(ctx, outsiderActor, public.ID, Patch{Description: str("public-write")}); err != nil {
		t.Fatalf("public update error = %v", err)
	}
	// Removal is audited and still protected for the creator.
	if err = s.RemoveMember(ctx, adminActor, private.ID, viewerActor.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RemoveMember(ctx, adminActor, private.ID, adminActor.ID); !errors.Is(err, ErrValidation) {
		t.Fatalf("creator removal error = %v", err)
	}

	seen := map[string]bool{}
	rows, err := db.QueryContext(ctx, `SELECT action FROM auth_audit WHERE action LIKE 'project.member_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		if err = rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		seen[action] = true
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{ActionMemberAdd, ActionMemberUpdate, ActionMemberRemove} {
		if !seen[want] {
			t.Fatalf("missing audit action %s in %v", want, seen)
		}
	}
}

// Archived projects are read-only for membership writes as well: adding,
// changing and removing a member are conflicts, and restoring the project
// re-opens exactly the same operations (decisions-2026-11-23 §3).
func TestArchivedProjectRejectsMemberWrites(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	seedUser(t, db, memberActor.ID, memberActor.Username)
	seedUser(t, db, viewerActor.ID, viewerActor.Username)
	project, err := s.Create(ctx, adminActor, Input{Name: "archive-member-writes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, memberActor.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, adminActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}

	if _, err = s.AddMember(ctx, adminActor, project.ID, viewerActor.ID, RoleViewer); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived add member error = %v, want ErrConflict", err)
	} else if !strings.Contains(err.Error(), "archived project is read-only until restored") {
		t.Fatalf("archived add member message = %q", err)
	}
	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, memberActor.ID, RoleMaintainer); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived update member role error = %v, want ErrConflict", err)
	}
	if err = s.RemoveMember(ctx, adminActor, project.ID, memberActor.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("archived remove member error = %v, want ErrConflict", err)
	}

	// Unarchive is the one accepted write; afterwards the member writes work.
	if _, err = s.Update(ctx, adminActor, project.ID, Patch{Archived: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, viewerActor.ID, RoleViewer); err != nil {
		t.Fatalf("add member after restore = %v", err)
	}
	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, memberActor.ID, RoleMaintainer); err != nil {
		t.Fatalf("update member role after restore = %v", err)
	}
	if err = s.RemoveMember(ctx, adminActor, project.ID, memberActor.ID); err != nil {
		t.Fatalf("remove member after restore = %v", err)
	}
}

// The creator keeps owner access for the lifetime of the project: a role
// downgrade is a validation error and leaves the stored role untouched, while
// other members keep changing roles normally (decisions-2026-11-23 §4).
func TestProjectCreatorCannotBeDemoted(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	seedUser(t, db, memberActor.ID, memberActor.Username)
	project, err := s.Create(ctx, adminActor, Input{Name: "creator-protection", Visibility: VisibilityPrivate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddMember(ctx, adminActor, project.ID, memberActor.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}

	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, adminActor.ID, RoleViewer); !errors.Is(err, ErrValidation) {
		t.Fatalf("creator demotion error = %v, want ErrValidation", err)
	} else if !strings.Contains(err.Error(), "creator cannot be demoted") {
		t.Fatalf("creator demotion message = %q", err)
	}
	members, err := s.ListMembers(ctx, adminActor, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	creatorRole := ""
	for _, member := range members {
		if member.UserID == adminActor.ID {
			creatorRole = member.Role
		}
	}
	if creatorRole != RoleMaintainer {
		t.Fatalf("creator role after rejected demotion = %q, want %q", creatorRole, RoleMaintainer)
	}
	// Membership changes for everyone else still work.
	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, memberActor.ID, RoleMaintainer); err != nil {
		t.Fatalf("promote other member = %v", err)
	}
	if _, err = s.UpdateMemberRole(ctx, adminActor, project.ID, memberActor.ID, RoleViewer); err != nil {
		t.Fatalf("demote other member = %v", err)
	}
	// Removing the creator stays a validation error.
	if err = s.RemoveMember(ctx, adminActor, project.ID, adminActor.ID); !errors.Is(err, ErrValidation) {
		t.Fatalf("creator removal error = %v, want ErrValidation", err)
	}
}

// A rename that passes the pre-check but collides with a concurrent insert must
// surface as ErrConflict: the unique index is the authority, and its 23505 must
// not leak to the HTTP layer as a 500. A second connection holds an uncommitted
// row with the target name, so the pre-check cannot see it and the UPDATE waits
// on the index entry; committing that row then makes PostgreSQL raise 23505
// deterministically (no timing loop needed).
func TestConcurrentRenameMapsUniqueViolationToConflict(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()
	alpha, err := s.Create(ctx, testActor, Input{Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}

	pending, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Rollback()
	now := time.Now().Unix()
	if _, err = pending.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name,status,created_by,created_at,updated_at)
	 VALUES($1,$2,'gamma-race','active',$3,$4,$4)`, "pending-00000000000001", testActor.TenantID, testActor.ID, now); err != nil {
		t.Fatal(err)
	}
	// Remember the backend that holds the uncommitted row, so the wait below is
	// matched against exactly this transaction instead of any unrelated session.
	var pendingPID int
	if err = pending.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pendingPID); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, renameErr := s.Update(ctx, testActor, alpha.ID, Patch{Name: str("gamma-race")})
		errCh <- renameErr
	}()

	// Wait until the rename's UPDATE is blocked by the pending transaction's
	// unique-index entry. pg_blocking_pids pins the check to that backend, so a
	// concurrently running test cannot be mistaken for this update.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
		 WHERE datname=current_database() AND wait_event_type='Lock'
		   AND query LIKE 'UPDATE projects SET name=%'
		   AND $1 = ANY(pg_blocking_pids(pid))`, pendingPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("rename did not block on the pending name; the regression cannot be exercised")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = pending.Commit(); err != nil {
		t.Fatal(err)
	}
	if renameErr := <-errCh; !errors.Is(renameErr, ErrConflict) {
		t.Fatalf("concurrent rename error = %v, want ErrConflict", renameErr)
	}
	// The losing transaction rolls back, so the original name is unchanged.
	current, err := s.Get(ctx, testActor, alpha.ID)
	if err != nil || current.Name != "alpha" {
		t.Fatalf("project after lost rename = %+v err=%v", current, err)
	}
}

// TestBuildStagesValidationAndLifecycle covers the batch H2 project-side stage
// configuration: field bounds, name uniqueness (case-sensitive), the
// create/update replacement semantics, ordered reads (including list pages),
// the empty list meaning "legacy single buildCommand mode", archived-project
// read-only behavior, and that no stage command text reaches the audit detail.
func TestBuildStagesValidationAndLifecycle(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()

	invalid := [][]ProjectStage{
		{{Name: "", Command: "echo one"}},
		{{Name: "trailing ", Command: "echo one"}},
		{{Name: "line\nbreak", Command: "echo one"}},
		// Every control character is rejected in a name, not only line breaks:
		// NUL/ESC/C1 would corrupt the row, the log or the UI.
		{{Name: "nul\x00name", Command: "echo one"}},
		{{Name: "esc\x1bname", Command: "echo one"}},
		{{Name: "c1\u0085name", Command: "echo one"}},
		{{Name: strings.Repeat("n", 65), Command: "echo one"}},
		{{Name: "build", Command: ""}},
		{{Name: "build", Command: " \n\t "}},
		{{Name: "build", Command: strings.Repeat("c", 4097)}},
		{{Name: "build", Command: string([]byte{0xff, 0xfe})}},
		// Tab/newline/CR are the only control characters a command may use.
		{{Name: "build", Command: "echo\x00bad"}},
		{{Name: "build", Command: "echo\x1bbad"}},
		{{Name: "dup", Command: "echo one"}, {Name: "dup", Command: "echo two"}},
	}
	for i, stages := range invalid {
		if _, err := s.Create(ctx, testActor, Input{Name: fmt.Sprintf("invalid-stage-%d", i), Stages: stages}); !errors.Is(err, ErrValidation) {
			t.Fatalf("Create with invalid stages[%d] error = %v", i, err)
		}
	}
	tooMany := make([]ProjectStage, maxProjectStages+1)
	for i := range tooMany {
		tooMany[i] = ProjectStage{Name: fmt.Sprintf("stage-%d", i), Command: "echo x"}
	}
	if _, err := s.Create(ctx, testActor, Input{Name: "too-many-stages", Stages: tooMany}); !errors.Is(err, ErrValidation) {
		t.Fatalf("21 stages error = %v", err)
	}
	// The stage command limit is deliberately larger than the 512-byte legacy
	// buildCommand: 600 bytes is valid for a stage.
	longCommand := "echo " + strings.Repeat("a", 600)
	if _, err := s.Create(ctx, testActor, Input{Name: "long-stage-command", Stages: []ProjectStage{{Name: "build", Command: longCommand}}}); err != nil {
		t.Fatalf("600-byte stage command rejected: %v", err)
	}

	// Names are unique case-sensitively on the raw value, so "Build" and
	// "build" may coexist, and multi-line commands (with tabs) are preserved
	// verbatim: those three control characters are legitimate shell whitespace.
	project, err := s.Create(ctx, testActor, Input{Name: "staged-project", Stages: []ProjectStage{
		{Name: "Build", Command: "echo build"},
		{Name: "build", Command: "echo lower"},
		{Name: "multi-line", Command: "echo one\n\techo two\r\n"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(project.Stages) != 3 || project.Stages[0].Name != "Build" || project.Stages[1].Name != "build" || project.Stages[2].Command != "echo one\n\techo two\r\n" {
		t.Fatalf("created project stages = %+v", project.Stages)
	}

	// Reads return the stages ordered by position. A project without stages
	// serializes an empty array (never null) so clients can rely on it.
	got, err := s.Get(ctx, testActor, project.ID)
	if err != nil || len(got.Stages) != 3 || got.Stages[2].Name != "multi-line" {
		t.Fatalf("Get stages = %+v err=%v", got, err)
	}
	legacy, err := s.Create(ctx, testActor, Input{Name: "legacy-stage-project", BuildCommand: "echo legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Stages == nil || len(legacy.Stages) != 0 {
		t.Fatalf("legacy project stages = %#v, want empty non-nil", legacy.Stages)
	}
	list, total, err := s.List(ctx, testActor, "", 100, 0)
	if err != nil || total < 2 {
		t.Fatalf("list = %d/%d err=%v", len(list), total, err)
	}
	found := false
	for _, item := range list {
		if item.ID == project.ID {
			found = len(item.Stages) == 3 && item.Stages[0].Name == "Build"
		}
	}
	if !found {
		t.Fatalf("list did not return the project's ordered stages: %+v", list)
	}

	// A stage-only patch replaces the whole ordered list inside one transaction
	// and does not require touching the other project fields.
	replaced := []ProjectStage{{Name: "first", Command: "echo first"}, {Name: "second", Command: "echo second"}}
	updated, err := s.Update(ctx, testActor, project.ID, Patch{Stages: &replaced})
	if err != nil || len(updated.Stages) != 2 || updated.Stages[0].Name != "first" || updated.Stages[1].Name != "second" {
		t.Fatalf("stage replacement = %+v err=%v", updated.Stages, err)
	}
	reloaded, err := s.Get(ctx, testActor, project.ID)
	if err != nil || len(reloaded.Stages) != 2 || reloaded.Stages[1].Command != "echo second" {
		t.Fatalf("reloaded stages = %+v err=%v", reloaded.Stages, err)
	}
	// An invalid replacement is rejected before anything is written.
	duplicate := []ProjectStage{{Name: "same", Command: "echo one"}, {Name: "same", Command: "echo two"}}
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Stages: &duplicate}); !errors.Is(err, ErrValidation) {
		t.Fatalf("duplicate stage update error = %v", err)
	}
	if reloaded, err = s.Get(ctx, testActor, project.ID); err != nil || len(reloaded.Stages) != 2 || reloaded.Stages[0].Name != "first" {
		t.Fatalf("failed update changed stages: %+v err=%v", reloaded.Stages, err)
	}

	// [] clears the stage configuration and restores the legacy mode.
	empty := []ProjectStage{}
	cleared, err := s.Update(ctx, testActor, project.ID, Patch{Stages: &empty})
	if err != nil || len(cleared.Stages) != 0 || cleared.Stages == nil {
		t.Fatalf("clear stages = %+v err=%v", cleared.Stages, err)
	}

	// An archived project is read-only; stage edits are rejected like field edits.
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Stages: &replaced}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stage edit on archived project error = %v", err)
	}
	if _, err = s.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}

	// Audit detail never contains command text (stage names/commands are not
	// secrets, but the established project audit style records only that fields
	// changed).
	var details []string
	rows, err := db.QueryContext(ctx, `SELECT detail FROM auth_audit WHERE action='project.update'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err = rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(details) == 0 {
		t.Fatal("no project.update audit rows")
	}
	for _, detail := range details {
		for _, command := range []string{"echo", "one", "two", "first", "second"} {
			if strings.Contains(detail, command) {
				t.Fatalf("project audit detail leaked stage command text: %q", detail)
			}
		}
	}
}

// TestProjectArtifactPaths covers the batch H3 project-side artifact
// configuration: the storage-disabled rejection, relative-glob field bounds,
// create/update replacement semantics, ordered reads (including list pages),
// the empty list meaning "collect nothing", archived read-only behavior and that
// the rendered globs never reach the audit detail.
func TestProjectArtifactPaths(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()

	// Without configured artifact storage the feature stays closed: a non-empty
	// list is rejected with the dedicated error, an empty list is accepted (a
	// project can exist before the operator enables storage).
	if _, err := s.Create(ctx, testActor, Input{Name: "disabled-artifacts", ArtifactPaths: []string{"out/**"}}); !errors.Is(err, ErrArtifactPathsDisabled) {
		t.Fatalf("artifact paths without storage error = %v", err)
	}
	plain, err := s.Create(ctx, testActor, Input{Name: "plain-artifacts"})
	if err != nil || plain.ArtifactPaths == nil || len(plain.ArtifactPaths) != 0 {
		t.Fatalf("project without artifact paths = %+v err=%v", plain.ArtifactPaths, err)
	}

	// From here on storage is enabled for the service.
	enabled := New(db).WithArtifactPathsEnabled(true)
	invalid := [][]string{
		{""},
		{"   "},
		{strings.Repeat("x", maxArtifactPathBytes+1)},
		{"/abs/path/**"},
		{"C:/build/**"},
		{"../outside/**"},
		{"out/../../outside/**"},
		{"./out/**"},
		{"out//report.txt"},
		{"out/"},
		{"out\\report.txt"},
		{"out/\x01bad/**"},
		{"out/[unclosed"},
	}
	for i, paths := range invalid {
		if _, err := enabled.Create(ctx, testActor, Input{Name: fmt.Sprintf("invalid-artifact-%d", i), ArtifactPaths: paths}); !errors.Is(err, ErrValidation) {
			t.Fatalf("Create with invalid artifactPaths[%d] error = %v", i, err)
		}
	}
	tooMany := make([]string, maxProjectArtifactPaths+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("dist/%d/**", i)
	}
	if _, err := enabled.Create(ctx, testActor, Input{Name: "too-many-artifacts", ArtifactPaths: tooMany}); !errors.Is(err, ErrValidation) {
		t.Fatalf("11 artifact paths error = %v", err)
	}

	// Valid globs are trimmed and stored in position order; the response always
	// carries an array.
	project, err := enabled.Create(ctx, testActor, Input{Name: "artifact-project", ArtifactPaths: []string{" out/** ", "dist/*.zip", "**/*.log"}})
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{"out/**", "dist/*.zip", "**/*.log"}
	if len(project.ArtifactPaths) != len(wantPaths) {
		t.Fatalf("created artifactPaths = %+v", project.ArtifactPaths)
	}
	for i, want := range wantPaths {
		if project.ArtifactPaths[i] != want {
			t.Fatalf("created artifactPaths[%d] = %q, want %q", i, project.ArtifactPaths[i], want)
		}
	}
	got, err := enabled.Get(ctx, testActor, project.ID)
	if err != nil || len(got.ArtifactPaths) != 3 || got.ArtifactPaths[2] != "**/*.log" {
		t.Fatalf("Get artifactPaths = %+v err=%v", got.ArtifactPaths, err)
	}
	workerPaths, err := enabled.ArtifactPaths(ctx, project.ID)
	if err != nil || len(workerPaths) != 3 || workerPaths[0] != "out/**" || workerPaths[2] != "**/*.log" {
		t.Fatalf("worker artifactPaths = %+v err=%v", workerPaths, err)
	}
	list, _, err := enabled.List(ctx, testActor, "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range list {
		if item.ID == project.ID {
			found = len(item.ArtifactPaths) == 3 && item.ArtifactPaths[0] == "out/**"
		}
	}
	if !found {
		t.Fatalf("list did not return the project's artifact paths: %+v", list)
	}

	// A patch replaces the whole ordered list; a subsequent failed validation
	// leaves the stored list untouched.
	replaced := []string{"build/report.txt", "logs/**"}
	updated, err := enabled.Update(ctx, testActor, project.ID, Patch{ArtifactPaths: &replaced})
	if err != nil || len(updated.ArtifactPaths) != 2 || updated.ArtifactPaths[0] != "build/report.txt" {
		t.Fatalf("artifact path replacement = %+v err=%v", updated.ArtifactPaths, err)
	}
	reloaded, err := enabled.Get(ctx, testActor, project.ID)
	if err != nil || len(reloaded.ArtifactPaths) != 2 || reloaded.ArtifactPaths[1] != "logs/**" {
		t.Fatalf("reloaded artifact paths = %+v err=%v", reloaded.ArtifactPaths, err)
	}
	bad := []string{"../escape"}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{ArtifactPaths: &bad}); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid artifact path update error = %v", err)
	}
	if reloaded, err = enabled.Get(ctx, testActor, project.ID); err != nil || len(reloaded.ArtifactPaths) != 2 {
		t.Fatalf("failed update changed artifact paths: %+v err=%v", reloaded.ArtifactPaths, err)
	}
	// A non-nil pointer to an empty list clears the configuration.
	emptyPaths := []string{}
	cleared, err := enabled.Update(ctx, testActor, project.ID, Patch{ArtifactPaths: &emptyPaths})
	if err != nil || len(cleared.ArtifactPaths) != 0 || cleared.ArtifactPaths == nil {
		t.Fatalf("clear artifact paths = %+v err=%v", cleared.ArtifactPaths, err)
	}

	// Archived projects are read-only for artifact edits too.
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{ArtifactPaths: &replaced}); !errors.Is(err, ErrConflict) {
		t.Fatalf("artifact edit on archived project error = %v", err)
	}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}

	// The established project audit style records only "fields updated": glob
	// patterns are not secret, but the concrete values never enter audit detail.
	var details []string
	rows, err := db.QueryContext(ctx, `SELECT detail FROM auth_audit WHERE action='project.update'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err = rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(details) == 0 {
		t.Fatal("no project.update audit rows")
	}
	for _, detail := range details {
		for _, artifactPath := range append(append([]string{}, wantPaths...), replaced...) {
			if strings.Contains(detail, artifactPath) {
				t.Fatalf("project audit detail leaked an artifact glob: %q", detail)
			}
		}
	}
}

// TestProjectCachePaths covers the batch-2 project-side build-cache
// configuration: the storage-disabled rejection (create and update), the shared
// relative-glob field bounds under the cache labels, create/update replacement
// semantics, ordered reads (detail, list page and the worker accessor), the
// empty list meaning "no build cache", archived read-only behavior and that the
// rendered globs never reach the audit detail.
func TestProjectCachePaths(t *testing.T) {
	s, db := testService(t)
	ctx := context.Background()

	// Without configured cache storage the feature stays closed: a non-empty
	// list is rejected with the dedicated error, an empty list is accepted (a
	// project can exist before the operator enables the cache).
	if _, err := s.Create(ctx, testActor, Input{Name: "disabled-cache", CachePaths: []string{"node_modules/**"}}); !errors.Is(err, ErrCachePathsDisabled) {
		t.Fatalf("cache paths without storage error = %v", err)
	}
	plain, err := s.Create(ctx, testActor, Input{Name: "plain-cache"})
	if err != nil || plain.CachePaths == nil || len(plain.CachePaths) != 0 {
		t.Fatalf("project without cache paths = %+v err=%v", plain.CachePaths, err)
	}
	if _, err = s.Update(ctx, testActor, plain.ID, Patch{CachePaths: &[]string{"node_modules/**"}}); !errors.Is(err, ErrCachePathsDisabled) {
		t.Fatalf("cache path update without storage error = %v", err)
	}

	// From here on cache storage is enabled for the service.
	enabled := New(db).WithCachePathsEnabled(true)
	invalid := [][]string{
		{""},
		{"   "},
		{strings.Repeat("x", maxCachePathBytes+1)},
		{"/abs/path/**"},
		{"C:/cache/**"},
		{"../outside/**"},
		{"out/../../outside/**"},
		{"./out/**"},
		{"out//report.txt"},
		{"out/"},
		{"out\\report.txt"},
		{"out/\x01bad/**"},
		{"out/[unclosed"},
	}
	for i, paths := range invalid {
		if _, err := enabled.Create(ctx, testActor, Input{Name: fmt.Sprintf("invalid-cache-%d", i), CachePaths: paths}); !errors.Is(err, ErrValidation) {
			t.Fatalf("Create with invalid cachePaths[%d] error = %v", i, err)
		}
	}
	tooMany := make([]string, maxProjectCachePaths+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cache/%d/**", i)
	}
	if _, err := enabled.Create(ctx, testActor, Input{Name: "too-many-cache", CachePaths: tooMany}); !errors.Is(err, ErrValidation) {
		t.Fatalf("11 cache paths error = %v", err)
	}
	// The shared validator names the cache field, so a client can tell which
	// list failed.
	errText := ""
	if _, err = enabled.Create(ctx, testActor, Input{Name: "cache-label", CachePaths: []string{"../escape"}}); err != nil {
		errText = err.Error()
	}
	if !strings.Contains(errText, "cache path 1") {
		t.Fatalf("cache path validation error does not name the cache list: %q", errText)
	}

	// Valid globs are trimmed and stored in position order; the response always
	// carries an array.
	project, err := enabled.Create(ctx, testActor, Input{Name: "cache-project", CachePaths: []string{" node_modules/** ", ".cache/*.bin", "dist/**"}})
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{"node_modules/**", ".cache/*.bin", "dist/**"}
	if len(project.CachePaths) != len(wantPaths) {
		t.Fatalf("created cachePaths = %+v", project.CachePaths)
	}
	for i, want := range wantPaths {
		if project.CachePaths[i] != want {
			t.Fatalf("created cachePaths[%d] = %q, want %q", i, project.CachePaths[i], want)
		}
	}
	got, err := enabled.Get(ctx, testActor, project.ID)
	if err != nil || len(got.CachePaths) != 3 || got.CachePaths[2] != "dist/**" {
		t.Fatalf("Get cachePaths = %+v err=%v", got.CachePaths, err)
	}
	workerPaths, err := enabled.CachePaths(ctx, project.ID)
	if err != nil || len(workerPaths) != 3 || workerPaths[0] != "node_modules/**" || workerPaths[2] != "dist/**" {
		t.Fatalf("worker cachePaths = %+v err=%v", workerPaths, err)
	}
	list, _, err := enabled.List(ctx, testActor, "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range list {
		if item.ID == project.ID {
			found = len(item.CachePaths) == 3 && item.CachePaths[0] == "node_modules/**"
		}
	}
	if !found {
		t.Fatalf("list did not return the project's cache paths: %+v", list)
	}

	// A patch replaces the whole ordered list; a subsequent failed validation
	// leaves the stored list untouched.
	replaced := []string{"build/cache.bin", ".cache/**"}
	updated, err := enabled.Update(ctx, testActor, project.ID, Patch{CachePaths: &replaced})
	if err != nil || len(updated.CachePaths) != 2 || updated.CachePaths[0] != "build/cache.bin" {
		t.Fatalf("cache path replacement = %+v err=%v", updated.CachePaths, err)
	}
	reloaded, err := enabled.Get(ctx, testActor, project.ID)
	if err != nil || len(reloaded.CachePaths) != 2 || reloaded.CachePaths[1] != ".cache/**" {
		t.Fatalf("reloaded cache paths = %+v err=%v", reloaded.CachePaths, err)
	}
	bad := []string{"../escape"}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{CachePaths: &bad}); !errors.Is(err, ErrValidation) {
		t.Fatalf("invalid cache path update error = %v", err)
	}
	if reloaded, err = enabled.Get(ctx, testActor, project.ID); err != nil || len(reloaded.CachePaths) != 2 {
		t.Fatalf("failed update changed cache paths: %+v err=%v", reloaded.CachePaths, err)
	}
	// A non-nil pointer to an empty list clears the configuration.
	emptyPaths := []string{}
	cleared, err := enabled.Update(ctx, testActor, project.ID, Patch{CachePaths: &emptyPaths})
	if err != nil || len(cleared.CachePaths) != 0 || cleared.CachePaths == nil {
		t.Fatalf("clear cache paths = %+v err=%v", cleared.CachePaths, err)
	}

	// Archived projects are read-only for cache edits too.
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{CachePaths: &replaced}); !errors.Is(err, ErrConflict) {
		t.Fatalf("cache edit on archived project error = %v", err)
	}
	if _, err = enabled.Update(ctx, testActor, project.ID, Patch{Archived: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}

	// Audit detail stays "fields updated": the concrete globs never enter audit.
	var details []string
	rows, err := db.QueryContext(ctx, `SELECT detail FROM auth_audit WHERE action='project.update'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err = rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(details) == 0 {
		t.Fatal("no project.update audit rows")
	}
	for _, detail := range details {
		for _, cachePath := range append(append([]string{}, wantPaths...), replaced...) {
			if strings.Contains(detail, cachePath) {
				t.Fatalf("project audit detail leaked a cache glob: %q", detail)
			}
		}
	}
}
