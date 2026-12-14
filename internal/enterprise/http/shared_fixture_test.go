package http_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	enterprisehttp "skill_registry/internal/enterprise/http"
	"skill_registry/internal/platform/auth"
)

// sharedEnterpriseFixture is the one principals table both control planes read.
// The node control plane lives in the sibling repository; a checkout without it
// skips these cases rather than inventing a second copy of the file.
func sharedEnterpriseFixture(t *testing.T) string {
	t.Helper()
	if path := strings.TrimSpace(os.Getenv("ENTERPRISE_SHARED_FIXTURE")); path != "" {
		return path
	}
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "dsh-zenlix-enterprise", "fixtures", "enterprise", "fixture.json"))
	if err != nil {
		t.Fatalf("resolve shared fixture path: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("shared enterprise fixture not found at %s", path)
	}
	return path
}

func newHarnessFromFixtureFile(t *testing.T, fixturePath string) *testHarness {
	t.Helper()
	repository := cataloginfra.NewMemoryRepository(cataloginfra.SampleData())
	service, err := enterprise.NewService(enterprise.Config{
		Enabled:        true,
		Debug:          true,
		FixturePath:    fixturePath,
		SigningKeyPEM:  testSigningKeyPEM,
		KeyID:          "control-plane-2026-12",
		ReadRepository: repository,
	})
	if err != nil {
		t.Fatalf("new enterprise service: %v", err)
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.UseRawPath = true
	engine.UnescapePathValues = false
	engine.Use(func(context *gin.Context) {
		if principal, ok := service.Authenticate(context.Request); ok {
			context.Request = context.Request.WithContext(auth.ContextWithPrincipal(context.Request.Context(), principal))
		}
		context.Next()
	})
	enterprisehttp.RegisterRoutes(engine, service)
	return &testHarness{engine: engine, service: service}
}

func sharedFixtureReport(eventID string) enterprise.RuntimeEvent {
	integrity := "sha256:7aeecebe3b9ceac83c1d72a8827edc4455be3c4e9026c7e1c7b716a880e8fb5b"
	return enterprise.RuntimeEvent{
		SchemaVersion:      "1",
		EventID:            eventID,
		TenantID:           "tenant-a",
		HostID:             "host-poc-1",
		Profile:            "default",
		AssetType:          "skill",
		Kind:               "observation",
		ObservationEpoch:   1,
		Sequence:           1,
		OccurredAt:         "2026-12-10T00:00:00Z",
		PolicyRevision:     1,
		RevocationRevision: 0,
		Entries: []enterprise.RuntimeEventEntry{{
			Name: "@zenlix/dsh-skill-demo", Version: "1.0.0",
			Integrity: &integrity,
			State:     "effective", Result: "ok",
		}},
	}
}

func TestSharedFixtureCarriesBothScopeFamilies(t *testing.T) {
	fixture, err := enterprise.LoadFixture(sharedEnterpriseFixture(t))
	if err != nil {
		t.Fatalf("load shared fixture: %v", err)
	}
	byToken := map[string]enterprise.FixturePrincipal{}
	for _, principal := range fixture.Principals {
		byToken[principal.Token] = principal
	}
	hostAdmin, ok := byToken["poc-token-tenant-a-admin"]
	if !ok {
		t.Fatalf("shared fixture has no plugin host admin principal")
	}
	for _, scope := range []string{"plugin:admin", "skill:approve", "skill:report"} {
		if !containsString(hostAdmin.Scopes, scope) {
			t.Fatalf("host admin principal is missing %s: %v", scope, hostAdmin.Scopes)
		}
	}
	for _, token := range []string{"demo-admin-a", "demo-member-a", "demo-admin-b", "demo-member-b"} {
		if _, ok := byToken[token]; !ok {
			t.Fatalf("shared fixture has no skill demo principal %s", token)
		}
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func TestSharedFixtureScopesDriveSkillScopeChecks(t *testing.T) {
	canonical := sharedEnterpriseFixture(t)
	h := newHarnessFromFixtureFile(t, canonical)
	recorder := h.request(t, http.MethodPost, "/api/v1/enterprise/skills/reports", "demo-admin-a", sharedFixtureReport("shared-1"))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for demo-admin-a, got %d body %s", recorder.Code, recorder.Body.String())
	}

	raw, err := os.ReadFile(canonical)
	if err != nil {
		t.Fatalf("read shared fixture: %v", err)
	}
	var fixture map[string]any
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("decode shared fixture: %v", err)
	}
	principals, _ := fixture["principals"].([]any)
	edited := false
	for _, item := range principals {
		entry, _ := item.(map[string]any)
		if entry["token"] != "demo-admin-a" {
			continue
		}
		scopes, _ := entry["scopes"].([]any)
		kept := make([]any, 0, len(scopes))
		for _, scope := range scopes {
			if scope != "skill:report" {
				kept = append(kept, scope)
			}
		}
		entry["scopes"] = kept
		edited = true
	}
	if !edited {
		t.Fatalf("shared fixture has no demo-admin-a principal")
	}
	patched, err := json.Marshal(fixture)
	if err != nil {
		t.Fatalf("encode patched fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "fixture.json")
	if err := os.WriteFile(path, patched, 0o600); err != nil {
		t.Fatalf("write patched fixture: %v", err)
	}

	trimmed := newHarnessFromFixtureFile(t, path)
	refused := trimmed.request(t, http.MethodPost, "/api/v1/enterprise/skills/reports", "demo-admin-a", sharedFixtureReport("shared-2"))
	if refused.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after removing skill:report, got %d body %s", refused.Code, refused.Body.String())
	}
	assertErrorCode(t, refused, enterprise.CodeScopeMissing)
}
