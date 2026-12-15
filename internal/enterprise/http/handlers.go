package http

import (
	"encoding/json"
	"errors"
	"io"
	stdhttp "net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	cataloghttp "skill_registry/internal/catalog/http"
	"skill_registry/internal/enterprise"
	"skill_registry/internal/platform/auth"
)

type handlers struct {
	service *enterprise.Service
}

func (h *handlers) effectivePolicy(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	policy, revocations, serviceErr := h.service.EffectivePolicy(context.Request.Context(), principal)
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	writeJSON(context, stdhttp.StatusOK, gin.H{"policy": policy, "revocations": revocations})
}

func (h *handlers) whoami(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	roles := append([]string{}, principal.Roles...)
	scopes := append([]string{}, principal.Scopes...)
	writeJSON(context, stdhttp.StatusOK, gin.H{
		"principal": gin.H{
			"tenantId":    principal.TenantID,
			"subjectId":   principal.SubjectID,
			"subjectType": principal.SubjectType,
			"roles":       roles,
			"scopes":      scopes,
		},
		"tenantId": principal.TenantID,
	})
}

func (h *handlers) revocations(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	revocations, serviceErr := h.service.RevocationList(context.Request.Context(), principal)
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	writeJSON(context, stdhttp.StatusOK, gin.H{"revocations": revocations})
}

func (h *handlers) createApproval(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	var input enterprise.ApproveInput
	if err := decodeStrict(context, &input); err != nil {
		writeError(context, stdhttp.StatusUnprocessableEntity, "invalid_request", "Request body is invalid.")
		return
	}
	approval, serviceErr := h.service.Approve(context.Request.Context(), principal, enterprise.ApproveInput{
		PackageName:  strings.TrimSpace(input.PackageName),
		Version:      strings.TrimSpace(input.Version),
		Integrity:    strings.TrimSpace(input.Integrity),
		Capabilities: input.Capabilities,
		Decision:     strings.TrimSpace(input.Decision),
	})
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	writeJSON(context, stdhttp.StatusCreated, gin.H{"approval": approval})
}

func (h *handlers) addRevocation(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	var input enterprise.RevocationInput
	if err := decodeStrict(context, &input); err != nil {
		writeError(context, stdhttp.StatusUnprocessableEntity, "invalid_request", "Request body is invalid.")
		return
	}
	revocation, serviceErr := h.service.AddRevocation(context.Request.Context(), principal, enterprise.RevocationInput{
		Name:      strings.TrimSpace(input.Name),
		Version:   strings.TrimSpace(input.Version),
		Integrity: strings.TrimSpace(input.Integrity),
		Severity:  strings.TrimSpace(input.Severity),
		Action:    strings.TrimSpace(input.Action),
		Reason:    strings.TrimSpace(input.Reason),
		GraceMs:   input.GraceMs,
	})
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	writeJSON(context, stdhttp.StatusCreated, gin.H{"revocation": revocation})
}

func (h *handlers) createReport(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	var event enterprise.RuntimeEvent
	if err := decodeStrict(context, &event); err != nil {
		writeError(context, stdhttp.StatusUnprocessableEntity, "invalid_request", "Request body is invalid.")
		return
	}
	result, serviceErr := h.service.IngestReport(context.Request.Context(), principal, event)
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	if result.Duplicate {
		writeJSON(context, stdhttp.StatusOK, gin.H{"accepted": false, "duplicate": true})
		return
	}
	payload := gin.H{"accepted": true, "eventId": result.EventID}
	if result.Stale {
		payload["stale"] = true
	}
	writeJSON(context, stdhttp.StatusAccepted, payload)
}

func (h *handlers) installTarget(context *gin.Context) {
	principal, ok := h.principal(context)
	if !ok {
		writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
		return
	}
	packageName, err := url.PathUnescape(context.Param("package"))
	if err != nil || strings.TrimSpace(packageName) == "" {
		writeError(context, stdhttp.StatusUnprocessableEntity, "invalid_request", "Package name is invalid.")
		return
	}
	version := strings.TrimSpace(context.Query("version"))
	if version == "" {
		writeError(context, stdhttp.StatusUnprocessableEntity, "invalid_request", "version is required.")
		return
	}
	resolution, serviceErr := h.service.ResolveInstallTarget(context.Request.Context(), principal, packageName, version)
	if serviceErr != nil {
		writeServiceError(context, serviceErr)
		return
	}
	writeJSON(context, stdhttp.StatusOK, cataloghttp.RewriteInstallTargetToProxy(context.Request, resolution))
}

