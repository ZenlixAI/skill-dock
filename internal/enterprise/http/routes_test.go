package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	enterprisehttp "skill_registry/internal/enterprise/http"
	"skill_registry/internal/platform/auth"
)

const (
	testPackage = "@platform.skill/pdf-skill"
	testVersion = "1.2.0"

	testSigningKeyPEM = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEICIZANFFJqLt2A7sGfv8bv5eyD0jYnUhcxwjX0t2auKa\n-----END PRIVATE KEY-----\n"
)

type testHarness struct {
	engine    *gin.Engine
	service   *enterprise.Service
	integrity string
}

type harnessOptions struct {
	// approvalIntegrity overrides the seeded approval digest; empty means the
	// digest the sample catalog actually carries.
	approvalIntegrity string
	debug             bool
	graceCap          int
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	return newTestHarnessWith(t, harnessOptions{debug: true})
}

func newTestHarnessWithApprovalIntegrity(t *testing.T, approvalIntegrity string) *testHarness {
	t.Helper()
	return newTestHarnessWith(t, harnessOptions{approvalIntegrity: approvalIntegrity, debug: true})
}

func newTestHarnessWith(t *testing.T, options harnessOptions) *testHarness {
	t.Helper()
	repository := cataloginfra.NewMemoryRepository(cataloginfra.SampleData())
	resolution, err := repository.ResolveInstallTarget(context.Background(), testPackage, testVersion)
	if err != nil {
		t.Fatalf("resolve sample install target: %v", err)
	}
	integrity := resolution.SkillManifestDigest
	if integrity == "" {
		t.Fatalf("sample catalog has no SKILL.md digest for %s@%s", testPackage, testVersion)
	}
	seededIntegrity := integrity
	if options.approvalIntegrity != "" {
		seededIntegrity = options.approvalIntegrity
	}

	service, err := enterprise.NewService(enterprise.Config{
		Enabled: true,
		Debug:   options.debug,
		Principals: map[string]enterprise.PrincipalConfig{
			"admin-a":    {TenantID: "tenant-a", SubjectID: "admin-a", SubjectType: "user", Roles: []string{"admin"}, Scopes: []string{"skill:approve", "skill:consume", "skill:report"}},
			"member-a":   {TenantID: "tenant-a", SubjectID: "member-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
			"admin-b":    {TenantID: "tenant-b", SubjectID: "admin-b", SubjectType: "user", Roles: []string{"admin"}, Scopes: []string{"skill:approve", "skill:consume", "skill:report"}},
			"security-a": {TenantID: "tenant-a", SubjectID: "security-a", SubjectType: "user", Roles: []string{"security-admin"}, Scopes: []string{"policy:revoke", "skill:read"}},
			"reader-a":   {TenantID: "tenant-a", SubjectID: "reader-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:read"}},
		},
		TenantIDs:            []string{"tenant-a", "tenant-b"},
		Ownership:            map[string]string{testPackage: "tenant-a"},
		Approvals:            []enterprise.SeedApproval{{PackageName: testPackage, Version: testVersion, Integrity: seededIntegrity, Decision: "approved", Capabilities: []string{}}},
		SigningKeyPEM:        testSigningKeyPEM,
		KeyID:                "control-plane-2026-12",
		ReadRepository:       repository,
		MaxRevocationGraceMs: options.graceCap,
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

	return &testHarness{engine: engine, service: service, integrity: integrity}
}

func (h *testHarness) request(t *testing.T, method string, path string, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, request)
	return recorder
}

type effectiveResponse struct {
	Policy      enterprise.PolicyEnvelope `json:"policy"`
	Revocations enterprise.RevocationList `json:"revocations"`
}

func (h *testHarness) effective(t *testing.T, token string) effectiveResponse {
	t.Helper()
	recorder := h.request(t, http.MethodGet, "/api/v1/enterprise/skills/policies/effective", token, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("effective policy status: got %d body %s", recorder.Code, recorder.Body.String())
	}
	var response effectiveResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode effective policy: %v", err)
	}
	return response
}

func TestEnterpriseUnauthenticatedReturns401(t *testing.T) {
	harness := newTestHarness(t)
	recorder := harness.request(t, http.MethodGet, "/api/v1/enterprise/skills/policies/effective", "", nil)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recorder.Code)
	}
	assertErrorCode(t, recorder, "unauthorized")
}

