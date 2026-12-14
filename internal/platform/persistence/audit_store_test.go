package persistence

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSQLAuditStoreBuildListSQLIncludesOnlyActiveFilters(t *testing.T) {
	store := newSQLAuditStore(nil, "sqlite")
	query := AuditQuery{
		Actor:       "svc-publisher",
		PackageName: "@platform.skill/pdf-skill",
		PageSize:    1,
		Cursor:      AuditCursor{CreatedAt: "2026-12-14T10:00:00.000000000Z", ID: "aud_2"},
	}

	sqlText := store.listSQL(query)
	if strings.Contains(sqlText, "(? = '' OR") {
		t.Fatalf("expected dynamic filters instead of optional predicate placeholders, got %q", sqlText)
	}
	if !strings.Contains(sqlText, "actor = ?") || !strings.Contains(sqlText, "package_name = ?") {
		t.Fatalf("expected active filters in SQL, got %q", sqlText)
	}
	if strings.Contains(sqlText, "OFFSET") {
		t.Fatalf("expected keyset pagination without OFFSET, got %q", sqlText)
	}
	if !strings.Contains(sqlText, "ORDER BY created_at DESC, id DESC") || !strings.Contains(sqlText, "LIMIT ?") {
		t.Fatalf("expected ordered LIMIT clause, got %q", sqlText)
	}
	if !strings.Contains(sqlText, "created_at < ? OR (created_at = ? AND id < ?)") {
		t.Fatalf("expected keyset cursor predicate, got %q", sqlText)
	}

	args := store.listArgs(query)
	want := []any{"svc-publisher", "@platform.skill/pdf-skill", "2026-12-14T10:00:00.000000000Z", "2026-12-14T10:00:00.000000000Z", "aud_2", 2}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("expected dynamic audit args %v, got %v", want, args)
	}
}

func TestSQLAuditStoreListsWithinAWindowInclusive(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLAuditStore(ctx, "file:"+filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("new audit store: %v", err)
	}
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for i, offset := range []time.Duration{-2 * time.Hour, -time.Hour, 0, time.Hour} {
		if err := store.Append(ctx, AuditEvent{RequestID: "req", Action: "release.record", Actor: "svc", Role: "publisher", AuthMechanism: "token", Endpoint: "/x", Method: "POST", PackageName: "@platform.skill/pdf-skill", Outcome: "succeeded", StatusCode: 201, Details: map[string]any{"index": i}, CreatedAt: base.Add(offset)}); err != nil {
			t.Fatalf("append event %d: %v", i, err)
		}
	}

	page, err := store.List(ctx, AuditQuery{From: base.Add(-time.Hour), To: base, PageSize: 10})
	if err != nil {
		t.Fatalf("list audit events: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected the two events on the inclusive window, got %d", len(page.Items))
	}
	if page.Items[0].Details["index"] != float64(2) || page.Items[1].Details["index"] != float64(1) {
		t.Fatalf("expected newest first inside the window, got %+v", page.Items)
	}
	if page.PageInfo.HasNextPage || page.PageInfo.NextCursor != nil {
		t.Fatalf("expected no next page, got %+v", page.PageInfo)
	}
}

func TestSQLAuditStorePagesWithoutGapsWhenTimestampsCollide(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLAuditStore(ctx, "file:"+filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("new audit store: %v", err)
	}
	base := time.Date(2026, 12, 14, 10, 0, 0, 123456789, time.UTC)
	for i := 0; i < 5; i++ {
		event := AuditEvent{RequestID: "req", Action: "release.record", Actor: "svc", Role: "publisher", AuthMechanism: "token", Endpoint: "/x", Method: "POST", PackageName: "pkg", Outcome: "succeeded", StatusCode: 201, Details: map[string]any{"index": i}, CreatedAt: base}
		if err := store.Append(ctx, event); err != nil {
			t.Fatalf("append event %d: %v", i, err)
		}
		if err := store.Append(ctx, AuditEvent{RequestID: "req", Action: "release.record", Actor: "svc", Role: "publisher", AuthMechanism: "token", Endpoint: "/x", Method: "POST", PackageName: "pkg", Outcome: "succeeded", StatusCode: 201, Details: map[string]any{"other": i}, CreatedAt: base.Add(time.Second)}); err != nil {
			t.Fatalf("append later event %d: %v", i, err)
		}
	}

	seen := map[string]bool{}
	var cursor AuditCursor
	pages := 0
	for {
		page, listErr := store.List(ctx, AuditQuery{PageSize: 2, Cursor: cursor})
		if listErr != nil {
			t.Fatalf("list page %d: %v", pages, listErr)
		}
		for _, item := range page.Items {
			if seen[item.ID] {
				t.Fatalf("event %s appeared twice", item.ID)
			}
			seen[item.ID] = true
		}
		pages++
		if !page.PageInfo.HasNextPage {
			break
		}
		next, ok := DecodeAuditCursor(*page.PageInfo.NextCursor)
		if !ok {
			t.Fatalf("cursor did not decode: %q", *page.PageInfo.NextCursor)
		}
		cursor = next
		if pages > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 10 {
		t.Fatalf("expected every event once, saw %d", len(seen))
	}
}

func TestSQLAuditStorePruneDeletesOnlyExpiredEvents(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLAuditStore(ctx, "file:"+filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("new audit store: %v", err)
	}
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{base.Add(-48 * time.Hour), base.Add(-24 * time.Hour), base} {
		if err := store.Append(ctx, AuditEvent{RequestID: "req", Action: "release.record", Actor: "svc", Role: "publisher", AuthMechanism: "token", Endpoint: "/x", Method: "POST", PackageName: "pkg", Outcome: "succeeded", StatusCode: 201, Details: map[string]any{}, CreatedAt: at}); err != nil {
			t.Fatalf("append at %v: %v", at, err)
		}
	}

	removed, err := store.Prune(ctx, base.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected one expired event removed, got %d", removed)
	}
	page, err := store.List(ctx, AuditQuery{PageSize: 10})
	if err != nil {
		t.Fatalf("list after prune: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected the boundary event and the newest one to stay, got %d", len(page.Items))
	}
}

func TestSQLAuditStoreRewritesLegacyTimestampsToFixedWidth(t *testing.T) {
	ctx := context.Background()
	store, err := NewSQLAuditStore(ctx, "file:"+filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("new audit store: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO audit_events (id, request_id, trace_id, tenant_id, action, actor, role, auth_mechanism, auth_decision, endpoint, method, package_name, version, outcome, status_code, details_json, created_at) VALUES ('aud_1', 'req', '', '', 'release.record', 'svc', 'publisher', 'token', '', '/x', 'POST', 'pkg', NULL, 'succeeded', 201, '{}', '2026-12-14T10:00:00.5Z')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := store.normalizeTimestamps(ctx); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	var stored string
	if err := store.db.QueryRowContext(ctx, `SELECT created_at FROM audit_events WHERE id = 'aud_1'`).Scan(&stored); err != nil {
		t.Fatalf("read normalized row: %v", err)
	}
	if stored != "2026-12-14T10:00:00.500000000Z" {
		t.Fatalf("expected fixed-width timestamp, got %q", stored)
	}
}
