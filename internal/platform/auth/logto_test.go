package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testLogtoIssuer   = "https://logto.mock.example/oidc"
	testLogtoAudience = "https://skills.dsh.example/api"
)

type logtoTestKey struct {
	keyID string
	key   *rsa.PrivateKey
}

func newLogtoTestKey(t *testing.T, keyID string) logtoTestKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return logtoTestKey{keyID: keyID, key: key}
}

func logtoTestJWKS(keys ...logtoTestKey) []byte {
	entries := make([]map[string]any, 0, len(keys))
	for _, item := range keys {
		entries = append(entries, map[string]any{
			"kty": "RSA",
			"kid": item.keyID,
			"alg": "RS256",
			"use": "sig",
			"n":   base64.RawURLEncoding.EncodeToString(item.key.PublicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(item.key.PublicKey.E)).Bytes()),
		})
	}
	body, _ := json.Marshal(map[string]any{"keys": entries})
	return body
}

func logtoTestToken(t *testing.T, signingKey logtoTestKey, header map[string]any, claims map[string]any) string {
	t.Helper()
	encodedHeader, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	encodedClaims, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(encodedHeader) + "." + base64.RawURLEncoding.EncodeToString(encodedClaims)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, signingKey.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func logtoTestClaims() map[string]any {
	now := time.Now()
	return map[string]any{
		"iss":             testLogtoIssuer,
		"aud":             testLogtoAudience,
		"sub":             "user-member-a",
		"exp":             now.Add(5 * time.Minute).Unix(),
		"iat":             now.Unix(),
		"organization_id": "tenant-a",
		"scope":           "skill:read skill:consume",
		"roles":           []string{"消费成员"},
	}
}

func newLogtoTestAuthorizer(t *testing.T, server *httptest.Server, extra Config) *Authorizer {
	t.Helper()
	config := extra
	config.AuthMode = AuthModeLogto
	config.Logto = &LogtoConfig{
		Issuer:              testLogtoIssuer,
		Audience:            testLogtoAudience,
		JWKSURL:             server.URL,
		JWKSRefreshInterval: 20 * time.Millisecond,
	}
	return NewAuthorizer(config)
}

func TestLogtoVerifierAcceptsOrganizationToken(t *testing.T) {
	signingKey := newLogtoTestKey(t, "key-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(logtoTestJWKS(signingKey))
	}))
	defer server.Close()

	verifier, err := NewLogtoVerifier(LogtoConfig{
		Issuer:   testLogtoIssuer,
		Audience: testLogtoAudience,
		JWKSURL:  server.URL,
	})
	if err != nil {
		t.Fatalf("new verifier: %v", err)
	}
	token := logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": signingKey.keyID}, logtoTestClaims())

	current, err := verifier.Verify(token)
	if err != nil {
		t.Fatalf("verify token: %v", err)
	}
	if current.SubjectID != "user-member-a" || current.Actor != "user-member-a" {
		t.Fatalf("unexpected subject: %+v", current)
	}
	if current.TenantID != "tenant-a" || current.OrgID != "tenant-a" {
		t.Fatalf("expected organization claim to scope the tenant, got %+v", current)
	}
	if len(current.Scopes) != 2 || current.Scopes[0] != "skill:read" || current.Scopes[1] != "skill:consume" {
		t.Fatalf("unexpected scopes: %v", current.Scopes)
	}
	if len(current.Roles) != 1 || current.Roles[0] != "消费成员" {
		t.Fatalf("roles claim should be kept for display, got %v", current.Roles)
	}
	if current.AuthMechanism != "logto_jwt" || current.AuthMode != AuthModeLogto || current.SubjectType != "user" {
		t.Fatalf("unexpected principal metadata: %+v", current)
	}
}

