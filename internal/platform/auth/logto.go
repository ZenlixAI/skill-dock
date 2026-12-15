package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// LogtoConfig describes the organization API resource a Skill Dock deployment
// trusts. Roles stay in Logto: the token's scope claim is the only authority
// this service reads for a logto_jwt principal.
type LogtoConfig struct {
	Issuer     string
	Audience   string
	JWKSURL    string
	ClockSkew  time.Duration
	HTTPClient *http.Client
	// JWKSRefreshInterval bounds how often an unknown key id may trigger a
	// fresh JWKS fetch.
	JWKSRefreshInterval time.Duration
}

const (
	logtoJWKSRefreshInterval = 30 * time.Second
	logtoJWKSRequestTimeout  = 5 * time.Second
	logtoDefaultClockSkew    = 60 * time.Second
)

type LogtoVerifier struct {
	issuer     string
	audience   string
	jwksURL    string
	clockSkew  time.Duration
	refreshGap time.Duration
	client     *http.Client
	mu         sync.Mutex
	keys       map[string]*rsa.PublicKey
	lastFetch  time.Time
	refreshing bool
}

func NewLogtoVerifier(config LogtoConfig) (*LogtoVerifier, error) {
	issuer := strings.TrimSpace(config.Issuer)
	audience := strings.TrimSpace(config.Audience)
	jwksURL := strings.TrimSpace(config.JWKSURL)
	if issuer == "" || audience == "" || jwksURL == "" {
		return nil, errors.New("logto: issuer, audience and jwksUrl are required")
	}
	clockSkew := config.ClockSkew
	if clockSkew <= 0 {
		clockSkew = logtoDefaultClockSkew
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: logtoJWKSRequestTimeout}
	}
	refreshGap := config.JWKSRefreshInterval
	if refreshGap <= 0 {
		refreshGap = logtoJWKSRefreshInterval
	}
	return &LogtoVerifier{
		issuer:     issuer,
		audience:   audience,
		jwksURL:    jwksURL,
		clockSkew:  clockSkew,
		refreshGap: refreshGap,
		client:     client,
	}, nil
}

type logtoHeader struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
}

type logtoClaims struct {
	Issuer         string          `json:"iss"`
	Audience       json.RawMessage `json:"aud"`
	Subject        string          `json:"sub"`
	ExpiresAt      int64           `json:"exp"`
	NotBefore      int64           `json:"nbf"`
	OrganizationID string          `json:"organization_id"`
	Scope          string          `json:"scope"`
	Roles          []string        `json:"roles"`
	SubjectType    string          `json:"subject_type"`
	ClientID       string          `json:"client_id"`
}

// Verify checks the token against the configured issuer, audience and signing
// keys and projects the organization claim into the tenant every Skill Dock
// query is scoped by.
func (v *LogtoVerifier) Verify(rawToken string) (Principal, error) {
	segments := strings.Split(rawToken, ".")
	if len(segments) != 3 {
		return Principal{}, errors.New("logto: token is not a signed JWT")
	}
	header, err := decodeSegment(segments[0])
	if err != nil {
		return Principal{}, fmt.Errorf("logto: token header is unreadable: %w", err)
	}
	var parsedHeader logtoHeader
	if err := json.Unmarshal(header, &parsedHeader); err != nil {
		return Principal{}, fmt.Errorf("logto: token header is unreadable: %w", err)
	}
	if parsedHeader.Algorithm != "RS256" {
		return Principal{}, fmt.Errorf("logto: signing algorithm %q is not accepted", parsedHeader.Algorithm)
	}
	if strings.TrimSpace(parsedHeader.KeyID) == "" {
		return Principal{}, errors.New("logto: token header has no key id")
	}

	payload, err := decodeSegment(segments[1])
	if err != nil {
		return Principal{}, fmt.Errorf("logto: token payload is unreadable: %w", err)
	}
	signature, err := decodeSegment(segments[2])
	if err != nil {
		return Principal{}, fmt.Errorf("logto: token signature is unreadable: %w", err)
	}
	publicKey, err := v.publicKey(parsedHeader.KeyID)
	if err != nil {
		return Principal{}, err
	}
	digest := sha256.Sum256([]byte(segments[0] + "." + segments[1]))
	if err := rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, digest[:], signature); err != nil {
		return Principal{}, errors.New("logto: token signature does not verify")
	}

	var claims logtoClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Principal{}, fmt.Errorf("logto: token claims are unreadable: %w", err)
	}
	if err := v.checkClaims(claims); err != nil {
		return Principal{}, err
	}

	subjectType := strings.TrimSpace(claims.SubjectType)
	if subjectType == "" {
		subjectType = "user"
	}
	subjectID := strings.TrimSpace(claims.Subject)
	return Principal{
		Role:          "logto",
		Actor:         subjectID,
		AuthMechanism: "logto_jwt",
		SubjectID:     subjectID,
		SubjectType:   subjectType,
		Roles:         append([]string(nil), claims.Roles...),
		Scopes:        strings.Fields(claims.Scope),
		TenantID:      strings.TrimSpace(claims.OrganizationID),
		OrgID:         strings.TrimSpace(claims.OrganizationID),
		AuthMode:      AuthModeLogto,
		AuthRevision:  1,
	}, nil
}

