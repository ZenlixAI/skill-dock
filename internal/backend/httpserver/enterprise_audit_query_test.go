package httpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cataloginfra "skill_registry/internal/catalog/infra"
	"skill_registry/internal/enterprise"
	persist "skill_registry/internal/platform/persistence"
)

type auditQueryFixture struct {
	server *httptest.Server
	store  *persist.SQLAuditStore
}

func newAuditQueryFixture(t *testing.T, retention time.Duration) auditQueryFixture {
	t.Helper()
	store, err := persist.NewSQLAuditStore(context.Background(), filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}
	server := NewServer(ServerConfig{
		Repository:     cataloginfra.NewMemoryRepository(cataloginfra.SampleData()),
		Audit:          store,
		AuditRetention: retention,
		Enterprise: &enterprise.Config{
			Enabled: true,
			Principals: map[string]enterprise.PrincipalConfig{
				"token-a": {TenantID: "tenant-a", SubjectID: "member-a", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
				"token-b": {TenantID: "tenant-b", SubjectID: "member-b", SubjectType: "user", Roles: []string{"member"}, Scopes: []string{"skill:consume"}},
			},
			TenantIDs: []string{"tenant-a", "tenant-b"},
		},
	})
	return auditQueryFixture{server: httptest.NewServer(server.Handler()), store: store}
}

func (f auditQueryFixture) appendEvent(t *testing.T, tenant string, actor string, packageName string, createdAt time.Time, index int) {
	t.Helper()
	if err := f.store.Append(context.Background(), persist.AuditEvent{
		TenantID:      tenant,
		RequestID:     fmt.Sprintf("req-%d", index),
		Action:        "release.record",
		Actor:         actor,
		Role:          "publisher",
		AuthMechanism: "token",
		Endpoint:      "/api/v1/skills/" + packageName + "/versions/1.0.0/release-record",
		Method:        http.MethodPut,
		PackageName:   packageName,
		Outcome:       "succeeded",
		StatusCode:    http.StatusCreated,
		Details:       map[string]any{"index": index},
		CreatedAt:     createdAt,
	}); err != nil {
		t.Fatalf("append event %d: %v", index, err)
	}
}

func (f auditQueryFixture) get(t *testing.T, token string, path string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, f.server.URL+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	return response
}

type auditPageBody struct {
	Items []struct {
		ID          string `json:"id"`
		Actor       string `json:"actor"`
		PackageName string `json:"packageName"`
		Details     struct {
			Index int `json:"index"`
		} `json:"details"`
	} `json:"items"`
	PageInfo struct {
		NextCursor  *string `json:"nextCursor"`
		HasNextPage bool    `json:"hasNextPage"`
	} `json:"pageInfo"`
}

func TestAuditEventsFilterByActorWindowAndKeysetCursor(t *testing.T) {
	fixture := newAuditQueryFixture(t, 0)
	defer fixture.server.Close()
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", base.Add(-3*time.Hour), 0)
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", base.Add(-2*time.Hour), 1)
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", base.Add(-time.Hour), 2)
	fixture.appendEvent(t, "tenant-a", "bob", "@platform.skill/pdf-skill", base.Add(-time.Hour), 3)
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", base, 4)
	fixture.appendEvent(t, "tenant-b", "alice", "@platform.skill/pdf-skill", base, 5)

	from := url.QueryEscape(base.Add(-2 * time.Hour).Format(time.RFC3339))
	to := url.QueryEscape(base.Format(time.RFC3339))
	response := fixture.get(t, "token-a", "/api/v1/audit-events?actor=alice&from="+from+"&to="+to+"&pageSize=2")
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", response.StatusCode)
	}
	var first auditPageBody
	if err := json.NewDecoder(response.Body).Decode(&first); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if !first.PageInfo.HasNextPage || first.PageInfo.NextCursor == nil {
		t.Fatalf("expected a next page, got %+v", first.PageInfo)
	}
	for _, item := range first.Items {
		if item.Actor != "alice" {
			t.Fatalf("actor filter leaked: %+v", first.Items)
		}
	}
	if len(first.Items) != 2 || first.Items[0].Details.Index != 4 || first.Items[1].Details.Index != 2 {
		t.Fatalf("expected the newest two alice events in the window, got %+v", first.Items)
	}

	seen := map[int]bool{}
	for _, item := range first.Items {
		seen[item.Details.Index] = true
	}
	cursor := *first.PageInfo.NextCursor
	for cursor != "" {
		response := fixture.get(t, "token-a", "/api/v1/audit-events?actor=alice&from="+from+"&to="+to+"&pageSize=2&cursor="+url.QueryEscape(cursor))
		var page auditPageBody
		err := json.NewDecoder(response.Body).Decode(&page)
		response.Body.Close()
		if err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on cursor page, got %d", response.StatusCode)
		}
		for _, item := range page.Items {
			if seen[item.Details.Index] {
				t.Fatalf("event %d appeared on two pages", item.Details.Index)
			}
			seen[item.Details.Index] = true
		}
		if page.PageInfo.HasNextPage && page.PageInfo.NextCursor != nil {
			cursor = *page.PageInfo.NextCursor
		} else {
			cursor = ""
		}
	}
	if len(seen) != 3 || !seen[1] || !seen[2] || !seen[4] {
		t.Fatalf("expected exactly the three alice events inside the window, saw %v", seen)
	}

	bad := fixture.get(t, "token-a", "/api/v1/audit-events?from=yesterday")
	defer bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed from bound, got %d", bad.StatusCode)
	}
	reversed := fixture.get(t, "token-a", "/api/v1/audit-events?from="+to+"&to="+from)
	defer reversed.Body.Close()
	if reversed.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when from is after to, got %d", reversed.StatusCode)
	}
}

