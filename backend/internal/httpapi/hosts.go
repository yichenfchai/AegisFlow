package httpapi

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yichenfchai/AegisFlow/backend/internal/hosts"
)

const hostAgentContextKey = "host.agent"

// createHostEnrollmentToken issues a one-time token an agent can exchange for a
// per-host bearer token. Only an administrator may mint one.
func (s *Server) createHostEnrollmentToken(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		TTLSeconds int64 `json:"ttlSeconds"`
	}
	if c.Request.ContentLength != 0 {
		if !s.decode(c, &input) {
			return
		}
	}
	ttl := time.Duration(input.TTLSeconds) * time.Second
	if input.TTLSeconds == 0 {
		ttl = time.Hour
	}
	token, err := s.hosts.CreateEnrollmentToken(c.Request.Context(), actorFrom(c), ttl)
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 201, token)
}

func (s *Server) listHosts(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.hosts.ListHosts(c.Request.Context(), actorFrom(c))
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

func (s *Server) getHost(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	host, err := s.hosts.GetHost(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 200, host)
}

func (s *Server) queueHostCommand(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Kind       string          `json:"kind"`
		Payload    json.RawMessage `json:"payload"`
		TTLSeconds int64           `json:"ttlSeconds"`
	}
	if !s.decodeWithLimit(c, &input, 40<<10, "40 KiB") {
		return
	}
	ttl := time.Duration(input.TTLSeconds) * time.Second
	command, err := s.hosts.QueueCommand(c.Request.Context(), actorFrom(c), c.Param("id"), input.Kind, input.Payload, ttl)
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 202, command)
}

func (s *Server) listHostCommands(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.hosts.ListCommands(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

// enrollHost is an unauthenticated machine endpoint: the one-time enrollment
// token is the credential. It returns the per-host agent token exactly once.
func (s *Server) enrollHost(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input hosts.EnrollInput
	if !s.decodeWithLimit(c, &input, 8<<10, "8 KiB") {
		return
	}
	result, err := s.hosts.Enroll(c.Request.Context(), input)
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 201, result)
}

func (s *Server) agentAuthenticate() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.hosts == nil {
			s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
			c.Abort()
			return
		}
		header := strings.TrimSpace(c.GetHeader("Authorization"))
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok {
			s.fail(c, 401, "agent_unauthorized", "missing agent credentials")
			c.Abort()
			return
		}
		agent, err := s.hosts.AuthenticateAgent(c.Request.Context(), strings.TrimSpace(token))
		if err != nil {
			if errors.Is(err, hosts.ErrUnauthorized) {
				s.fail(c, 401, "agent_unauthorized", "invalid agent credentials")
			} else {
				s.fail(c, 500, "internal_error", "internal server error")
			}
			c.Abort()
			return
		}
		c.Set(hostAgentContextKey, agent)
		c.Next()
	}
}

func hostAgentFrom(c *gin.Context) hosts.Agent {
	value, _ := c.Get(hostAgentContextKey)
	agent, _ := value.(hosts.Agent)
	return agent
}

func (s *Server) heartbeatHost(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input hosts.HeartbeatInput
	if !s.decodeWithLimit(c, &input, 256<<10, "256 KiB") {
		return
	}
	result, err := s.hosts.Heartbeat(c.Request.Context(), hostAgentFrom(c), input)
	if err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 200, result)
}

func (s *Server) completeHostCommand(c *gin.Context) {
	if s.hosts == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input hosts.CommandResultInput
	if !s.decodeWithLimit(c, &input, 128<<10, "128 KiB") {
		return
	}
	if err := s.hosts.CompleteCommand(c.Request.Context(), hostAgentFrom(c), c.Param("id"), input); err != nil {
		s.hostError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"status": "ok"})
}

func (s *Server) hostError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, hosts.ErrValidation):
		s.fail(c, 400, "validation_failed", err.Error())
	case errors.Is(err, hosts.ErrUnauthorized):
		s.fail(c, 401, "agent_unauthorized", "invalid or expired credentials")
	case errors.Is(err, hosts.ErrNotFound):
		s.fail(c, 404, "not_found", "host or command not found")
	default:
		s.logger.Error("host operation failed", "error", err)
		s.fail(c, 500, "internal_error", "internal server error")
	}
}
