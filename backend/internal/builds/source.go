package builds

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	// credentialKindHTTPSToken / credentialKindSSHKey mirror the credential
	// store's documented kinds. builds deliberately keeps its own literals so it
	// never imports internal/repoauth (the cmd/server adapter maps the values).
	credentialKindHTTPSToken = "https_token"
	credentialKindSSHKey     = "ssh_key"
	// sshCredentialDirName is the private per-clone directory under the build
	// workspace that holds the deploy key and the known_hosts file. It is removed
	// after the clone, on success and on failure.
	sshCredentialDirName  = ".aegis-ssh"
	sshPrivateKeyFileName = "id_key"
	sshKnownHostsFileName = "known_hosts"
)

// ErrRepoCredentialTransportMismatch is the generic worker failure for a stored
// credential whose kind does not match the build repository transport (an SSH
// key for an http(s) URL or a token for an SSH one). It never contains key
// material and is also the message written to the build log: the operator must
// re-save the credential for the current repository.
var ErrRepoCredentialTransportMismatch = errors.New("repository credential kind does not match the repository transport; re-save it for the current repository")

// sshRepoURL matches the SSH transports git supports and the project validator
// accepts: an ssh:// URL, or the scp-like git@host:path form. The user part is a
// standard SSH login name, not an inline credential.
var sshRepoURLPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[^\s]+$`)

// sshExecutable is the OpenSSH-compatible client used for deploy-key clones.
// It is a package variable (never operator configuration) so the clone tests can
// substitute a fake ssh helper: Git for Windows prepends its own bin directories
// to PATH, so shadowing the bundled ssh with a test executable is not reliable
// there. Production always uses the documented `ssh` from PATH.
var sshExecutable = "ssh"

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
// the stored HTTPS-token credential can authenticate.
func httpRepoURL(repoURL string) bool {
	parsed, err := url.Parse(repoURL)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// sshRepoURL reports whether a repository URL uses an SSH transport that the
// stored deploy-key credential can authenticate: an ssh:// URL or the scp-like
// git@host:path form.
func sshRepoURL(repoURL string) bool {
	if strings.HasPrefix(repoURL, "ssh://") {
		parsed, err := url.Parse(repoURL)
		if err != nil || parsed.Hostname() == "" {
			return false
		}
		return true
	}
	return sshRepoURLPattern.MatchString(repoURL)
}

// inlineCredentialURL rejects a repository URL that embeds its own credentials.
// For http(s) URLs any userinfo is forbidden; for ssh:// URLs a login name
// (git@) is legitimate transport syntax but a password is not — the encrypted
// deploy key is the only SSH secret.
func inlineCredentialURL(repoURL string) bool {
	parsed, err := url.Parse(repoURL)
	if err != nil {
		return false
	}
	switch parsed.Scheme {
	case "http", "https":
		return parsed.User != nil
	case "ssh":
		if parsed.User == nil {
			return false
		}
		_, hasPassword := parsed.User.Password()
		return hasPassword
	default:
		return false
	}
}

// displayRepoURL strips embedded credentials before a URL reaches a log line.
// An SSH login name is not a credential, so an ssh://git@host URL stays
// readable; an ssh://... password is still redacted (defensive: the project
// validator rejects such URLs, but a historical row may not).
func displayRepoURL(repoURL string) string {
	parsed, err := url.Parse(repoURL)
	if err != nil || parsed.User == nil {
		return repoURL
	}
	if parsed.Scheme == "ssh" {
		if _, hasPassword := parsed.User.Password(); !hasPassword {
			return repoURL
		}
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
// workDir/repo. A non-nil credential is injected only when its kind matches the
// repository transport, and only through the process environment: the clone
// command line never contains a token, a private key or a key path. An
// https_token is injected as a one-shot git `http.extraHeader`; an ssh_key gets
// a 0700 directory inside the build workspace holding the 0600 private key and
// known_hosts file, which git uses through GIT_SSH_COMMAND
// (StrictHostKeyChecking=yes, IdentitiesOnly=yes, BatchMode=yes). The directory
// is removed after the clone, on success and on failure. It never prompts: an
// unauthenticated private repository fails fast instead of waiting for input.
// Local paths and file:/// URLs require the explicit operator opt-in.
func (s *Service) cloneRepositoryWithCredential(ctx context.Context, repoURL, branch, workDir string, credential *RepoCredential) error {
	// An inline credential in the URL would bypass the encrypted store and leak
	// through logs/process listings, so it is rejected for http(s) and SSH alike.
	if inlineCredentialURL(repoURL) {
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
	sensitive := credentialSensitiveValues(credential)
	if credential != nil {
		switch {
		case credentialKindHTTPSTokenOrLegacy(credential.Kind) && httpRepoURL(repoURL):
			// git reads GIT_CONFIG_COUNT/KEY/VALUE pairs as command-scope config,
			// so the one-shot Authorization header cannot be overridden by a
			// repository or system credential helper.
			cmd.Env = overrideEnv(cmd.Env, gitCredentialEnv(*credential))
		case credential.Kind == credentialKindSSHKey && sshRepoURL(repoURL):
			env, pathValues, cleanup, prepareErr := prepareSSHClone(workDir, *credential)
			defer cleanup()
			if prepareErr != nil {
				return prepareErr
			}
			cmd.Env = overrideEnv(cmd.Env, env)
			// git/ssh diagnostics may mention the credential file paths; they are
			// redacted from the summary like the key material itself.
			sensitive = append(sensitive, pathValues...)
		default:
			// Defense in depth: the worker already refuses a mismatched store
			// credential before cloning, so this only guards direct callers.
			return ErrRepoCredentialTransportMismatch
		}
	}
	output := &limitedBuffer{limit: cloneOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, summarizeCloneOutput(output.String(), sensitive...))
	}
	return nil
}

// credentialKindHTTPSTokenOrLegacy treats an empty kind as an HTTPS token for
// backward compatibility with callers/tests that construct RepoCredential
// directly; the real provider always sets Kind.
func credentialKindHTTPSTokenOrLegacy(kind string) bool {
	return kind == "" || kind == credentialKindHTTPSToken
}

// overrideEnv appends credential-specific variables to the tool environment
// after removing any same-named entry. toolEnv already sets a generic
// GIT_SSH_COMMAND ("ssh -oBatchMode=yes"), so a naive append could leave two
// values for one variable whose winner differs between Unix (first entry) and
// Windows (last entry) and silently bypass the deploy key.
func overrideEnv(base, overrides []string) []string {
	merged := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		replaced := false
		for _, override := range overrides {
			if strings.HasPrefix(override, name+"=") {
				replaced = true
				break
			}
		}
		if !replaced {
			merged = append(merged, entry)
		}
	}
	return append(merged, overrides...)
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

// prepareSSHClone writes the deploy key and known_hosts for one clone into a
// 0700 directory inside the build workspace (private key 0600) and returns the
// environment that makes git use them only for that clone:
//
//	GIT_SSH_COMMAND=ssh -i "<key>" -o IdentitiesOnly=yes -o UserKnownHostsFile="<kh>"
//	 -o StrictHostKeyChecking=yes -o BatchMode=yes
//	GIT_TERMINAL_PROMPT=0
//	GIT_SSH_VARIANT=ssh
//
// Paths are absolute and slash-normalized so the value parses through the shell
// git uses on every platform. GIT_SSH_VARIANT forces the OpenSSH-compatible
// option syntax even on a Windows git that might otherwise guess plink. The
// returned cleanup removes the whole directory and must run after the clone on
// both success and failure. Error messages are deliberately generic: neither
// the key path nor the key material may reach an error string or a log line.
func prepareSSHClone(workDir string, credential RepoCredential) (env []string, sensitive []string, cleanup func(), err error) {
	dir := filepath.Join(workDir, sshCredentialDirName)
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, cleanup, errors.New("cannot prepare the SSH deploy key for the clone")
	}
	// MkdirAll keeps an existing directory's mode; the workspace is created 0700,
	// but tighten the credential directory explicitly on Unix.
	_ = os.Chmod(dir, 0o700)
	keyPath := filepath.Join(dir, sshPrivateKeyFileName)
	hostsPath := filepath.Join(dir, sshKnownHostsFileName)
	if err = writePrivateFile(keyPath, credential.PrivateKey); err != nil {
		return nil, nil, cleanup, errors.New("cannot prepare the SSH deploy key for the clone")
	}
	if err = writePrivateFile(hostsPath, credential.KnownHosts); err != nil {
		return nil, nil, cleanup, errors.New("cannot prepare the SSH known_hosts file for the clone")
	}
	quotedKey, err := sshCommandPath(keyPath)
	if err != nil {
		return nil, nil, cleanup, errors.New("cannot prepare the SSH deploy key for the clone")
	}
	quotedHosts, err := sshCommandPath(hostsPath)
	if err != nil {
		return nil, nil, cleanup, errors.New("cannot prepare the SSH known_hosts file for the clone")
	}
	sshBinary := sshExecutable
	if strings.ContainsAny(sshExecutable, `/\`) {
		// A test helper passes an absolute path; quote it like the credential
		// paths so a directory containing spaces still parses.
		if sshBinary, err = sshCommandPath(sshExecutable); err != nil {
			return nil, nil, cleanup, errors.New("cannot prepare the SSH client for the clone")
		}
	}
	command := sshBinary + " -i " + quotedKey +
		" -o IdentitiesOnly=yes" +
		" -o UserKnownHostsFile=" + quotedHosts +
		" -o StrictHostKeyChecking=yes" +
		" -o BatchMode=yes"
	env = []string{
		"GIT_SSH_COMMAND=" + command,
		"GIT_SSH_VARIANT=ssh",
		"GIT_TERMINAL_PROMPT=0",
	}
	// The paths are not secrets, but they are credential material paths: keep
	// them out of clone failure summaries as well (the key content and the
	// command itself are covered by credentialSensitiveValues).
	sensitive = []string{filepath.ToSlash(keyPath), filepath.ToSlash(hostsPath), filepath.ToSlash(dir), command}
	return env, sensitive, cleanup, nil
}

// writePrivateFile writes one credential file with mode 0600. On Unix a
// pre-existing file keeps its mode, so the chmod is explicit; on Windows the
// mode only maps to the read-only flag, which 0600 does not set.
func writePrivateFile(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// sshCommandPath renders one absolute filesystem path as a double-quoted shell
// token for GIT_SSH_COMMAND. git runs the value through a shell on every
// platform; slash-normalized absolute paths inside double quotes survive
// Windows (git's sh) and Unix. Quotes/newlines/NUL cannot appear in a real
// temporary path; treat them as a preparation failure instead of trying to
// escape them into a shell command.
func sshCommandPath(path string) (string, error) {
	slashed := filepath.ToSlash(path)
	if strings.ContainsAny(slashed, "\"\r\n\x00") {
		return "", errors.New("invalid SSH credential path")
	}
	return `"` + slashed + `"`, nil
}

// credentialSensitiveValues lists the strings derived from a credential that
// must never reach a log line: for an HTTPS token the header itself, its base64
// value and the raw token; for an SSH key every non-empty key line (the PEM
// block state machine already redacts the markers, and this covers a key that
// git/ssh diagnostics might echo). They are redacted from the clone failure
// summary defensively even though git should never print them.
func credentialSensitiveValues(credential *RepoCredential) []string {
	if credential == nil {
		return nil
	}
	if credential.Kind == credentialKindSSHKey {
		var values []string
		for _, line := range strings.Split(credential.PrivateKey, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				values = append(values, line)
			}
		}
		return values
	}
	if credential.Token == "" {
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