func readAuditExport(t *testing.T, response *http.Response) []int {
	t.Helper()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from export, got %d", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "application/x-ndjson" {
		t.Fatalf("expected ndjson content type, got %q", got)
	}
	if got := response.Header.Get("Content-Disposition"); !strings.Contains(got, "attachment") {
		t.Fatalf("expected an attachment download, got %q", got)
	}
	indices := make([]int, 0)
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var record struct {
			Details struct {
				Index int `json:"index"`
			} `json:"details"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode export line %q: %v", line, err)
		}
		indices = append(indices, record.Details.Index)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read export: %v", err)
	}
	return indices
}

func TestAuditExportStreamsEveryEventOfTheTenantBeyondOnePage(t *testing.T) {
	fixture := newAuditQueryFixture(t, 0)
	defer fixture.server.Close()
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	const total = 105
	for i := 0; i < total; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", at, i)
	}
	for i := 0; i < 3; i++ {
		fixture.appendEvent(t, "tenant-b", "mallory", "@platform.skill/pdf-skill", base.Add(time.Hour), 1000+i)
	}

	response := fixture.get(t, "token-a", "/api/v1/audit-events/export")
	indices := readAuditExport(t, response)
	if len(indices) != total {
		t.Fatalf("expected every event of tenant-a across pages, got %d", len(indices))
	}
	if indices[0] != total-1 || indices[len(indices)-1] != 0 {
		t.Fatalf("expected newest-first order over the whole export, got first %d last %d", indices[0], indices[len(indices)-1])
	}
	for i := 0; i < total; i++ {
		if indices[i] != total-1-i {
			t.Fatalf("export order is not contiguous at %d: %v", i, indices[:10])
		}
	}

	filtered := readAuditExport(t, fixture.get(t, "token-a", "/api/v1/audit-events/export?from="+url.QueryEscape(base.Add(100*time.Minute).Format(time.RFC3339))))
	if len(filtered) != 5 || filtered[0] != 104 || filtered[4] != 100 {
		t.Fatalf("expected the from filter to bound the export, got %v", filtered)
	}

	other := readAuditExport(t, fixture.get(t, "token-b", "/api/v1/audit-events/export"))
	if len(other) != 3 {
		t.Fatalf("expected tenant-b to export only its own events, got %v", other)
	}

	invalid := fixture.get(t, "token-a", "/api/v1/audit-events/export?to=never")
	defer invalid.Body.Close()
	if invalid.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected a refusal before any line is written, got %d", invalid.StatusCode)
	}
	if got := invalid.Header.Get("Content-Type"); strings.Contains(got, "ndjson") {
		t.Fatalf("refusal must not carry the export content type, got %q", got)
	}

	unknown := fixture.get(t, "token-nope", "/api/v1/audit-events/export")
	unknown.Body.Close()
	if unknown.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for an unknown token, got %d", unknown.StatusCode)
	}
}

func TestAuditRetentionHidesAndRemovesExpiredEvents(t *testing.T) {
	fixture := newAuditQueryFixture(t, 24*time.Hour)
	defer fixture.server.Close()
	now := time.Now().UTC()
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", now.Add(-48*time.Hour), 0)
	fixture.appendEvent(t, "tenant-a", "alice", "@platform.skill/pdf-skill", now.Add(-time.Hour), 1)

	response := fixture.get(t, "token-a", "/api/v1/audit-events")
	defer response.Body.Close()
	var page auditPageBody
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Details.Index != 1 {
		t.Fatalf("expected only the event inside the retention window, got %+v", page.Items)
	}
	exported := readAuditExport(t, fixture.get(t, "token-a", "/api/v1/audit-events/export"))
	if len(exported) != 1 || exported[0] != 1 {
		t.Fatalf("expected the export to leave out the expired event, got %v", exported)
	}
	remaining, err := fixture.store.List(context.Background(), persist.AuditQuery{PageSize: 10})
	if err != nil {
		t.Fatalf("list remaining rows: %v", err)
	}
	if len(remaining.Items) != 1 {
		t.Fatalf("expected the expired row to be deleted from the store, %d remain", len(remaining.Items))
	}
}
