package httpapi

import (
	"errors"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/yichenfchai/AegisFlow/backend/internal/k8s"
)

func (s *Server) listK8sClusters(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.k8s.ListClusters(c.Request.Context(), actorFrom(c))
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

func (s *Server) createK8sCluster(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input k8s.ClusterInput
	if !s.decodeWithLimit(c, &input, 128<<10, "128 KiB") {
		return
	}
	cluster, err := s.k8s.CreateCluster(c.Request.Context(), actorFrom(c), input)
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 201, cluster)
}

func (s *Server) getK8sCluster(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	cluster, err := s.k8s.GetCluster(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, cluster)
}

func (s *Server) deleteK8sCluster(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	if err := s.k8s.DeleteCluster(c.Request.Context(), actorFrom(c), c.Param("id")); err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"status": "deleted"})
}

func (s *Server) checkK8sCluster(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	cluster, err := s.k8s.CheckCluster(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		// The check records the failure; return the cluster snapshot with the
		// upstream error so the UI can display lastCheckDetail.
		if errors.Is(err, k8s.ErrUnavailable) || errors.Is(err, k8s.ErrForbidden) {
			s.respond(c, 200, gin.H{"cluster": cluster, "reachable": false, "error": err.Error()})
			return
		}
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"cluster": cluster, "reachable": true})
}

func (s *Server) listK8sNamespaces(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.k8s.Namespaces(c.Request.Context(), actorFrom(c), c.Param("id"))
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

func (s *Server) listK8sWorkloads(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.k8s.Workloads(c.Request.Context(), actorFrom(c), c.Param("id"), c.Param("namespace"), c.Query("kind"))
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

func (s *Server) listK8sPods(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	items, err := s.k8s.Pods(c.Request.Context(), actorFrom(c), c.Param("id"), c.Param("namespace"))
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"items": items})
}

func (s *Server) restartK8sWorkload(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	if err := s.k8s.RestartWorkload(c.Request.Context(), actorFrom(c), c.Param("id"), c.Param("namespace"), c.Param("kind"), c.Param("name")); err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"status": "restarted"})
}

func (s *Server) scaleK8sWorkload(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	var input struct {
		Replicas int `json:"replicas"`
	}
	if !s.decode(c, &input) {
		return
	}
	if err := s.k8s.ScaleWorkload(c.Request.Context(), actorFrom(c), c.Param("id"), c.Param("namespace"), c.Param("kind"), c.Param("name"), input.Replicas); err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"status": "scaled"})
}

func (s *Server) k8sPodLogs(c *gin.Context) {
	if s.k8s == nil {
		s.fail(c, 503, "dependencies_unavailable", "dependencies unavailable")
		return
	}
	tail, _ := strconv.Atoi(strings.TrimSpace(c.Query("tailLines")))
	logs, err := s.k8s.PodLogs(c.Request.Context(), actorFrom(c), c.Param("id"), c.Param("namespace"), c.Param("pod"), strings.TrimSpace(c.Query("container")), tail)
	if err != nil {
		s.k8sError(c, err)
		return
	}
	s.respond(c, 200, gin.H{"pod": c.Param("pod"), "logs": logs})
}

func (s *Server) k8sError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, k8s.ErrValidation):
		s.fail(c, 400, "validation_failed", err.Error())
	case errors.Is(err, k8s.ErrNotFound):
		s.fail(c, 404, "not_found", "cluster, namespace or workload not found")
	case errors.Is(err, k8s.ErrForbidden):
		s.fail(c, 502, "k8s_forbidden", "the cluster rejected the service credential")
	case errors.Is(err, k8s.ErrNotConfigured):
		s.fail(c, 503, "k8s_not_configured", "cluster credential storage is not configured")
	case errors.Is(err, k8s.ErrUnavailable):
		s.fail(c, 502, "k8s_unavailable", "kubernetes cluster is unavailable")
	default:
		s.logger.Error("kubernetes operation failed", "error", err)
		s.fail(c, 500, "internal_error", "internal server error")
	}
}
