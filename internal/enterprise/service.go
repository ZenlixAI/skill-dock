package enterprise

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	catalog "skill_registry/internal/catalog/domain"
	"skill_registry/internal/platform/auth"
	platformhttp "skill_registry/internal/platform/http"
)

// PrincipalConfig is one static token-to-principal mapping. Tokens are map keys
// in Config and never leave the process.
type PrincipalConfig struct {
	TenantID     string   `json:"tenantId"`
	OrgID        string   `json:"orgId"`
	SubjectID    string   `json:"subjectId"`
	SubjectType  string   `json:"subjectType"`
	Roles        []string `json:"roles"`
	Scopes       []string `json:"scopes"`
	AuthRevision int      `json:"authRevision"`
}

// SeedApproval seeds an approved exact version without bumping a revision.
type SeedApproval struct {
	PackageName  string
	Version      string
	Integrity    string
	Decision     string
	Capabilities []string
}

type Config struct {
	Enabled bool
	// Debug registers the read-only inspection surface and the reset route that
	// reloads the fixture. It is off unless a demo or test asks for it.
	Debug             bool
	FixturePath       string
	OrgID             string
	Principals        map[string]PrincipalConfig
	TenantIDs         []string
	Ownership         map[string]string
	Approvals         []SeedApproval
	SigningKeyPEM     string
	SigningKeyPath    string
	KeyID             string
	MinRuntimeVersion string
	PolicyTTL         time.Duration
	OfflineTTL        time.Duration
	// MaxRevocationGraceMs caps the grace a disable revocation may carry; 0
	// means every disable takes effect at issue time.
	MaxRevocationGraceMs int
	Now                  func() time.Time
	ReadRepository       catalog.ReadRepository
}

type ApproveInput struct {
	PackageName  string   `json:"packageName"`
	Version      string   `json:"version"`
	Integrity    string   `json:"integrity"`
	Capabilities []string `json:"capabilities"`
	Decision     string   `json:"decision"`
}

type RevocationInput struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Integrity string `json:"integrity"`
	Severity  string `json:"severity"`
	Action    string `json:"action"`
	Reason    string `json:"reason"`
	GraceMs   int    `json:"graceMs"`
}

type ReportResult struct {
	Accepted  bool
	Duplicate bool
	Stale     bool
	EventID   string
}

type storedEvent struct {
	Event     RuntimeEvent
	Duplicate bool
	Stale     bool
}

type eventPosition struct {
	epoch    int
	sequence int
}

type tenantState struct {
	tenantID           string
	policyRevision     int
	revocationRevision int
	policyIssuedAt     time.Time
	revocationIssuedAt time.Time
	approvals          map[string]SkillApproval
	revocations        []Revocation
	events             map[string]*storedEvent
	eventList          []*storedEvent
	projections        map[string]eventPosition
	audit              []AuditEvent
}

type serviceSeed struct {
	orgID      string
	principals map[string]PrincipalConfig
	tenantIDs  []string
	ownership  map[string]string
	approvals  []SeedApproval
}

type Service struct {
	mu sync.RWMutex

	now                  func() time.Time
	readRepository       catalog.ReadRepository
	privateKey           ed25519.PrivateKey
	publicKey            ed25519.PublicKey
	publicKeyPEM         string
	keyID                string
	minRuntimeVersion    string
	policyTTL            time.Duration
	offlineTTL           time.Duration
	maxRevocationGraceMs int
	fixturePath          string
	debug                bool
	seed                 serviceSeed

	orgID      string
	principals map[string]PrincipalConfig
	ownership  map[string]string
	tenants    map[string]*tenantState
	idSeq      uint64
}

