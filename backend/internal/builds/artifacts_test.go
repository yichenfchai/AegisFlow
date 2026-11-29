package builds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yichenfchai/AegisFlow/backend/internal/projects"
)

// artifactTestService returns a service with artifact storage wired to a fresh
// temporary root; the caller owns project creation through the returned registry
// (s.projects), whose artifact-path configuration is enabled.
func artifactTestService(t *testing.T, maxBytes int64, maxFiles int) (*Service, string) {
	t.Helper()
	s, registry := testService(t)
	root := t.TempDir()
	s.WithArtifacts(root, maxBytes, maxFiles)
	registry.WithArtifactPathsEnabled(true)
	return s, root
}

// createArtifactProject registers a project with a build command and the given
// artifact globs.
func createArtifactProject(t *testing.T, s *Service, name, command string, paths []string) *projects.Project {
	t.Helper()
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{
		Name:          name,
		BuildCommand:  command,
		DefaultBranch: "main",
		ArtifactPaths: paths,
	})
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// writeArtifactWorkspaceFile creates root/rel (parents included) with content and
// returns its host path.
func writeArtifactWorkspaceFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return target
}

// createDirLink creates link pointing at the target directory. Ordinary Windows
// accounts cannot create symbolic links, so a directory junction (no extra
// privilege required) is used as the fallback there: both are reparse points a
// hostile build could create and both must be rejected by the matcher. Returns
// false when the OS refuses to create either form.
func createDirLink(t *testing.T, link, target string) bool {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return true
	} else {
		t.Logf("os.Symlink directory link skipped: %v", err)
	}
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err == nil {
			return true
		} else {
			t.Logf("mklink /J directory link skipped: %v (%s)", err, out)
		}
	}
	return false
}

func sha256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// TestMatchArtifactsSecurityAndDedup covers the workspace matcher used by the
// worker: multiple patterns are merged, a file matched twice is collected once,
// only regular files are candidates (symlinks are skipped even when they point
// at a regular file), and results are ordered by relative path.
func TestMatchArtifactsSecurityAndDedup(t *testing.T) {
	root := t.TempDir()
	writeArtifactWorkspaceFile(t, root, "out/report.txt", "hello-artifact")
	writeArtifactWorkspaceFile(t, root, "out/nested/data.bin", strings.Repeat("x", 256))
	writeArtifactWorkspaceFile(t, root, "dist/app.zip", "zip")
	writeArtifactWorkspaceFile(t, root, "empty.txt", "")
	writeArtifactWorkspaceFile(t, root, "README.md", "readme")

	// A symlink to a regular file and a symlink to a directory: neither may be
	// followed or collected. On Windows creating symlinks usually needs extra
	// privileges; the case is skipped there when the OS refuses.
	symlinkCreated := true
	if err := os.Symlink(filepath.Join(root, "out", "report.txt"), filepath.Join(root, "link.txt")); err != nil {
		symlinkCreated = false
		t.Logf("symlink-to-file case skipped: %v", err)
	}
	symlinkDirCreated := createDirLink(t, filepath.Join(root, "outlink"), filepath.Join(root, "out"))

	candidates, err := matchArtifacts(root, []string{"out/**", "out/*.txt", "**/*.txt", "dist/*.zip", "outlink/**", "link.txt"})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		got = append(got, candidate.rel)
	}
	// Byte order: uppercase before lowercase. "**/*.txt" does not match
	// "README.md", so only the four txt/zip files below match; the duplicate
	// matches from "out/**", "out/*.txt" and "**/*.txt" collapse into one entry.
	want := []string{"dist/app.zip", "empty.txt", "out/nested/data.bin", "out/report.txt"}
	if len(got) != len(want) {
		t.Fatalf("matches = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("matches[%d] = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}
	if symlinkCreated {
		for _, candidate := range candidates {
			if candidate.rel == "link.txt" {
				t.Fatal("symlink to a regular file was collected")
			}
		}
	}
	if symlinkDirCreated {
		for _, candidate := range candidates {
			if strings.HasPrefix(candidate.rel, "outlink/") {
				t.Fatalf("symlinked directory was traversed: %q", candidate.rel)
			}
		}
	}

	// An empty match set is not an error: the build stays successful with no
	// artifacts.
	empty, err := matchArtifacts(root, []string{"does-not-exist/**"})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty match = %v err=%v", empty, err)
	}
}

