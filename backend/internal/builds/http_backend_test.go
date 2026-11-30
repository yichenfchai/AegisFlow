package builds

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
	"github.com/yichenfchai/AegisFlow/backend/internal/repoauth"
)

// These tests exercise the real private-repository path: a bare git repository
// served by the genuine `git http-backend` CGI program over HTTP Basic
// authentication, cloned by the build worker with the credential injected
// through the environment. They are the acceptance evidence that the encrypted
// credential is actually usable for a smart-HTTP clone (not just unit-tested).

// repoauthProvider adapts the real credential store to the worker provider
// interface; cmd/server uses the same adapter (buildRepoCredentials).
type repoauthProvider struct {
	service *repoauth.Service
}

func (p repoauthProvider) ForBuild(ctx context.Context, projectID string) (RepoCredential, bool, error) {
	credential, err := p.service.ForBuild(ctx, projectID)
	if errors.Is(err, repoauth.ErrNotFound) {
		return RepoCredential{}, false, nil
	}
	if err != nil {
		return RepoCredential{}, false, err
	}
	return RepoCredential{
		Kind:       credential.Kind,
		Username:   credential.Username,
		Token:      credential.Token,
		PrivateKey: credential.PrivateKey,
		KnownHosts: credential.KnownHosts,
		RepoURL:    credential.RepoURL,
	}, true, nil
}

// smartHTTPServer serves one directory of bare repositories through
// `git http-backend` with HTTP Basic authentication.
type smartHTTPServer struct {
	Server *httptest.Server
	// Requests counts every HTTP request that reached the auth wrapper.
	Requests atomic.Int64
	// Denied counts requests rejected by the auth wrapper.
	Denied atomic.Int64
	mu     sync.Mutex
	last   string
}

func (s *smartHTTPServer) lastAuthorization() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *smartHTTPServer) record(header string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = header
}

// gitHTTPBackendPath resolves the git-http-backend program that ships with the
// git installation. The test only skips when the program is genuinely absent
// (a minimal git packaging); a CI or developer install that runs builds has it.
func gitHTTPBackendPath(t *testing.T) string {
	t.Helper()
	requireGit(t)
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	candidates := []string{filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")}
	if runtime.GOOS == "windows" {
		candidates = []string{candidates[0] + ".exe"}
	}
	for _, candidate := range candidates {
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate
		}
	}
	t.Skipf("git http-backend not found beside %q; the smart-HTTP clone test needs it", filepath.Join(strings.TrimSpace(string(out)), "git-http-backend"))
	return ""
}

// newSmartHTTPServer serves repositoryRoot over the smart HTTP protocol. Every
// request must carry the expected Basic credentials; the wrapper records the
// Authorization header the worker actually sent.
func newSmartHTTPServer(t *testing.T, repositoryRoot, username, token string) *smartHTTPServer {
	t.Helper()
	backend := &cgi.Handler{
		Path: gitHTTPBackendPath(t),
		Env:  []string{"GIT_PROJECT_ROOT=" + repositoryRoot, "GIT_HTTP_EXPORT_ALL=1"},
	}
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+token))
	server := &smartHTTPServer{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Requests.Add(1)
		if r.Header.Get("Authorization") != expected {
			server.Denied.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="aegisflow-test"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		server.record(r.Header.Get("Authorization"))
		backend.ServeHTTP(w, r)
	})
	server.Server = httptest.NewServer(handler)
	t.Cleanup(server.Server.Close)
	return server
}

// bareRepositoryWithFile creates a bare repository served under name and returns
// the branch a clone must check out.
func bareRepositoryWithFile(t *testing.T, repositoryRoot, name, fileName, content string) string {
	t.Helper()
	source := gitRepoWithFile(t, fileName, content)
	branch := currentBranch(t, source)
	if err := os.MkdirAll(repositoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "clone", "--bare", "--quiet", source, filepath.Join(repositoryRoot, name))
	return branch
}

// smartHTTPProbeCommand prints the three clone properties the acceptance test
// asserts: the checkout is shallow, the fetch refspec is single-branch, and the
// command runs inside the cloned repository (file content visible).
func smartHTTPProbeCommand() string {
	if runtime.GOOS == "windows" {
		return "git rev-parse --is-shallow-repository & git config --get remote.origin.fetch & type marker.txt"
	}
	return "git rev-parse --is-shallow-repository; git config --get remote.origin.fetch; cat marker.txt"
}

// credentialTestService wires the real credential store into the build service so
// the worker resolves the encrypted row from PostgreSQL.
func credentialTestService(t *testing.T) (*Service, *projects.Service, *repoauth.Service) {
	t.Helper()
	service, registry := testService(t)
	credentials := repoauth.New(service.db, registry, repoauth.Options{SecretKey: []byte("0123456789abcdef0123456789abcdef")})
	service.WithSource(true, false).WithRepoCredentials(repoauthProvider{service: credentials})
	return service, registry, credentials
}