func TestApprovalBumpsPolicyRevisionAndSignatureVerifies(t *testing.T) {
	harness := newTestHarness(t)
	before := harness.effective(t, "member-a")
	if before.Policy.Revision != 1 {
		t.Fatalf("expected baseline revision 1, got %d", before.Policy.Revision)
	}

	recorder := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/approvals", "admin-a", enterprise.ApproveInput{
		PackageName:  testPackage,
		Version:      testVersion,
		Integrity:    harness.integrity,
		Capabilities: []string{"fs.read"},
		Decision:     "approved",
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body %s", recorder.Code, recorder.Body.String())
	}

	after := harness.effective(t, "member-a")
	if after.Policy.Revision != before.Policy.Revision+1 {
		t.Fatalf("expected revision %d, got %d", before.Policy.Revision+1, after.Policy.Revision)
	}
	if after.Policy.Subject.Kind != "tenant" || after.Policy.Subject.ID != "tenant-a" {
		t.Fatalf("unexpected subject %+v", after.Policy.Subject)
	}
	if len(after.Policy.Body.Approvals) != 1 {
		t.Fatalf("expected one approval, got %d", len(after.Policy.Body.Approvals))
	}

	keyRecorder := harness.request(t, http.MethodGet, "/api/v1/enterprise/debug/signing-key", "admin-a", nil)
	if keyRecorder.Code != http.StatusOK {
		t.Fatalf("signing key status: got %d", keyRecorder.Code)
	}
	var keyResponse struct {
		KeyID        string `json:"keyId"`
		PublicKeyPEM string `json:"publicKeyPem"`
	}
	if err := json.Unmarshal(keyRecorder.Body.Bytes(), &keyResponse); err != nil {
		t.Fatalf("decode signing key: %v", err)
	}
	publicKey, err := enterprise.ParsePublicKeyPEM(keyResponse.PublicKeyPEM)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	if err := enterprise.VerifyDocumentSignature(after.Policy, publicKey); err != nil {
		t.Fatalf("verify policy signature: %v", err)
	}
	if err := enterprise.ValidatePolicyEnvelope(after.Policy, time.Now().UTC(), publicKey); err != nil {
		t.Fatalf("validate policy envelope: %v", err)
	}
}

func TestReportReplayIsDeduplicated(t *testing.T) {
	harness := newTestHarness(t)
	before := harness.service.AuditCount("tenant-a")
	event := enterprise.RuntimeEvent{
		SchemaVersion:      "1",
		EventID:            "event-1",
		TenantID:           "tenant-a",
		HostID:             "host-a",
		Profile:            "default",
		AssetType:          "skill",
		Kind:               "observation",
		ObservationEpoch:   1,
		Sequence:           1,
		OccurredAt:         "2026-12-10T00:00:00Z",
		PolicyRevision:     1,
		RevocationRevision: 0,
		Entries: []enterprise.RuntimeEventEntry{{
			Name: testPackage, Version: testVersion, Integrity: harness.integrity, State: "effective", Result: "ok",
		}},
	}

	first := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/reports", "admin-a", event)
	if first.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d body %s", first.Code, first.Body.String())
	}
	second := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/reports", "admin-a", event)
	if second.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", second.Code)
	}
	var duplicate struct {
		Accepted  bool `json:"accepted"`
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &duplicate); err != nil {
		t.Fatalf("decode duplicate: %v", err)
	}
	if duplicate.Accepted || !duplicate.Duplicate {
		t.Fatalf("expected duplicate response, got %+v", duplicate)
	}
	if after := harness.service.AuditCount("tenant-a"); after != before+1 {
		t.Fatalf("expected one audit row for two posts, got delta %d", after-before)
	}
}

