package auth

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	catalog "skill_registry/internal/catalog/domain"
)

const (
	AuthModeStatic = "static"
	AuthModeLogto  = "logto"
)

type Config struct {
	ReaderToken       string
	AuthoringToken    string
	PublisherToken    string
	Tokens            map[string]TokenConfig
	DisableHeaderAuth bool
	AuthMode          string
	Logto             *LogtoConfig
}

type TokenConfig struct {
	Role            string   `json:"role"`
	Actor           string   `json:"actor,omitempty"`
	AllowedPackages []string `json:"allowedPackages,omitempty"`
	SubjectID       string   `json:"subjectId,omitempty"`
	SubjectType     string   `json:"subjectType,omitempty"`
	Roles           []string `json:"roles,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
	TenantID        string   `json:"tenantId,omitempty"`
	OrgID           string   `json:"orgId,omitempty"`
	AuthMode        string   `json:"authMode,omitempty"`
	AuthRevision    int      `json:"authRevision,omitempty"`
}

type Principal struct {
	Role            string
	Actor           string
	AuthMechanism   string
	AllowedPackages []string
	SubjectID       string
	SubjectType     string
	Roles           []string
	Scopes          []string
	TenantID        string
	OrgID           string
	AuthMode        string
	AuthRevision    int
}

type Action string

const (
	ActionReadCatalog            Action = "catalog.read"
	ActionReadAuditEvents        Action = "audit.read"
	ActionReadHealthz            Action = "system.healthz.read"
	ActionReadReadyz             Action = "system.readyz.read"
	ActionReadMetrics            Action = "system.metrics.read"
	ActionPackagingPrepare       Action = "packaging.prepare"
	ActionPackagingValidate      Action = "packaging.validate"
	ActionPackagingPack          Action = "packaging.pack"
	ActionPackagingPublish       Action = "packaging.publish"
	ActionCreateReleaseRecord    Action = "catalog.release_record.create"
	ActionApplySkillGovernance   Action = "catalog.governance.skill.apply"
	ActionApplyVersionGovernance Action = "catalog.governance.version.apply"
)

type AuthorizationError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

type Authorizer struct {
	tokens          map[string]Principal
	allowHeaderAuth bool
	logto           *LogtoVerifier
	capabilities    map[Action]map[string]struct{}
}

func (a *Authorizer) LogtoMode() bool {
	return a != nil && a.logto != nil
}

func NewAuthorizer(config Config) *Authorizer {
	mode := strings.TrimSpace(config.AuthMode)
	if mode == "" {
		mode = AuthModeStatic
	}
	if mode != AuthModeStatic && mode != AuthModeLogto {
		panic("auth: unknown auth mode " + mode)
	}
	var logto *LogtoVerifier
	if mode == AuthModeLogto {
		if config.Logto == nil {
			panic("auth: logto mode requires a logto configuration")
		}
		verifier, err := NewLogtoVerifier(*config.Logto)
		if err != nil {
			panic("auth: " + err.Error())
		}
		logto = verifier
	}

	tokens := make(map[string]Principal)
	if mode == AuthModeStatic {
		for token, tokenConfig := range config.Tokens {
			role := strings.TrimSpace(tokenConfig.Role)
			if strings.TrimSpace(token) == "" || role == "" {
				continue
			}
			actor := strings.TrimSpace(tokenConfig.Actor)
			if actor == "" {
				actor = role
			}
			subjectID := strings.TrimSpace(tokenConfig.SubjectID)
			if subjectID == "" {
				subjectID = actor
			}
			authRevision := tokenConfig.AuthRevision
			if authRevision <= 0 {
				authRevision = 1
			}
			tokens[strings.TrimSpace(token)] = Principal{
				Role:            role,
				Actor:           actor,
				AuthMechanism:   "configured_token",
				AllowedPackages: append([]string(nil), tokenConfig.AllowedPackages...),
				SubjectID:       subjectID,
				SubjectType:     strings.TrimSpace(tokenConfig.SubjectType),
				Roles:           append([]string(nil), tokenConfig.Roles...),
				Scopes:          append([]string(nil), tokenConfig.Scopes...),
				TenantID:        strings.TrimSpace(tokenConfig.TenantID),
				OrgID:           strings.TrimSpace(tokenConfig.OrgID),
				AuthMode:        strings.TrimSpace(tokenConfig.AuthMode),
				AuthRevision:    authRevision,
			}
		}
		if len(tokens) == 0 {
			if strings.TrimSpace(config.ReaderToken) != "" {
				tokens[strings.TrimSpace(config.ReaderToken)] = Principal{Role: "reader", Actor: "reader", AuthMechanism: "legacy_token"}
			}
			if strings.TrimSpace(config.AuthoringToken) != "" {
				tokens[strings.TrimSpace(config.AuthoringToken)] = Principal{Role: "authoring", Actor: "authoring", AuthMechanism: "legacy_token"}
			}
			if strings.TrimSpace(config.PublisherToken) != "" {
				tokens[strings.TrimSpace(config.PublisherToken)] = Principal{Role: "publisher", Actor: "publisher", AuthMechanism: "legacy_token"}
			}
		}
	}

	return &Authorizer{
		tokens:          tokens,
		allowHeaderAuth: mode == AuthModeStatic && len(tokens) == 0 && !config.DisableHeaderAuth,
		logto:           logto,
		capabilities:    defaultCapabilities(),
	}
}

func (a *Authorizer) Authenticate(request *http.Request) (Principal, bool) {
	authorization := strings.TrimSpace(request.Header.Get("Authorization"))
	if authorization != "" {
		const bearerPrefix = "Bearer "
		if !strings.HasPrefix(authorization, bearerPrefix) {
			return Principal{}, false
		}
		token := strings.TrimSpace(strings.TrimPrefix(authorization, bearerPrefix))
		if token == "" {
			return Principal{}, false
		}
		if a.logto != nil {
			current, err := a.logto.Verify(token)
			return current, err == nil
		}
		current, ok := a.tokens[token]
		return current, ok
	}
	if !a.allowHeaderAuth {
		return Principal{}, false
	}
	role := strings.TrimSpace(request.Header.Get("X-Role"))
	if role == "" {
		return Principal{}, false
	}
	actor := strings.TrimSpace(request.Header.Get("X-Actor"))
	if actor == "" {
		actor = role
	}
	return Principal{
		Role:          role,
		Actor:         actor,
		AuthMechanism: "dev_header",
	}, true
}

func (a *Authorizer) AuthorizeRole(current Principal, allowedRoles ...string) *AuthorizationError {
	for _, allowedRole := range allowedRoles {
		if current.Role == allowedRole {
			return nil
		}
	}
	return &AuthorizationError{
		Status:  http.StatusForbidden,
		Code:    "forbidden",
		Message: "Role is not allowed for this endpoint.",
		Details: map[string]any{"role": current.Role},
	}
}

func (a *Authorizer) AuthorizeAction(current Principal, action Action) *AuthorizationError {
	if current.AuthMechanism == "logto_jwt" {
		requiredScope, gated := actionScopes[action]
		if !gated || current.HasScope(requiredScope) {
			return nil
		}
		return &AuthorizationError{
			Status:  http.StatusForbidden,
			Code:    "forbidden",
			Message: "Action requires a scope the organization token does not carry.",
			Details: map[string]any{"action": string(action), "requiredScope": requiredScope},
		}
	}
	allowedRoles, ok := a.capabilities[action]
	if !ok {
		return &AuthorizationError{
			Status:  http.StatusForbidden,
			Code:    "forbidden",
			Message: "Action is not allowed for this endpoint.",
			Details: map[string]any{"action": string(action), "role": current.Role},
		}
	}
	if _, ok := allowedRoles[current.Role]; ok {
		return nil
	}
	return &AuthorizationError{
		Status:  http.StatusForbidden,
		Code:    "forbidden",
		Message: "Action is not allowed for this endpoint.",
		Details: map[string]any{"action": string(action), "role": current.Role},
	}
}

func (a *Authorizer) AuthorizePackage(current Principal, packageName string) *AuthorizationError {
	if current.CanAccessPackage(packageName) {
		return nil
	}
	return &AuthorizationError{
		Status:  http.StatusForbidden,
		Code:    "package_forbidden",
		Message: "Actor is not allowed to access this package.",
		Details: map[string]any{"packageName": packageName},
	}
}

func (a *Authorizer) RequirePackageFilter(current Principal, packageName string) *AuthorizationError {
	if len(current.AllowedPackages) == 0 || strings.TrimSpace(packageName) != "" {
		return nil
	}
	return &AuthorizationError{
		Status:  http.StatusForbidden,
		Code:    "package_forbidden",
		Message: "package_name filter is required for package-scoped principals.",
	}
}

func (e *AuthorizationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *AuthorizationError) CatalogError() *catalog.Error {
	return catalog.NewError(e.Status, e.Code, e.Message, e.Details)
}

func (p Principal) HasScope(scope string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return true
	}
	for _, current := range p.Scopes {
		if strings.TrimSpace(current) == scope {
			return true
		}
	}
	return false
}

func (p Principal) CanAccessPackage(packageName string) bool {
	if strings.TrimSpace(packageName) == "" || len(p.AllowedPackages) == 0 {
		return true
	}
	for _, pattern := range p.AllowedPackages {
		if matchesPackagePattern(pattern, packageName) {
			return true
		}
	}
	return false
}

func (a *Authorizer) AllowedActionsForRole(role string) []string {
	allowed := make([]string, 0)
	for action, roles := range a.capabilities {
		if _, ok := roles[role]; ok {
			allowed = append(allowed, string(action))
		}
	}
	sort.Strings(allowed)
	return allowed
}

func FilterSkillSummariesByPrincipal(items []catalog.SkillSummary, current Principal) []catalog.SkillSummary {
	if len(current.AllowedPackages) == 0 {
		return items
	}
	filtered := make([]catalog.SkillSummary, 0, len(items))
	for _, item := range items {
		if current.CanAccessPackage(item.PackageName) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func FilterCuratedSkillSummariesByPrincipal(items []catalog.CuratedSkillSummary, current Principal) []catalog.CuratedSkillSummary {
	if len(current.AllowedPackages) == 0 {
		return items
	}
	filtered := make([]catalog.CuratedSkillSummary, 0, len(items))
	for _, item := range items {
		if current.CanAccessPackage(item.PackageName) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func FilterGovernanceRecordsByPrincipal(items []catalog.GovernanceRecord, current Principal) []catalog.GovernanceRecord {
	if len(current.AllowedPackages) == 0 {
		return items
	}
	filtered := make([]catalog.GovernanceRecord, 0, len(items))
	for _, item := range items {
		if current.CanAccessPackage(item.PackageName) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func matchesPackagePattern(pattern string, packageName string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(packageName, strings.TrimSuffix(pattern, "*"))
	}
	return packageName == pattern
}

// actionScopes is the scope each action needs from an organization token. A
// logto_jwt principal is authorized by these alone; configured tokens keep the
// role table so existing deployments and fixtures are unaffected.
var actionScopes = map[Action]string{
	ActionReadCatalog:            "skill:read",
	ActionReadAuditEvents:        "audit:read",
	ActionPackagingPrepare:       "skill:publish",
	ActionPackagingValidate:      "skill:publish",
	ActionPackagingPack:          "skill:publish",
	ActionPackagingPublish:       "skill:publish",
	ActionCreateReleaseRecord:    "skill:publish",
	ActionApplySkillGovernance:   "skill:publish",
	ActionApplyVersionGovernance: "skill:publish",
}

func defaultCapabilities() map[Action]map[string]struct{} {
	return map[Action]map[string]struct{}{
		ActionReadCatalog: {
			"reader":    {},
			"publisher": {},
			"operator":  {},
		},
		ActionReadAuditEvents: {
			"reader":    {},
			"publisher": {},
			"operator":  {},
		},
		ActionPackagingPrepare: {
			"authoring": {},
			"publisher": {},
			"operator":  {},
		},
		ActionPackagingValidate: {
			"authoring": {},
			"publisher": {},
			"operator":  {},
		},
		ActionPackagingPack: {
			"authoring": {},
			"publisher": {},
			"operator":  {},
		},
		ActionPackagingPublish: {
			"publisher": {},
			"operator":  {},
		},
		ActionCreateReleaseRecord: {
			"publisher": {},
			"operator":  {},
		},
		ActionApplySkillGovernance: {
			"publisher": {},
			"operator":  {},
		},
		ActionApplyVersionGovernance: {
			"publisher": {},
			"operator":  {},
		},
	}
}
