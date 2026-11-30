package builds

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// This file covers the SSH deploy-key clone path (enhancement batch 4): the
// on-disk credential preparation, the GIT_SSH_COMMAND environment, and a real
// clone through a fake ssh executable that validates the injected key files and
// then serves the git protocol from a local bare repository. The fake ssh is
// compiled from the generated source below so the test runs on Unix and Windows
// alike (a shell script is not reliably executable through git's sh on
// Windows); when the Go toolchain used to run the tests is unavailable the
// integration test skips, while the preparation unit tests still run.

// sshTestMaterial generates one unencrypted Ed25519 OpenSSH private key and a
// valid known_hosts line. Values are generated per test so no real key material
// is committed.
func sshTestMaterial(t *testing.T) (privateKey, knownHosts string) {
	t.Helper()
	publicKey, privateKeyValue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(privateKeyValue, "aegis-builds-test")
	if err != nil {
		t.Fatal(err)
	}
	privateKey = string(pem.EncodeToMemory(block))
	sshPublic, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	knownHosts = "git.example.invalid " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic))) + "\n"
	return privateKey, knownHosts
}

func envLookup(t *testing.T, env []string, key string) string {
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

// TestPrepareSSHCloneFilesAndEnvironment pins the on-disk layout and the exact
// GIT_SSH_COMMAND contract: a 0700 directory inside the build workspace, a 0600
// private key and known_hosts file with the exact secret content, and ssh
// options that forbid identity fallback, extra known_hosts sources and
// interactive prompting. The cleanup function must remove the directory.
func TestPrepareSSHCloneFilesAndEnvironment(t *testing.T) {
	work := t.TempDir()
	privateKey, knownHosts := sshTestMaterial(t)
	env, sensitive, cleanup, err := prepareSSHClone(work, RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts})
	if err != nil {
		t.Fatalf("prepareSSHClone: %v", err)
	}
	dir := filepath.Join(work, sshCredentialDirName)
	keyPath := filepath.Join(dir, sshPrivateKeyFileName)
	hostsPath := filepath.Join(dir, sshKnownHostsFileName)
	keyData, err := os.ReadFile(keyPath)
	if err != nil || string(keyData) != privateKey {
		t.Fatalf("private key file content mismatch: err=%v", err)
	}
	hostsData, err := os.ReadFile(hostsPath)
	if err != nil || string(hostsData) != knownHosts {
		t.Fatalf("known_hosts content mismatch: err=%v", err)
	}
	command := envLookup(t, env, "GIT_SSH_COMMAND")
	slashedKey := filepath.ToSlash(keyPath)
	slashedHosts := filepath.ToSlash(hostsPath)
	for _, want := range []string{
		`ssh -i "` + slashedKey + `"`,
		`-o IdentitiesOnly=yes`,
		`-o UserKnownHostsFile="` + slashedHosts + `"`,
		`-o StrictHostKeyChecking=yes`,
		`-o BatchMode=yes`,
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("GIT_SSH_COMMAND %q missing %q", command, want)
		}
	}
	if got := envLookup(t, env, "GIT_TERMINAL_PROMPT"); got != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q", got)
	}
	if got := envLookup(t, env, "GIT_SSH_VARIANT"); got != "ssh" {
		t.Fatalf("GIT_SSH_VARIANT = %q", got)
	}
	if command := envLookup(t, env, "GIT_SSH_COMMAND"); strings.Contains(command, "\n") || strings.Contains(command, "\r") {
		t.Fatalf("GIT_SSH_COMMAND contains a line break: %q", command)
	}
	// The directory and the files inside are removed afterwards.
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("credential directory survived cleanup: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(work, sshCredentialDirName))
		if err == nil {
			t.Fatalf("credential directory survived cleanup: %+v", info)
		}
	}
	// Sensitive values carry both credential paths so a clone failure summary
	// can redact them.
	joined := strings.Join(sensitive, "\n")
	for _, want := range []string{slashedKey, slashedHosts, filepath.ToSlash(dir)} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sensitive values missing %q: %v", want, sensitive)
		}
	}
}