func NewService(config Config) (*Service, error) {
	now := config.Now
	if now == nil {
		now = time.Now
	}
	keyID := strings.TrimSpace(config.KeyID)
	if keyID == "" {
		keyID = "control-plane-2026-12"
	}
	minRuntimeVersion := strings.TrimSpace(config.MinRuntimeVersion)
	if minRuntimeVersion == "" {
		minRuntimeVersion = MinRuntimeVersion
	}
	policyTTL := config.PolicyTTL
	if policyTTL <= 0 {
		policyTTL = 7 * 24 * time.Hour
	}
	offlineTTL := config.OfflineTTL
	if offlineTTL <= 0 || offlineTTL >= policyTTL {
		offlineTTL = policyTTL - time.Hour
	}
	if offlineTTL <= 0 {
		offlineTTL = policyTTL / 2
	}

	privateKey, err := loadSigningKey(config)
	if err != nil {
		return nil, err
	}
	publicKey := privateKey.Public().(ed25519.PublicKey)
	publicKeyPEM, err := MarshalPublicKeyPEM(publicKey)
	if err != nil {
		return nil, err
	}

	service := &Service{
		now:                  now,
		readRepository:       config.ReadRepository,
		privateKey:           privateKey,
		publicKey:            publicKey,
		publicKeyPEM:         publicKeyPEM,
		keyID:                keyID,
		minRuntimeVersion:    minRuntimeVersion,
		policyTTL:            policyTTL,
		offlineTTL:           offlineTTL,
		maxRevocationGraceMs: config.MaxRevocationGraceMs,
		fixturePath:          strings.TrimSpace(config.FixturePath),
		debug:                config.Debug,
	}

	var seed serviceSeed
	if service.fixturePath != "" {
		fixture, loadErr := LoadFixture(service.fixturePath)
		if loadErr != nil {
			return nil, loadErr
		}
		seed = seedFromFixture(fixture, config.OrgID)
	} else {
		seed = seedFromConfig(config)
	}
	service.seed = seed
	service.resetLocked(seed)
	return service, nil
}

func loadSigningKey(config Config) (ed25519.PrivateKey, error) {
	pemData := config.SigningKeyPEM
	if strings.TrimSpace(pemData) == "" && strings.TrimSpace(config.SigningKeyPath) != "" {
		raw, err := os.ReadFile(config.SigningKeyPath)
		if err != nil {
			return nil, err
		}
		pemData = string(raw)
	}
	if strings.TrimSpace(pemData) == "" {
		return GenerateSigningKey()
	}
	return ParsePrivateKeyPEM(pemData)
}

func seedFromConfig(config Config) serviceSeed {
	seed := serviceSeed{
		orgID:      strings.TrimSpace(config.OrgID),
		principals: make(map[string]PrincipalConfig, len(config.Principals)),
		ownership:  make(map[string]string, len(config.Ownership)),
	}
	for token, principal := range config.Principals {
		if strings.TrimSpace(token) == "" {
			continue
		}
		principal.Roles = appendUnique(nil, principal.Roles...)
		principal.Scopes = appendUnique(nil, principal.Scopes...)
		if principal.OrgID == "" {
			principal.OrgID = seed.orgID
		}
		if principal.AuthRevision < 1 {
			principal.AuthRevision = 1
		}
		seed.principals[token] = principal
		seed.tenantIDs = appendUnique(seed.tenantIDs, principal.TenantID)
	}
	for _, tenantID := range config.TenantIDs {
		seed.tenantIDs = appendUnique(seed.tenantIDs, tenantID)
	}
	for packageName, tenantID := range config.Ownership {
		seed.ownership[packageName] = tenantID
		seed.tenantIDs = appendUnique(seed.tenantIDs, tenantID)
	}
	for _, approval := range config.Approvals {
		seed.approvals = append(seed.approvals, approval)
	}
	return seed
}

