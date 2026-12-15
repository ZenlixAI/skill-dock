package http

import (
	"github.com/gin-gonic/gin"

	"skill_registry/internal/enterprise"
)

func RegisterRoutes(engine *gin.Engine, service *enterprise.Service) {
	if engine == nil || service == nil {
		return
	}
	handlers := &handlers{service: service}

	engine.GET("/api/v1/enterprise/skills/policies/effective", handlers.requireLogtoScope("skill:read", handlers.effectivePolicy))
	engine.GET("/api/v1/enterprise/skills/revocations", handlers.requireLogtoScope("skill:read", handlers.revocations))
	engine.GET("/api/v1/enterprise/skills/whoami", handlers.requireLogtoScope("skill:read", handlers.whoami))
	engine.POST("/api/v1/enterprise/skills/revocations", handlers.requireAnyScope([]string{"policy:revoke", "skill:approve"}, handlers.addRevocation))
	engine.POST("/api/v1/enterprise/skills/approvals", handlers.requireScope("skill:approve", handlers.createApproval))
	engine.POST("/api/v1/enterprise/skills/reports", handlers.requireAnyScope([]string{"skill:report", "host:report"}, handlers.createReport))
	engine.GET("/api/v1/enterprise/skills/:package/install-target", handlers.requireScope("skill:consume", handlers.installTarget))

	// Inspection and fixture reload exist for demos, acceptance runs and tests.
	// A production-shaped deployment leaves ENTERPRISE_DEBUG unset and gets none
	// of them, so no route can reset approvals or print the trust anchor.
	if service.DebugEnabled() {
		engine.GET("/api/v1/enterprise/debug/state", handlers.requireAdmin(handlers.debugState))
		engine.GET("/api/v1/enterprise/debug/signing-key", handlers.requireAdmin(handlers.debugSigningKey))
		engine.POST("/api/v1/enterprise/debug/reset", handlers.requireAdmin(handlers.debugReset))
	}
}
