package httpserver

import (
	"context"
	stdhttp "net/http"

	catalog "skill_registry/internal/catalog/domain"
	"skill_registry/internal/enterprise"
	"skill_registry/internal/platform/auth"
)

// enterpriseReadRepository filters catalog reads by the caller's tenant. It
// sits outside the SQL store so every read path shares one visibility rule.
type enterpriseReadRepository struct {
	catalog.ReadRepository
	service *enterprise.Service
}

func (r *enterpriseReadRepository) ListSkills(ctx context.Context, query catalog.SkillQuery) (catalog.SkillsPage, error) {
	page, err := r.ReadRepository.ListSkills(ctx, query)
	if err != nil {
		return page, err
	}
	principal := auth.PrincipalFromContext(ctx)
	filtered := make([]catalog.SkillSummary, 0, len(page.Items))
	for _, item := range page.Items {
		if r.service.VisibleTo(principal, item.PackageName) {
			filtered = append(filtered, item)
		}
	}
	page.Items = filtered
	return page, nil
}

func (r *enterpriseReadRepository) ListCuratedSkills(ctx context.Context, query catalog.CuratedSkillQuery) (catalog.CuratedSkillsPage, error) {
	page, err := r.ReadRepository.ListCuratedSkills(ctx, query)
	if err != nil {
		return page, err
	}
	principal := auth.PrincipalFromContext(ctx)
	filtered := make([]catalog.CuratedSkillSummary, 0, len(page.Items))
	for _, item := range page.Items {
		if r.service.VisibleTo(principal, item.PackageName) {
			filtered = append(filtered, item)
		}
	}
	page.Items = filtered
	return page, nil
}

func (r *enterpriseReadRepository) GetSkill(ctx context.Context, packageName string) (catalog.SkillDetail, error) {
	if !r.visible(ctx, packageName) {
		return catalog.SkillDetail{}, hiddenError()
	}
	return r.ReadRepository.GetSkill(ctx, packageName)
}

func (r *enterpriseReadRepository) ListVersions(ctx context.Context, query catalog.VersionQuery) (catalog.VersionsPage, error) {
	if !r.visible(ctx, query.PackageName) {
		return catalog.VersionsPage{}, hiddenError()
	}
	return r.ReadRepository.ListVersions(ctx, query)
}

func (r *enterpriseReadRepository) GetVersion(ctx context.Context, packageName string, version string) (catalog.SkillVersionDetail, error) {
	if !r.visible(ctx, packageName) {
		return catalog.SkillVersionDetail{}, hiddenError()
	}
	return r.ReadRepository.GetVersion(ctx, packageName, version)
}

// ResolveInstallTarget applies the same consumption gate as the enterprise
// resolution entry. The skills CLI reaches this catalog route, so visibility
// alone would let a tenant token resolve any visible version, approved or not.
func (r *enterpriseReadRepository) ResolveInstallTarget(ctx context.Context, packageName string, version string) (catalog.InstallResolution, error) {
	principal := auth.PrincipalFromContext(ctx)
	if _, gateErr := r.service.CheckConsume(principal, packageName, version); gateErr != nil {
		return catalog.InstallResolution{}, catalog.NewError(gateErr.Status, gateErr.Code, gateErr.Message, nil)
	}
	return r.ReadRepository.ResolveInstallTarget(ctx, packageName, version)
}

func (r *enterpriseReadRepository) visible(ctx context.Context, packageName string) bool {
	return r.service.VisibleTo(auth.PrincipalFromContext(ctx), packageName)
}

func hiddenError() error {
	return catalog.NewError(stdhttp.StatusNotFound, "not_visible", "Skill not found.", nil)
}
