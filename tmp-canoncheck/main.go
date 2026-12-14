package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"

	"skill_registry/internal/enterprise"
)

func main() {
	raw, _ := os.ReadFile("/tmp/policy.json")
	var wrapper struct {
		Policy enterprise.PolicyEnvelope `json:"policy"`
	}
	json.Unmarshal(raw, &wrapper)

	fromStruct, _ := enterprise.CanonicalJSON(wrapper.Policy)
	m := map[string]any{}
	json.Unmarshal(raw, &m)
	fromMap, _ := enterprise.CanonicalJSON(m["policy"])
	fmt.Printf("struct %x\nmap    %x\nsame=%v\n", sha256.Sum256(fromStruct), sha256.Sum256(fromMap), string(fromStruct) == string(fromMap))

	pubPEM, _ := os.ReadFile("/tmp/dsh-demo-ui4/keys/public.pem")
	pubBlock, _ := pem.Decode(pubPEM)
	parsed, _ := x509.ParsePKIXPublicKey(pubBlock.Bytes)
	pub := parsed.(ed25519.PublicKey)
	rawSig, _ := base64.StdEncoding.DecodeString(wrapper.Policy.Signature.Sig)
	fmt.Println("verifyStruct", ed25519.Verify(pub, fromStruct, rawSig))
}
