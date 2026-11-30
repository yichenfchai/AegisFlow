package httpapi

import "github.com/gin-gonic/gin"

// Development build metadata. A plain `go build`/`go run` reports these values;
// only the release pipeline's -ldflags injection replaces them (see
// backend/cmd/server/main.go and .github/workflows/release.yml), so the binary
// never claims a version it was not built as.
const (
	DevVersion           = "0.0.0-dev"
	UnknownBuildMetadata = "unknown"
)

// BuildInfo is the release metadata compiled into the running binary. It is
// exposed by GET /version for deployment smoke checks and support diagnostics
// and deliberately contains nothing else: no environment values, no host paths
// and no build flags that could describe the deployment's configuration.
type BuildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

// normalize fills the development defaults field by field, so a partially
// injected build still answers a complete and honest object instead of an empty
// string that a client could mistake for a known value.
func (b BuildInfo) normalize() BuildInfo {
	if b.Version == "" {
		b.Version = DevVersion
	}
	if b.Commit == "" {
		b.Commit = UnknownBuildMetadata
	}
	if b.Date == "" {
		b.Date = UnknownBuildMetadata
	}
	return b
}

// version answers GET /version. The route is registered outside /api/v1 and
// needs no authentication: it is a read-only deployment identity used by
// release smoke checks, while every /api/v1 route keeps its documented security
// requirements. The shared envelope (data/requestId) and no-store headers are
// inherited from the middleware.
func (s *Server) version(c *gin.Context) {
	s.respond(c, 200, s.build)
}