func TestLogtoVerifierRejectsInvalidTokens(t *testing.T) {
	signingKey := newLogtoTestKey(t, "key-1")
	strangerKey := newLogtoTestKey(t, "key-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(logtoTestJWKS(signingKey))
	}))
	defer server.Close()

	verifier, err := NewLogtoVerifier(LogtoConfig{
		Issuer:     testLogtoIssuer,
		Audience:   testLogtoAudience,
		JWKSURL:    server.URL,
		ClockSkew:  30 * time.Second,
		HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatalf("new verifier: %v", err)
	}

	header := map[string]any{"alg": "RS256", "kid": signingKey.keyID}
	cases := map[string]struct {
		token string
		want  string
	}{
		"expired": func() struct {
			token string
			want  string
		} {
			claims := logtoTestClaims()
			claims["exp"] = time.Now().Add(-2 * time.Minute).Unix()
			return struct {
				token string
				want  string
			}{logtoTestToken(t, signingKey, header, claims), "expired"}
		}(),
		"wrong issuer": func() struct {
			token string
			want  string
		} {
			claims := logtoTestClaims()
			claims["iss"] = "https://other.example/oidc"
			return struct {
				token string
				want  string
			}{logtoTestToken(t, signingKey, header, claims), "issuer"}
		}(),
		"wrong audience": func() struct {
			token string
			want  string
		} {
			claims := logtoTestClaims()
			claims["aud"] = "https://api.dsh.example/enterprise"
			return struct {
				token string
				want  string
			}{logtoTestToken(t, signingKey, header, claims), "audience"}
		}(),
		"foreign signature": {
			logtoTestToken(t, strangerKey, header, logtoTestClaims()), "signature",
		},
		"missing organization": func() struct {
			token string
			want  string
		} {
			claims := logtoTestClaims()
			delete(claims, "organization_id")
			return struct {
				token string
				want  string
			}{logtoTestToken(t, signingKey, header, claims), "organization"}
		}(),
		"unsigned token": func() struct {
			token string
			want  string
		} {
			parts := strings.Split(logtoTestToken(t, signingKey, header, logtoTestClaims()), ".")
			unsignedHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"key-1"}`))
			return struct {
				token string
				want  string
			}{unsignedHeader + "." + parts[1] + ".", "algorithm"}
		}(),
		"not a jwt": {logtoTestLookalikeStaticToken(), "JWT"},
		"unknown key id": func() struct {
			token string
			want  string
		} {
			claims := logtoTestClaims()
			return struct {
				token string
				want  string
			}{logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-2"}, claims), "signing key"}
		}(),
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := verifier.Verify(testCase.token)
			if err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("expected error containing %q, got %v", testCase.want, err)
			}
		})
	}
}

func logtoTestLookalikeStaticToken() string {
	return "poc-token-tenant-a-admin"
}

func TestLogtoVerifierRefreshesJWKSForUnknownKeyIDAtMostOncePerInterval(t *testing.T) {
	firstKey := newLogtoTestKey(t, "key-1")
	rotatedKey := newLogtoTestKey(t, "key-2")
	var document atomic.Value
	document.Store(logtoTestJWKS(firstKey))
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fetches.Add(1)
		_, _ = writer.Write(document.Load().([]byte))
	}))
	defer server.Close()

	authorizer := newLogtoTestAuthorizer(t, server, Config{})
	firstToken := logtoTestToken(t, firstKey, map[string]any{"alg": "RS256", "kid": "key-1"}, logtoTestClaims())
	if _, ok := authorizer.Authenticate(bearerRequest(firstToken)); !ok {
		t.Fatal("expected first token to authenticate")
	}

	document.Store(logtoTestJWKS(firstKey, rotatedKey))
	time.Sleep(30 * time.Millisecond)
	rotatedToken := logtoTestToken(t, rotatedKey, map[string]any{"alg": "RS256", "kid": "key-2"}, logtoTestClaims())
	if _, ok := authorizer.Authenticate(bearerRequest(rotatedToken)); !ok {
		t.Fatal("expected rotated key to authenticate after a JWKS refresh")
	}
	fetchesAfterRotation := fetches.Load()

	unknownToken := logtoTestToken(t, rotatedKey, map[string]any{"alg": "RS256", "kid": "key-3"}, logtoTestClaims())
	if _, ok := authorizer.Authenticate(bearerRequest(unknownToken)); ok {
		t.Fatal("expected unknown key id to be rejected")
	}
	if fetches.Load() != fetchesAfterRotation {
		t.Fatalf("expected no refresh inside the interval, fetches went from %d to %d", fetchesAfterRotation, fetches.Load())
	}
}

func TestAuthorizerLogtoModeIgnoresStaticTableAndDevHeaders(t *testing.T) {
	signingKey := newLogtoTestKey(t, "key-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(logtoTestJWKS(signingKey))
	}))
	defer server.Close()

	authorizer := newLogtoTestAuthorizer(t, server, Config{
		Tokens: map[string]TokenConfig{
			"static-token": {Role: "reader", TenantID: "tenant-a"},
		},
	})

	if _, ok := authorizer.Authenticate(bearerRequest("static-token")); ok {
		t.Fatal("expected a configured static token to be refused in logto mode")
	}
	headerRequest := httptest.NewRequest(http.MethodGet, "/api/v1/skills", nil)
	headerRequest.Header.Set("X-Role", "publisher")
	if _, ok := authorizer.Authenticate(headerRequest); ok {
		t.Fatal("expected development headers to be refused in logto mode")
	}
	token := logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-1"}, logtoTestClaims())
	current, ok := authorizer.Authenticate(bearerRequest(token))
	if !ok || current.TenantID != "tenant-a" {
		t.Fatalf("expected a valid organization token to authenticate, got %+v ok=%v", current, ok)
	}
}

func TestAuthorizerStaticModeStaysOnConfiguredTokens(t *testing.T) {
	signingKey := newLogtoTestKey(t, "key-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(logtoTestJWKS(signingKey))
	}))
	defer server.Close()

	authorizer := NewAuthorizer(Config{
		Tokens: map[string]TokenConfig{"static-token": {Role: "reader", TenantID: "tenant-a"}},
		Logto:  &LogtoConfig{Issuer: testLogtoIssuer, Audience: testLogtoAudience, JWKSURL: server.URL},
	})
	if _, ok := authorizer.Authenticate(bearerRequest("static-token")); !ok {
		t.Fatal("expected static token to authenticate in static mode")
	}
	token := logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-1"}, logtoTestClaims())
	if _, ok := authorizer.Authenticate(bearerRequest(token)); ok {
		t.Fatal("expected a JWT to be refused in static mode")
	}
}

func TestAuthorizerLogtoPrincipalIsAuthorizedByScopeAlone(t *testing.T) {
	signingKey := newLogtoTestKey(t, "key-1")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write(logtoTestJWKS(signingKey))
	}))
	defer server.Close()
	authorizer := newLogtoTestAuthorizer(t, server, Config{})

	memberClaims := logtoTestClaims()
	memberClaims["scope"] = "skill:consume"
	memberClaims["roles"] = []string{"admin", "publisher"}
	member, ok := authorizer.Authenticate(bearerRequest(logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-1"}, memberClaims)))
	if !ok {
		t.Fatal("expected member token to authenticate")
	}
	if err := authorizer.AuthorizeAction(member, ActionReadCatalog); err == nil {
		t.Fatal("expected catalog.read without skill:read to be refused even when roles claim names admin")
	}
	if err := authorizer.AuthorizeAction(member, ActionApplySkillGovernance); err == nil {
		t.Fatal("expected governance without skill:publish to be refused")
	}

	auditorClaims := logtoTestClaims()
	auditorClaims["scope"] = "skill:read audit:read"
	auditor, ok := authorizer.Authenticate(bearerRequest(logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-1"}, auditorClaims)))
	if !ok {
		t.Fatal("expected auditor token to authenticate")
	}
	if err := authorizer.AuthorizeAction(auditor, ActionReadCatalog); err != nil {
		t.Fatalf("expected catalog.read with skill:read to pass: %v", err)
	}
	if err := authorizer.AuthorizeAction(auditor, ActionReadAuditEvents); err != nil {
		t.Fatalf("expected audit.read with audit:read to pass: %v", err)
	}

	readerClaims := logtoTestClaims()
	readerClaims["scope"] = "skill:read"
	reader, ok := authorizer.Authenticate(bearerRequest(logtoTestToken(t, signingKey, map[string]any{"alg": "RS256", "kid": "key-1"}, readerClaims)))
	if !ok {
		t.Fatal("expected reader token to authenticate")
	}
	if err := authorizer.AuthorizeAction(reader, ActionReadAuditEvents); err == nil {
		t.Fatal("expected skill:read alone to be insufficient for audit.read")
	}
	if err := authorizer.AuthorizeAction(reader, ActionPackagingPublish); err == nil {
		t.Fatal("expected skill:read alone to be insufficient for publishing")
	}
}

func bearerRequest(token string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/skills", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	return request
}
