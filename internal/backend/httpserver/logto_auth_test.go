package httpserver

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	"skill_registry/internal/platform/auth"
)

const (
	logtoServerIssuer   = "https://logto.mock.example/oidc"
	logtoServerAudience = "https://skills.dsh.example/api"
)

type serverLogtoKey struct {
	keyID string
	key   *rsa.PrivateKey
}

func newServerLogtoKey(t *testing.T, keyID string) serverLogtoKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return serverLogtoKey{keyID: keyID, key: key}
}

func (k serverLogtoKey) jwksServer(t *testing.T) *httptest.Server {
	t.Helper()
	document, err := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "RSA",
		"kid": k.keyID,
		"alg": "RS256",
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(k.key.PublicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.key.PublicKey.E)).Bytes()),
	}}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(document)
	}))
	t.Cleanup(server.Close)
	return server
}

func (k serverLogtoKey) token(t *testing.T, overrides map[string]any) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{
		"iss":             logtoServerIssuer,
		"aud":             logtoServerAudience,
		"sub":             "member-a",
		"organization_id": "tenant-a",
		"scope":           "skill:consume",
		"roles":           []string{"$roles"},
		"subject_type":    "user",
		"iat":             now.Unix(),
		"exp":             now.Add(5 * time.Minute).Unix(),
		"jti":             "token-1",
	}
	for key, value := range overrides {
		if value == nil {
			delete(claims, key)
			continue
		}
		claims[key] = value
	}
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "at+jwt", "kid": k.keyID})
	payload, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func newLogtoEnterpriseServer(t *testing.T, jwksURL string) *httptest.Server {
	t.Helper()
	server := NewServer(ServerConfig{
		Repository: cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		AuthMode:   auth.AuthModeLogto,
		Logto: &auth.LogtoConfig{
			Issuer:   logtoServerIssuer,
			Audience: logtoServerAudience,
			JWKSURL:  jwksURL,
		},
		AuthTokens: map[string]auth.TokenConfig{
			"token-a": {TenantID: "tenant-a", SubjectID: "member-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
		},
		Enterprise: &enterprise.Config{
			Enabled:   true,
			TenantIDs: []string{"tenant-a", "tenant-b"},
			Ownership: map[string]string{"@platform.skill/pdf-skill": "tenant-a"},
			Approvals: []enterprise.SeedApproval{
				{PackageName: "@platform.skill/pdf-skill", Version: "1.2.0", Decision: "approved"},
			},
		},
	})
	return httptest.NewServer(server.Handler())
}

func TestLogtoOrganizationTokenDrivesEnterpriseAuthorization(t *testing.T) {
	signingKey := newServerLogtoKey(t, "key-1")
	jwks := signingKey.jwksServer(t)
	server := newLogtoEnterpriseServer(t, jwks.URL)
	defer server.Close()

	installPath := "/api/v1/enterprise/skills/%40platform.skill%2Fpdf-skill/install-target?version=1.2.0"
	cases := []struct {
		name       string
		token      string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "organization token with skill:consume resolves the install target",
			token:      signingKey.token(t, nil),
			wantStatus: http.StatusOK,
		},
		{
			name:       "organization token without skill:consume is refused",
			token:      signingKey.token(t, map[string]any{"scope": "skill:read"}),
			wantStatus: http.StatusForbidden,
			wantCode:   "scope_missing",
		},
		{
			name:       "another organization cannot reach the tenant's skill",
			token:      signingKey.token(t, map[string]any{"organization_id": "tenant-b"}),
			wantStatus: http.StatusForbidden,
			wantCode:   "not_visible",
		},
		{
			name:       "configured static token is ignored in logto mode",
			token:      "token-a",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "token for another audience is refused",
			token:      signingKey.token(t, map[string]any{"aud": "https://api.dsh.example/enterprise"}),
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "token without organization is refused",
			token:      signingKey.token(t, map[string]any{"organization_id": nil}),
			wantStatus: http.StatusUnauthorized,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response := enterpriseGet(t, server, installPath, testCase.token)
			defer response.Body.Close()
			if response.StatusCode != testCase.wantStatus {
				body, _ := io.ReadAll(response.Body)
				t.Fatalf("expected %d, got %d body %s", testCase.wantStatus, response.StatusCode, body)
			}
			if testCase.wantCode == "" {
				return
			}
			var payload struct {
				Code string `json:"code"`
			}
			if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if payload.Code != testCase.wantCode {
				t.Fatalf("expected error code %q, got %q", testCase.wantCode, payload.Code)
			}
		})
	}
}

