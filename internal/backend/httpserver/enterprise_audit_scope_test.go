package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	persist "skill_registry/internal/platform/persistence"
)

type auditScopeFixture struct {
	server *httptest.Server
	store  *persist.SQLAuditStore
}

func newAuditScopeFixture(t *testing.T) auditScopeFixture {
	t.Helper()
	store, err := persist.NewSQLAuditStore(context.Background(), filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	server := NewServer(ServerConfig{
		Repository: cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		Audit:      store,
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
	return auditScopeFixture{server: httptest.NewServer(server.Handler()), store: store}
}

func (f auditScopeFixture) writeReleaseRecord(t *testing.T, token string, packageName string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPut, f.server.URL+"/api/v1/skills/"+url.PathEscape(packageName)+"/versions/1.2.0/release-record", strings.NewReader("{"))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 400 || response.StatusCode >= 500 {
		t.Fatalf("expected the write to be refused with a client error, got %d", response.StatusCode)
	}
}

func (f auditScopeFixture) auditEvents(t *testing.T, token string) (int, []string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, f.server.URL+"/api/v1/audit-events?pageSize=100", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return response.StatusCode, nil
	}
	var page struct {
		Items []struct {
			Actor string `json:"actor"`
		} `json:"items"`
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		t.Fatalf("decode audit page: %v", err)
	}
	actors := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		actors = append(actors, item.Actor)
	}
	return response.StatusCode, actors
}

func (f auditScopeFixture) governancePackages(t *testing.T, token string) []string {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, f.server.URL+"/api/v1/governance-changes?pageSize=100", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from governance-changes, got %d", response.StatusCode)
	}
	var page struct {
		Items []struct {
			PackageName string `json:"packageName"`
		} `json:"items"`
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		t.Fatalf("decode governance page: %v", err)
	}
	packages := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		packages = append(packages, item.PackageName)
	}
	return packages
}

func TestGovernanceChangesHidePackagesAnotherTenantOwns(t *testing.T) {
	fixture := newAuditScopeFixture(t)
	defer fixture.server.Close()

	tenantA := fixture.governancePackages(t, "token-a")
	tenantB := fixture.governancePackages(t, "token-b")

	if !contains(tenantA, "@platform.skill/pdf-skill") {
		t.Fatalf("tenant-a should read the history of its own package, got %v", tenantA)
	}
	if contains(tenantB, "@platform.skill/pdf-skill") {
		t.Fatalf("tenant-b read the history of a package it does not own: %v", tenantB)
	}
	if !contains(tenantB, "@community/legacy-notes") || !contains(tenantA, "@community/legacy-notes") {
		t.Fatalf("a package with no owner should stay readable to everyone, got %v and %v", tenantA, tenantB)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestAuditEventsAreReadableOnlyByTheTenantThatProducedThem(t *testing.T) {
	fixture := newAuditScopeFixture(t)
	defer fixture.server.Close()

	fixture.writeReleaseRecord(t, "token-a", "@platform.skill/pdf-skill")
	fixture.writeReleaseRecord(t, "token-b", "@platform.skill/code-review")

	_, tenantAActors := fixture.auditEvents(t, "token-a")
	_, tenantBActors := fixture.auditEvents(t, "token-b")

	if len(tenantAActors) == 0 || len(tenantBActors) == 0 {
		t.Fatalf("expected both tenants to have their own events, got %v and %v", tenantAActors, tenantBActors)
	}
	for _, actor := range tenantAActors {
		if actor != "member-a" {
			t.Fatalf("tenant-a read an event of another tenant: %v", tenantAActors)
		}
	}
	for _, actor := range tenantBActors {
		if actor != "member-b" {
			t.Fatalf("tenant-b read an event of another tenant: %v", tenantBActors)
		}
	}
}

func TestAuditEventsLeftOutOfEveryTenantStayUnreadable(t *testing.T) {
	fixture := newAuditScopeFixture(t)
	defer fixture.server.Close()

	fixture.writeReleaseRecord(t, "token-a", "@platform.skill/pdf-skill")
	if err := fixture.store.Append(context.Background(), persist.AuditEvent{
		Action:      "release.record",
		Actor:       "legacy-worker",
		Role:        "publisher",
		Endpoint:    "/api/v1/skills/@platform.skill/pdf-skill/versions/1.2.0/release-record",
		Method:      http.MethodPut,
		PackageName: "@platform.skill/pdf-skill",
		Outcome:     "failed",
		StatusCode:  http.StatusBadRequest,
	}); err != nil {
		t.Fatalf("append legacy event: %v", err)
	}
	recorded, err := fixture.store.UntaggedTenantCount(context.Background())
	if err != nil {
		t.Fatalf("count untagged events: %v", err)
	}
	if recorded != 1 {
		t.Fatalf("expected one event without a tenant, got %d", recorded)
	}

	_, actors := fixture.auditEvents(t, "token-a")
	if len(actors) == 0 {
		t.Fatal("expected the tenant to keep reading its own events")
	}
	for _, actor := range actors {
		if actor == "legacy-worker" {
			t.Fatalf("an event without a tenant reached a tenant: %v", actors)
		}
	}
}

func TestAuditEventsRefuseAnUnknownToken(t *testing.T) {
	fixture := newAuditScopeFixture(t)
	defer fixture.server.Close()

	status, _ := fixture.auditEvents(t, "token-nope")
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an unknown token, got %d", status)
	}
}

func TestStartupReportsHowManyEventsCarryNoTenant(t *testing.T) {
	store, err := persist.NewSQLAuditStore(context.Background(), filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := store.Append(context.Background(), persist.AuditEvent{
			Action:      "release.record",
			Actor:       "legacy-worker",
			PackageName: "@platform.skill/pdf-skill",
			Outcome:     "succeeded",
			StatusCode:  http.StatusOK,
		}); err != nil {
			t.Fatalf("append legacy event: %v", err)
		}
	}
	var output bytes.Buffer
	NewServer(ServerConfig{
		Repository: cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		Audit:      store,
		Logger:     log.New(&output, "", 0),
		Enterprise: &enterprise.Config{Enabled: true, TenantIDs: []string{"tenant-a"}},
	})
	if !strings.Contains(output.String(), `"event":"audit_legacy_rows","count":2`) {
		t.Fatalf("expected the startup line to name the untagged count, got %q", output.String())
	}
}
