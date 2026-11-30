package httpapi

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yichenfchai/AegisFlow/backend/internal/builds"
)

// listBuildArtifacts returns the collected artifacts of one build, oldest first.
// Visibility is the build's own project visibility: the service resolves the
// build through the same predicate as the detail endpoint, so an invisible
// project and a foreign tenant answer 404 rather than an empty list.
func (s *Server) listBuildArtifacts(c *gin.Context) {
	if s.builds == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.builds.Artifacts(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.buildError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

// downloadBuildArtifact streams one stored artifact with the bearer-authenticated
// API: Content-Type is always application/octet-stream, the file name is an
// ASCII-safe base name, ETag is the content SHA-256 and caching is explicitly
// private/no-store. A row whose stored object was removed (local directory or S3
// bucket) is a 404; the persisted size is the response length, and for the local
// backend a file whose size disagrees with the database row is served with the
// actual length and a path-free warning (an object store returns exactly the
// stored object, so the row is authoritative there).
func (s *Server) downloadBuildArtifact(c *gin.Context) {
	if s.builds == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	buildID := c.Param("id")
	artifactID := c.Param("artifactId")
	artifact, reader, err := s.builds.OpenArtifact(c.Request.Context(), actorFrom(c), buildID, artifactID)
	if err != nil {
		s.buildError(c, err)
		return
	}
	defer reader.Close()
	s.streamArtifact(c, buildID, artifact, reader)
}

// streamArtifact writes one opened artifact with the shared download contract:
// Content-Type is always application/octet-stream, the file name is an ASCII-safe
// base name, ETag is the content SHA-256 and caching is explicitly
// private/no-store. The row's size is the response length; the local backend
// returns an *os.File, and a local file whose size disagrees with the database row
// is served with the actual length and a path-free warning (the file is what gets
// served; the row is only the reporting source of truth). The write deadline is
// cleared because a large download may outlive the server's global WriteTimeout.
func (s *Server) streamArtifact(c *gin.Context, buildID string, artifact *builds.Artifact, reader io.ReadCloser) {
	length := artifact.Size
	// The local backend opens a real file: its size is authoritative and a
	// mismatch is worth a warning (an object store returns exactly the object it
	// stores, so the database row stays the only length source there).
	if file, ok := reader.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			s.logger.ErrorContext(c.Request.Context(), "build artifact stat failed", "requestId", requestID(c),
				"buildId", buildID, "artifactId", artifact.ID, "error", err)
			s.fail(c, 404, "not_found", "resource not found")
			return
		}
		length = info.Size()
		if artifact.Size != length {
			s.logger.WarnContext(c.Request.Context(), "build artifact size mismatch; serving the file's actual length",
				"requestId", requestID(c), "buildId", buildID, "artifactId", artifact.ID,
				"recordedSize", artifact.Size, "actualSize", length)
		}
	}
	// A large download may outlive the server's global WriteTimeout; the same
	// explicit-clearing used by the SSE stream keeps the copy from being cut off.
	controller := http.NewResponseController(c.Writer)
	if err := controller.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.fail(c, 500, "internal_error", "streaming unavailable")
		return
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", `attachment; filename="`+artifactDownloadFilename(artifact.Name)+`"`)
	c.Header("ETag", `"`+artifact.SHA256+`"`)
	c.Header("Cache-Control", "private, no-store")
	c.DataFromReader(http.StatusOK, length, "application/octet-stream", reader, nil)
}

// artifactDownloadFilename renders the ASCII-safe Content-Disposition file name.
// Quotes, backslashes, path separators and non-printable/non-ASCII runes become
// '_' so the header can never be injected into (or split by) a hostile file
// name; the printable-ASCII allowlist also drops Unicode bidirectional/format
// characters (Cf), which would otherwise let a name visually reorder in a save
// dialog. A name that is empty after sanitizing falls back to "artifact".
func artifactDownloadFilename(name string) string {
	var builder strings.Builder
	for _, r := range name {
		switch {
		case r >= 0x20 && r < 0x7f && r != '"' && r != '\\' && r != '/' && r != ';':
			builder.WriteRune(r)
		default:
			builder.WriteByte('_')
		}
	}
	result := strings.TrimSpace(builder.String())
	if result == "" || result == "." || result == ".." {
		result = "artifact"
	}
	if len(result) > 100 {
		result = result[:100]
	}
	return result
}
