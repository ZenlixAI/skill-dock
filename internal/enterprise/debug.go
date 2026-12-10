package enterprise

import (
	"sort"
)

type DebugPrincipal struct {
	TenantID    string   `json:"tenantId"`
	SubjectID   string   `json:"subjectId"`
	SubjectType string   `json:"subjectType"`
	Roles       []string `json:"roles"`
	Scopes      []string `json:"scopes"`
}

type DebugEvent struct {
	EventID          string `json:"eventId"`
	Kind             string `json:"kind"`
	HostID           string `json:"hostId"`
	Profile          string `json:"profile"`
	ObservationEpoch int    `json:"observationEpoch"`
	Sequence         int    `json:"sequence"`
	Duplicate        bool   `json:"duplicate"`
	Stale            bool   `json:"stale"`
}

type DebugTenant struct {
	TenantID           string          `json:"tenantId"`
	PolicyRevision     int             `json:"policyRevision"`
	RevocationRevision int             `json:"revocationRevision"`
	Approvals          []SkillApproval `json:"approvals"`
	Revocations        []Revocation    `json:"revocations"`
	AuditCount         int             `json:"auditCount"`
	Events             []DebugEvent    `json:"events"`
}

type DebugState struct {
	OrgID        string            `json:"orgId"`
	Principals   []DebugPrincipal  `json:"principals"`
	Ownership    map[string]string `json:"ownership"`
	Tenants      []DebugTenant     `json:"tenants"`
	AuditCount   int               `json:"auditCount"`
	SigningKeyID string            `json:"signingKeyId"`
}

// DebugState returns a read-only snapshot for the acceptance harness. Tokens
// are never included; principals are reduced to ids.
func (s *Service) DebugState() DebugState {
	s.mu.RLock()
	defer s.mu.RUnlock()

	state := DebugState{
		OrgID:        s.orgID,
		Ownership:    make(map[string]string, len(s.ownership)),
		SigningKeyID: s.keyID,
	}
	for packageName, tenantID := range s.ownership {
		state.Ownership[packageName] = tenantID
	}

	state.Principals = make([]DebugPrincipal, 0, len(s.principals))
	for _, principal := range s.principals {
		state.Principals = append(state.Principals, DebugPrincipal{
			TenantID:    principal.TenantID,
			SubjectID:   principal.SubjectID,
			SubjectType: principal.SubjectType,
			Roles:       appendUnique(nil, principal.Roles...),
			Scopes:      appendUnique(nil, principal.Scopes...),
		})
	}
	sort.Slice(state.Principals, func(i int, j int) bool {
		if state.Principals[i].TenantID != state.Principals[j].TenantID {
			return state.Principals[i].TenantID < state.Principals[j].TenantID
		}
		return state.Principals[i].SubjectID < state.Principals[j].SubjectID
	})

	tenantIDs := make([]string, 0, len(s.tenants))
	for tenantID := range s.tenants {
		tenantIDs = append(tenantIDs, tenantID)
	}
	sort.Strings(tenantIDs)

	for _, tenantID := range tenantIDs {
		tenant := s.tenants[tenantID]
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
			return approvals[i].Version < approvals[j].Version
		})

		events := make([]DebugEvent, 0, len(tenant.eventList))
		for _, stored := range tenant.eventList {
			events = append(events, DebugEvent{
				EventID:          stored.Event.EventID,
				Kind:             stored.Event.Kind,
				HostID:           stored.Event.HostID,
				Profile:          stored.Event.Profile,
				ObservationEpoch: stored.Event.ObservationEpoch,
				Sequence:         stored.Event.Sequence,
				Duplicate:        stored.Duplicate,
				Stale:            stored.Stale,
			})
		}

		state.AuditCount += len(tenant.audit)
		state.Tenants = append(state.Tenants, DebugTenant{
			TenantID:           tenant.tenantID,
			PolicyRevision:     tenant.policyRevision,
			RevocationRevision: tenant.revocationRevision,
			Approvals:          approvals,
			Revocations:        append([]Revocation{}, tenant.revocations...),
			AuditCount:         len(tenant.audit),
			Events:             events,
		})
	}

	// Keep visibility of the empty case deterministic for clients.
	if state.Principals == nil {
		state.Principals = []DebugPrincipal{}
	}
	return state
}
