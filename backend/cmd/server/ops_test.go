package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRealProcessLifecycle is the P1 operational acceptance: it builds the
// real server binary, starts it against real PostgreSQL and Redis, verifies
// readiness, logs in, terminates it with the OS termination signal, requires a
// clean exit, restarts it, and proves the session and project data survive.
// It skips without AEGIS_OPS_DATABASE_URL/AEGIS_OPS_REDIS_URL; a skip is not
// an acceptance pass.
func TestRealProcessLifecycle(t *testing.T) {
	databaseURL := os.Getenv("AEGIS_OPS_DATABASE_URL")
	redisURL := os.Getenv("AEGIS_OPS_REDIS_URL")
	if databaseURL == "" || redisURL == "" {
		t.Skip("real process acceptance skipped: set AEGIS_OPS_DATABASE_URL and AEGIS_OPS_REDIS_URL")
	}
	const (
		origin   = "http://ops.aegisflow.test"
		username = "ops-admin"
		password = "Ops-admin-password-2026"
	)
	// One secret for both processes: persistence across restarts requires it.
	const jwtSecret = "ops-acceptance-secret-at-least-32-bytes"
	bin := buildServer(t)

	first := startServer(t, bin, databaseURL, redisURL, jwtSecret, origin)
	waitReady(t, first)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	var login struct {
		Data struct {
			AccessToken string `json:"accessToken"`
			User        struct {
				Username string `json:"username"`
			} `json:"user"`
		} `json:"data"`
	}
	loginBody := fmt.Sprintf(`{"username":%q,"password":%q,"remember":true}`, username, password)
	postJSON(t, client, origin, first.baseURL+"/api/v1/auth/login", loginBody, "", &login)
	if login.Data.AccessToken == "" || login.Data.User.Username != username {
		t.Fatalf("login payload: %+v", login.Data)
	}
	me := getJSON(t, client, origin, first.baseURL+"/api/v1/auth/me", login.Data.AccessToken)
	if !strings.Contains(me, username) {
		t.Fatalf("me after login: %s", me)
	}
	// Seed a project before shutdown.
	projectName := fmt.Sprintf("ops-project-%d", time.Now().UnixNano())
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	projectBody := fmt.Sprintf(`{"name":%q,"repoUrl":"https://github.com/example/ops.git","defaultBranch":"main"}`, projectName)
	postJSON(t, client, origin, first.baseURL+"/api/v1/projects", projectBody, login.Data.AccessToken, &created)
	if created.Data.ID == "" {
		t.Fatal("project create returned no id")
	}

	stopGracefully(t, first)

	second := startServer(t, bin, databaseURL, redisURL, jwtSecret, origin)
	waitReady(t, second)
	// The access token, refresh cookie and project data all survive restart.
	me = getJSON(t, client, origin, second.baseURL+"/api/v1/auth/me", login.Data.AccessToken)
	if !strings.Contains(me, username) {
		t.Fatalf("access token lost after restart: %s", me)
	}
	var refreshed struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	postJSON(t, client, origin, second.baseURL+"/api/v1/auth/refresh", "{}", "", &refreshed)
	if refreshed.Data.AccessToken == "" {
		t.Fatal("refresh cookie lost after restart")
	}
	// Read the project itself instead of scanning a page of the shared list: an
	// ops database may be reused across runs (backend/README documents that),
	// and after enough runs the new project sorts past the first page. The list
	// endpoint's pagination has its own coverage; this test owns process
	// lifecycle, so it asserts the row survived the restart, not page position.
	detail := getJSON(t, client, origin, second.baseURL+"/api/v1/projects/"+created.Data.ID, login.Data.AccessToken)
	if !strings.Contains(detail, projectName) {
		t.Fatalf("project lost after restart: %s", detail)
	}
	stopGracefully(t, second)
}

func buildServer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "aegis-server-ops")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build server binary: %v\n%s", err, out)
	}
	return bin
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type serverProcess struct {
	cmd     *exec.Cmd
	logs    *syncBuffer
	baseURL string
}

