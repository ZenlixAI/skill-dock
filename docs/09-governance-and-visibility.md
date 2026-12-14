# Governance and visibility

## Responsibility

The server owns skill and release lifecycle state. Governance is independent of bundle storage and remains visible through catalog and audit APIs.

## Governed state

A skill can be active or retired. A release can be published, deprecated, or yanked, with an install policy such as `catalog_only`, `resolvable`, or `blocked`.

Governance operations include:

- retiring a skill;
- deprecating a version;
- yanking a version;
- recording a reason and optional replacement recommendation.

## Rules

- state changes are explicit;
- release history is not deleted to represent a lifecycle change;
- the artifact repository does not decide visibility or installability;
- the latest published or resolvable version is exposed by server resolution;
- governance mutations leave an audit record with actor, target, reason, and time.

## API surfaces

The server exposes skill-level and version-level governance mutation routes, plus audit-event reads. Read responses include status, version status, install policy, and provenance fields where applicable.

A deprecated or yanked release must not be silently selected as a replacement. If no installable release can be resolved, the server returns an explicit error.

## Visibility rules

Visibility answers what a caller may read; it is separate from what a caller
may install. The rules below are the contract pinned by the integration tests
named next to each row.

| Surface | Rule | Test |
| --- | --- | --- |
| `GET /api/v1/skills`, `/skills/search`, `/skills/curated` | Packages another tenant owns are left out of the page; packages without an owner stay visible to every tenant. | `TestEnterpriseCatalogListHidesOtherTenantPackages`, `TestGovernanceChangesHidePackagesAnotherTenantOwns` |
| `GET /api/v1/skills/:package`, `/versions`, `/versions/:version` | A package another tenant owns answers 404 `not_visible`; the owner tenant reads it. | `TestEnterpriseCatalogListHidesOtherTenantPackages`, `TestEnterpriseCatalogHidesOtherTenantVersionsAndVersionDetail` |
| `GET /api/v1/skills/:package/install-target`, `POST /api/v1/enterprise/skills/:package/install-target` | Same visibility rule, then the exact-version approval gate: a visible version that is not approved for the caller's tenant answers 403 `not_approved`, a revoked one 403 `revoked`, another tenant's package 403 `not_visible`. | `TestEnterpriseCatalogInstallTargetRequiresExactApproval`, `TestEnterpriseInstallTargetRejectsCrossTenantPackage` |
| `GET /api/v1/governance-changes` | Governance history belongs to the package, not to the tenant that wrote it. A tenant reads records of packages it owns and of packages without an owner; records of other tenants' packages are left out of the page. | `TestGovernanceChangesHidePackagesAnotherTenantOwns` |
| `GET /api/v1/audit-events`, `GET /api/v1/audit-events/export` | Audit rows are scoped to the tenant that produced them. Rows written without a tenant are visible to no tenant and are counted once at startup (`audit_legacy_rows`). Both routes share the same tenant scope and the same filters (`action`, `actor`, `auth_decision`, `package_name`, `version`, `outcome`, `from`, `to`). | `TestAuditEventsAreReadableOnlyByTheTenantThatProducedThem`, `TestAuditEventsLeftOutOfEveryTenantStayUnreadable`, `TestAuditExportStreamsEveryEventOfTheTenantBeyondOnePage`, `TestAuditEventsFilterByActorWindowAndKeysetCursor` |
| Package-scoped tokens (`AllowedPackages` non-empty) | Audit list and export require a `package_name` filter answering 403 `package_forbidden`; catalog reads keep the existing package authorization. | `TestAuditQueryModuleRequiresPackageFilterForScopedPrincipal`, `TestScopedAuditPrincipalMustNameAPackageForListAndExport` |
| Authoring routes (release record, governance mutations, enterprise approvals and revocations) | Tenant ownership and enterprise scopes apply; the artifact repository is never the authority. | `TestEnterpriseRevocationBeatsTheReadCache`, `TestEnterpriseCatalogInstallTargetRequiresExactApproval` |

## Known gaps against the target contract

- The design asks for an independent `audit:read` scope on audit reads. In the
  current enterprise token model every authenticated principal is given the
  `reader` role (`internal/enterprise/service.go`, `principalFromConfig`), and
  `audit.read` is held by `reader`, `publisher`, and `operator`. Any token of a
  tenant can therefore read and export that tenant's audit rows without a
  dedicated audit scope. Tenant isolation is enforced; the scope split is not.
- Audit retention is a deployment setting (`SKILL_REGISTRY_AUDIT_RETENTION`,
  default 90 days). Rows older than the window are deleted lazily before an
  audit read or export answers, and are excluded from that answer even if the
  delete fails. There is no scheduled prune while the server is idle.
- Export is a read: it records no audit row of its own.
