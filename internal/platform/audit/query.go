package audit

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	catalog "skill_registry/internal/catalog/domain"
	internalcataloghttp "skill_registry/internal/catalog/http"
	"skill_registry/internal/platform/auth"
	platformhttp "skill_registry/internal/platform/http"
	persist "skill_registry/internal/platform/persistence"
)

// exportPageSize keeps each export round small enough to stream while still
// using the same keyset walk as the paged read.
const exportPageSize = 100

type QueryModule struct {
	audit        persist.AuditStore
	authorizer   *auth.Authorizer
	tenantScoped bool
	retention    time.Duration
	now          func() time.Time
}

// NewQueryModule builds the read side. tenantScoped is set by a deployment
// that identifies every caller by tenant: each row then belongs to the tenant
// that produced it, and a caller sees only the rows of its own tenant. A
// positive retention bounds how far back any read or export may look, and rows
// past it are deleted before the read answers.
func NewQueryModule(store persist.AuditStore, authorizer *auth.Authorizer, tenantScoped bool, retention time.Duration) *QueryModule {
	return &QueryModule{audit: store, authorizer: authorizer, tenantScoped: tenantScoped, retention: retention}
}

func (m *QueryModule) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *QueryModule) ListEvents(ctx context.Context, principal auth.Principal, values url.Values) (persist.AuditPage, *catalog.Error) {
	if m.audit == nil {
		return persist.AuditPage{}, errAuditStoreMissing()
	}
	query, err := m.baseQuery(ctx, principal, values)
	if err != nil {
		return persist.AuditPage{}, err
	}
	pageSize, err := internalcataloghttp.ParsePageSize(values)
	if err != nil {
		return persist.AuditPage{}, err
	}
	cursor, ok := persist.DecodeAuditCursor(values.Get("cursor"))
	if !ok {
		return persist.AuditPage{}, catalog.NewError(http.StatusBadRequest, "invalid_request", "cursor must be a valid cursor token.", map[string]any{"cursor": values.Get("cursor")})
	}
	query.PageSize = pageSize
	query.Cursor = cursor

	page, listErr := m.audit.List(ctx, query)
	if listErr != nil {
		return persist.AuditPage{}, platformhttp.CatalogErrorFromError(listErr)
	}
	return page, nil
}

// ExportEvents writes every matching event as one JSON object per line. The
// caller's own retention window and tenant scope bound the export the same way
// they bound ListEvents.
func (m *QueryModule) ExportEvents(ctx context.Context, principal auth.Principal, values url.Values, writer io.Writer) *catalog.Error {
	if m.audit == nil {
		return errAuditStoreMissing()
	}
	query, err := m.baseQuery(ctx, principal, values)
	if err != nil {
		return err
	}
	query.PageSize = exportPageSize
	encoder := json.NewEncoder(writer)
	for {
		page, listErr := m.audit.List(ctx, query)
		if listErr != nil {
			return platformhttp.CatalogErrorFromError(listErr)
		}
		for _, item := range page.Items {
			if encodeErr := encoder.Encode(item); encodeErr != nil {
				return catalog.NewError(http.StatusInternalServerError, "internal_error", "Audit export could not be written.", nil)
			}
		}
		if !page.PageInfo.HasNextPage || page.PageInfo.NextCursor == nil {
			return nil
		}
		next, ok := persist.DecodeAuditCursor(*page.PageInfo.NextCursor)
		if !ok {
			return catalog.NewError(http.StatusInternalServerError, "internal_error", "Audit export could not continue.", nil)
		}
		query.Cursor = next
	}
}

func (m *QueryModule) baseQuery(ctx context.Context, principal auth.Principal, values url.Values) (persist.AuditQuery, *catalog.Error) {
	packageName := values.Get("package_name")
	if m.authorizer != nil {
		if authErr := m.authorizer.RequirePackageFilter(principal, packageName); authErr != nil {
			return persist.AuditQuery{}, authErr.CatalogError()
		}
	}
	authDecision, authDecisionErr := internalcataloghttp.ParseAuthDecisionFilter(values.Get("auth_decision"))
	if authDecisionErr != nil {
		return persist.AuditQuery{}, authDecisionErr
	}
	version, versionErr := internalcataloghttp.ParseExactVersionQueryParam(values.Get("version"), "version")
	if versionErr != nil {
		return persist.AuditQuery{}, versionErr
	}
	from, fromErr := parseTimeBound(values.Get("from"), "from")
	if fromErr != nil {
		return persist.AuditQuery{}, fromErr
	}
	to, toErr := parseTimeBound(values.Get("to"), "to")
	if toErr != nil {
		return persist.AuditQuery{}, toErr
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		return persist.AuditQuery{}, catalog.NewError(http.StatusBadRequest, "invalid_request", "from must not be after to.", map[string]any{"from": values.Get("from"), "to": values.Get("to")})
	}
	if m.retention > 0 {
		cutoff := m.clock().Add(-m.retention)
		if _, pruneErr := m.audit.Prune(ctx, cutoff); pruneErr != nil {
			return persist.AuditQuery{}, platformhttp.CatalogErrorFromError(pruneErr)
		}
		if from.IsZero() || from.Before(cutoff) {
			from = cutoff
		}
	}
	return persist.AuditQuery{
		Action:       values.Get("action"),
		Actor:        values.Get("actor"),
		AuthDecision: authDecision,
		PackageName:  packageName,
		Version:      version,
		Outcome:      values.Get("outcome"),
		TenantID:     principal.TenantID,
		TenantScoped: m.tenantScoped,
		From:         from,
		To:           to,
	}, nil
}

func parseTimeBound(raw string, field string) (time.Time, *catalog.Error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, catalog.NewError(http.StatusBadRequest, "invalid_request", field+" must be an RFC3339 timestamp.", map[string]any{field: raw})
	}
	return parsed.UTC(), nil
}

func errAuditStoreMissing() *catalog.Error {
	return catalog.NewError(http.StatusServiceUnavailable, "internal_error", "Audit store is not configured.", nil)
}
