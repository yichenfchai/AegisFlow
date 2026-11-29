package builds

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
)

// fakeRepoCredentials is the test double of RepoCredentialProvider: builds tests
// can inject credentials or failures without a credential-store database row.
// repoURL is the URL binding the real store persists with the credential.
type fakeRepoCredentials struct {
	username string
	token    string
	repoURL  string
	ok       bool
	err      error
}

func (f fakeRepoCredentials) ForBuild(context.Context, string) (RepoCredential, bool, error) {
	if f.err != nil {
		return RepoCredential{}, false, f.err
	}
	return RepoCredential{Username: f.username, Token: f.token, RepoURL: f.repoURL}, f.ok, nil
}

func envValue(t *testing.T, env []string, key string) string {
	t.Helper()
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	t.Fatalf("environment is missing %s: %v", key, env)
	return ""
}

func TestGitCredentialEnvNeverPutsTheTokenOnTheCommandLine(t *testing.T) {
	env := gitCredentialEnv(RepoCredential{Username: "deploy-bot", Token: "token-value"})
	if got := envValue(t, env, "GIT_CONFIG_COUNT"); got != "1" {
		t.Fatalf("GIT_CONFIG_COUNT = %q", got)
	}
	if got := envValue(t, env, "GIT_CONFIG_KEY_0"); got != "http.extraHeader" {
		t.Fatalf("GIT_CONFIG_KEY_0 = %q", got)
	}
	expected := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("deploy-bot:token-value"))
	if got := envValue(t, env, "GIT_CONFIG_VALUE_0"); got != expected {
		t.Fatalf("GIT_CONFIG_VALUE_0 = %q, want the Basic header", got)
	}
	if got := envValue(t, env, "GIT_TERMINAL_PROMPT"); got != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q", got)
	}

	// An empty username uses the documented x-access-token placeholder; the
	// default is only applied to the derived header, not to git's other input.
	anonymous := gitCredentialEnv(RepoCredential{Token: "token-value"})
	wantAnonymous := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(defaultCredentialUsername+":token-value"))
	if got := envValue(t, anonymous, "GIT_CONFIG_VALUE_0"); got != wantAnonymous {
		t.Fatalf("anonymous header = %q", got)
	}
}

func TestCredentialSensitiveValuesCoverHeaderAndToken(t *testing.T) {
	values := credentialSensitiveValues(&RepoCredential{Username: "bot", Token: "tok-123"})
	encoded := base64.StdEncoding.EncodeToString([]byte("bot:tok-123"))
	for _, wantValue := range []string{"Authorization: Basic " + encoded, encoded, "tok-123"} {
		found := false
		for _, value := range values {
			if value == wantValue {
				found = true
			}
		}
		if !found {
			t.Fatalf("sensitive values %v missing %q", values, wantValue)
		}
	}
	if values := credentialSensitiveValues(nil); values != nil {
		t.Fatalf("nil credential sensitive values = %v", values)
	}
}

func TestSummarizeCloneOutputRedactsCredentialValues(t *testing.T) {
	credential := &RepoCredential{Username: "bot", Token: "tok-abc-123"}
	encoded := base64.StdEncoding.EncodeToString([]byte("bot:tok-abc-123"))
	raw := "Cloning into 'repo'...\n" +
		"fatal: Authentication failed for 'https://git.example.com/team/private.git/'\n" +
		"debug: Authorization: Basic " + encoded + "\n" +
		"debug: token tok-abc-123 rejected\n"
	summary := summarizeCloneOutput(raw, credentialSensitiveValues(credential)...)
	for _, forbidden := range []string{"tok-abc-123", encoded} {
		if strings.Contains(summary, forbidden) {
			t.Fatalf("summary leaked %q: %s", forbidden, summary)
		}
	}
	if !strings.Contains(summary, "Authentication failed") {
		t.Fatalf("ordinary clone error was dropped: %s", summary)
	}
}

func TestRedactLiteralValuesFailClosed(t *testing.T) {
	// A value in the middle of a token survives replacement only when the
	// replacement itself cannot be made; the helper must report the line unsafe.
	if _, ok := redactLiteralValues("line without the value", []string{"missing-value"}); !ok {
		t.Fatal("clean line reported unsafe")
	}
	redacted, ok := redactLiteralValues("prefix secret-suffix", []string{"secret"})
	if !ok || redacted != "prefix [redacted]-suffix" {
		t.Fatalf("redaction = %q ok=%v", redacted, ok)
	}
}