func startServer(t *testing.T, bin, databaseURL, redisURL, jwtSecret, origin string) *serverProcess {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"AEGIS_HTTP_ADDR=127.0.0.1:0",
		"AEGIS_DATABASE_URL="+databaseURL,
		"AEGIS_REDIS_URL="+redisURL,
		// A fresh namespace per run keeps repeated local acceptances from
		// sharing the login rate-limit window.
		"AEGIS_REDIS_NAMESPACE=ops-"+hexSuffix(),
		"AEGIS_JWT_SECRET="+jwtSecret,
		"AEGIS_BOOTSTRAP_USERNAME=ops-admin",
		"AEGIS_BOOTSTRAP_PASSWORD=Ops-admin-password-2026",
		"AEGIS_COOKIE_SECURE=false",
		"AEGIS_ALLOWED_ORIGINS="+origin,
		// The server has no sandbox default; the acceptance process exercises
		// the developer path explicitly.
		"AEGIS_BUILD_SANDBOX=none",
		"GIN_MODE=release",
	)
	cmd.SysProcAttr = procAttr()
	logs := &syncBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	p := &serverProcess{cmd: cmd, logs: logs}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	// The listener binds port 0; the startup log reports the real address.
	deadline := time.Now().Add(15 * time.Second)
	for {
		line := ""
		for _, candidate := range strings.Split(logs.String(), "\n") {
			if strings.Contains(candidate, "server listening") {
				line = candidate
			}
		}
		if line != "" {
			var record struct {
				Address string `json:"address"`
			}
			if err := json.Unmarshal([]byte(line), &record); err == nil && record.Address != "" && !strings.HasSuffix(record.Address, ":0") {
				p.baseURL = "http://" + record.Address
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not log its address; output:\n%s", logs.String())
		}
		if cmd.ProcessState != nil {
			t.Fatalf("server exited during startup (%v); output:\n%s", cmd.ProcessState, logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitReady(t *testing.T, p *serverProcess) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(p.baseURL + "/readyz")
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never became ready; output:\n%s", p.logs.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func stopGracefully(t *testing.T, p *serverProcess) {
	t.Helper()
	start := time.Now()
	if err := terminate(p.cmd); err != nil {
		t.Fatalf("send termination signal: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server did not exit cleanly: %v; output:\n%s", err, tail(p.logs.String()))
		}
		if elapsed := time.Since(start); elapsed > 15*time.Second {
			t.Fatalf("shutdown took %s", elapsed)
		}
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Fatalf("graceful shutdown timed out; output:\n%s", tail(p.logs.String()))
	}
}

func tail(log string) string {
	if len(log) > 4000 {
		return log[len(log)-4000:]
	}
	return log
}

func hexSuffix() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "fixed"
	}
	return hex.EncodeToString(b[:])
}

func postJSON(t *testing.T, client *http.Client, origin, url, body, token string, out any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST %s: %d %s", url, resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("POST %s payload: %v (%s)", url, err, data)
	}
}

func getJSON(t *testing.T, client *http.Client, origin, url, token string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", url, resp.StatusCode, data)
	}
	return string(data)
}

// envWith replaces the given keys in the current environment. The child must
// still inherit Windows system variables for exec to work.
func envWith(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrides[key]; replaced {
			continue
		}
		env = append(env, kv)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	// The server has no sandbox default, so the wiring tests opt into the
	// developer path unless they are testing another mode.
	if _, ok := overrides["AEGIS_BUILD_SANDBOX"]; !ok {
		env = append(env, "AEGIS_BUILD_SANDBOX=none")
	}
	return env
}

// TestArtifactStorageStartupWiring proves the cmd/server wiring of the batch H3
// artifact storage: with AEGIS_ARTIFACT_DIR unset the process logs the feature as
// disabled and keeps the previous behavior; a configured directory is created and
// the feature reported enabled; a path that is not a usable directory fails
// startup without echoing the configured value. The process is then expected to
// exit for the deliberately unreachable database, which is why the test only
// inspects the startup log lines written before the connection attempt.
func TestArtifactStorageStartupWiring(t *testing.T) {
	bin := buildServer(t)
	dummy := func(overrides map[string]string) []string {
		base := map[string]string{
			"AEGIS_DATABASE_URL": "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
			"AEGIS_REDIS_URL":    "redis://127.0.0.1:1/0",
			"AEGIS_JWT_SECRET":   strings.Repeat("s", 32),
		}
		for key, value := range overrides {
			base[key] = value
		}
		return envWith(base)
	}
	run := func(env []string) string {
		cmd := exec.Command(bin)
		cmd.Env = env
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		if err := cmd.Run(); err == nil {
			t.Fatal("server started against an unreachable database")
		}
		return output.String()
	}

	// Unset: artifacts are disabled (the pre-H3 behavior).
	out := run(dummy(map[string]string{"AEGIS_ARTIFACT_DIR": ""}))
	if !strings.Contains(out, "build artifact storage disabled") {
		t.Fatalf("startup output does not report disabled artifact storage: %s", out)
	}

	// Configured: a missing directory is created and the feature is enabled.
	root := filepath.Join(t.TempDir(), "artifacts-nested")
	out = run(dummy(map[string]string{"AEGIS_ARTIFACT_DIR": root}))
	if !strings.Contains(out, "build artifact storage enabled") {
		t.Fatalf("startup output does not report enabled artifact storage: %s", out)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("configured artifact root was not created: %v", err)
	}

	// Invalid: a regular file fails startup, names the switch and never echoes
	// the configured path.
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	out = run(dummy(map[string]string{"AEGIS_ARTIFACT_DIR": file}))
	if !strings.Contains(out, "AEGIS_ARTIFACT_DIR") {
		t.Fatalf("invalid artifact root output does not name the switch: %s", out)
	}
	if strings.Contains(out, file) {
		t.Fatalf("invalid artifact root output echoes the configured path: %s", out)
	}
}