func TestLogtoCatalogActionRequiresSkillReadScope(t *testing.T) {
	signingKey := newServerLogtoKey(t, "key-1")
	jwks := signingKey.jwksServer(t)
	server := newLogtoEnterpriseServer(t, jwks.URL)
	defer server.Close()

	listPath := "/api/v1/skills?pageSize=50&include_retired=true"
	reader := enterpriseGet(t, server, listPath, signingKey.token(t, map[string]any{"scope": "skill:read"}))
	defer reader.Body.Close()
	if reader.StatusCode != http.StatusOK {
		t.Fatalf("expected catalog read with skill:read to succeed, got %d", reader.StatusCode)
	}

	consumer := enterpriseGet(t, server, listPath, signingKey.token(t, map[string]any{"scope": "skill:consume"}))
	defer consumer.Body.Close()
	if consumer.StatusCode != http.StatusForbidden {
		t.Fatalf("expected catalog read without skill:read to be refused, got %d", consumer.StatusCode)
	}
}

func TestLogtoReportsAcceptHostReportScope(t *testing.T) {
	signingKey := newServerLogtoKey(t, "key-1")
	jwks := signingKey.jwksServer(t)
	server := newLogtoEnterpriseServer(t, jwks.URL)
	defer server.Close()

	postReport := func(token string) int {
		request, err := http.NewRequest(http.MethodPost, server.URL+"/api/v1/enterprise/skills/reports", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		response.Body.Close()
		return response.StatusCode
	}

	hostToken := signingKey.token(t, map[string]any{
		"sub":             "host-poc-1",
		"subject_type":    "service",
		"scope":           "host:report host:sync",
		"organization_id": "tenant-a",
	})
	if status := postReport(hostToken); status == http.StatusUnauthorized || status == http.StatusForbidden {
		t.Fatalf("host:report token must pass the reports gate, got %d", status)
	}
	userToken := signingKey.token(t, map[string]any{"scope": "skill:read"})
	if status := postReport(userToken); status != http.StatusForbidden {
		t.Fatalf("token without a report scope must be refused, got %d", status)
	}
}

func TestLogtoPolicyReadsRequireSkillReadScope(t *testing.T) {
	signingKey := newServerLogtoKey(t, "key-1")
	jwks := signingKey.jwksServer(t)
	server := newLogtoEnterpriseServer(t, jwks.URL)
	defer server.Close()

	for _, path := range []string{"/api/v1/enterprise/skills/policies/effective", "/api/v1/enterprise/skills/revocations", "/api/v1/enterprise/skills/whoami"} {
		reader := enterpriseGet(t, server, path, signingKey.token(t, map[string]any{"scope": "skill:read"}))
		reader.Body.Close()
		if reader.StatusCode == http.StatusUnauthorized || reader.StatusCode == http.StatusForbidden {
			t.Fatalf("%s with skill:read must pass the gate, got %d", path, reader.StatusCode)
		}
		consumer := enterpriseGet(t, server, path, signingKey.token(t, map[string]any{"scope": "skill:consume"}))
		consumer.Body.Close()
		if consumer.StatusCode != http.StatusForbidden {
			t.Fatalf("%s without skill:read must be refused, got %d", path, consumer.StatusCode)
		}
	}
}