// TestMatchArtifactsNeverEscapesWorkspace proves the matcher cannot leave root:
// parent-directory and absolute patterns either fail or match nothing, and no
// candidate path resolves outside the workspace.
func TestMatchArtifactsNeverEscapesWorkspace(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeArtifactWorkspaceFile(t, base, "outside.txt", "outside")
	for _, pattern := range []string{"../outside.txt", "../../**", "/etc/passwd", "C:/Windows/**", "**/../../outside.txt"} {
		candidates, err := matchArtifacts(root, []string{pattern})
		if err == nil && len(candidates) != 0 {
			t.Fatalf("pattern %q escaped the workspace: %+v", pattern, candidates)
		}
		for _, candidate := range candidates {
			abs, absErr := filepath.Abs(candidate.abs)
			if absErr != nil {
				t.Fatal(absErr)
			}
			rel, relErr := filepath.Rel(root, abs)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("pattern %q matched outside the workspace: %q", pattern, abs)
			}
		}
	}
}

// TestMatchArtifactsRejectsLinkedPrefix is the regression for the doublestar
// no-follow caveat: a literal path component before the first wildcard is
// resolved with Stat, so a pattern such as out/** where out is a symlink or
// Windows junction would read host files outside the workspace. The matcher's
// own component check must reject those matches, explicit paths through the
// link included, and the copy layer must refuse them even if a match slipped
// through.
func TestMatchArtifactsRejectsLinkedPrefix(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeArtifactWorkspaceFile(t, outside, "secret.txt", "host-secret")
	writeArtifactWorkspaceFile(t, outside, "nested/deep.txt", "deep")
	if !createDirLink(t, filepath.Join(root, "out"), outside) {
		t.Skip("cannot create a symlink or junction on this host")
	}

	candidates, err := matchArtifacts(root, []string{"out/**", "out/*.txt", "out/secret.txt", "out"})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("matches through a linked prefix = %+v", candidates)
	}
	full := New(nil, nil).WithArtifacts(t.TempDir(), 1<<20, 100)
	files, buildDir, err := full.collectArtifacts(root, t.TempDir(), "build-linked", []string{"out/**"})
	if err != nil || len(files) != 0 || buildDir != "" {
		t.Fatalf("collect through a linked prefix = %+v dir=%q err=%v", files, buildDir, err)
	}

	// Defence in depth: even if a candidate bypassed the match, the workspace
	// Root refuses to open a path that resolves outside it.
	workRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer workRoot.Close()
	dest := filepath.Join(t.TempDir(), "build-direct")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := copyArtifact(workRoot, artifactCandidate{rel: "out/secret.txt", abs: filepath.Join(root, "out", "secret.txt"), size: 11}, "build-direct", dest, 1<<20); err == nil {
		t.Fatal("copyArtifact read a file through a link that escapes the workspace")
	}
}

