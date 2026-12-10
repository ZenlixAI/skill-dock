package httpserver

import (
	"bytes"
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
				"token-a":       {TenantID: "tenant-a", SubjectID: "member-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
				"token-b":       {TenantID: "tenant-b", SubjectID: "member-b", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
				"token-admin-a": {TenantID: "tenant-a", SubjectID: "admin-a", SubjectType: "user", Roles: []string{"admin"}, Scopes: []string{"skill:consume", "skill:approve", "skill:report"}},
			},
			TenantIDs: []string{"tenant-a", "tenant-b"},
			Ownership: map[string]string{
				"@platform.skill/pdf-skill":   "tenant-a",
				"@platform.skill/code-review": "tenant-b",
			},
			Approvals: []enterprise.SeedApproval{
				{PackageName: "@platform.skill/pdf-skill", Version: "1.2.0", Decision: "approved"},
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

// The skills CLI resolves through the catalog route, so that route must apply
// the exact-version approval gate too: visibility alone is not consumption.
func TestEnterpriseCatalogInstallTargetRequiresExactApproval(t *testing.T) {
	server := newEnterpriseTestServer(t)
	defer server.Close()

	unapproved := enterpriseGet(t, server, "/api/v1/skills/%40platform.skill%2Fpdf-skill/install-target?version=1.0.0", "token-a")
	defer unapproved.Body.Close()
	if unapproved.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for an unapproved version, got %d", unapproved.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(unapproved.Body).Decode(&body); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if body.Error.Code != "not_approved" {
		t.Fatalf("expected not_approved, got %q", body.Error.Code)
	}

	approved := enterpriseGet(t, server, "/api/v1/skills/%40platform.skill%2Fpdf-skill/install-target?version=1.2.0", "token-a")
	defer approved.Body.Close()
	if approved.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for the approved version, got %d", approved.StatusCode)
	}

	foreign := enterpriseGet(t, server, "/api/v1/skills/%40platform.skill%2Fpdf-skill/install-target?version=1.2.0", "token-b")
	defer foreign.Body.Close()
	if foreign.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for another tenant, got %d", foreign.StatusCode)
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

// A revocation must stop the very next install, not the one after the read
// cache expires. Resolution answers carry an authorization decision, so the
// catalog route may not serve them from its five-second read cache.
func TestEnterpriseRevocationBeatsTheReadCache(t *testing.T) {
	server := newEnterpriseTestServer(t)
	defer server.Close()

	const path = "/api/v1/skills/%40platform.skill%2Fpdf-skill/install-target?version=1.2.0"
	approved := enterpriseGet(t, server, path, "token-a")
	approved.Body.Close()
	if approved.StatusCode != http.StatusOK {
		t.Fatalf("expected the approved version to resolve, got %d", approved.StatusCode)
	}

	body := bytes.NewBufferString(`{"name":"@platform.skill/pdf-skill","version":"1.2.0","integrity":"sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d2be5a6e7c9a1c4a4b2d9e0f1","severity":"critical","action":"block-new","reason":"cache regression test"}`)
	request, err := http.NewRequest(http.MethodPost, server.URL+"/api/v1/enterprise/skills/revocations", body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer token-admin-a")
	request.Header.Set("Content-Type", "application/json")
	revoked, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer revoked.Body.Close()
	if revoked.StatusCode != http.StatusCreated {
		t.Fatalf("expected the revocation to be accepted, got %d", revoked.StatusCode)
	}

	after := enterpriseGet(t, server, path, "token-a")
	defer after.Body.Close()
	if after.StatusCode != http.StatusForbidden {
		t.Fatalf("expected the revoked version to be refused immediately, got %d", after.StatusCode)
	}
}