func seedFromFixture(fixture Fixture, fallbackOrgID string) serviceSeed {
	orgID := strings.TrimSpace(fixture.OrgID)
	if orgID == "" {
		orgID = strings.TrimSpace(fallbackOrgID)
	}
	seed := serviceSeed{
		orgID:      orgID,
		principals: make(map[string]PrincipalConfig, len(fixture.Principals)),
		ownership:  make(map[string]string, len(fixture.Packages)),
	}
	for _, tenant := range fixture.Tenants {
		seed.tenantIDs = appendUnique(seed.tenantIDs, tenant.TenantID)
	}
	for _, principal := range fixture.Principals {
		token := strings.TrimSpace(principal.Token)
		if token == "" {
			continue
		}
		seed.principals[token] = PrincipalConfig{
			TenantID:     principal.TenantID,
			OrgID:        orgID,
			SubjectID:    principal.SubjectID,
			SubjectType:  principal.SubjectType,
			Roles:        appendUnique(nil, principal.Roles...),
			Scopes:       appendUnique(nil, principal.Scopes...),
			AuthRevision: 1,
		}
		seed.tenantIDs = appendUnique(seed.tenantIDs, principal.TenantID)
	}
	for _, pkg := range fixture.Packages {
		if strings.TrimSpace(pkg.PackageName) == "" {
			continue
		}
		seed.ownership[pkg.PackageName] = pkg.TenantID
		seed.tenantIDs = appendUnique(seed.tenantIDs, pkg.TenantID)
	}
	for _, approval := range fixture.Approvals {
		if strings.TrimSpace(approval.PackageName) == "" {
			continue
		}
		seed.approvals = append(seed.approvals, SeedApproval{
			PackageName:  approval.PackageName,
			Version:      approval.Version,
			Integrity:    approval.Integrity,
			Decision:     "approved",
			Capabilities: []string{},
		})
	}
	return seed
}

func (s *Service) resetLocked(seed serviceSeed) {
	s.orgID = seed.orgID
	s.principals = make(map[string]PrincipalConfig, len(seed.principals))
	for token, principal := range seed.principals {
		s.principals[token] = principal
	}
	s.ownership = make(map[string]string, len(seed.ownership))
	for packageName, tenantID := range seed.ownership {
		s.ownership[packageName] = tenantID
	}
	s.tenants = make(map[string]*tenantState)
	s.idSeq = 0
	now := s.now()
	for _, tenantID := range seed.tenantIDs {
		if strings.TrimSpace(tenantID) == "" {
			continue
		}
		s.tenants[tenantID] = newTenantState(tenantID, now)
	}
	for _, seedApproval := range seed.approvals {
		tenantID := s.ownership[seedApproval.PackageName]
		if tenantID == "" {
			continue
		}
		tenant := s.tenants[tenantID]
		if tenant == nil {
			tenant = newTenantState(tenantID, now)
			s.tenants[tenantID] = tenant
		}
		decision := seedApproval.Decision
		if decision != "approved" && decision != "blocked" {
			decision = "approved"
		}
		capabilities := seedApproval.Capabilities
		if capabilities == nil {
			capabilities = []string{}
		}
		tenant.approvals[approvalKey(seedApproval.PackageName, seedApproval.Version)] = SkillApproval{
			ApprovalID:   approvalID(seedApproval.PackageName, seedApproval.Version),
			Name:         seedApproval.PackageName,
			Version:      seedApproval.Version,
			Integrity:    seedApproval.Integrity,
			Decision:     decision,
			Capabilities: capabilities,
			ApprovedBy:   "fixture",
			ApprovedAt:   formatTime(now),
		}
	}
}

func newTenantState(tenantID string, now time.Time) *tenantState {
	return &tenantState{
		tenantID:           tenantID,
		policyRevision:     1,
		revocationRevision: 1,
		policyIssuedAt:     now,
		revocationIssuedAt: now,
		approvals:          make(map[string]SkillApproval),
		revocations:        []Revocation{},
		events:             make(map[string]*storedEvent),
		eventList:          []*storedEvent{},
		projections:        make(map[string]eventPosition),
		audit:              []AuditEvent{},
	}
}

// Authenticate maps a bearer token to a static enterprise principal. Tokens
// never appear in logs or audit rows.
func (s *Service) DebugEnabled() bool {
	return s.debug
}