// TestCollectArtifactsLimitsAndStorage covers the per-build byte/file caps
// (including cleanup when a cap trips) and the success shape: content-addressed
// storage names below the build id, 0600 files, correct sizes and SHA-256.
func TestCollectArtifactsLimitsAndStorage(t *testing.T) {
	workspace := t.TempDir()
	writeArtifactWorkspaceFile(t, workspace, "out/small.txt", "small")
	writeArtifactWorkspaceFile(t, workspace, "out/empty.txt", "")

	// File count cap fails before copying, leaving no files behind.
	limitedRoot := t.TempDir()
	limited := New(nil, nil).WithArtifacts(limitedRoot, 1<<20, 1)
	files, _, err := limited.collectArtifacts(workspace, limitedRoot, "build-files", []string{"out/**"})
	if err == nil || !strings.Contains(err.Error(), "file count") {
		t.Fatalf("file limit error = %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("files copied past the file limit: %+v", files)
	}
	if entries, readErr := os.ReadDir(filepath.Join(limitedRoot, "build-files")); readErr == nil && len(entries) != 0 {
		t.Fatalf("artifact directory left %d entries after the file limit failure", len(entries))
	}

	// Byte cap removes the file copied before the cap tripped.
	writeArtifactWorkspaceFile(t, workspace, "out/big.bin", strings.Repeat("b", 100))
	byteRoot := t.TempDir()
	limited = New(nil, nil).WithArtifacts(byteRoot, 16, 100)
	files, _, err = limited.collectArtifacts(workspace, byteRoot, "build-bytes", []string{"out/**"})
	if err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("byte limit error = %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("files returned past the byte limit: %+v", files)
	}
	if entries, readErr := os.ReadDir(filepath.Join(byteRoot, "build-bytes")); readErr == nil && len(entries) != 0 {
		t.Fatalf("artifact directory left %d entries after the byte limit failure", len(entries))
	}

	// Success: all three files are stored under one build directory with a
	// <sha256[:12]>-<base> name, mode 0600, and the SHA-256 of the bytes.
	successRoot := t.TempDir()
	full := New(nil, nil).WithArtifacts(successRoot, 1<<20, 100)
	files, buildDir, err := full.collectArtifacts(workspace, successRoot, "build-ok", []string{"out/**"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("collected %d files, want 3: %+v", len(files), files)
	}
	if filepath.Base(buildDir) != "build-ok" {
		t.Fatalf("build directory = %q", buildDir)
	}
	for _, file := range files {
		if file.size == 0 && file.path != "out/empty.txt" {
			t.Fatalf("only the empty file may have size 0: %+v", file)
		}
		if !strings.HasPrefix(file.storageKey, "build-ok/") {
			t.Fatalf("storage key = %q", file.storageKey)
		}
		if runtime.GOOS != "windows" {
			info, statErr := os.Stat(file.absolutePath)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("artifact file mode = %o, want 0600", info.Mode().Perm())
			}
			buildInfo, statErr := os.Stat(buildDir)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if buildInfo.Mode().Perm() != 0o700 {
				t.Fatalf("artifact build directory mode = %o, want 0700", buildInfo.Mode().Perm())
			}
		}
		content, readErr := os.ReadFile(file.absolutePath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if int64(len(content)) != file.size {
			t.Fatalf("stored size = %d, want %d", len(content), file.size)
		}
		if sha256Hex(string(content)) != file.sha256 {
			t.Fatalf("stored sha256 = %q, want %q", file.sha256, sha256Hex(string(content)))
		}
		if file.name != filepath.Base(filepath.FromSlash(file.path)) {
			t.Fatalf("artifact name = %q for path %q", file.name, file.path)
		}
		if len(file.sha256) != 64 {
			t.Fatalf("sha256 = %q", file.sha256)
		}
	}
	// The empty file has the well-known empty SHA-256 and is a valid artifact.
	for _, file := range files {
		if file.path == "out/empty.txt" {
			if file.size != 0 || file.sha256 != sha256Hex("") {
				t.Fatalf("empty artifact = %+v", file)
			}
		}
	}
}

// TestSanitizeArtifactBase covers the storage-name sanitizer: hostile base names
// cannot introduce path separators or traversal and never become empty.
func TestSanitizeArtifactBase(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"report.txt", "report.txt"},
		{"a b.txt", "a_b.txt"},
		{"报告.txt", "__.txt"},
		{"", "artifact"},
		{".", "artifact"},
		{"..", "artifact"},
		{strings.Repeat("n", 300), strings.Repeat("n", maxArtifactBaseBytes)},
	} {
		if got := sanitizeArtifactBase(tc.name); got != tc.want {
			t.Fatalf("sanitizeArtifactBase(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// artifactCommand is the portable shell command that creates one artifact under
// out/ in the build workspace.
func artifactCommand(content string) string {
	return "mkdir out && echo " + content + "> out/report.txt"
}

// TestWorkerCollectsBuildArtifacts is the end-to-end worker path: a successful
// build copies the matched file, records one row before the succeeded terminal
// state, logs the collection and serves the stored bytes through OpenArtifact.
func TestWorkerCollectsBuildArtifacts(t *testing.T) {
	s, root := artifactTestService(t, DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	startWorker(t, s)
	project := createArtifactProject(t, s, "artifact-collect", artifactCommand("hello-artifact"), []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)

	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("artifacts = %+v", items)
	}
	item := items[0]
	if item.Name != "report.txt" || item.Path != "out/report.txt" {
		t.Fatalf("artifact identity = %+v", item)
	}
	if item.DownloadURL != "/api/v1/builds/"+build.ID+"/artifacts/"+item.ID {
		t.Fatalf("download URL = %q", item.DownloadURL)
	}
	if item.Size <= 0 || len(item.SHA256) != 64 {
		t.Fatalf("artifact size/sha = %+v", item)
	}
	// The row's storage file exists and its bytes match the recorded metadata.
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(item.StorageKey)))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("stored artifact mode = %o", info.Mode().Perm())
		}
	}
	// OpenArtifact streams the stored bytes for a visible project.
	opened, file, err := s.OpenArtifact(context.Background(), testActor, build.ID, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	content := make([]byte, int(item.Size))
	read, readErr := file.Read(content)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(content[:read]), "hello-artifact") {
		t.Fatalf("downloaded content = %q", content[:read])
	}
	if opened.SHA256 != item.SHA256 || opened.Size != item.Size {
		t.Fatalf("opened artifact = %+v", opened)
	}
	// The collection is reported in the build log before the success line.
	text := waitForLog(t, s, build.ID, "collected 1 build artifact(s)")
	if !strings.Contains(text, "build succeeded") {
		t.Fatalf("success line missing: %s", text)
	}
}