func (h *handlers) debugState(context *gin.Context) {
	writeJSON(context, stdhttp.StatusOK, h.service.DebugState())
}

func (h *handlers) debugSigningKey(context *gin.Context) {
	keyID, publicKeyPEM := h.service.SigningKey()
	writeJSON(context, stdhttp.StatusOK, gin.H{"keyId": keyID, "publicKeyPem": publicKeyPEM})
}

func (h *handlers) debugReset(context *gin.Context) {
	if err := h.service.Reset(); err != nil {
		writeError(context, stdhttp.StatusInternalServerError, "invalid_contract", "Fixture could not be reloaded.")
		return
	}
	writeJSON(context, stdhttp.StatusOK, gin.H{"reset": true})
}

func (h *handlers) requireScope(scope string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(context *gin.Context) {
		principal, ok := h.principal(context)
		if !ok {
			writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
			return
		}
		if !principal.HasScope(scope) {
			writeError(context, stdhttp.StatusForbidden, enterprise.CodeScopeMissing, "Required scope is missing.")
			return
		}
		next(context)
	}
}

func (h *handlers) requireLogtoScope(scope string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(context *gin.Context) {
		principal, ok := h.principal(context)
		if !ok {
			writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
			return
		}
		if principal.AuthMode == auth.AuthModeLogto && !principal.HasScope(scope) {
			writeError(context, stdhttp.StatusForbidden, enterprise.CodeScopeMissing, "Required scope is missing.")
			return
		}
		next(context)
	}
}

func (h *handlers) requireAnyScope(scopes []string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(context *gin.Context) {
		principal, ok := h.principal(context)
		if !ok {
			writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
			return
		}
		for _, scope := range scopes {
			if principal.HasScope(scope) {
				next(context)
				return
			}
		}
		writeError(context, stdhttp.StatusForbidden, enterprise.CodeScopeMissing, "Required scope is missing.")
	}
}

func (h *handlers) requireAdmin(next gin.HandlerFunc) gin.HandlerFunc {
	return func(context *gin.Context) {
		principal, ok := h.principal(context)
		if !ok {
			writeError(context, stdhttp.StatusUnauthorized, "unauthorized", "Authentication is required.")
			return
		}
		if !hasAdmin(principal) {
			writeError(context, stdhttp.StatusForbidden, enterprise.CodeScopeMissing, "Admin scope is required.")
			return
		}
		next(context)
	}
}

func (h *handlers) principal(context *gin.Context) (auth.Principal, bool) {
	principal := auth.PrincipalFromContext(context.Request.Context())
	if strings.TrimSpace(principal.SubjectID) == "" && strings.TrimSpace(principal.Actor) == "" {
		return principal, false
	}
	if strings.TrimSpace(principal.TenantID) == "" {
		return principal, false
	}
	return principal, true
}

func hasAdmin(principal auth.Principal) bool {
	for _, role := range principal.Roles {
		if strings.EqualFold(strings.TrimSpace(role), "admin") {
			return true
		}
	}
	return principal.HasScope("admin")
}

func decodeStrict(context *gin.Context, target any) error {
	decoder := json.NewDecoder(context.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeServiceError(context *gin.Context, serviceErr *enterprise.Error) {
	if serviceErr == nil {
		writeError(context, stdhttp.StatusInternalServerError, "internal_error", "Internal server error.")
		return
	}
	writeError(context, serviceErr.Status, serviceErr.Code, serviceErr.Message)
}

func writeError(context *gin.Context, status int, code string, message string) {
	writeJSON(context, status, gin.H{"code": code, "message": message})
}

func writeJSON(context *gin.Context, status int, payload any) {
	context.JSON(status, payload)
}
