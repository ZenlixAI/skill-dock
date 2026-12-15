package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"skill_registry/internal/backend"
	"skill_registry/internal/backend/httpserver"
	catalog "skill_registry/internal/catalog/domain"
	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	artifactadapter "skill_registry/internal/platform/artifact"
	"skill_registry/internal/platform/auth"
)

func main() {
	ctx := context.Background()
	runtime, err := backend.NewRuntime(ctx, configuredRuntimeConfig())
	if err != nil {
		log.Fatal(err)
	}
	if err := seedEnterpriseCatalog(ctx, runtime); err != nil {
		log.Fatal(err)
	}

	log.Printf("skill registry listening on %s", runtime.HTTPServer.Addr)
	if err := serveHTTPServer(runtime.HTTPServer); err != nil {
		log.Fatal(err)
	}
}

func envOrDefault(key string, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

func configuredArtifactSource() catalog.ArtifactSource {
	if path := os.Getenv("SKILL_REGISTRY_ARTIFACTS_PATH"); path != "" {
		return artifactadapter.NewJSONArtifactSource(path)
	}
	artifactReadURL := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ARTIFACT_READ_URL"))
	if artifactReadURL == "" {
		artifactReadURL = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_REGISTRY_URL"))
	}
	if artifactReadURL != "" {
		artifactReadAuthorization := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ARTIFACT_READ_AUTHORIZATION"))
		if artifactReadAuthorization == "" {
			artifactReadAuthorization = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_READ_AUTHORIZATION"))
			if artifactReadAuthorization == "" {
				artifactReadAuthorization = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_AUTHORIZATION"))
				if artifactReadAuthorization == "" {
					if token := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_TOKEN")); token != "" {
						artifactReadAuthorization = "Bearer " + token
					}
				}
			}
		}
		return artifactadapter.NewAuthenticatedNPMRegistryArtifactSource(artifactReadURL, artifactReadAuthorization, nil)
	}
	return cataloginfra.NewStaticArtifactSource(nil)
}

func configuredRepositoryOptions(artifactSource catalog.ArtifactSource) cataloginfra.SQLRepositoryOptions {
	return cataloginfra.SQLRepositoryOptions{
		ArtifactSource: artifactSource,
		DisableSeed:    envBoolOrDefault("SKILL_REGISTRY_DISABLE_SEED", true),
	}
}

func configuredExternalSkillSearcher() catalog.ExternalSkillSearcher {
	if !skillsShEnabled() {
		return nil
	}
	skillsShURL := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_SKILLS_SH_URL"))
	if skillsShURL == "" {
		skillsShURL = "https://skills.sh"
	}
	return cataloginfra.NewSkillsShSearchSource(skillsShURL, nil)
}

func skillsShEnabled() bool {
	for _, key := range []string{"SKILLS_SH_ENABLED", "SKILL_REGISTRY_SKILLS_SH_ENABLED"} {
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" {
			continue
		}
		switch strings.ToLower(value) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		default:
			log.Fatalf("parse %s: expected boolean value, got %q", key, value)
		}
	}
	return true
}

