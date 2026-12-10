package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
)

func newEnterpriseTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := NewServer(ServerConfig{
		Repository: cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		Enterprise: &enterprise.Config{
			Enabled: true,
			Principals: map[string]enterprise.PrincipalConfig{
				"token-a": {TenantID: "tenant-a", SubjectID: "member-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
				"token-b": {TenantID: "tenant-b", SubjectID: "member-b", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
			},
			TenantIDs: []string{"tenant-a", "tenant-b"},
			Ownership: map[string]string{
				"@platform.skill/pdf-skill":   "tenant-a",
				"@platform.skill/code-review": "tenant-b",
			},
		},
	})
	return httptest.NewServer(server.Handler())
}

func enterpriseGet(t *testing.T, server *httptest.Server, path string, token string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return response
}

func TestEnterpriseCatalogListHidesOtherTenantPackages(t *testing.T) {
	server := newEnterpriseTestServer(t)
	defer server.Close()

	response := enterpriseGet(t, server, "/api/v1/skills?pageSize=50&include_retired=true", "token-a")
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.StatusCode)
	}
	var page struct {
		Items []struct {
			PackageName string `json:"packageName"`
		} `json:"items"`
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	visible := map[string]bool{}
	for _, item := range page.Items {
		visible[item.PackageName] = true
	}
	if !visible["@platform.skill/pdf-skill"] {
		t.Fatal("tenant-a should see its own package")
	}
	if !visible["@community/legacy-notes"] {
		t.Fatal("tenant-a should see public packages")
	}
	if visible["@platform.skill/code-review"] {
		t.Fatal("tenant-a must not see tenant-b's package")
	}

	detail := enterpriseGet(t, server, "/api/v1/skills/%40platform.skill%2Fcode-review", "token-a")
	defer detail.Body.Close()
	if detail.StatusCode != http.StatusNotFound {
		t.Fatalf("expected hidden detail 404, got %d", detail.StatusCode)
	}

	owned := enterpriseGet(t, server, "/api/v1/skills/%40platform.skill%2Fcode-review", "token-b")
	defer owned.Body.Close()
	if owned.StatusCode != http.StatusOK {
		t.Fatalf("expected owner detail 200, got %d", owned.StatusCode)
	}
}

func TestEnterpriseInstallTargetRejectsCrossTenantPackage(t *testing.T) {
	server := newEnterpriseTestServer(t)
	defer server.Close()

	response := enterpriseGet(t, server, "/api/v1/enterprise/skills/%40platform.skill%2Fcode-review/install-target?version=0.9.0", "token-a")
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", response.StatusCode)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if body.Code != "not_visible" {
		t.Fatalf("expected not_visible, got %q", body.Code)
	}
}