func (v *LogtoVerifier) checkClaims(claims logtoClaims) error {
	if strings.TrimSpace(claims.Issuer) != v.issuer {
		return fmt.Errorf("logto: token issuer %q is not accepted", claims.Issuer)
	}
	audiences, err := decodeAudience(claims.Audience)
	if err != nil {
		return err
	}
	if !containsString(audiences, v.audience) {
		return fmt.Errorf("logto: token audience does not include %q", v.audience)
	}
	if claims.ExpiresAt == 0 {
		return errors.New("logto: token has no expiry")
	}
	now := time.Now()
	if now.After(time.Unix(claims.ExpiresAt, 0).Add(v.clockSkew)) {
		return errors.New("logto: token has expired")
	}
	if claims.NotBefore != 0 && now.Before(time.Unix(claims.NotBefore, 0).Add(-v.clockSkew)) {
		return errors.New("logto: token is not valid yet")
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return errors.New("logto: token has no subject")
	}
	if strings.TrimSpace(claims.OrganizationID) == "" {
		return errors.New("logto: token has no organization")
	}
	return nil
}

func decodeAudience(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("logto: token has no audience")
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, nil
	}
	var multiple []string
	if err := json.Unmarshal(raw, &multiple); err == nil {
		return multiple, nil
	}
	return nil, errors.New("logto: token audience has an unsupported shape")
}

func decodeSegment(segment string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(segment)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (v *LogtoVerifier) publicKey(keyID string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	if key, ok := v.keys[keyID]; ok {
		v.mu.Unlock()
		return key, nil
	}
	canRefresh := !v.refreshing && time.Since(v.lastFetch) >= v.refreshGap
	if canRefresh {
		v.refreshing = true
	}
	v.mu.Unlock()

	if !canRefresh {
		return nil, fmt.Errorf("logto: no signing key for key id %q", keyID)
	}
	keys, err := v.fetchKeys()
	v.mu.Lock()
	v.refreshing = false
	if err == nil {
		v.keys = keys
		v.lastFetch = time.Now()
	}
	v.mu.Unlock()
	if err != nil {
		return nil, err
	}
	key, ok := keys[keyID]
	if !ok {
		return nil, fmt.Errorf("logto: no signing key for key id %q", keyID)
	}
	return key, nil
}

type jwksDocument struct {
	Keys []jwksKey `json:"keys"`
}

type jwksKey struct {
	KeyType   string `json:"kty"`
	KeyID     string `json:"kid"`
	Algorithm string `json:"alg"`
	Use       string `json:"use"`
	Modulus   string `json:"n"`
	Exponent  string `json:"e"`
}

func (v *LogtoVerifier) fetchKeys() (map[string]*rsa.PublicKey, error) {
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, fmt.Errorf("logto: jwks request could not be built: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	response, err := v.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("logto: jwks request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("logto: jwks endpoint returned %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("logto: jwks response is unreadable: %w", err)
	}
	var document jwksDocument
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, fmt.Errorf("logto: jwks response is not JSON: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(document.Keys))
	for _, candidate := range document.Keys {
		if !strings.EqualFold(candidate.KeyType, "RSA") {
			continue
		}
		if candidate.Algorithm != "" && candidate.Algorithm != "RS256" {
			continue
		}
		if candidate.Use != "" && candidate.Use != "sig" {
			continue
		}
		keyID := strings.TrimSpace(candidate.KeyID)
		key, err := rsaKey(candidate.Modulus, candidate.Exponent)
		if keyID == "" || err != nil {
			continue
		}
		keys[keyID] = key
	}
	if len(keys) == 0 {
		return nil, errors.New("logto: jwks response holds no usable signing key")
	}
	return keys, nil
}

func rsaKey(modulus string, exponent string) (*rsa.PublicKey, error) {
	n, err := base64.RawURLEncoding.DecodeString(modulus)
	if err != nil {
		return nil, err
	}
	e, err := base64.RawURLEncoding.DecodeString(exponent)
	if err != nil {
		return nil, err
	}
	if len(n) == 0 || len(e) == 0 {
		return nil, errors.New("empty key material")
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(n),
		E: int(new(big.Int).SetBytes(e).Int64()),
	}, nil
}
