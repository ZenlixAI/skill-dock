package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/platform/auth"
	persist "skill_registry/internal/platform/persistence"
)

func TestEnterpriseCatalogHidesOtherTenantVersionsAndVersionDetail(t *testing.T) {
	server := newEnterpriseTestServer(t)
	defer server.Close()

	for _, path := range []string{
		"/api/v1/skills/%40platform.skill%2Fpdf-skill/versions",
		"/api/v1/skills/%40platform.skill%2Fpdf-skill/versions/1.2.0",
	} {
		hidden := enterpriseGet(t, server, path, "token-b")
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		decodeErr := json.NewDecoder(hidden.Body).Decode(&body)
		hidden.Body.Close()
		if hidden.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for another tenant on %s, got %d", path, hidden.StatusCode)
		}
		if decodeErr != nil || body.Error.Code != "not_visible" {
			t.Fatalf("expected not_visible on %s, got %+v (decode %v)", path, body, decodeErr)
		}

		owned := enterpriseGet(t, server, path, "token-a")
		owned.Body.Close()
		if owned.StatusCode != http.StatusOK {
			t.Fatalf("expected the owner tenant to read %s, got %d", path, owned.StatusCode)
		}
	}
}

func TestScopedAuditPrincipalMustNameAPackageForListAndExport(t *testing.T) {
	store, err := persist.NewSQLAuditStore(context.Background(), filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	server := NewServer(ServerConfig{
		Repository: cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		Audit:      store,
		AuthTokens: map[string]auth.TokenConfig{
			"reader-secret": {
				Role:            "reader",
				Actor:           "scoped-reader",
				AllowedPackages: []string{"@platform.skill/pdf-skill"},
			},
		},
	})
	handler := server.Handler()

	for _, path := range []string{"/api/v1/audit-events", "/api/v1/audit-events/export"} {
		refused := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer reader-secret")
		handler.ServeHTTP(refused, request)
		if refused.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on %s without package_name, got %d body=%s", path, refused.Code, refused.Body.String())
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil || body.Error.Code != "package_forbidden" {
			t.Fatalf("expected package_forbidden on %s, got %s", path, refused.Body.String())
		}

		allowed := httptest.NewRecorder()
		request = httptest.NewRequest(http.MethodGet, path+"?package_name="+url.QueryEscape("@platform.skill/pdf-skill"), nil)
		request.Header.Set("Authorization", "Bearer reader-secret")
		handler.ServeHTTP(allowed, request)
		if allowed.Code != http.StatusOK {
			t.Fatalf("expected 200 on %s with package_name, got %d body=%s", path, allowed.Code, allowed.Body.String())
		}
	}
}