// TestPrepareSSHCloneFileModes pins the 0700/0600 modes on Unix (Windows does
// not expose POSIX permission bits).
func TestPrepareSSHCloneFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not represented on Windows")
	}
	work := t.TempDir()
	privateKey, knownHosts := sshTestMaterial(t)
	_, _, cleanup, err := prepareSSHClone(work, RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dir := filepath.Join(work, sshCredentialDirName)
	for path, want := range map[string]os.FileMode{
		dir: 0o700,
		filepath.Join(dir, sshPrivateKeyFileName): 0o600,
		filepath.Join(dir, sshKnownHostsFileName): 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %o, want %o", filepath.Base(path), got, want)
		}
	}
}

// TestOverrideEnvReplacesToolDefaults proves the credential variables replace
// the generic tool-environment values instead of competing with them; a
// duplicated GIT_SSH_COMMAND would resolve differently on Unix and Windows and
// could silently skip the injected key.
func TestOverrideEnvReplacesToolDefaults(t *testing.T) {
	base := []string{"PATH=/usr/bin", "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -oBatchMode=yes"}
	merged := overrideEnv(base, []string{"GIT_SSH_COMMAND=ssh -i \"key\"", "GIT_TERMINAL_PROMPT=0"})
	count := 0
	for _, entry := range merged {
		if strings.HasPrefix(entry, "GIT_SSH_COMMAND=") {
			count++
			if entry != `GIT_SSH_COMMAND=ssh -i "key"` {
				t.Fatalf("GIT_SSH_COMMAND = %q", entry)
			}
		}
	}
	if count != 1 {
		t.Fatalf("GIT_SSH_COMMAND entries = %d, want 1: %v", count, merged)
	}
	if envLookup(t, merged, "PATH") != "/usr/bin" {
		t.Fatalf("unrelated environment lost: %v", merged)
	}
}

// TestCredentialSensitiveValuesCoverPrivateKeyLines pins the defense-in-depth
// redaction input for SSH: every non-empty key line is a sensitive value, so a
// git/ssh diagnostic that echoes a key body line is dropped from the summary.
func TestCredentialSensitiveValuesCoverPrivateKeyLines(t *testing.T) {
	privateKey, knownHosts := sshTestMaterial(t)
	credential := &RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts}
	values := credentialSensitiveValues(credential)
	lines := strings.Split(strings.TrimSpace(privateKey), "\n")
	mid := lines[len(lines)/2]
	found := false
	for _, value := range values {
		if value == mid {
			found = true
		}
	}
	if !found {
		t.Fatalf("sensitive values do not include a key body line: %v", values)
	}
	if strings.Contains(strings.Join(values, "\n"), knownHosts) {
		t.Fatal("known_hosts content should not be treated as a secret")
	}
}

// fakeSSHProgram is compiled into a fake `ssh` executable by the integration
// test. It parses the arguments git passes (the -i key path, the -o options, the
// host and the remote command), verifies that the credential files exist with
// the expected content, records the evidence as JSON, and then serves the git
// protocol from a local bare repository with the real git-upload-pack — the same
// contract a real SSH remote implements. A "# simulate-clone-failure" line in the
// known_hosts file makes it fail while printing credential-looking diagnostics,
// which exercises the clone failure redaction.
const fakeSSHProgram = `package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const logPath = __LOG__
const bareRepo = __BARE__
const expectedKey = __EXPECTED_KEY__
const expectedKnownHosts = __EXPECTED_HOSTS__

func main() {
	args := os.Args[1:]
	keyPath, knownHostsPath := "", ""
	strict, identities, batch := false, false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-i":
			if i+1 < len(args) {
				keyPath = args[i+1]
				i++
			}
		case "-o":
			if i+1 < len(args) {
				option := args[i+1]
				i++
				switch {
				case option == "StrictHostKeyChecking=yes":
					strict = true
				case option == "IdentitiesOnly=yes":
					identities = true
				case option == "BatchMode=yes":
					batch = true
				case strings.HasPrefix(option, "UserKnownHostsFile="):
					knownHostsPath = strings.TrimPrefix(option, "UserKnownHostsFile=")
				}
			}
		case "-p":
			i++
		}
	}
	host, command := "", ""
	if len(args) >= 2 {
		host = args[len(args)-2]
		command = args[len(args)-1]
	}
	keyData, keyErr := os.ReadFile(keyPath)
	knownData, knownErr := os.ReadFile(knownHostsPath)
	report := fmt.Sprintf("{\"key_path\":%q,\"known_hosts_path\":%q,\"key_matches\":%t,\"known_hosts_matches\":%t,\"key_mode\":%q,\"known_hosts_mode\":%q,\"credential_dir_mode\":%q,\"host\":%q,\"command\":%q,\"strict_host_key_checking\":%t,\"identities_only\":%t,\"batch_mode\":%t,\"terminal_prompt\":%q,\"ssh_variant\":%q}\n",
		keyPath, knownHostsPath,
		keyErr == nil && string(keyData) == expectedKey,
		knownErr == nil && string(knownData) == expectedKnownHosts,
		fileMode(keyPath), fileMode(knownHostsPath), fileMode(filepath.Dir(keyPath)),
		host, command, strict, identities, batch,
		os.Getenv("GIT_TERMINAL_PROMPT"), os.Getenv("GIT_SSH_VARIANT"))
	_ = os.WriteFile(logPath, []byte(report), 0o600)
	if strings.Contains(string(knownData), "simulate-clone-failure") {
		cleanKey := strings.TrimSpace(expectedKey)
		lines := strings.Split(cleanKey, "\n")
		fmt.Fprintf(os.Stderr, "fake-ssh: identity file %s rejected\n", keyPath)
		fmt.Fprintf(os.Stderr, "fake-ssh: key material %s\n", lines[len(lines)/2])
		fmt.Fprintf(os.Stderr, "fake-ssh: command %s\n", os.Getenv("GIT_SSH_COMMAND"))
		os.Exit(1)
	}
	cmd := exec.Command("git-upload-pack", bareRepo)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "fake-ssh: git-upload-pack: %v\n", err)
		os.Exit(1)
	}
}

func fileMode(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return info.Mode().Perm().String()
}
`