func TestRevocationBumpsRevisionAndBlocksInstall(t *testing.T) {
	harness := newTestHarness(t)
	installPath := "/api/v1/enterprise/skills/" + urlEscape(testPackage) + "/install-target?version=" + testVersion
	if recorder := harness.request(t, http.MethodGet, installPath, "member-a", nil); recorder.Code != http.StatusOK {
		t.Fatalf("expected approved install target 200, got %d body %s", recorder.Code, recorder.Body.String())
	}

	before := harness.effective(t, "member-a")
	recorder := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/revocations", "admin-a", enterprise.RevocationInput{
		Name:      testPackage,
		Version:   testVersion,
		Integrity: harness.integrity,
		Severity:  "high",
		Action:    "disable",
		Reason:    "test revocation",
	})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body %s", recorder.Code, recorder.Body.String())
	}

	after := harness.effective(t, "member-a")
	if after.Revocations.Revision != before.Revocations.Revision+1 {
		t.Fatalf("expected revocation revision %d, got %d", before.Revocations.Revision+1, after.Revocations.Revision)
	}
	if after.Policy.RevocationRevision != before.Policy.RevocationRevision+1 {
		t.Fatalf("expected policy revocationRevision %d, got %d", before.Policy.RevocationRevision+1, after.Policy.RevocationRevision)
	}

	blocked := harness.request(t, http.MethodGet, installPath, "member-a", nil)
	if blocked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for revoked version, got %d body %s", blocked.Code, blocked.Body.String())
	}
	assertErrorCode(t, blocked, "revoked")
}