func configuredRuntimeConfig() backend.Config {
	artifactReadURL := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ARTIFACT_READ_URL"))
	if artifactReadURL == "" {
		artifactReadURL = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_REGISTRY_URL"))
	}
	artifactReadAuthorization := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ARTIFACT_READ_AUTHORIZATION"))
	if artifactReadAuthorization == "" {
		artifactReadAuthorization = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_READ_AUTHORIZATION"))
		if artifactReadAuthorization == "" {
			artifactReadAuthorization = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_AUTHORIZATION"))
			if artifactReadAuthorization == "" {
				if token := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_TOKEN")); token != "" {
					artifactReadAuthorization = "Bearer " + token
				}
			}
		}
	}
	artifactPublishAuthorization := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ARTIFACT_PUBLISH_AUTHORIZATION"))
	if artifactPublishAuthorization == "" {
		artifactPublishAuthorization = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_AUTHORIZATION"))
		if artifactPublishAuthorization == "" {
			if token := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_NPM_PUBLISH_TOKEN")); token != "" {
				artifactPublishAuthorization = "Bearer " + token
			}
		}
	}
	publicInstallURL := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_PUBLIC_INSTALL_URL"))
	if publicInstallURL == "" {
		publicInstallURL = strings.TrimSpace(os.Getenv("SKILL_REGISTRY_PUBLIC_NPM_REGISTRY_URL"))
	}
	artifactSource := configuredArtifactSource()

	installTargetMode := httpserver.InstallTargetMode(os.Getenv("SKILL_REGISTRY_INSTALL_TARGET_MODE"))
	if strings.TrimSpace(string(installTargetMode)) == "" {
		installTargetMode = httpserver.InstallTargetModeProxy
	}

	return backend.Config{
		Addr:                configuredAddr(),
		DatabaseURL:         envOrDefault("SKILL_REGISTRY_DATABASE_URL", "file:"+filepath.Join("data", "skill-registry.db")),
		SharedWorkspaceRoot: envOrDefault("SKILL_REGISTRY_SHARED_WORKSPACE_ROOT", filepath.Join("data", "packaging-workspaces")),
		ArtifactSource:      artifactSource,
		RepositoryOptions:   configuredRepositoryOptions(artifactSource),
		Server: httpserver.ServerConfig{
			Mode:                            httpserver.ServerMode(os.Getenv("SKILL_REGISTRY_SERVER_MODE")),
			InstallTargetMode:               installTargetMode,
			ReadListCacheTTL:                envDurationOrDefault("SKILL_REGISTRY_READ_CACHE_LIST_TTL", 2*time.Second),
			ReadDetailCacheTTL:              envDurationOrDefault("SKILL_REGISTRY_READ_CACHE_DETAIL_TTL", 5*time.Second),
			AuditRetention:                  envDurationOrDefault("SKILL_REGISTRY_AUDIT_RETENTION", 90*24*time.Hour),
			ReadMaxInFlight:                 envIntOrDefault("SKILL_REGISTRY_READ_MAX_IN_FLIGHT", 64),
			WriteMaxInFlight:                envIntOrDefault("SKILL_REGISTRY_WRITE_MAX_IN_FLIGHT", 4),
			ReaderToken:                     os.Getenv("SKILL_REGISTRY_READER_TOKEN"),
			AuthoringToken:                  os.Getenv("SKILL_REGISTRY_AUTHORING_TOKEN"),
			PublisherToken:                  os.Getenv("SKILL_REGISTRY_PUBLISHER_TOKEN"),
			NPMRegistryURL:                  artifactReadURL,
			NPMRegistryReadAuthorization:    artifactReadAuthorization,
			NPMRegistryPublishAuthorization: artifactPublishAuthorization,
			PublicNPMRegistryURL:            publicInstallURL,
			AuthTokens:                      configuredAuthTokens(),
			AuthMode:                        os.Getenv("SKILL_REGISTRY_AUTH_MODE"),
			Logto:                           configuredLogto(),
			Enterprise:                      configuredEnterprise(),
			ExternalSkillSearcher:           configuredExternalSkillSearcher(),
			Logger:                          log.New(os.Stderr, "", 0),
		},
		HTTPServer: httpserver.HTTPServerConfig{
			ReadHeaderTimeout: envDurationOrDefault("SKILL_REGISTRY_HTTP_READ_HEADER_TIMEOUT", 2*time.Second),
			ReadTimeout:       envDurationOrDefault("SKILL_REGISTRY_HTTP_READ_TIMEOUT", 15*time.Second),
			WriteTimeout:      envDurationOrDefault("SKILL_REGISTRY_HTTP_WRITE_TIMEOUT", 60*time.Second),
			IdleTimeout:       envDurationOrDefault("SKILL_REGISTRY_HTTP_IDLE_TIMEOUT", 60*time.Second),
		},
		DBPool: backend.DBPoolConfig{
			MaxOpenConns:    envIntOrDefault("SKILL_REGISTRY_DB_MAX_OPEN_CONNS", 20),
			MaxIdleConns:    envIntOrDefault("SKILL_REGISTRY_DB_MAX_IDLE_CONNS", 20),
			ConnMaxLifetime: envDurationOrDefault("SKILL_REGISTRY_DB_CONN_MAX_LIFETIME", time.Hour),
			ConnMaxIdleTime: envDurationOrDefault("SKILL_REGISTRY_DB_CONN_MAX_IDLE_TIME", 15*time.Minute),
		},
		IdempotencyTTL: 10 * time.Minute,
	}
}