type fakeSSHEvidence struct {
	KeyPath            string `json:"key_path"`
	KnownHostsPath     string `json:"known_hosts_path"`
	KeyMatches         bool   `json:"key_matches"`
	KnownHostsMatches  bool   `json:"known_hosts_matches"`
	KeyMode            string `json:"key_mode"`
	KnownHostsMode     string `json:"known_hosts_mode"`
	CredentialDirMode  string `json:"credential_dir_mode"`
	Host               string `json:"host"`
	Command            string `json:"command"`
	StrictHostKeyCheck bool   `json:"strict_host_key_checking"`
	IdentitiesOnly     bool   `json:"identities_only"`
	BatchMode          bool   `json:"batch_mode"`
	TerminalPrompt     string `json:"terminal_prompt"`
	SSHVariant         string `json:"ssh_variant"`
}

// buildFakeSSH compiles the fake ssh executable into a prepended PATH directory.
func buildFakeSSH(t *testing.T, bareRepo, privateKey, knownHosts, logPath string) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("the Go toolchain is not in PATH; cannot build the fake ssh helper: %v", err)
	}
	dir := t.TempDir()
	program := strings.NewReplacer(
		"__LOG__", strconv.Quote(logPath),
		"__BARE__", strconv.Quote(bareRepo),
		"__EXPECTED_KEY__", strconv.Quote(privateKey),
		"__EXPECTED_HOSTS__", strconv.Quote(knownHosts),
	).Replace(fakeSSHProgram)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	// A minimal module keeps the build independent of the workspace module and
	// of GOPROXY (the helper imports only the standard library).
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module aegisflow-fake-ssh\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "ssh"
	if runtime.GOOS == "windows" {
		name = "ssh.exe"
	}
	build := exec.Command("go", "build", "-o", name, ".")
	build.Dir = dir
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake ssh: %v: %s", err, out)
	}
	return dir
}

// useFakeSSH points the production clone path at the fake ssh helper for one
// test. A package variable (not PATH shadowing) is used because Git for Windows
// prepends its own bin directories to PATH, so a test directory cannot reliably
// override the bundled ssh there. The production default stays "ssh".
func useFakeSSH(t *testing.T, dir string) {
	t.Helper()
	name := "ssh"
	if runtime.GOOS == "windows" {
		name = "ssh.exe"
	}
	previous := sshExecutable
	sshExecutable = filepath.Join(dir, name)
	t.Cleanup(func() { sshExecutable = previous })
}

func readFakeSSHEvidence(t *testing.T, path string) fakeSSHEvidence {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fake ssh evidence missing: %v", err)
	}
	var evidence fakeSSHEvidence
	if err := json.Unmarshal(data, &evidence); err != nil {
		t.Fatalf("fake ssh evidence invalid: %v: %s", err, data)
	}
	return evidence
}

