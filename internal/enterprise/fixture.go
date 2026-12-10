package enterprise

import (
	"encoding/json"
	"fmt"
	"os"
)

// Fixture is the static state loaded by the enterprise PoC at startup and on
// POST /api/v1/enterprise/debug/reset.
type Fixture struct {
	OrgID      string             `json:"orgId"`
	Tenants    []FixtureTenant    `json:"tenants"`
	Principals []FixturePrincipal `json:"principals"`
	Packages   []FixturePackage   `json:"packages"`
	Approvals  []FixtureApproval  `json:"approvals"`
	// Catalog lists exact releases the runtime records from the artifact
	// source at startup, so a demo fixture ships real tarball digests.
	Catalog []FixtureCatalogRelease `json:"catalog"`
}

type FixtureCatalogRelease struct {
	PackageName string `json:"packageName"`
	Version     string `json:"version"`
}

type FixtureTenant struct {
	TenantID string `json:"tenantId"`
}

type FixturePrincipal struct {
	Token       string   `json:"token"`
	TenantID    string   `json:"tenantId"`
	SubjectID   string   `json:"subjectId"`
	SubjectType string   `json:"subjectType"`
	Roles       []string `json:"roles"`
	Scopes      []string `json:"scopes"`
}

type FixturePackage struct {
	PackageName string `json:"packageName"`
	TenantID    string `json:"tenantId"`
}

type FixtureApproval struct {
	PackageName string `json:"packageName"`
	Version     string `json:"version"`
	Integrity   string `json:"integrity"`
}

// LoadFixture reads the static enterprise fixture from disk.
func LoadFixture(path string) (Fixture, error) {
	var fixture Fixture
	raw, err := os.ReadFile(path)
	if err != nil {
		return fixture, err
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		return fixture, fmt.Errorf("parse enterprise fixture: %w", err)
	}
	return fixture, nil
}