// TestS3ArtifactStorageStartupWiring proves the enhancement-batch-5 backend
// switch is wired into cmd/server: a valid s3 configuration logs the enabled S3
// backend without requiring a local directory, while a missing S3 variable or a
// stale local directory fails startup before the unreachable database is even
// touched and never echoes a credential. Only the startup lines written before
// the connection attempt are inspected, because the process then exits for the
// deliberately unreachable database/Redis.
func TestS3ArtifactStorageStartupWiring(t *testing.T) {
	bin := buildServer(t)
	run := func(overrides map[string]string) string {
		base := map[string]string{
			"AEGIS_DATABASE_URL":           "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
			"AEGIS_REDIS_URL":              "redis://127.0.0.1:1/0",
			"AEGIS_JWT_SECRET":             strings.Repeat("s", 32),
			"AEGIS_ARTIFACT_DIR":           "",
			"AEGIS_ARTIFACT_STORAGE":       "s3",
			"AEGIS_ARTIFACT_S3_ENDPOINT":   "http://127.0.0.1:9000",
			"AEGIS_ARTIFACT_S3_BUCKET":     "aegis-artifacts",
			"AEGIS_ARTIFACT_S3_ACCESS_KEY": "access-key-do-not-echo",
			"AEGIS_ARTIFACT_S3_SECRET_KEY": "secret-key-do-not-echo",
		}
		for key, value := range overrides {
			base[key] = value
		}
		cmd := exec.Command(bin)
		cmd.Env = envWith(base)
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		_ = cmd.Run() // the process is expected to exit for the unreachable database
		return output.String()
	}

	// A complete s3 configuration enables the feature and logs the backend; no
	// local directory exists or is created.
	out := run(nil)
	if !strings.Contains(out, "build artifact storage enabled") || !strings.Contains(out, `"backend":"s3"`) || !strings.Contains(out, `"bucket":"aegis-artifacts"`) {
		t.Fatalf("startup output does not report the s3 artifact backend: %s", out)
	}
	if strings.Contains(out, "access-key-do-not-echo") || strings.Contains(out, "secret-key-do-not-echo") {
		t.Fatalf("startup output leaked an artifact credential: %s", out)
	}

	// Missing required values and a stale local directory fail startup; the
	// failure names the variable and never echoes a credential.
	for _, tc := range []struct{ key, value, want string }{
		{"AEGIS_ARTIFACT_S3_BUCKET", "", "AEGIS_ARTIFACT_S3_BUCKET"},
		{"AEGIS_ARTIFACT_S3_ENDPOINT", "", "AEGIS_ARTIFACT_S3_ENDPOINT"},
		{"AEGIS_ARTIFACT_S3_SECRET_KEY", "", "AEGIS_ARTIFACT_S3_SECRET_KEY"},
		{"AEGIS_ARTIFACT_DIR", t.TempDir(), "AEGIS_ARTIFACT_DIR"},
		{"AEGIS_ARTIFACT_STORAGE", "minio", "AEGIS_ARTIFACT_STORAGE"},
		{"AEGIS_ARTIFACT_S3_BUCKET", "Bad_Bucket", "AEGIS_ARTIFACT_S3_BUCKET"},
	} {
		out := run(map[string]string{tc.key: tc.value})
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%s invalid: startup output does not name the switch: %s", tc.key, out)
		}
		if strings.Contains(out, "access-key-do-not-echo") || strings.Contains(out, "secret-key-do-not-echo") {
			t.Fatalf("%s invalid: startup output leaked an artifact credential: %s", tc.key, out)
		}
	}
}