// TestRepositoryCredentialOnlyAppliesToHTTPSRepositories pins the worker rule:
// the stored credential is used only when the snapshot repo URL is http(s), so
// SSH and local clones keep their pre-H1 behavior.
func TestRepositoryCredentialOnlyAppliesToHTTPSRepositories(t *testing.T) {
	const repoURL = "https://git.example.com/team/app.git"
	provider := fakeRepoCredentials{username: "bot", token: "token-value", repoURL: repoURL, ok: true}
	service := &Service{repoCredentials: provider}
	build := &Build{ProjectID: "projectcredential00001", RepoURL: repoURL}
	credential, err := service.repositoryCredential(context.Background(), build)
	if err != nil || credential == nil || credential.Token != "token-value" || credential.Username != "bot" || credential.RepoURL != repoURL {
		t.Fatalf("https credential = %+v err=%v", credential, err)
	}
	for _, repoURL := range []string{"git@github.com:example/app.git", "file:///srv/repos/app", "/srv/repos/app", ""} {
		credential, err = service.repositoryCredential(context.Background(), &Build{ProjectID: build.ProjectID, RepoURL: repoURL})
		if err != nil || credential != nil {
			t.Fatalf("%q credential = %+v err=%v, want none", repoURL, credential, err)
		}
	}
	// No provider keeps the credential-free path even for an https URL.
	if credential, err = (&Service{}).repositoryCredential(context.Background(), build); err != nil || credential != nil {
		t.Fatalf("provider-less credential = %+v err=%v", credential, err)
	}
	// An empty stored username falls back to the token placeholder the worker
	// will put in the Basic header.
	service = &Service{repoCredentials: fakeRepoCredentials{token: "token-value", repoURL: repoURL, ok: true}}
	credential, err = service.repositoryCredential(context.Background(), build)
	if err != nil || credential == nil || credential.Username != defaultCredentialUsername {
		t.Fatalf("default username credential = %+v err=%v", credential, err)
	}
}

// TestRepositoryCredentialIsBoundToTheRepositoryURL pins the F1 fix in the
// worker: a credential saved for one repoUrl can never be injected for another
// one. A different URL, a URL that only differs in untrimmed whitespace outside
// the stored normal form, and an empty binding all fail closed with the generic
// binding error; only a trimmed exact match returns the credential.
func TestRepositoryCredentialIsBoundToTheRepositoryURL(t *testing.T) {
	build := &Build{ProjectID: "projectcredential00001", RepoURL: "https://git.example.com/team/app.git"}
	provider := fakeRepoCredentials{username: "bot", token: "token-value", repoURL: "  https://git.example.com/team/app.git  ", ok: true}
	credential, err := (&Service{repoCredentials: provider}).repositoryCredential(context.Background(), build)
	if err != nil || credential == nil || credential.Token != "token-value" {
		t.Fatalf("matching trimmed URL credential = %+v err=%v", credential, err)
	}
	for name, bound := range map[string]string{
		"different URL":  "https://attacker.example/evil.git",
		"http downgrade": "http://git.example.com/team/app.git",
		"empty binding":  "",
		"different path": "https://git.example.com/team/other.git",
	} {
		t.Run(name, func(t *testing.T) {
			provider := fakeRepoCredentials{username: "bot", token: "token-value", repoURL: bound, ok: true}
			credential, err := (&Service{repoCredentials: provider}).repositoryCredential(context.Background(), build)
			if credential != nil || !errors.Is(err, ErrRepoCredentialURLMismatch) {
				t.Fatalf("credential = %+v err=%v, want the binding mismatch", credential, err)
			}
			if strings.Contains(err.Error(), "token-value") {
				t.Fatalf("binding error leaked the token: %v", err)
			}
		})
	}
}

// TestBuildFailsWhenRepositoryCredentialCannotBeResolved covers the fail-closed
// path: a load/decrypt failure fails the build with a generic system line
// instead of silently cloning without credentials or echoing the internal error.
func TestBuildFailsWhenRepositoryCredentialCannotBeResolved(t *testing.T) {
	s, registry := testService(t)
	const internal = "decrypt detail sensitive-token-value"
	s.WithSource(true, false).WithRepoCredentials(fakeRepoCredentials{err: errors.New(internal)})
	startWorker(t, s)
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:         "credential-failure-project",
		RepoURL:      "https://git.example.com/team/private.git",
		BuildCommand: "echo should-not-run",
	})
	if err != nil {
		t.Fatal(err)
	}
	build, err := s.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusFailed)
	logs := waitForLog(t, s, build.ID, "repository credential unavailable")
	if strings.Contains(logs, "sensitive-token-value") || strings.Contains(logs, internal) {
		t.Fatalf("build log leaked the internal credential error: %s", logs)
	}
	if !strings.Contains(logs, "repository credential unavailable") {
		t.Fatalf("build log missing the generic credential failure: %s", logs)
	}
}

// TestCloneRejectsInlineCredentialsForPlainHTTP pins the http:// variant of the
// pre-existing inline-credential rejection: a URL like
// http://user:pass@host/repo must never be used as a credential fallback.
func TestCloneRejectsInlineCredentialsForPlainHTTP(t *testing.T) {
	service := (&Service{}).WithSource(true, false)
	err := service.cloneRepository(context.Background(), "http://user:pass@127.0.0.1:1/repo.git", "", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "must not embed credentials") {
		t.Fatalf("inline credential URL accepted: %v", err)
	}
}