func TestDisableRevocationCarriesAGraceWithinTheTenantCap(t *testing.T) {
	harness := newTestHarnessWith(t, harnessOptions{debug: true, graceCap: 3600000})
	path := "/api/v1/enterprise/skills/revocations"
	base := enterprise.RevocationInput{
		Name:      testPackage,
		Version:   testVersion,
		Integrity: harness.integrity,
		Severity:  "high",
		Action:    "disable",
		Reason:    "test revocation",
	}

	overCap := base
	overCap.GraceMs = 7200000
	recorder := harness.request(t, http.MethodPost, path, "admin-a", overCap)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a grace over the tenant cap, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "grace_exceeds_cap")

	onBlockNew := base
	onBlockNew.Action = "block-new"
	onBlockNew.GraceMs = 60000
	recorder = harness.request(t, http.MethodPost, path, "admin-a", onBlockNew)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a grace on block-new, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "grace_not_applicable")

	negative := base
	negative.GraceMs = -1
	recorder = harness.request(t, http.MethodPost, path, "admin-a", negative)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a negative grace, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "invalid_request")

	granted := base
	granted.GraceMs = 600000
	recorder = harness.request(t, http.MethodPost, path, "admin-a", granted)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a disable with a grace inside the cap, got %d body %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		Revocation enterprise.Revocation `json:"revocation"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode revocation: %v", err)
	}
	if created.Revocation.GraceMs != 600000 {
		t.Fatalf("expected graceMs 600000 on the revocation, got %d", created.Revocation.GraceMs)
	}

	effective := harness.effective(t, "member-a")
	if effective.Policy.Body.MaxRevocationGraceMs != 3600000 {
		t.Fatalf("expected the policy to carry the tenant grace cap 3600000, got %d", effective.Policy.Body.MaxRevocationGraceMs)
	}
	if len(effective.Revocations.Revocations) != 1 || effective.Revocations.Revocations[0].GraceMs != 600000 {
		t.Fatalf("expected the effective revocation to carry graceMs 600000, got %+v", effective.Revocations.Revocations)
	}
}

func TestCrossTenantInstallTargetIsNotVisible(t *testing.T) {
	harness := newTestHarness(t)
	path := "/api/v1/enterprise/skills/" + urlEscape(testPackage) + "/install-target?version=" + testVersion
	recorder := harness.request(t, http.MethodGet, path, "admin-b", nil)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "not_visible")
}

func TestDebugSurfaceRequiresAdminScope(t *testing.T) {
	harness := newTestHarness(t)
	member := harness.request(t, http.MethodGet, "/api/v1/enterprise/debug/state", "member-a", nil)
	if member.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", member.Code)
	}
	assertErrorCode(t, member, "scope_missing")

	admin := harness.request(t, http.MethodGet, "/api/v1/enterprise/debug/state", "admin-a", nil)
	if admin.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body %s", admin.Code, admin.Body.String())
	}
	var state enterprise.DebugState
	if err := json.Unmarshal(admin.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode debug state: %v", err)
	}
	if state.SigningKeyID == "" || len(state.Tenants) != 2 {
		t.Fatalf("unexpected debug state %+v", state)
	}
}

func assertErrorCode(t *testing.T, recorder *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", recorder.Body.String(), err)
	}
	if body.Code != want {
		t.Fatalf("expected error code %q, got %q body %s", want, body.Code, recorder.Body.String())
	}
}

func urlEscape(packageName string) string {
	return strings.NewReplacer("@", "%40", "/", "%2F").Replace(packageName)
}

func TestInstallTargetRejectsApprovalDigestDrift(t *testing.T) {
	harness := newTestHarnessWithApprovalIntegrity(t, "sha256:"+strings.Repeat("ab", 32))
	installPath := "/api/v1/enterprise/skills/" + urlEscape(testPackage) + "/install-target?version=" + testVersion
	recorder := harness.request(t, http.MethodGet, installPath, "member-a", nil)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for drifted digest, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "integrity_mismatch")
}

func TestApprovalRequiresTheCatalogDigest(t *testing.T) {
	harness := newTestHarness(t)
	recorder := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/approvals", "admin-a", enterprise.ApproveInput{
		PackageName: testPackage,
		Version:     testVersion,
		Integrity:   "sha256:" + strings.Repeat("cd", 32),
		Decision:    "approved",
	})
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a digest the catalog does not carry, got %d body %s", recorder.Code, recorder.Body.String())
	}
	assertErrorCode(t, recorder, "integrity_mismatch")

	accepted := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/approvals", "admin-a", enterprise.ApproveInput{
		PackageName: testPackage,
		Version:     testVersion,
		Integrity:   harness.integrity,
		Decision:    "approved",
	})
	if accepted.Code != http.StatusCreated {
		t.Fatalf("expected 201 for the catalog digest, got %d body %s", accepted.Code, accepted.Body.String())
	}
}

func TestDebugRoutesNeedExplicitDebugMode(t *testing.T) {
	harness := newTestHarnessWith(t, harnessOptions{})
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/enterprise/debug/state"},
		{http.MethodGet, "/api/v1/enterprise/debug/signing-key"},
		{http.MethodPost, "/api/v1/enterprise/debug/reset"},
	} {
		if recorder := harness.request(t, route.method, route.path, "admin-a", nil); recorder.Code != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404 without debug mode, got %d", route.method, route.path, recorder.Code)
		}
	}
}

func TestWhoamiReportsAuthenticatedPrincipal(t *testing.T) {
	harness := newTestHarness(t)
	recorder := harness.request(t, http.MethodGet, "/api/v1/enterprise/skills/whoami", "admin-a", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		TenantID  string `json:"tenantId"`
		Principal struct {
			TenantID  string   `json:"tenantId"`
			SubjectID string   `json:"subjectId"`
			Roles     []string `json:"roles"`
			Scopes    []string `json:"scopes"`
		} `json:"principal"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if payload.TenantID != "tenant-a" || payload.Principal.TenantID != "tenant-a" || payload.Principal.SubjectID != "admin-a" {
		t.Fatalf("unexpected whoami identity: %+v", payload)
	}
	if !containsString(payload.Principal.Scopes, "skill:approve") || !containsString(payload.Principal.Roles, "admin") {
		t.Fatalf("whoami must carry roles and scopes: %+v", payload.Principal)
	}
	anonymous := harness.request(t, http.MethodGet, "/api/v1/enterprise/skills/whoami", "", nil)
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a token, got %d", anonymous.Code)
	}
}

func TestRevocationScopeIsSeparateFromApprovalScope(t *testing.T) {
	harness := newTestHarness(t)
	input := enterprise.RevocationInput{
		Name:      testPackage,
		Version:   testVersion,
		Integrity: harness.integrity,
		Severity:  "high",
		Action:    "disable",
		Reason:    "security withdrawal",
	}
	refused := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/revocations", "reader-a", input)
	if refused.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for skill:read only, got %d body %s", refused.Code, refused.Body.String())
	}
	assertErrorCode(t, refused, enterprise.CodeScopeMissing)
	created := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/revocations", "security-a", input)
	if created.Code != http.StatusCreated {
		t.Fatalf("expected 201 for policy:revoke, got %d body %s", created.Code, created.Body.String())
	}
	approval := harness.request(t, http.MethodPost, "/api/v1/enterprise/skills/approvals", "security-a", map[string]any{
		"packageName": testPackage,
		"version":     testVersion,
		"integrity":   harness.integrity,
		"decision":    "approved",
	})
	if approval.Code != http.StatusForbidden {
		t.Fatalf("policy:revoke alone must not grant approvals, got %d body %s", approval.Code, approval.Body.String())
	}
}