// assertLogHidesCredential fails when any credential-derived value reached the
// build log.
func assertLogHidesCredential(t *testing.T, logs string, values ...string) {
	t.Helper()
	for _, value := range values {
		if value == "" {
			continue
		}
		if strings.Contains(logs, value) {
			t.Fatalf("build log leaked credential value %q:\n%s", value, logs)
		}
	}
	if strings.Contains(logs, "Authorization: Basic") {
		t.Fatalf("build log leaked a Basic authorization header:\n%s", logs)
	}
}

func TestBuildClonesPrivateRepositoryOverSmartHTTP(t *testing.T) {
	requireGit(t)
	repositoryRoot := t.TempDir()
	branch := bareRepositoryWithFile(t, repositoryRoot, "private.git", "marker.txt", "from-private-repository")
	const username = "deploy-bot"
	const token = "smart-http-token-6c1f"
	server := newSmartHTTPServer(t, repositoryRoot, username, token)
	repoURL := server.Server.URL + "/private.git"

	service, registry, credentials := credentialTestService(t)
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:          "private-smart-http-project",
		RepoURL:       repoURL,
		DefaultBranch: branch,
		BuildCommand:  smartHTTPProbeCommand(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = credentials.Set(ctx, testActor, project.ID, repoauth.SetInput{Kind: repoauth.KindHTTPSToken, Username: username, Token: token}); err != nil {
		t.Fatal(err)
	}
	startWorker(t, service)

	build, err := service.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, service, build.ID, StatusSucceeded)
	logs := waitForLog(t, service, build.ID, "build succeeded")

	// The clone really came from the HTTP server, with the expected credential.
	if got := server.Requests.Load(); got == 0 {
		t.Fatal("the smart HTTP server received no request: the build did not clone over HTTP")
	}
	expectedHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+token))
	if got := server.lastAuthorization(); got != expectedHeader {
		t.Fatalf("server saw Authorization %q, want the injected Basic header", got)
	}
	// The checkout is shallow and single-branch, and the command ran inside it.
	for _, want := range []string{"true", "+refs/heads/" + branch + ":refs/remotes/origin/" + branch, "from-private-repository"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("build log missing %q (clone was not a shallow single-branch checkout in repo/):\n%s", want, logs)
		}
	}
	// The credential never reaches the log (and is never on the command line).
	assertLogHidesCredential(t, logs, token, username+":"+token,
		base64.StdEncoding.EncodeToString([]byte(username+":"+token)))
	if metadata, metaErr := credentials.GetMetadata(ctx, testActor, project.ID); metaErr != nil || !metadata.Configured || metadata.Username != username {
		t.Fatalf("credential metadata after successful build = %+v err=%v", metadata, metaErr)
	}
}

func TestBuildCloneWithWrongCredentialFailsWithoutLeakingToken(t *testing.T) {
	requireGit(t)
	repositoryRoot := t.TempDir()
	branch := bareRepositoryWithFile(t, repositoryRoot, "private.git", "marker.txt", "private-content")
	const username = "deploy-bot"
	const token = "correct-token-9f2a"
	const wrongToken = "wrong-token-4b71"
	server := newSmartHTTPServer(t, repositoryRoot, username, token)

	service, registry, credentials := credentialTestService(t)
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:          "wrong-credential-project",
		RepoURL:       server.Server.URL + "/private.git",
		DefaultBranch: branch,
		BuildCommand:  readFileCommand("marker.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = credentials.Set(ctx, testActor, project.ID, repoauth.SetInput{Kind: repoauth.KindHTTPSToken, Username: username, Token: wrongToken}); err != nil {
		t.Fatal(err)
	}
	startWorker(t, service)
	build, err := service.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, service, build.ID, StatusFailed)
	logs := waitForLog(t, service, build.ID, "git clone failed")
	assertLogHidesCredential(t, logs, wrongToken, token, username+":"+wrongToken)
	if got := server.Denied.Load(); got == 0 {
		t.Fatal("the smart HTTP server rejected no request: the wrong token was not actually used")
	}
}

func TestBuildCloneWithoutCredentialFailsForPrivateRepository(t *testing.T) {
	requireGit(t)
	repositoryRoot := t.TempDir()
	branch := bareRepositoryWithFile(t, repositoryRoot, "private.git", "marker.txt", "private-content")
	server := newSmartHTTPServer(t, repositoryRoot, "deploy-bot", "unused-token")
	service, registry, _ := credentialTestService(t)
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:          "no-credential-private-project",
		RepoURL:       server.Server.URL + "/private.git",
		DefaultBranch: branch,
		BuildCommand:  readFileCommand("marker.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	startWorker(t, service)
	build, err := service.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, service, build.ID, StatusFailed)
	logs := waitForLog(t, service, build.ID, "git clone failed")
	assertLogHidesCredential(t, logs, "unused-token")
	if got := server.Denied.Load(); got == 0 {
		t.Fatal("the private repository accepted an unauthenticated clone")
	}
}

