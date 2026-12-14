package httpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
)

const (
	approvedTarballPath   = "/platform.skill/pdf-skill/-/pdf-skill-1.2.0.tgz"
	unapprovedTarballPath = "/platform.skill/pdf-skill/-/pdf-skill-1.1.0.tgz"
)

type npmGateUpstream struct {
	server         *httptest.Server
	mu             sync.Mutex
	requests       []string
	authorizations []string
}

func newNPMGateUpstream(t *testing.T) *npmGateUpstream {
	t.Helper()
	upstream := &npmGateUpstream{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		upstream.mu.Lock()
		upstream.requests = append(upstream.requests, request.URL.Path)
		upstream.authorizations = append(upstream.authorizations, request.Header.Get("Authorization"))
		upstream.mu.Unlock()

		if strings.HasSuffix(request.URL.Path, ".tgz") {
			writer.Header().Set("Content-Type", "application/octet-stream")
			_, _ = writer.Write([]byte("tarball:" + request.URL.Path))
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"name":"` + request.URL.Path + `","versions":{}}`))
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *npmGateUpstream) seen() ([]string, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.requests...), append([]string(nil), u.authorizations...)
}

type npmGateFixture struct {
	server   *httptest.Server
	upstream *npmGateUpstream
}

func newNPMGateFixture(t *testing.T) npmGateFixture {
	t.Helper()
	upstream := newNPMGateUpstream(t)
	server := NewServer(ServerConfig{
		Repository:                   cataloginfra.NewMemoryRepository(cataloginfra.SampleDataWithRegistryBase(upstream.server.URL)),
		NPMRegistryURL:               upstream.server.URL,
		NPMRegistryReadAuthorization: "Bearer registry-read",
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
			Approvals: []enterprise.SeedApproval{
				{PackageName: "@platform.skill/pdf-skill", Version: "1.2.0", Decision: "approved"},
				{PackageName: "@platform.skill/code-review", Version: "0.9.0", Decision: "approved"},
			},
		},
	})
	return npmGateFixture{server: httptest.NewServer(server.Handler()), upstream: upstream}
}

func (f npmGateFixture) get(t *testing.T, path string, token string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, f.server.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return response, body
}

func decodeRefusalCode(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode refusal %q: %v", string(body), err)
	}
	return payload.Error.Code
}

func TestNPMRegistryRefusesAnAnonymousCaller(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+approvedTarballPath, "")
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an anonymous caller, got %d: %s", response.StatusCode, string(body))
	}
	if code := decodeRefusalCode(t, body); code != "unauthorized" {
		t.Fatalf("expected the unauthorized code, got %q", code)
	}
	if strings.Contains(string(body), "tarball:") {
		t.Fatalf("the refusal carried artifact bytes: %s", string(body))
	}
	if requests, _ := fixture.upstream.seen(); len(requests) != 0 {
		t.Fatalf("an anonymous call reached the artifact repository: %v", requests)
	}
}

func TestNPMRegistryServesAnApprovedVersionWithTheRegistryCredential(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+approvedTarballPath, "token-a")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected the approved artifact, got %d: %s", response.StatusCode, string(body))
	}
	if string(body) != "tarball:"+approvedTarballPath {
		t.Fatalf("unexpected artifact body %q", string(body))
	}

	requests, authorizations := fixture.upstream.seen()
	if len(requests) != 1 || requests[0] != approvedTarballPath {
		t.Fatalf("unexpected upstream requests %v", requests)
	}
	if authorizations[0] != "Bearer registry-read" {
		t.Fatalf("the caller token reached the artifact repository: %q", authorizations[0])
	}
}

func TestNPMRegistryRefusesAnotherTenantsPackage(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+approvedTarballPath, "token-b")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 across tenants, got %d: %s", response.StatusCode, string(body))
	}
	if code := decodeRefusalCode(t, body); code != enterprise.CodeNotVisible {
		t.Fatalf("expected %q, got %q", enterprise.CodeNotVisible, code)
	}
	if strings.Contains(string(body), "tarball:") {
		t.Fatalf("the refusal carried artifact bytes: %s", string(body))
	}
	if requests, _ := fixture.upstream.seen(); len(requests) != 0 {
		t.Fatalf("a cross-tenant call reached the artifact repository: %v", requests)
	}
}

func TestNPMRegistryRefusesAnUnapprovedVersion(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+unapprovedTarballPath, "token-a")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for a version outside the approval list, got %d: %s", response.StatusCode, string(body))
	}
	if code := decodeRefusalCode(t, body); code != enterprise.CodeNotApproved {
		t.Fatalf("expected %q, got %q", enterprise.CodeNotApproved, code)
	}
}

func TestNPMRegistryAppliesVisibilityToThePackument(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+"/@platform.skill/pdf-skill", "token-b")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for a packument another tenant owns, got %d: %s", response.StatusCode, string(body))
	}
	if code := decodeRefusalCode(t, body); code != enterprise.CodeNotVisible {
		t.Fatalf("expected %q, got %q", enterprise.CodeNotVisible, code)
	}

	response, body = fixture.get(t, npmRegistryMountPath+"/@platform.skill/pdf-skill", "token-a")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected the owner's packument, got %d: %s", response.StatusCode, string(body))
	}
}

func TestNPMRegistryRefusesAPathThatNamesNoPackage(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, npmRegistryMountPath+"/-/v1/search?text=pdf", "token-a")
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for a path with no package, got %d: %s", response.StatusCode, string(body))
	}
	if code := decodeRefusalCode(t, body); code != "invalid_request" {
		t.Fatalf("expected invalid_request, got %q", code)
	}
}

func TestEnterpriseInstallTargetPointsAtTheGatedMount(t *testing.T) {
	fixture := newNPMGateFixture(t)

	response, body := fixture.get(t, "/api/v1/enterprise/skills/"+url.PathEscape("@platform.skill/pdf-skill")+"/install-target?version=1.2.0", "token-a")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected the install target, got %d: %s", response.StatusCode, string(body))
	}
	var resolution struct {
		NPMRegistry        string `json:"npmRegistry"`
		TarballURL         string `json:"tarballUrl"`
		RegistryAccessMode string `json:"registryAccessMode"`
	}
	if err := json.Unmarshal(body, &resolution); err != nil {
		t.Fatalf("decode resolution: %v", err)
	}
	if resolution.RegistryAccessMode != "direct" {
		t.Fatalf("expected the client to be told to send its own credential, got %q", resolution.RegistryAccessMode)
	}
	expectedRegistry := fixture.server.URL + npmRegistryMountPath
	if resolution.NPMRegistry != expectedRegistry {
		t.Fatalf("expected the gated mount %q, got %q", expectedRegistry, resolution.NPMRegistry)
	}
	tarball, err := url.Parse(resolution.TarballURL)
	if err != nil {
		t.Fatalf("parse tarball url %q: %v", resolution.TarballURL, err)
	}
	if tarball.Host != strings.TrimPrefix(fixture.server.URL, "http://") || !strings.HasPrefix(tarball.Path, npmRegistryMountPath+"/") {
		t.Fatalf("the tarball url does not point at the gated mount: %q", resolution.TarballURL)
	}

	artifact, artifactBody := fixture.get(t, tarball.RequestURI(), "token-a")
	if artifact.StatusCode != http.StatusOK {
		t.Fatalf("expected the install target to be downloadable, got %d: %s", artifact.StatusCode, string(artifactBody))
	}
	refused, refusedBody := fixture.get(t, tarball.RequestURI(), "token-b")
	if refused.StatusCode != http.StatusForbidden {
		t.Fatalf("expected the install target to stay closed to another tenant, got %d: %s", refused.StatusCode, string(refusedBody))
	}
}

func TestCatalogInstallTargetSharesTheGatedContract(t *testing.T) {
	fixture := newNPMGateFixture(t)

	path := "/api/v1/skills/" + url.PathEscape("@platform.skill/pdf-skill") + "/install-target?version=1.2.0"
	response, body := fixture.get(t, path, "token-a")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected the catalog install target, got %d: %s", response.StatusCode, string(body))
	}
	var resolution struct {
		NPMRegistry        string `json:"npmRegistry"`
		RegistryAccessMode string `json:"registryAccessMode"`
	}
	if err := json.Unmarshal(body, &resolution); err != nil {
		t.Fatalf("decode resolution: %v", err)
	}
	if resolution.NPMRegistry != fixture.server.URL+npmRegistryMountPath || resolution.RegistryAccessMode != "direct" {
		t.Fatalf("the catalog route does not name the gated mount: %s", string(body))
	}

	refused, refusedBody := fixture.get(t, path, "token-b")
	if refused.StatusCode != http.StatusForbidden {
		t.Fatalf("expected the catalog route to refuse another tenant, got %d: %s", refused.StatusCode, string(refusedBody))
	}
	if code := decodeRefusalCode(t, refusedBody); code != enterprise.CodeNotVisible {
		t.Fatalf("expected %q, got %q", enterprise.CodeNotVisible, code)
	}
}