func (s *Service) Authenticate(request *http.Request) (auth.Principal, bool) {
	if request == nil {
		return auth.Principal{}, false
	}
	token := bearerToken(request.Header.Get("Authorization"))
	if token == "" {
		return auth.Principal{}, false
	}
	s.mu.RLock()
	principal, ok := s.principals[token]
	orgID := s.orgID
	s.mu.RUnlock()
	if !ok {
		return auth.Principal{}, false
	}
	return principalFromConfig(principal, orgID), true
}

func principalFromConfig(config PrincipalConfig, orgID string) auth.Principal {
	subjectID := strings.TrimSpace(config.SubjectID)
	if subjectID == "" {
		subjectID = "service"
	}
	subjectType := strings.TrimSpace(config.SubjectType)
	if subjectType == "" {
		subjectType = "user"
	}
	org := strings.TrimSpace(config.OrgID)
	if org == "" {
		org = orgID
	}
	revision := config.AuthRevision
	if revision < 1 {
		revision = 1
	}
	return auth.Principal{
		// Reader keeps the existing catalog read gates green; enterprise
		// operations are gated by scopes instead.
		Role:          "reader",
		Actor:         subjectID,
		AuthMechanism: "enterprise_static",
		SubjectID:     subjectID,
		SubjectType:   subjectType,
		Roles:         appendUnique(nil, config.Roles...),
		Scopes:        appendUnique(nil, config.Scopes...),
		TenantID:      strings.TrimSpace(config.TenantID),
		OrgID:         org,
		AuthMode:      "static",
		AuthRevision:  revision,
	}
}