// TestBuildFailsClosedWhenCredentialBoundToDifferentRepositoryURL is the F1
// attack regression end to end: a credential saved for repository A must never
// be sent to repository B after the project repoUrl is changed. The change is
// performed by a plain global member (a public project keeps that write model
// on purpose) through the project service directly, which is the strictest
// variant: it simulates the HTTP-layer credential cleanup not having run (race
// or failure), so only the worker-side URL binding protects the token. The build
// must fail before any network request: both servers see zero requests and the
// log contains neither the token nor the Authorization header.
func TestBuildFailsClosedWhenCredentialBoundToDifferentRepositoryURL(t *testing.T) {
	requireGit(t)
	repositoryRoot := t.TempDir()
	branch := bareRepositoryWithFile(t, repositoryRoot, "private.git", "marker.txt", "private-content")
	const username = "deploy-bot"
	const token = "bound-credential-token-31d0"
	legit := newSmartHTTPServer(t, repositoryRoot, username, token)
	attacker := newSmartHTTPServer(t, repositoryRoot, username, token)

	service, registry, credentials := credentialTestService(t)
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:          "url-binding-project",
		RepoURL:       legit.Server.URL + "/private.git",
		DefaultBranch: branch,
		BuildCommand:  readFileCommand("marker.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = credentials.Set(ctx, testActor, project.ID, repoauth.SetInput{Kind: repoauth.KindHTTPSToken, Username: username, Token: token}); err != nil {
		t.Fatal(err)
	}
	// A global member who is not a maintainer of the public project may still
	// change its repoUrl (unchanged project write model, documented).
	attackerURL := attacker.Server.URL + "/private.git"
	if _, err = registry.Update(ctx, outsiderActor, project.ID, projects.Patch{RepoURL: &attackerURL}); err != nil {
		t.Fatalf("member repoUrl change: %v", err)
	}
	// The direct service path does not clear the credential: it is still stored
	// and bound to the old URL, which is exactly what the worker must catch.
	if metadata, metaErr := credentials.GetMetadata(ctx, testActor, project.ID); metaErr != nil || !metadata.Configured {
		t.Fatalf("credential row before build = %+v err=%v (the test needs the row to survive the URL change)", metadata, metaErr)
	}
	startWorker(t, service)
	build, err := service.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, service, build.ID, StatusFailed)
	logs := waitForLog(t, service, build.ID, "bound to a different repository URL")
	assertLogHidesCredential(t, logs, token, username+":"+token,
		base64.StdEncoding.EncodeToString([]byte(username+":"+token)))
	// No credential-bearing request may reach the attacker URL, and the legit
	// repository is not contacted either because the build snapshot points at B.
	if got := attacker.Requests.Load(); got != 0 {
		t.Fatalf("attacker repository received %d request(s): a mismatched credential was used", got)
	}
	if got := legit.Requests.Load(); got != 0 {
		t.Fatalf("legit repository received %d request(s): the changed URL was not used", got)
	}
	if got := attacker.lastAuthorization(); got != "" {
		t.Fatalf("attacker repository saw an Authorization header %q", got)
	}
}

// TestBuildFailsWhenStoredCredentialCannotBeDecrypted uses two credential store
// instances with different keys: the row was sealed by one and the worker only
// has the other, so the build must fail closed with the generic message instead
// of silently retrying without credentials.
func TestBuildFailsWhenStoredCredentialCannotBeDecrypted(t *testing.T) {
	requireGit(t)
	repositoryRoot := t.TempDir()
	branch := bareRepositoryWithFile(t, repositoryRoot, "private.git", "marker.txt", "private-content")
	const token = "undecryptable-token-77c1"
	server := newSmartHTTPServer(t, repositoryRoot, "deploy-bot", token)

	service, registry := testService(t)
	sealer := repoauth.New(service.db, registry, repoauth.Options{SecretKey: []byte("0123456789abcdef0123456789abcdef")})
	reader := repoauth.New(service.db, registry, repoauth.Options{SecretKey: []byte("ffffffffffffffffffffffffffffffff")})
	service.WithSource(true, false).WithRepoCredentials(repoauthProvider{service: reader})
	ctx := context.Background()
	project, err := registry.Create(ctx, testActor, projects.Input{
		Name:          "undecryptable-credential-project",
		RepoURL:       server.Server.URL + "/private.git",
		DefaultBranch: branch,
		BuildCommand:  readFileCommand("marker.txt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sealer.Set(ctx, testActor, project.ID, repoauth.SetInput{Kind: repoauth.KindHTTPSToken, Username: "deploy-bot", Token: token}); err != nil {
		t.Fatal(err)
	}
	startWorker(t, service)
	build, err := service.Trigger(ctx, testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, service, build.ID, StatusFailed)
	logs := waitForLog(t, service, build.ID, "repository credential unavailable")
	assertLogHidesCredential(t, logs, token)
	if strings.Contains(logs, "cannot be decrypted") {
		t.Fatalf("build log leaked the internal decryption error detail:\n%s", logs)
	}
	if got := server.Requests.Load(); got != 0 {
		t.Fatalf("build attempted the clone despite an unresolved credential (%d server requests)", got)
	}
}
