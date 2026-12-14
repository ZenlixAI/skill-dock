package enterprise

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	SchemaVersion     = "1"
	MinRuntimeVersion = "0.2.2-rc.5"
	SignatureAlg      = "ed25519"
)

// Contract error codes shared by both centers and the runtime.
const (
	CodeNotApproved        = "not_approved"
	CodeNotVisible         = "not_visible"
	CodeRevoked            = "revoked"
	CodeScopeMissing       = "scope_missing"
	CodeTenantMismatch     = "tenant_mismatch"
	CodeStaleEvent         = "stale_event"
	CodeInvalidContract    = "invalid_contract"
	CodeGraceNotApplicable = "grace_not_applicable"
	CodeGraceExceedsCap    = "grace_exceeds_cap"
)

var contractErrorCodes = map[string]struct{}{
	"not_approved": {}, "not_visible": {}, "revoked": {}, "policy_expired": {},
	"principal_expired": {}, "scope_missing": {}, "tenant_mismatch": {},
	"subject_mismatch": {}, "integrity_mismatch": {}, "preview_expired": {},
	"preview_consumed": {}, "preview_binding_changed": {}, "unsupported_asset": {},
	"stale_revision": {}, "stale_event": {}, "policy_not_yet_valid": {},
	"runtime_too_old": {}, "signature_invalid": {},
}

var (
	timestampPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?Z$`)
	integrityPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	semverPattern    = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
)

type Subject struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type Signature struct {
	Alg   string `json:"alg"`
	KeyID string `json:"keyId"`
	Sig   string `json:"sig"`
}

type SkillApproval struct {
	ApprovalID   string   `json:"approvalId"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Integrity    string   `json:"integrity"`
	Decision     string   `json:"decision"`
	Capabilities []string `json:"capabilities"`
	ApprovedBy   string   `json:"approvedBy"`
	ApprovedAt   string   `json:"approvedAt"`
}

type SkillPolicyBody struct {
	Approvals            []SkillApproval `json:"approvals"`
	MaxRevocationGraceMs int             `json:"maxRevocationGraceMs,omitempty"`
}

type PolicyEnvelope struct {
	SchemaVersion      string          `json:"schemaVersion"`
	PolicyType         string          `json:"policyType"`
	TenantID           string          `json:"tenantId"`
	Subject            Subject         `json:"subject"`
	Revision           int             `json:"revision"`
	IssuedAt           string          `json:"issuedAt"`
	ExpiresAt          string          `json:"expiresAt"`
	OfflineUntil       string          `json:"offlineUntil"`
	RevocationRevision int             `json:"revocationRevision"`
	MinRuntimeVersion  string          `json:"minRuntimeVersion"`
	Body               SkillPolicyBody `json:"body"`
	Signature          Signature       `json:"signature"`
}

type Revocation struct {
	AssetType string  `json:"assetType"`
	Name      string  `json:"name"`
	Version   string  `json:"version"`
	Integrity string  `json:"integrity"`
	Severity  string  `json:"severity"`
	Action    string  `json:"action"`
	Reason    string  `json:"reason"`
	IssuedAt  string  `json:"issuedAt"`
	ExpiresAt *string `json:"expiresAt,omitempty"`
	GraceMs   int     `json:"graceMs,omitempty"`
}

type RevocationList struct {
	SchemaVersion string       `json:"schemaVersion"`
	TenantID      string       `json:"tenantId"`
	Revision      int          `json:"revision"`
	IssuedAt      string       `json:"issuedAt"`
	Revocations   []Revocation `json:"revocations"`
	Signature     Signature    `json:"signature"`
}

type RuntimeEventEntry struct {
	Name      string  `json:"name"`
	Version   string  `json:"version"`
	Integrity *string `json:"integrity"`
	State     string  `json:"state"`
	Result    string  `json:"result"`
	ErrorCode string  `json:"errorCode,omitempty"`
}

type RuntimeEvent struct {
	SchemaVersion      string              `json:"schemaVersion"`
	EventID            string              `json:"eventId"`
	TenantID           string              `json:"tenantId"`
	HostID             string              `json:"hostId"`
	EnrollmentID       *string             `json:"enrollmentId,omitempty"`
	Profile            string              `json:"profile"`
	AssetType          string              `json:"assetType"`
	Kind               string              `json:"kind"`
	ObservationEpoch   int                 `json:"observationEpoch"`
	Sequence           int                 `json:"sequence"`
	OccurredAt         string              `json:"occurredAt"`
	PolicyRevision     int                 `json:"policyRevision"`
	RevocationRevision int                 `json:"revocationRevision"`
	Entries            []RuntimeEventEntry `json:"entries"`
	Reason             *string             `json:"reason,omitempty"`
}