func (s *Service) EffectivePolicy(ctx context.Context, principal auth.Principal) (PolicyEnvelope, RevocationList, *Error) {
	if principal.TenantID == "" {
		return PolicyEnvelope{}, RevocationList{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tenant := s.tenantLocked(principal.TenantID)
	policy, err := s.buildPolicyLocked(tenant)
	if err != nil {
		return PolicyEnvelope{}, RevocationList{}, newError(http.StatusInternalServerError, "internal_error", err.Error())
	}
	revocations, err := s.buildRevocationsLocked(tenant)
	if err != nil {
		return PolicyEnvelope{}, RevocationList{}, newError(http.StatusInternalServerError, "internal_error", err.Error())
	}
	s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.policy.fetch", AuditTarget{AssetType: "skill", Name: "policy"}, "allowed", "ok", "", "")
	return policy, revocations, nil
}

func (s *Service) RevocationList(ctx context.Context, principal auth.Principal) (RevocationList, *Error) {
	if principal.TenantID == "" {
		return RevocationList{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tenant := s.tenantLocked(principal.TenantID)
	list, err := s.buildRevocationsLocked(tenant)
	if err != nil {
		return RevocationList{}, newError(http.StatusInternalServerError, "internal_error", err.Error())
	}
	s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.revocation.fetch", AuditTarget{AssetType: "skill", Name: "revocations"}, "allowed", "ok", "", "")
	return list, nil
}

func (s *Service) Approve(ctx context.Context, principal auth.Principal, input ApproveInput) (SkillApproval, *Error) {
	if principal.TenantID == "" {
		return SkillApproval{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	if strings.TrimSpace(input.PackageName) == "" {
		return SkillApproval{}, newError(http.StatusBadRequest, "invalid_request", "packageName is required.")
	}
	if !semverPattern.MatchString(input.Version) {
		return SkillApproval{}, newError(http.StatusUnprocessableEntity, "invalid_request", "version must be an exact semver string.")
	}
	if !integrityPattern.MatchString(input.Integrity) {
		return SkillApproval{}, newError(http.StatusUnprocessableEntity, "invalid_request", "integrity must be sha256:<64 hex>.")
	}
	if input.Decision != "approved" && input.Decision != "blocked" {
		return SkillApproval{}, newError(http.StatusUnprocessableEntity, "invalid_request", "decision must be approved or blocked.")
	}
	if !s.VisibleTo(principal, input.PackageName) {
		return SkillApproval{}, newError(http.StatusForbidden, CodeNotVisible, "Skill is not visible to this tenant.")
	}
	if input.Decision == "approved" && s.readRepository != nil {
		resolution, err := s.readRepository.ResolveInstallTarget(ctx, input.PackageName, input.Version)
		if err != nil || resolution.SkillManifestDigest != input.Integrity {
			return SkillApproval{}, newError(http.StatusUnprocessableEntity, "integrity_mismatch", "Approved digest must equal the catalog SKILL.md digest for this exact version.")
		}
	}
	capabilities := appendUnique(nil, input.Capabilities...)

	s.mu.Lock()
	defer s.mu.Unlock()
	tenant := s.tenantLocked(principal.TenantID)
	now := s.now()
	approval := SkillApproval{
		ApprovalID:   approvalID(input.PackageName, input.Version),
		Name:         input.PackageName,
		Version:      input.Version,
		Integrity:    input.Integrity,
		Decision:     input.Decision,
		Capabilities: capabilities,
		ApprovedBy:   principal.SubjectID,
		ApprovedAt:   formatTime(now),
	}
	tenant.approvals[approvalKey(input.PackageName, input.Version)] = approval
	tenant.policyRevision++
	tenant.policyIssuedAt = now
	s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.approve", AuditTarget{
		AssetType: "skill",
		Name:      input.PackageName,
		Version:   stringPointer(input.Version),
		Integrity: stringPointer(input.Integrity),
	}, input.Decision, "ok", "", "")
	return approval, nil
}

func (s *Service) AddRevocation(ctx context.Context, principal auth.Principal, input RevocationInput) (Revocation, *Error) {
	if principal.TenantID == "" {
		return Revocation{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	switch {
	case strings.TrimSpace(input.Name) == "":
		return Revocation{}, newError(http.StatusBadRequest, "invalid_request", "name is required.")
	case !semverPattern.MatchString(input.Version):
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "version must be an exact semver string.")
	case !integrityPattern.MatchString(input.Integrity):
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "integrity must be sha256:<64 hex>.")
	case input.Severity != "critical" && input.Severity != "high":
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "severity must be critical or high.")
	case input.Action != "block-new" && input.Action != "disable":
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "action must be block-new or disable.")
	case strings.TrimSpace(input.Reason) == "":
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "reason is required.")
	case input.GraceMs < 0:
		return Revocation{}, newError(http.StatusUnprocessableEntity, "invalid_request", "graceMs must be a non-negative whole number of milliseconds.")
	case input.GraceMs > 0 && input.Action != "disable":
		return Revocation{}, newError(http.StatusUnprocessableEntity, CodeGraceNotApplicable, "only a disable revocation carries a grace period.")
	case input.GraceMs > s.maxRevocationGraceMs:
		return Revocation{}, newError(http.StatusUnprocessableEntity, CodeGraceExceedsCap, fmt.Sprintf("a withdrawal may wait at most %d ms in this tenant.", s.maxRevocationGraceMs))
	}
	if !s.VisibleTo(principal, input.Name) {
		return Revocation{}, newError(http.StatusForbidden, CodeNotVisible, "Skill is not visible to this tenant.")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tenant := s.tenantLocked(principal.TenantID)
	now := s.now()
	revocation := Revocation{
		AssetType: "skill",
		Name:      input.Name,
		Version:   input.Version,
		Integrity: input.Integrity,
		Severity:  input.Severity,
		Action:    input.Action,
		Reason:    input.Reason,
		IssuedAt:  formatTime(now),
		GraceMs:   input.GraceMs,
	}
	tenant.revocations = append(tenant.revocations, revocation)
	tenant.revocationRevision++
	tenant.revocationIssuedAt = now
	s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.revoke", AuditTarget{
		AssetType: "skill",
		Name:      input.Name,
		Version:   stringPointer(input.Version),
		Integrity: stringPointer(input.Integrity),
	}, input.Action, "ok", "", "")
	return revocation, nil
}