// TestWorkerArtifactEmptyMatchSucceeds proves an empty match set keeps the build
// successful and records a system hint instead of failing.
func TestWorkerArtifactEmptyMatchSucceeds(t *testing.T) {
	s, _ := artifactTestService(t, DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	startWorker(t, s)
	project := createArtifactProject(t, s, "artifact-empty", "echo nothing-to-collect", []string{"dist/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 0 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
	waitForLog(t, s, build.ID, "no artifacts matched the configured artifact paths")
}

// TestWorkerArtifactLimitFailsBuild proves a limit breach fails the build (not a
// silent success) and leaves neither files nor rows behind.
func TestWorkerArtifactLimitFailsBuild(t *testing.T) {
	s, root := artifactTestService(t, 8, DefaultArtifactMaxFiles)
	startWorker(t, s)
	project := createArtifactProject(t, s, "artifact-limited", "mkdir out && echo this-is-longer-than-the-cap> out/report.txt", []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusFailed)
	waitForLog(t, s, build.ID, "build artifacts could not be collected")
	if entries, readErr := os.ReadDir(filepath.Join(root, build.ID)); readErr == nil && len(entries) != 0 {
		t.Fatalf("artifact directory left %d entries after the limit failure", len(entries))
	}
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 0 {
		t.Fatalf("artifacts after failure = %+v err=%v", items, err)
	}
}

// TestWorkerArtifactDatabaseFailureCleansFiles proves that when the artifact
// rows cannot commit, the copied files are removed and the build fails instead
// of reporting success with unrecorded output.
func TestWorkerArtifactDatabaseFailureCleansFiles(t *testing.T) {
	s, root := artifactTestService(t, DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	startWorker(t, s)
	project := createArtifactProject(t, s, "artifact-db-failure", artifactCommand("hello-artifact"), []string{"out/**"})
	// Remove the target table after migration so the insert fails. The test's
	// isolated schema makes this safe and the build row/log tables stay usable.
	// CASCADE also drops the schema-v24 deployments.artifact_id foreign key that
	// references build_artifacts; deployments are unrelated to this worker test.
	if _, err := s.db.ExecContext(context.Background(), `DROP TABLE build_artifacts CASCADE`); err != nil {
		t.Fatal(err)
	}
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusFailed)
	waitForLog(t, s, build.ID, "build artifacts could not be recorded")
	if entries, readErr := os.ReadDir(filepath.Join(root, build.ID)); readErr == nil && len(entries) != 0 {
		t.Fatalf("artifact directory left %d entries after the database failure", len(entries))
	}
}

// TestWorkerArtifactsDisabledWithConfiguredPaths proves a project configured
// while storage existed keeps building successfully (without artifacts) when the
// deployment turns artifact storage off, with an explicit system hint.
func TestWorkerArtifactsDisabledWithConfiguredPaths(t *testing.T) {
	s, _ := testService(t)
	// The registry accepts the globs; the build service has no artifact root.
	s.projects.WithArtifactPathsEnabled(true)
	startWorker(t, s)
	project := createArtifactProject(t, s, "artifact-disabled", artifactCommand("hello-artifact"), []string{"out/**"})
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	waitForLog(t, s, build.ID, "artifact storage is disabled on this server")
	if items, err := s.Artifacts(context.Background(), testActor, build.ID); err != nil || len(items) != 0 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
}

// TestArtifactReadVisibility proves artifact reads follow the build's project
// visibility: another user gets ErrNotFound, and a missing/removed file is
// reported as ErrNotFound instead of an internal error.
func TestArtifactReadVisibility(t *testing.T) {
	s, root := artifactTestService(t, DefaultArtifactMaxBytes, DefaultArtifactMaxFiles)
	startWorker(t, s)
	project, err := s.projects.Create(context.Background(), testActor, projects.Input{
		Name:          "artifact-private",
		BuildCommand:  artifactCommand("hello-artifact"),
		DefaultBranch: "main",
		Visibility:    projects.VisibilityPrivate,
		ArtifactPaths: []string{"out/**"},
	})
	if err != nil {
		t.Fatal(err)
	}
	build, err := s.Trigger(context.Background(), testActor, project.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, s, build.ID, StatusSucceeded)
	items, err := s.Artifacts(context.Background(), testActor, build.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("artifacts = %+v err=%v", items, err)
	}
	item := items[0]
	outsider := testActor
	outsider.ID = "outsider-0000000000001"
	outsider.Username = "outsider"
	if _, err := s.Artifacts(context.Background(), outsider, build.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider list error = %v", err)
	}
	if _, _, err := s.OpenArtifact(context.Background(), outsider, build.ID, item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider open error = %v", err)
	}
	// Removing the stored file (an operator cleaning the directory) answers
	// not found, not a 500.
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(item.StorageKey))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.OpenArtifact(context.Background(), testActor, build.ID, item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing file error = %v", err)
	}
}