type AuditActor struct {
	SubjectID   string   `json:"subjectId"`
	SubjectType string   `json:"subjectType"`
	Roles       []string `json:"roles"`
}

type AuditTarget struct {
	AssetType string  `json:"assetType"`
	Name      string  `json:"name"`
	Version   *string `json:"version,omitempty"`
	Integrity *string `json:"integrity,omitempty"`
}

type AuditEvent struct {
	EventID            string      `json:"eventId"`
	TenantID           string      `json:"tenantId"`
	Actor              AuditActor  `json:"actor"`
	Action             string      `json:"action"`
	Target             AuditTarget `json:"target"`
	Decision           string      `json:"decision"`
	PolicyRevision     int         `json:"policyRevision"`
	RevocationRevision int         `json:"revocationRevision"`
	HostID             string      `json:"hostId,omitempty"`
	Entry              string      `json:"entry"`
	Result             string      `json:"result"`
	ErrorCode          string      `json:"errorCode,omitempty"`
	At                 string      `json:"at"`
	CorrelationID      string      `json:"correlationId"`
}

// Error is an enterprise API error carrying the flat {code,message} contract.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func newError(status int, code string, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// SignDocument signs the canonical JSON of v without its signature member.
func SignDocument(v any, key ed25519.PrivateKey, keyID string) (Signature, error) {
	input, err := CanonicalJSON(v)
	if err != nil {
		return Signature{}, err
	}
	sig := ed25519.Sign(key, input)
	return Signature{
		Alg:   SignatureAlg,
		KeyID: keyID,
		Sig:   base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// VerifyDocumentSignature verifies a document's signature with the given key.
func VerifyDocumentSignature(v any, publicKey ed25519.PublicKey) error {
	sig, err := SignatureOf(v)
	if err != nil {
		return err
	}
	if sig.Alg != SignatureAlg {
		return errors.New("missing or unsupported signature")
	}
	raw, err := base64.StdEncoding.DecodeString(sig.Sig)
	if err != nil {
		return fmt.Errorf("signature is not valid base64: %w", err)
	}
	input, err := CanonicalJSON(v)
	if err != nil {
		return err
	}
	if !ed25519.Verify(publicKey, input, raw) {
		return errors.New("signature does not match the document")
	}
	return nil
}

// SignatureOf reads the signature member of a document.
func SignatureOf(v any) (Signature, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return Signature{}, err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return Signature{}, err
	}
	payload, ok := members["signature"]
	if !ok {
		return Signature{}, errors.New("document has no signature")
	}
	var sig Signature
	if err := json.Unmarshal(payload, &sig); err != nil {
		return Signature{}, err
	}
	return sig, nil
}

// CanonicalJSON serializes v using the RFC 8785 subset shared with the
// enterprise contracts: object keys sort by UTF-16 code units and the
// signature member is excluded.
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var generic any
	if err := decoder.Decode(&generic); err != nil {
		return nil, err
	}
	if object, ok := generic.(map[string]any); ok {
		delete(object, "signature")
	}
	var buffer bytes.Buffer
	if err := writeCanonical(&buffer, generic); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func writeCanonical(buffer *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case nil:
		buffer.WriteString("null")
	case bool:
		if typed {
			buffer.WriteString("true")
		} else {
			buffer.WriteString("false")
		}
	case string:
		return writeCanonicalString(buffer, typed)
	case json.Number:
		text := typed.String()
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			return fmt.Errorf("canonical JSON cannot represent non-integer number %q", text)
		}
		buffer.WriteString(text)
	case float64:
		if math.Trunc(typed) != typed {
			return fmt.Errorf("canonical JSON cannot represent non-integer number %v", typed)
		}
		buffer.WriteString(strconv.FormatInt(int64(typed), 10))
	case []any:
		buffer.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if err := writeCanonical(buffer, item); err != nil {
				return err
			}
		}
		buffer.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i int, j int) bool { return compareUTF16(keys[i], keys[j]) < 0 })
		buffer.WriteByte('{')
		for index, key := range keys {
			if index > 0 {
				buffer.WriteByte(',')
			}
			if err := writeCanonicalString(buffer, key); err != nil {
				return err
			}
			buffer.WriteByte(':')
			if err := writeCanonical(buffer, typed[key]); err != nil {
				return err
			}
		}
		buffer.WriteByte('}')
	default:
		return fmt.Errorf("canonical JSON cannot represent %T", value)
	}
	return nil
}

