package httpserver

import (
	"net/http"
	"strings"

	catalog "skill_registry/internal/catalog/domain"
	"skill_registry/internal/enterprise"
	"skill_registry/internal/platform/auth"
	platformhttp "skill_registry/internal/platform/http"
)

// gateNPMRegistry turns the artifact mount into the enterprise consumption
// entry: the caller names a tenant, the path names one package, and a tarball
// path additionally names one exact version that must still be approved. The
// mount used to forward without looking at the caller, which let any token
// download an artifact the approval list never admitted.
func (s *Server) gateNPMRegistry(proxy http.Handler) http.Handler {
	if s.enterprise == nil {
		return proxy
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		principal := auth.PrincipalFromContext(request.Context())
		if strings.TrimSpace(principal.TenantID) == "" {
			writeNPMRegistryRefusal(writer, request, http.StatusUnauthorized, "unauthorized", "An enterprise token is required to read this registry.")
			return
		}
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writeNPMRegistryRefusal(writer, request, http.StatusForbidden, "forbidden", "This registry is read-only for enterprise tokens.")
			return
		}

		entry, ok := parseNPMRegistryPath(request.URL.Path)
		if !ok {
			writeNPMRegistryRefusal(writer, request, http.StatusForbidden, "invalid_request", "The registry path names no package.")
			return
		}
		if entry.version == "" {
			if !s.enterprise.VisibleTo(principal, entry.packageName) {
				writeNPMRegistryRefusal(writer, request, http.StatusForbidden, enterprise.CodeNotVisible, "Skill is not visible to this tenant.")
				return
			}
			proxy.ServeHTTP(writer, request)
			return
		}
		if _, consumeErr := s.enterprise.CheckConsume(principal, entry.packageName, entry.version); consumeErr != nil {
			writeNPMRegistryRefusal(writer, request, consumeErr.Status, consumeErr.Code, consumeErr.Message)
			return
		}
		proxy.ServeHTTP(writer, request)
	})
}

type npmRegistryEntry struct {
	packageName string
	version     string
}

// parseNPMRegistryPath reads the npm path shapes a client actually asks for:
// "<name>" and "@scope/name" for the packument, "<name>/-/<name>-<version>.tgz"
// and "@scope/name/-/<name>-<version>.tgz" for one artifact. The catalog also
// publishes scoped tarball URLs without the leading "@", so a two-segment path
// whose second segment is not "-" is read as scope/name too. Anything else
// (search, ping, audit endpoints) names no package and is refused.
func parseNPMRegistryPath(path string) (npmRegistryEntry, bool) {
	remainder := strings.TrimPrefix(strings.TrimSpace(path), npmRegistryMountPath)
	segments := splitPathSegments(remainder)
	if len(segments) == 0 {
		return npmRegistryEntry{}, false
	}

	var packageName string
	var rest []string
	switch {
	case strings.HasPrefix(segments[0], "@"):
		if len(segments) < 2 {
			return npmRegistryEntry{}, false
		}
		packageName = segments[0] + "/" + segments[1]
		rest = segments[2:]
	case len(segments) >= 2 && segments[1] != "-":
		packageName = "@" + segments[0] + "/" + segments[1]
		rest = segments[2:]
	default:
		packageName = segments[0]
		rest = segments[1:]
	}
	if len(rest) == 0 {
		return npmRegistryEntry{packageName: packageName}, true
	}
	if len(rest) != 2 || rest[0] != "-" {
		return npmRegistryEntry{}, false
	}

	fileName := rest[1]
	if !strings.HasSuffix(fileName, ".tgz") {
		return npmRegistryEntry{}, false
	}
	baseName := packageName
	if index := strings.LastIndex(baseName, "/"); index >= 0 {
		baseName = baseName[index+1:]
	}
	version := strings.TrimSuffix(strings.TrimPrefix(fileName, baseName+"-"), ".tgz")
	if version == fileName || strings.TrimSpace(version) == "" {
		return npmRegistryEntry{}, false
	}
	return npmRegistryEntry{packageName: packageName, version: version}, true
}

func splitPathSegments(path string) []string {
	segments := make([]string, 0, 4)
	for _, segment := range strings.Split(path, "/") {
		if strings.TrimSpace(segment) != "" {
			segments = append(segments, segment)
		}
	}
	return segments
}

func writeNPMRegistryRefusal(writer http.ResponseWriter, request *http.Request, status int, code string, message string) {
	platformhttp.WriteCatalogError(writer, request, catalog.NewError(status, code, message, nil))
}