func (s *Service) IngestReport(ctx context.Context, principal auth.Principal, event RuntimeEvent) (ReportResult, *Error) {
	if principal.TenantID == "" {
		return ReportResult{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	if err := ValidateRuntimeEvent(event); err != nil {
		return ReportResult{}, newError(http.StatusUnprocessableEntity, CodeInvalidContract, err.Error())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if event.TenantID != principal.TenantID {
		tenant := s.tenantLocked(principal.TenantID)
		s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.report", auditTargetForEvent(event), "denied", "refused", CodeTenantMismatch, event.HostID)
		return ReportResult{}, newError(http.StatusForbidden, CodeTenantMismatch, "Runtime event tenant does not match the authenticated tenant.")
	}

	tenant := s.tenantLocked(principal.TenantID)
	if stored, exists := tenant.events[event.EventID]; exists {
		stored.Duplicate = true
		return ReportResult{Accepted: false, Duplicate: true, EventID: event.EventID}, nil
	}
	stale := false
	key := event.HostID + "\x00" + event.Profile
	if current, exists := tenant.projections[key]; exists {
		if event.ObservationEpoch < current.epoch || (event.ObservationEpoch == current.epoch && event.Sequence <= current.sequence) {
			stale = true
		}
	}
	stored := &storedEvent{Event: event, Stale: stale}
	tenant.events[event.EventID] = stored
	tenant.eventList = append(tenant.eventList, stored)
	if !stale {
		tenant.projections[key] = eventPosition{epoch: event.ObservationEpoch, sequence: event.Sequence}
	}

	result := "ok"
	errorCode := ""
	if stale {
		result = "stale_event"
		errorCode = CodeStaleEvent
	}
	s.appendAuditLocked(tenant, principal, correlationFromContext(ctx), "skill.report", auditTargetForEvent(event), "accepted", result, errorCode, event.HostID)
	return ReportResult{Accepted: true, Stale: stale, EventID: event.EventID}, nil
}

func (s *Service) ResolveInstallTarget(ctx context.Context, principal auth.Principal, packageName string, version string) (catalog.InstallResolution, *Error) {
	if principal.TenantID == "" {
		return catalog.InstallResolution{}, newError(http.StatusUnauthorized, "unauthorized", "Enterprise tenant identity is required.")
	}
	packageName = strings.TrimSpace(packageName)
	version = strings.TrimSpace(version)
	if packageName == "" || !semverPattern.MatchString(version) {
		return catalog.InstallResolution{}, newError(http.StatusBadRequest, "invalid_request", "package and an exact version are required.")
	}
	approval, gateErr := s.CheckConsume(principal, packageName, version)
	if gateErr != nil {
		return catalog.InstallResolution{}, gateErr
	}
	if s.readRepository == nil {
		return catalog.InstallResolution{}, newError(http.StatusInternalServerError, "internal_error", "Catalog is not configured.")
	}

	resolution, err := s.readRepository.ResolveInstallTarget(ctx, packageName, version)
	if err != nil {
		var catalogError *catalog.Error
		if errors.As(err, &catalogError) {
			if catalogError.Status == http.StatusNotFound {
				return catalog.InstallResolution{}, newError(http.StatusNotFound, CodeNotApproved, "Exact skill version is not resolvable.")
			}
			return catalog.InstallResolution{}, newError(catalogError.Status, catalogError.Code, catalogError.Message)
		}
		return catalog.InstallResolution{}, newError(http.StatusInternalServerError, "internal_error", "Internal server error.")
	}
	if approval.Integrity != "" && resolution.SkillManifestDigest != approval.Integrity {
		return catalog.InstallResolution{}, newError(http.StatusForbidden, "integrity_mismatch", "Resolved SKILL.md digest does not match the approved digest.")
	}
	// The client downloads from the gated mount with its own token; it has to
	// know to send that credential with the artifact request.
	resolution.RegistryAccessMode = "direct"
	return resolution, nil
}

// CheckConsume is the consumption gate for one exact version: the tenant must
// own the package, the version must not be revoked, and the tenant must hold an
// approved exact version. Catalog resolution routes share it so a tenant token
// cannot fetch a tarball the enterprise resolution entry would refuse.
func (s *Service) CheckConsume(principal auth.Principal, packageName string, version string) (*SkillApproval, *Error) {
	if !s.VisibleTo(principal, packageName) {
		return nil, newError(http.StatusForbidden, CodeNotVisible, "Skill is not visible to this tenant.")
	}

	s.mu.RLock()
	tenant := s.tenants[principal.TenantID]
	revoked := false
	var approval *SkillApproval
	if tenant != nil {
		for _, revocation := range tenant.revocations {
			if revocation.Name == packageName && revocation.Version == version {
				revoked = true
				break
			}
		}
		if stored, ok := tenant.approvals[approvalKey(packageName, version)]; ok {
			copied := stored
			approval = &copied
		}
	}
	s.mu.RUnlock()

	if revoked {
		return nil, newError(http.StatusForbidden, CodeRevoked, "Skill version is revoked.")
	}
	if approval == nil || approval.Decision != "approved" {
		return nil, newError(http.StatusForbidden, CodeNotApproved, "Exact skill version is not approved for this tenant.")
	}
	return approval, nil
}

// VisibleTo reports whether a principal's tenant may see a package. Packages
// without an owner are public.
func (s *Service) VisibleTo(principal auth.Principal, packageName string) bool {
	s.mu.RLock()
	owner, owned := s.ownership[packageName]
	s.mu.RUnlock()
	if !owned || strings.TrimSpace(owner) == "" {
		return true
	}
	return principal.TenantID != "" && owner == principal.TenantID
}

func (s *Service) AuditCount(tenantID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if tenantID != "" {
		if tenant := s.tenants[tenantID]; tenant != nil {
			return len(tenant.audit)
		}
		return 0
	}
	total := 0
	for _, tenant := range s.tenants {
		total += len(tenant.audit)
	}
	return total
}

func (s *Service) SigningKey() (string, string) {
	return s.keyID, s.publicKeyPEM
}

func (s *Service) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	seed := s.seed
	if s.fixturePath != "" {
		fixture, err := LoadFixture(s.fixturePath)
		if err != nil {
			return err
		}
		seed = seedFromFixture(fixture, s.seed.orgID)
	}
	s.seed = seed
	s.resetLocked(seed)
	return nil
}

func (s *Service) tenantLocked(tenantID string) *tenantState {
	if tenant, ok := s.tenants[tenantID]; ok {
		return tenant
	}
	tenant := newTenantState(tenantID, s.now())
	s.tenants[tenantID] = tenant
	return tenant
}

func (s *Service) buildPolicyLocked(tenant *tenantState) (PolicyEnvelope, error) {
	approvals := make([]SkillApproval, 0, len(tenant.approvals))
	for _, approval := range tenant.approvals {
		if approval.Capabilities == nil {
			approval.Capabilities = []string{}
		}
		approvals = append(approvals, approval)
	}
	sort.Slice(approvals, func(i int, j int) bool {
		if approvals[i].Name != approvals[j].Name {
			return approvals[i].Name < approvals[j].Name
		}
		if approvals[i].Version != approvals[j].Version {
			return approvals[i].Version < approvals[j].Version
		}
		return approvals[i].ApprovalID < approvals[j].ApprovalID
	})

	envelope := PolicyEnvelope{
		SchemaVersion:      SchemaVersion,
		PolicyType:         "skill",
		TenantID:           tenant.tenantID,
		Subject:            Subject{Kind: "tenant", ID: tenant.tenantID},
		Revision:           tenant.policyRevision,
		IssuedAt:           formatTime(tenant.policyIssuedAt),
		ExpiresAt:          formatTime(tenant.policyIssuedAt.Add(s.policyTTL)),
		OfflineUntil:       formatTime(tenant.policyIssuedAt.Add(s.offlineTTL)),
		RevocationRevision: tenant.revocationRevision,
		MinRuntimeVersion:  s.minRuntimeVersion,
		Body:               SkillPolicyBody{Approvals: approvals, MaxRevocationGraceMs: s.maxRevocationGraceMs},
	}
	signature, err := SignDocument(envelope, s.privateKey, s.keyID)
	if err != nil {
		return envelope, err
	}
	envelope.Signature = signature
	return envelope, ValidatePolicyEnvelope(envelope, s.now(), s.publicKey)
}

func (s *Service) buildRevocationsLocked(tenant *tenantState) (RevocationList, error) {
	revocations := append([]Revocation{}, tenant.revocations...)
	list := RevocationList{
		SchemaVersion: SchemaVersion,
		TenantID:      tenant.tenantID,
		Revision:      tenant.revocationRevision,
		IssuedAt:      formatTime(tenant.revocationIssuedAt),
		Revocations:   revocations,
	}
	signature, err := SignDocument(list, s.privateKey, s.keyID)
	if err != nil {
		return list, err
	}
	list.Signature = signature
	return list, ValidateRevocationList(list, s.now(), s.publicKey)
}

func (s *Service) appendAuditLocked(tenant *tenantState, principal auth.Principal, correlationID string, action string, target AuditTarget, decision string, result string, errorCode string, hostID string) {
	s.idSeq++
	eventID := fmt.Sprintf("audit-%d", s.idSeq)
	if correlationID == "" {
		correlationID = eventID
	}
	actor := AuditActor{
		SubjectID:   principal.SubjectID,
		SubjectType: principal.SubjectType,
		Roles:       appendUnique(nil, principal.Roles...),
	}
	if actor.SubjectID == "" {
		actor.SubjectID = principal.Actor
	}
	if actor.SubjectID == "" {
		actor.SubjectID = "unknown"
	}
	if actor.SubjectType == "" {
		actor.SubjectType = "service"
	}
	if actor.Roles == nil {
		actor.Roles = []string{}
	}
	tenant.audit = append(tenant.audit, AuditEvent{
		EventID:            eventID,
		TenantID:           tenant.tenantID,
		Actor:              actor,
		Action:             action,
		Target:             target,
		Decision:           decision,
		PolicyRevision:     tenant.policyRevision,
		RevocationRevision: tenant.revocationRevision,
		HostID:             hostID,
		Entry:              "api",
		Result:             result,
		ErrorCode:          errorCode,
		At:                 formatTime(s.now()),
		CorrelationID:      correlationID,
	})
}

func auditTargetForEvent(event RuntimeEvent) AuditTarget {
	target := AuditTarget{AssetType: event.AssetType, Name: "report"}
	if len(event.Entries) > 0 {
		entry := event.Entries[0]
		target.Name = entry.Name
		target.Version = stringPointer(entry.Version)
		target.Integrity = stringPointer(entry.Integrity)
	}
	return target
}

func approvalKey(name string, version string) string {
	return name + "\x00" + version
}

func approvalID(name string, version string) string {
	return "approval-" + name + "-" + version
}

func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339)
}

func stringPointer(value string) *string {
	return &value
}

func appendUnique(existing []string, values ...string) []string {
	seen := make(map[string]struct{}, len(existing)+len(values))
	result := make([]string, 0, len(existing)+len(values))
	for _, value := range append(existing, values...) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		result = append(result, trimmed)
	}
	return result
}

func bearerToken(header string) string {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(header, prefix))
}

func correlationFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	return platformhttp.RequestIDFromContext(ctx)
}