// TestSSHCloneInjectsDeployKey is the batch-4 acceptance test for SSH cloning:
// a real `git clone --depth 1` talks to a fake ssh (through GIT_SSH_COMMAND)
// that validates the key/known_hosts files and options the worker prepared, and
// serves a real local bare repository with git-upload-pack. The cloned content
// proves the checkout succeeded, the evidence proves the files were actually used
// by git, and the cleanup assertions prove the private directory is removed.
func TestSSHCloneInjectsDeployKey(t *testing.T) {
	requireGit(t)
	source := gitRepoWithFile(t, "marker.txt", "from-ssh-repository")
	parent := t.TempDir()
	runGit(t, parent, "clone", "-q", "--bare", source, "app.git")
	bareRepo := filepath.Join(parent, "app.git")
	privateKey, knownHosts := sshTestMaterial(t)
	logPath := filepath.Join(t.TempDir(), "fake-ssh-evidence.json")
	fakeDir := buildFakeSSH(t, bareRepo, privateKey, knownHosts, logPath)
	useFakeSSH(t, fakeDir)

	for _, testCase := range []struct {
		name    string
		sshURL  string
		host    string
		command string
	}{
		{name: "ssh scheme with port", sshURL: "ssh://git@git.example.invalid:2222/team/app.git", host: "git@git.example.invalid", command: "git-upload-pack"},
		{name: "scp like", sshURL: "git@git.example.invalid:team/app.git", host: "git@git.example.invalid", command: "git-upload-pack"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// Stop the remote command check from depending on the URL path shape:
			// both transports must invoke git-upload-pack on the remote.
			work := t.TempDir()
			service := (&Service{}).WithSource(true, false)
			credential := &RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts, RepoURL: testCase.sshURL}
			if err := service.cloneRepositoryWithCredential(context.Background(), testCase.sshURL, "", work, credential); err != nil {
				t.Fatalf("ssh clone: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(work, "repo", "marker.txt"))
			if err != nil || string(data) != "from-ssh-repository" {
				t.Fatalf("cloned content = %q err=%v", data, err)
			}
			evidence := readFakeSSHEvidence(t, logPath)
			if !evidence.KeyMatches {
				t.Fatalf("git used a key file whose content differs from the stored credential: %+v", evidence)
			}
			if !evidence.KnownHostsMatches {
				t.Fatalf("git used a known_hosts file whose content differs from the stored credential: %+v", evidence)
			}
			if evidence.Host != testCase.host {
				t.Fatalf("fake ssh host = %q, want %q", evidence.Host, testCase.host)
			}
			if !strings.Contains(evidence.Command, testCase.command) {
				t.Fatalf("remote command = %q, want %q", evidence.Command, testCase.command)
			}
			if !evidence.StrictHostKeyCheck || !evidence.IdentitiesOnly || !evidence.BatchMode {
				t.Fatalf("ssh options not enforced: %+v", evidence)
			}
			if evidence.TerminalPrompt != "0" || evidence.SSHVariant != "ssh" {
				t.Fatalf("ssh environment not enforced: %+v", evidence)
			}
			credentialDir := filepath.Join(work, sshCredentialDirName)
			if !strings.HasPrefix(filepath.ToSlash(evidence.KeyPath), filepath.ToSlash(credentialDir)) {
				t.Fatalf("key path %q is not inside the build workspace credential dir %q", evidence.KeyPath, credentialDir)
			}
			if !strings.HasPrefix(filepath.ToSlash(evidence.KnownHostsPath), filepath.ToSlash(credentialDir)) {
				t.Fatalf("known_hosts path %q is not inside the build workspace credential dir %q", evidence.KnownHostsPath, credentialDir)
			}
			if runtime.GOOS != "windows" {
				if evidence.KeyMode != "-rw-------" || evidence.KnownHostsMode != "-rw-------" || evidence.CredentialDirMode != "drwx------" {
					t.Fatalf("credential file modes = key=%q hosts=%q dir=%q", evidence.KeyMode, evidence.KnownHostsMode, evidence.CredentialDirMode)
				}
			}
			// On success the credential directory is removed after the clone.
			if _, err := os.Stat(credentialDir); !os.IsNotExist(err) {
				t.Fatalf("credential directory survived a successful clone: %v", err)
			}
		})
	}
}

