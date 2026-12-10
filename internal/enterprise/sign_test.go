package enterprise_test

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"skill_registry/internal/enterprise"
)

const signingVectorPath = "../../../dsh-zenlix-skill-center/packages/enterprise-contracts/testdata/signing-vector.json"

type signingVector struct {
	KeyID         string          `json:"keyId"`
	PrivateKeyPEM string          `json:"privateKeyPem"`
	PublicKeyPEM  string          `json:"publicKeyPem"`
	Document      json.RawMessage `json:"document"`
	Canonical     string          `json:"canonical"`
	Signature     struct {
		Alg   string `json:"alg"`
		KeyID string `json:"keyId"`
		Sig   string `json:"sig"`
	} `json:"signature"`
}

// TestCanonicalJSONMatchesSigningVector proves the Go canonicalizer and signer
// are byte-compatible with the shared JavaScript implementation.
func TestCanonicalJSONMatchesSigningVector(t *testing.T) {
	raw, err := os.ReadFile(signingVectorPath)
	if err != nil {
		t.Skipf("shared signing vector not available: %v", err)
	}
	var vector signingVector
	if err := json.Unmarshal(raw, &vector); err != nil {
		t.Fatalf("decode vector: %v", err)
	}

	var document map[string]any
	if err := json.Unmarshal(vector.Document, &document); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	canonical, err := enterprise.CanonicalJSON(document)
	if err != nil {
		t.Fatalf("canonicalize: %v", err)
	}
	if string(canonical) != vector.Canonical {
		t.Fatalf("canonical JSON mismatch\n got: %s\nwant: %s", canonical, vector.Canonical)
	}

	privateKey, err := enterprise.ParsePrivateKeyPEM(vector.PrivateKeyPEM)
	if err != nil {
		t.Fatalf("parse private key: %v", err)
	}
	signature, err := enterprise.SignDocument(document, privateKey, vector.KeyID)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if signature.Sig != vector.Signature.Sig {
		t.Fatalf("signature mismatch\n got: %s\nwant: %s", signature.Sig, vector.Signature.Sig)
	}

	publicKey, err := enterprise.ParsePublicKeyPEM(vector.PublicKeyPEM)
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	signed := make(map[string]any, len(document)+1)
	for key, value := range document {
		signed[key] = value
	}
	signed["signature"] = map[string]any{"alg": signature.Alg, "keyId": signature.KeyID, "sig": signature.Sig}
	if err := enterprise.VerifyDocumentSignature(signed, publicKey); err != nil {
		t.Fatalf("verify: %v", err)
	}

	var envelope enterprise.PolicyEnvelope
	if err := json.Unmarshal(vector.Document, &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	envelope.Signature = enterprise.Signature{Alg: signature.Alg, KeyID: signature.KeyID, Sig: signature.Sig}
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if err := enterprise.ValidatePolicyEnvelope(envelope, now, publicKey); err != nil {
		t.Fatalf("validate envelope: %v", err)
	}
}