// TestBuildWorkersStartupWiring proves cmd/server validates
// AEGIS_BUILD_WORKERS before it touches any dependency and reports the
// configured concurrency in its startup log: an invalid value fails closed and
// names the switch, a valid one is logged. The process then exits for the
// deliberately unreachable database, which is why only the lines written before
// the connection attempt are inspected.
func TestBuildWorkersStartupWiring(t *testing.T) {
	bin := buildServer(t)
	run := func(workers string) string {
		cmd := exec.Command(bin)
		cmd.Env = envWith(map[string]string{
			"AEGIS_DATABASE_URL":  "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
			"AEGIS_REDIS_URL":     "redis://127.0.0.1:1/0",
			"AEGIS_JWT_SECRET":    strings.Repeat("s", 32),
			"AEGIS_BUILD_WORKERS": workers,
		})
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		if err := cmd.Run(); err == nil {
			t.Fatal("server started against an unreachable database")
		}
		return output.String()
	}

	out := run("3")
	if !strings.Contains(out, "build workers configured") || !strings.Contains(out, `"workers":3`) {
		t.Fatalf("startup output does not report the configured build workers: %s", out)
	}
	out = run("17")
	if !strings.Contains(out, "AEGIS_BUILD_WORKERS") {
		t.Fatalf("invalid build worker count output does not name the switch: %s", out)
	}
}

// TestBuildCacheStartupWiring proves the cmd/server wiring of the batch-2 build
// cache: with AEGIS_BUILD_CACHE_DIR unset the process logs the feature as
// disabled; a configured directory is created (0700) and reported enabled; a
// path that is not a usable directory fails startup without echoing the
// configured value. The process then exits for the deliberately unreachable
// database, so only the startup lines written before the connection attempt are
// inspected.
func TestBuildCacheStartupWiring(t *testing.T) {
	bin := buildServer(t)
	dummy := func(overrides map[string]string) []string {
		base := map[string]string{
			"AEGIS_DATABASE_URL": "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
			"AEGIS_REDIS_URL":    "redis://127.0.0.1:1/0",
			"AEGIS_JWT_SECRET":   strings.Repeat("s", 32),
		}
		for key, value := range overrides {
			base[key] = value
		}
		return envWith(base)
	}
	run := func(env []string) string {
		cmd := exec.Command(bin)
		cmd.Env = env
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		if err := cmd.Run(); err == nil {
			t.Fatal("server started against an unreachable database")
		}
		return output.String()
	}

	out := run(dummy(map[string]string{"AEGIS_BUILD_CACHE_DIR": ""}))
	if !strings.Contains(out, "build cache disabled") {
		t.Fatalf("startup output does not report disabled build cache: %s", out)
	}

	root := filepath.Join(t.TempDir(), "cache-nested")
	out = run(dummy(map[string]string{"AEGIS_BUILD_CACHE_DIR": root}))
	if !strings.Contains(out, "build cache enabled") {
		t.Fatalf("startup output does not report enabled build cache: %s", out)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("configured cache root was not created: %v", err)
	}

	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	out = run(dummy(map[string]string{"AEGIS_BUILD_CACHE_DIR": file}))
	if !strings.Contains(out, "AEGIS_BUILD_CACHE_DIR") {
		t.Fatalf("invalid cache root output does not name the switch: %s", out)
	}
	if strings.Contains(out, file) {
		t.Fatalf("invalid cache root output echoes the configured path: %s", out)
	}
}

// TestUnsupportedBuildSandboxFailsClosed proves the process refuses to start
// when an isolation mode that is not implemented is requested. Accepting it
// would let an operator believe builds are isolated when they are not.
func TestUnsupportedBuildSandboxFailsClosed(t *testing.T) {
	bin := buildServer(t)
	cmd := exec.Command(bin)
	cmd.Env = envWith(map[string]string{
		"AEGIS_BUILD_SANDBOX": "user",
		"AEGIS_DATABASE_URL":  "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
		"AEGIS_REDIS_URL":     "redis://127.0.0.1:1/0",
		"AEGIS_JWT_SECRET":    strings.Repeat("s", 32),
	})
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err == nil {
		t.Fatal("server started with an unimplemented build sandbox mode")
	}
	if !strings.Contains(output.String(), "AEGIS_BUILD_SANDBOX") {
		t.Fatalf("startup output does not name the switch: %s", output.String())
	}
}

// TestContainerSandboxRequiresRuntime proves the container mode fails closed
// when no usable runtime is reachable, instead of silently running commands as
// the service account.
func TestContainerSandboxRequiresRuntime(t *testing.T) {
	bin := buildServer(t)
	cmd := exec.Command(bin)
	cmd.Env = envWith(map[string]string{
		"AEGIS_BUILD_SANDBOX": "container",
		"AEGIS_DATABASE_URL":  "postgres://user:pass@127.0.0.1:1/aegis?sslmode=disable",
		"AEGIS_REDIS_URL":     "redis://127.0.0.1:1/0",
		"AEGIS_JWT_SECRET":    strings.Repeat("s", 32),
		// An empty PATH hides docker from the startup probe.
		"PATH": "",
	})
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err == nil {
		t.Fatal("server started with container sandbox and no runtime")
	}
	if !strings.Contains(output.String(), "docker") {
		t.Fatalf("startup output does not explain the missing runtime: %s", output.String())
	}
}