// seedEnterpriseCatalog records the fixture's exact releases through the normal
// import path and checks every pinned approval against the digest the artifact
// source computed. Enterprise principals cannot reach the write routes, so this
// is the only way a demo fixture gets real catalog rows and real digests.
func seedEnterpriseCatalog(ctx context.Context, runtime *backend.Runtime) error {
	if !envBoolOrDefault("ENTERPRISE_MODE", false) {
		return nil
	}
	path := strings.TrimSpace(os.Getenv("ENTERPRISE_FIXTURE"))
	if path == "" {
		return nil
	}
	fixture, err := enterprise.LoadFixture(path)
	if err != nil {
		return err
	}
	if len(fixture.Catalog) == 0 {
		return nil
	}

	releases := make([]backend.CatalogRelease, 0, len(fixture.Catalog))
	for _, entry := range fixture.Catalog {
		releases = append(releases, backend.CatalogRelease{PackageName: entry.PackageName, Version: entry.Version})
	}
	digests, err := runtime.SeedCatalogReleases(ctx, releases)
	if err != nil {
		return err
	}
	for _, approval := range fixture.Approvals {
		if strings.TrimSpace(approval.Integrity) == "" {
			continue
		}
		key := approval.PackageName + "@" + approval.Version
		resolved, seeded := digests[key]
		if seeded && resolved != approval.Integrity {
			return fmt.Errorf("fixture approval for %s pins %s but the artifact source resolved %s", key, approval.Integrity, resolved)
		}
	}
	return nil
}

func configuredEnterprise() *enterprise.Config {
	if !envBoolOrDefault("ENTERPRISE_MODE", false) {
		return nil
	}
	authMode := strings.TrimSpace(os.Getenv("ENTERPRISE_AUTH_MODE"))
	if authMode != "" && authMode != "static" {
		log.Fatalf("unrecognized ENTERPRISE_AUTH_MODE %q: only static is supported", authMode)
	}
	return &enterprise.Config{
		Enabled:              true,
		Debug:                envBoolOrDefault("ENTERPRISE_DEBUG", false),
		FixturePath:          strings.TrimSpace(os.Getenv("ENTERPRISE_FIXTURE")),
		SigningKeyPath:       strings.TrimSpace(os.Getenv("ENTERPRISE_SIGNING_KEY_PATH")),
		KeyID:                strings.TrimSpace(os.Getenv("ENTERPRISE_SIGNING_KEY_ID")),
		MaxRevocationGraceMs: configuredGraceCap(),
	}
}

func configuredGraceCap() int {
	raw := strings.TrimSpace(os.Getenv("ENTERPRISE_MAX_REVOCATION_GRACE_MS"))
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		log.Fatalf("ENTERPRISE_MAX_REVOCATION_GRACE_MS must be a non-negative whole number of milliseconds, got %q", raw)
	}
	return value
}

func configuredAddr() string {
	if addr := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_ADDR")); addr != "" {
		return addr
	}
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		return ":" + port
	}
	return ":8080"
}

func configuredLogto() *auth.LogtoConfig {
	issuer := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_LOGTO_ISSUER"))
	audience := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_LOGTO_AUDIENCE"))
	jwksURL := strings.TrimSpace(os.Getenv("SKILL_REGISTRY_LOGTO_JWKS_URL"))
	if issuer == "" && audience == "" && jwksURL == "" {
		return nil
	}
	return &auth.LogtoConfig{
		Issuer:    issuer,
		Audience:  audience,
		JWKSURL:   jwksURL,
		ClockSkew: envDurationOrDefault("SKILL_REGISTRY_LOGTO_CLOCK_SKEW", 60*time.Second),
	}
}

func configuredAuthTokens() map[string]auth.TokenConfig {
	raw := os.Getenv("SKILL_REGISTRY_AUTH_TOKENS_JSON")
	if raw == "" {
		return nil
	}

	var authTokens map[string]auth.TokenConfig
	if err := json.Unmarshal([]byte(raw), &authTokens); err != nil {
		log.Fatalf("parse SKILL_REGISTRY_AUTH_TOKENS_JSON: %v", err)
	}
	return authTokens
}

func envIntOrDefault(key string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		log.Fatalf("parse %s: expected integer value, got %q", key, value)
	}
	return parsed
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		log.Fatalf("parse %s: expected duration value, got %q", key, value)
	}
	return parsed
}

func envBoolOrDefault(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		log.Fatalf("parse %s: expected boolean value, got %q", key, value)
		return fallback
	}
}

func serveHTTPServer(httpServer *http.Server) error {
	if httpServer == nil {
		return nil
	}

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- httpServer.ListenAndServe()
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-serverErr:
		if err == nil || err == http.ErrServerClosed {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), envDurationOrDefault("SKILL_REGISTRY_HTTP_SHUTDOWN_TIMEOUT", 20*time.Second))
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return err
	}

	if err := <-serverErr; err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
