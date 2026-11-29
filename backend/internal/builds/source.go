package builds

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// cloneOutputLimit bounds the clone output kept for a failure summary; a
	// verbose git error must not flood the log table.
	cloneOutputLimit = 8 << 10
	// maxCloneLines caps the lines written for a failed clone.
	maxCloneLines = 12
	// defaultCredentialUsername is the Basic-auth username for an empty stored
	// username: GitHub and GitLab both accept (and prefer) a token as the
	// password with this placeholder user.
	defaultCredentialUsername = "x-access-token"
)

// WithSource configures repository cloning. cloneEnabled is the AEGIS_BUILD_CLONE
// gray switch and allowLocalRepo is AEGIS_BUILD_ALLOW_LOCAL_REPO; both default
// to false so an existing deployment never starts cloning by surprise.
func (s *Service) WithSource(cloneEnabled, allowLocalRepo bool) *Service {
	s.cloneEnabled = cloneEnabled
	s.allowLocalRepo = allowLocalRepo
	return s
}

// WithDiskLimit caps the total workspace size per build; zero disables the
// check (tests that do not care about disk behaviour keep the old path).
func (s *Service) WithDiskLimit(limit int64) *Service {
	s.diskLimit = limit
	return s
}

// localRepoURL mirrors project validation: file:/// URLs, absolute POSIX paths
// and Windows drive paths all point at the host filesystem.
func localRepoURL(repoURL string) bool {
	if strings.HasPrefix(repoURL, "file://") || strings.HasPrefix(repoURL, "/") {
		return true
	}
	return len(repoURL) >= 3 && repoURL[1] == ':' && (repoURL[2] == '\\' || repoURL[2] == '/')
}

// httpRepoURL reports whether a repository URL uses the http(s) transport that
// the stored repository credential can authenticate. Everything else (SSH,
// file:/// and local paths) clones without a credential.
func httpRepoURL(repoURL string) bool {
	parsed, err := url.Parse(repoURL)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// displayRepoURL strips embedded credentials before a URL reaches a log line.
func displayRepoURL(repoURL string) string {
	parsed, err := url.Parse(repoURL)
	if err != nil || parsed.User == nil {
		return repoURL
	}
	parsed.User = url.User("redacted")
	return parsed.String()
}

// cloneRepository is the credential-free clone path used by public repositories
// and the local-path tests.
func (s *Service) cloneRepository(ctx context.Context, repoURL, branch, workDir string) error {
	return s.cloneRepositoryWithCredential(ctx, repoURL, branch, workDir, nil)
}

// cloneRepositoryWithCredential performs a shallow, single-branch checkout into
// workDir/repo. A non-nil credential is injected only for an http(s) repository
// URL, and only through the process environment: the clone command line never
// contains the token. It never prompts: an unauthenticated private repository
// fails fast instead of waiting for input. Local paths and file:/// URLs require
// the explicit operator opt-in.
func (s *Service) cloneRepositoryWithCredential(ctx context.Context, repoURL, branch, workDir string, credential *RepoCredential) error {
	// An inline credential in the URL would bypass the encrypted store and leak
	// through logs/process listings, so it is rejected for both http and https.
	if parsed, err := url.Parse(repoURL); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.User != nil {
		return errors.New("repository URLs must not embed credentials; configure a private repository credential instead")
	}
	if localRepoURL(repoURL) && !s.allowLocalRepo {
		return errors.New("local repository paths are disabled (set AEGIS_BUILD_ALLOW_LOCAL_REPO=true only on a trusted host)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is required to clone repositories: %w", err)
	}
	args := []string{"clone", "--depth", "1", "--single-branch", "--no-tags", "--quiet"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	dest := filepath.Join(workDir, "repo")
	args = append(args, "--", repoURL, dest)
	cmd, err := s.sandbox.toolCommand(ctx, "git", args, workDir)
	if err != nil {
		return err
	}
	if credential != nil && httpRepoURL(repoURL) {
		// git reads GIT_CONFIG_COUNT/KEY/VALUE pairs as command-scope config, so
		// the one-shot Authorization header cannot be overridden by a repository
		// or system credential helper.
		cmd.Env = append(cmd.Env, gitCredentialEnv(*credential)...)
	}
	output := &limitedBuffer{limit: cloneOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, summarizeCloneOutput(output.String(), credentialSensitiveValues(credential)...))
	}
	return nil
}

// gitCredentialEnv renders the environment that hands one HTTPS token to git
// without putting it on the command line (where the process list, error
// strings and logs could capture it). The base environment stays the existing
// tool allowlist, so the service's AEGIS_* credentials are never inherited by
// the git process.
func gitCredentialEnv(credential RepoCredential) []string {
	username := credential.Username
	if username == "" {
		username = defaultCredentialUsername
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+credential.Token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
		"GIT_TERMINAL_PROMPT=0",
	}
}

// credentialSensitiveValues lists the strings derived from a credential that
// must never reach a log line: the header itself, its base64 value and the raw
// token. They are redacted from the clone failure summary defensively even
// though git should never print them.
func credentialSensitiveValues(credential *RepoCredential) []string {
	if credential == nil || credential.Token == "" {
		return nil
	}
	username := credential.Username
	if username == "" {
		username = defaultCredentialUsername
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + credential.Token))
	return []string{"Authorization: Basic " + encoded, encoded, credential.Token}
}

// summarizeCloneOutput keeps the tail of git's stderr, redacts every kept line
// and drops the ones that still match a sensitive pattern (fail closed). Only
// the summary reaches the log table, never the raw buffer. sensitive carries
// values derived from the repository credential for this clone.
func summarizeCloneOutput(raw string, sensitive ...string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) > maxCloneLines {
		lines = lines[len(lines)-maxCloneLines:]
	}
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		redacted, _, ok := redactOutputLine(line)
		if !ok {
			continue
		}
		redacted, ok = redactLiteralValues(redacted, sensitive)
		if !ok {
			continue
		}
		kept = append(kept, redacted)
	}
	if len(kept) == 0 {
		return "no output"
	}
	return strings.Join(kept, "; ")
}

// redactLiteralValues replaces known secret values (longest first, so a header
// containing its base64 value is replaced whole) and reports whether the line
// is safe to keep. A line where a value survives the replacement is dropped by
// the caller (fail closed).
func redactLiteralValues(line string, sensitive []string) (string, bool) {
	if len(sensitive) == 0 {
		return line, true
	}
	values := append([]string(nil), sensitive...)
	sort.SliceStable(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		if value == "" {
			continue
		}
		line = strings.ReplaceAll(line, value, "[redacted]")
	}
	for _, value := range values {
		if value != "" && strings.Contains(line, value) {
			return line, false
		}
	}
	return line, true
}

// limitedBuffer keeps at most limit bytes and reports truncation, so a runaway
// clone cannot grow memory without bound.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) <= remaining {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remaining])
			b.truncated = true
		}
	} else {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "\n…[truncated]"
	}
	return b.buf.String()
}