func writeCanonicalString(buffer *bytes.Buffer, value string) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	buffer.Write(bytes.TrimSuffix(encoded.Bytes(), []byte("\n")))
	return nil
}

func compareUTF16(left string, right string) int {
	leftUnits := utf16.Encode([]rune(left))
	rightUnits := utf16.Encode([]rune(right))
	for index := 0; index < len(leftUnits) && index < len(rightUnits); index++ {
		if leftUnits[index] < rightUnits[index] {
			return -1
		}
		if leftUnits[index] > rightUnits[index] {
			return 1
		}
	}
	switch {
	case len(leftUnits) < len(rightUnits):
		return -1
	case len(leftUnits) > len(rightUnits):
		return 1
	default:
		return 0
	}
}

// ParsePrivateKeyPEM decodes a PKCS#8 ed25519 private key.
func ParsePrivateKeyPEM(data string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(data))
	if block == nil {
		return nil, errors.New("private key is not PEM encoded")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not ed25519")
	}
	return key, nil
}

// ParsePublicKeyPEM decodes a PKIX ed25519 public key.
func ParsePublicKeyPEM(data string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(data))
	if block == nil {
		return nil, errors.New("public key is not PEM encoded")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("public key is not ed25519")
	}
	return key, nil
}

func MarshalPublicKeyPEM(key ed25519.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

func GenerateSigningKey() (ed25519.PrivateKey, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	return key, err
}

// ValidatePolicyEnvelope mirrors validateEnvelopeHeader for skill policies.
func ValidatePolicyEnvelope(envelope PolicyEnvelope, now time.Time, publicKey ed25519.PublicKey) error {
	if envelope.SchemaVersion != SchemaVersion {
		return errors.New("schemaVersion must be 1")
	}
	if envelope.PolicyType != "skill" {
		return errors.New("policyType must be skill")
	}
	if envelope.TenantID == "" {
		return errors.New("tenantId is required")
	}
	if envelope.Subject.Kind != "tenant" || envelope.Subject.ID != envelope.TenantID {
		return errors.New("subject must be the tenant itself")
	}
	if envelope.Revision < 1 {
		return errors.New("revision must be at least 1")
	}
	if _, err := validateWindow(envelope.IssuedAt, envelope.ExpiresAt, envelope.OfflineUntil, now); err != nil {
		return err
	}
	if envelope.RevocationRevision < 0 {
		return errors.New("revocationRevision must not be negative")
	}
	if !semverPattern.MatchString(envelope.MinRuntimeVersion) {
		return errors.New("minRuntimeVersion has an invalid format")
	}
	if envelope.Body.Approvals == nil {
		return errors.New("body.approvals is required")
	}
	if envelope.Body.MaxRevocationGraceMs < 0 {
		return errors.New("body.maxRevocationGraceMs must not be negative")
	}
	for _, approval := range envelope.Body.Approvals {
		if err := validateApproval(approval); err != nil {
			return err
		}
	}
	if err := validateSignature(envelope.Signature); err != nil {
		return err
	}
	if publicKey != nil {
		if err := VerifyDocumentSignature(envelope, publicKey); err != nil {
			return err
		}
	}
	return nil
}

func validateApproval(approval SkillApproval) error {
	switch {
	case approval.ApprovalID == "":
		return errors.New("approvalId is required")
	case approval.Name == "":
		return errors.New("approval name is required")
	case !semverPattern.MatchString(approval.Version):
		return errors.New("approval version is invalid")
	case !integrityPattern.MatchString(approval.Integrity):
		return errors.New("approval integrity is invalid")
	case approval.Decision != "approved" && approval.Decision != "blocked":
		return errors.New("approval decision is invalid")
	case approval.Capabilities == nil:
		return errors.New("approval capabilities is required")
	case approval.ApprovedBy == "":
		return errors.New("approvedBy is required")
	case !timestampPattern.MatchString(approval.ApprovedAt):
		return errors.New("approvedAt must be an RFC3339 UTC timestamp")
	}
	for _, capability := range approval.Capabilities {
		if capability == "" {
			return errors.New("approval capability must not be empty")
		}
	}
	return nil
}

// ValidateRevocationList mirrors validateRevocationList.
func ValidateRevocationList(list RevocationList, now time.Time, publicKey ed25519.PublicKey) error {
	if list.SchemaVersion != SchemaVersion {
		return errors.New("schemaVersion must be 1")
	}
	if list.TenantID == "" {
		return errors.New("tenantId is required")
	}
	if list.Revision < 1 {
		return errors.New("revision must be at least 1")
	}
	if !timestampPattern.MatchString(list.IssuedAt) {
		return errors.New("issuedAt must be an RFC3339 UTC timestamp")
	}
	if list.Revocations == nil {
		return errors.New("revocations is required")
	}
	for _, revocation := range list.Revocations {
		if err := validateRevocation(revocation, now); err != nil {
			return err
		}
	}
	if err := validateSignature(list.Signature); err != nil {
		return err
	}
	if publicKey != nil {
		if err := VerifyDocumentSignature(list, publicKey); err != nil {
			return err
		}
	}
	return nil
}

func validateRevocation(revocation Revocation, now time.Time) error {
	switch {
	case revocation.AssetType != "skill" && revocation.AssetType != "plugin":
		return errors.New("revocation assetType is invalid")
	case revocation.Name == "":
		return errors.New("revocation name is required")
	case !semverPattern.MatchString(revocation.Version):
		return errors.New("revocation version is invalid")
	case !integrityPattern.MatchString(revocation.Integrity):
		return errors.New("revocation integrity is invalid")
	case revocation.Severity != "critical" && revocation.Severity != "high":
		return errors.New("revocation severity is invalid")
	case revocation.Action != "block-new" && revocation.Action != "disable":
		return errors.New("revocation action is invalid")
	case revocation.Reason == "":
		return errors.New("revocation reason is required")
	case !timestampPattern.MatchString(revocation.IssuedAt):
		return errors.New("revocation issuedAt must be an RFC3339 UTC timestamp")
	case revocation.GraceMs < 0:
		return errors.New("revocation graceMs must be a non-negative whole number of milliseconds")
	case revocation.GraceMs > 0 && revocation.Action != "disable":
		return errors.New("only a disable revocation carries a grace period")
	}
	if revocation.ExpiresAt != nil {
		if !timestampPattern.MatchString(*revocation.ExpiresAt) {
			return errors.New("revocation expiresAt must be an RFC3339 UTC timestamp")
		}
		expiresAt, err := time.Parse(time.RFC3339, *revocation.ExpiresAt)
		if err != nil {
			return err
		}
		issuedAt, _ := time.Parse(time.RFC3339, revocation.IssuedAt)
		if !expiresAt.After(issuedAt) || !expiresAt.After(now) {
			return errors.New("revocation expiresAt must be in the future")
		}
	}
	return nil
}

// ValidateRuntimeEvent mirrors validateRuntimeEvent without the projection
// check, which the service applies against stored state.
func ValidateRuntimeEvent(event RuntimeEvent) error {
	if event.SchemaVersion != SchemaVersion {
		return errors.New("schemaVersion must be 1")
	}
	if event.EventID == "" || event.TenantID == "" || event.HostID == "" || event.Profile == "" {
		return errors.New("eventId, tenantId, hostId and profile are required")
	}
	if event.AssetType != "skill" && event.AssetType != "plugin" {
		return errors.New("assetType is invalid")
	}
	switch event.Kind {
	case "observation", "admission", "refresh", "revocation":
	default:
		return errors.New("kind is invalid")
	}
	if event.ObservationEpoch < 1 || event.Sequence < 1 {
		return errors.New("observationEpoch and sequence must be at least 1")
	}
	if event.PolicyRevision < 1 || event.RevocationRevision < 0 {
		return errors.New("policyRevision or revocationRevision is invalid")
	}
	if !timestampPattern.MatchString(event.OccurredAt) {
		return errors.New("occurredAt must be an RFC3339 UTC timestamp")
	}
	if event.Entries == nil {
		return errors.New("entries is required")
	}
	for _, entry := range event.Entries {
		if entry.Name == "" || !semverPattern.MatchString(entry.Version) {
			return errors.New("entry name or version is invalid")
		}
		if entry.Integrity != nil && !integrityPattern.MatchString(*entry.Integrity) {
			return errors.New("entry integrity is invalid")
		}
		switch entry.State {
		case "effective", "blocked", "revoked", "disabled":
		default:
			return errors.New("entry state is invalid")
		}
		switch entry.Result {
		case "ok", "refused", "error":
		default:
			return errors.New("entry result is invalid")
		}
		if entry.ErrorCode != "" {
			if _, ok := contractErrorCodes[entry.ErrorCode]; !ok {
				return errors.New("entry errorCode is unknown")
			}
		}
	}
	return nil
}

// ValidateAuditEvent mirrors validateAuditEvent for stored rows.
func ValidateAuditEvent(event AuditEvent) error {
	if event.EventID == "" || event.TenantID == "" || event.Action == "" || event.Decision == "" ||
		event.Result == "" || event.CorrelationID == "" {
		return errors.New("audit event required fields are missing")
	}
	if event.Actor.SubjectID == "" {
		return errors.New("audit actor.subjectId is required")
	}
	switch event.Actor.SubjectType {
	case "user", "host", "service":
	default:
		return errors.New("audit actor.subjectType is invalid")
	}
	if event.Actor.Roles == nil {
		return errors.New("audit actor.roles is required")
	}
	if event.Target.AssetType != "skill" && event.Target.AssetType != "plugin" {
		return errors.New("audit target.assetType is invalid")
	}
	if event.Target.Name == "" {
		return errors.New("audit target.name is required")
	}
	if event.Target.Version != nil && !semverPattern.MatchString(*event.Target.Version) {
		return errors.New("audit target.version is invalid")
	}
	if event.Target.Integrity != nil && !integrityPattern.MatchString(*event.Target.Integrity) {
		return errors.New("audit target.integrity is invalid")
	}
	if event.PolicyRevision < 1 || event.RevocationRevision < 0 {
		return errors.New("audit revisions are invalid")
	}
	switch event.Entry {
	case "ui", "tool", "cli", "session", "api":
	default:
		return errors.New("audit entry is invalid")
	}
	if event.ErrorCode != "" {
		if _, ok := contractErrorCodes[event.ErrorCode]; !ok {
			return errors.New("audit errorCode is unknown")
		}
	}
	if !timestampPattern.MatchString(event.At) {
		return errors.New("audit at must be an RFC3339 UTC timestamp")
	}
	return nil
}

func validateWindow(issuedAtText string, expiresAtText string, offlineUntilText string, now time.Time) (time.Time, error) {
	if !timestampPattern.MatchString(issuedAtText) || !timestampPattern.MatchString(expiresAtText) || !timestampPattern.MatchString(offlineUntilText) {
		return time.Time{}, errors.New("policy timestamps must be RFC3339 UTC")
	}
	issuedAt, err := time.Parse(time.RFC3339, issuedAtText)
	if err != nil {
		return time.Time{}, err
	}
	expiresAt, err := time.Parse(time.RFC3339, expiresAtText)
	if err != nil {
		return time.Time{}, err
	}
	offlineUntil, err := time.Parse(time.RFC3339, offlineUntilText)
	if err != nil {
		return time.Time{}, err
	}
	if !expiresAt.After(issuedAt) {
		return time.Time{}, errors.New("expiresAt must be after issuedAt")
	}
	if offlineUntil.After(expiresAt) {
		return time.Time{}, errors.New("offlineUntil must not outlive expiresAt")
	}
	if offlineUntil.Before(issuedAt) {
		return time.Time{}, errors.New("offlineUntil must not precede issuedAt")
	}
	if !now.Before(expiresAt) {
		return time.Time{}, errors.New("policy expired")
	}
	if issuedAt.After(now.Add(5 * time.Minute)) {
		return time.Time{}, errors.New("policy is not yet valid")
	}
	return issuedAt, nil
}

func validateSignature(signature Signature) error {
	if signature.Alg != SignatureAlg || signature.KeyID == "" || signature.Sig == "" {
		return errors.New("signature is missing or unsupported")
	}
	if _, err := base64.StdEncoding.DecodeString(signature.Sig); err != nil {
		return errors.New("signature is not valid base64")
	}
	return nil
}

func isKnownErrorCode(code string) bool {
	_, ok := contractErrorCodes[strings.TrimSpace(code)]
	return ok
}