// TestSSHCloneFailureRedactsKeyMaterial proves a failing clone never persists the
// private key, the known_hosts path or the private-key path: the fake ssh prints
// all of them on stderr, and the summarized error must redact or drop them. The
// temporary credential directory is still removed (defer cleanup on failure).
func TestSSHCloneFailureRedactsKeyMaterial(t *testing.T) {
	requireGit(t)
	source := gitRepoWithFile(t, "marker.txt", "content")
	parent := t.TempDir()
	runGit(t, parent, "clone", "-q", "--bare", source, "app.git")
	bareRepo := filepath.Join(parent, "app.git")
	privateKey, knownHosts := sshTestMaterial(t)
	knownHosts += "# simulate-clone-failure\n"
	logPath := filepath.Join(t.TempDir(), "fake-ssh-evidence.json")
	fakeDir := buildFakeSSH(t, bareRepo, privateKey, knownHosts, logPath)
	useFakeSSH(t, fakeDir)

	work := t.TempDir()
	sshURL := "ssh://git@git.example.invalid/team/app.git"
	service := (&Service{}).WithSource(true, false)
	credential := &RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts, RepoURL: sshURL}
	err := service.cloneRepositoryWithCredential(context.Background(), sshURL, "", work, credential)
	if err == nil {
		t.Fatal("failing fake ssh still produced a successful clone")
	}
	evidence := readFakeSSHEvidence(t, logPath)
	lines := strings.Split(strings.TrimSpace(privateKey), "\n")
	keyBodyLine := lines[len(lines)/2]
	message := err.Error()
	for _, forbidden := range []string{privateKey, keyBodyLine, evidence.KeyPath, evidence.KnownHostsPath, "PRIVATE KEY"} {
		if forbidden != "" && strings.Contains(message, forbidden) {
			t.Fatalf("clone failure leaked credential material %q: %s", forbidden, message)
		}
	}
	// The failure is still diagnosable: the fake ssh error line is kept (with
	// the redacted values replaced).
	if !strings.Contains(message, "identity file") && !strings.Contains(message, "[redacted]") && !strings.Contains(message, "no output") {
		t.Fatalf("clone failure summary lost its diagnostic text: %s", message)
	}
	if _, statErr := os.Stat(filepath.Join(work, sshCredentialDirName)); !os.IsNotExist(statErr) {
		t.Fatalf("credential directory survived a failed clone: %v", statErr)
	}
}

// TestSSHCloneKindMismatchFailsClosed pins the worker-level guard for a credential
// whose kind does not match the repository transport: the clone function refuses
// before starting any network operation, so a stored SSH key can never be handed
// to an https remote (or vice versa).
func TestSSHCloneKindMismatchFailsClosed(t *testing.T) {
	privateKey, knownHosts := sshTestMaterial(t)
	service := (&Service{}).WithSource(true, false)
	cases := []struct {
		name       string
		repoURL    string
		credential *RepoCredential
	}{
		{"ssh key for https", "https://git.example.com/team/app.git", &RepoCredential{Kind: credentialKindSSHKey, PrivateKey: privateKey, KnownHosts: knownHosts, RepoURL: "https://git.example.com/team/app.git"}},
		{"https token for scp", "git@git.example.com:team/app.git", &RepoCredential{Kind: credentialKindHTTPSToken, Token: "token-value", RepoURL: "git@git.example.com:team/app.git"}},
		{"https token for ssh url", "ssh://git@git.example.com/team/app.git", &RepoCredential{Kind: credentialKindHTTPSToken, Token: "token-value", RepoURL: "ssh://git@git.example.com/team/app.git"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := service.cloneRepositoryWithCredential(context.Background(), testCase.repoURL, "", t.TempDir(), testCase.credential)
			if !errors.Is(err, ErrRepoCredentialTransportMismatch) {
				t.Fatalf("error = %v, want the transport mismatch", err)
			}
			if strings.Contains(err.Error(), "token-value") || strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Fatalf("mismatch error leaked credential material: %v", err)
			}
		})
	}
}

// TestCloneRejectsSSHPasswordURL covers the defense-in-depth URL check: an
// ssh:// URL with an embedded password is rejected before any credential is
// prepared (the project validator rejects it at write time too).
func TestCloneRejectsSSHPasswordURL(t *testing.T) {
	service := (&Service{}).WithSource(true, false)
	err := service.cloneRepository(context.Background(), "ssh://git:secret@git.example.com/team/app.git", "", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "must not embed credentials") {
		t.Fatalf("ssh password URL accepted: %v", err)
	}
}
