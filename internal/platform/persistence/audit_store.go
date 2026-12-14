package persistence

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
	catalog "skill_registry/internal/catalog/domain"
	platformobservability "skill_registry/internal/platform/observability"
)

type AuditStore interface {
	Append(ctx context.Context, event AuditEvent) error
	List(ctx context.Context, query AuditQuery) (AuditPage, error)
	Prune(ctx context.Context, before time.Time) (int64, error)
}

type AuditEvent struct {
	Action        string
	RequestID     string
	TraceID       string
	TenantID      string
	Actor         string
	Role          string
	AuthMechanism string
	AuthDecision  platformobservability.AuthDecision
	Endpoint      string
	Method        string
	PackageName   string
	Version       *string
	Outcome       string
	StatusCode    int
	Details       map[string]any
	CreatedAt     time.Time
}

type AuditQuery struct {
	Action       string
	Actor        string
	AuthDecision string
	PackageName  string
	Version      string
	Outcome      string
	// TenantID is the tenant the caller may read. TenantScoped is set by a
	// deployment that identifies callers by tenant; it makes the filter
	// unconditional, so a caller with no tenant reads only untagged rows.
	TenantID     string
	TenantScoped bool
	// From and To bound created_at inclusively; a zero time leaves that end open.
	From     time.Time
	To       time.Time
	PageSize int
	Cursor   AuditCursor
}

// AuditCursor is the position after which the next page starts: the
// (created_at, id) pair of the last row of the previous page. Rows are ordered
// newest first, so a page continues strictly below that pair.
type AuditCursor struct {
	CreatedAt string
	ID        string
}

func (c AuditCursor) IsZero() bool {
	return c.CreatedAt == "" && c.ID == ""
}

const auditCursorPrefix = "cursor_"

func EncodeAuditCursor(createdAt string, id string) string {
	payload := createdAt + "\n" + id
	return auditCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func DecodeAuditCursor(raw string) (AuditCursor, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return AuditCursor{}, true
	}
	if !strings.HasPrefix(value, auditCursorPrefix) {
		return AuditCursor{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, auditCursorPrefix))
	if err != nil {
		return AuditCursor{}, false
	}
	createdAt, id, ok := strings.Cut(string(decoded), "\n")
	if !ok || strings.TrimSpace(createdAt) == "" || strings.TrimSpace(id) == "" {
		return AuditCursor{}, false
	}
	if _, err := time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return AuditCursor{}, false
	}
	return AuditCursor{CreatedAt: createdAt, ID: id}, true
}

type AuditRecord struct {
	ID            string                             `json:"id"`
	RequestID     string                             `json:"requestId"`
	TraceID       string                             `json:"traceId"`
	TenantID      string                             `json:"-"`
	Action        string                             `json:"action"`
	Actor         string                             `json:"actor"`
	Role          string                             `json:"role"`
	AuthMechanism string                             `json:"authMechanism"`
	AuthDecision  platformobservability.AuthDecision `json:"authDecision"`
	Endpoint      string                             `json:"endpoint"`
	Method        string                             `json:"method"`
	PackageName   string                             `json:"packageName"`
	Version       *string                            `json:"version,omitempty"`
	Outcome       string                             `json:"outcome"`
	StatusCode    int                                `json:"statusCode"`
	Details       map[string]any                     `json:"details"`
	CreatedAt     time.Time                          `json:"createdAt"`
}

type AuditPage struct {
	Items    []AuditRecord    `json:"items"`
	PageInfo catalog.PageInfo `json:"pageInfo"`
}

type SQLAuditStore struct {
	db      *sql.DB
	dialect string
}

func NewSQLAuditStore(ctx context.Context, databaseURL string) (*SQLAuditStore, error) {
	driver := auditSQLDriverNameForURL(databaseURL)
	db, err := sql.Open(driver, databaseURL)
	if err != nil {
		return nil, err
	}
	store := newSQLAuditStore(db, auditSQLDialectForDriver(driver))
	if err := store.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func newSQLAuditStore(db *sql.DB, dialect string) *SQLAuditStore {
	return &SQLAuditStore{
		db:      db,
		dialect: dialect,
	}
}

func (s *SQLAuditStore) Append(ctx context.Context, event AuditEvent) error {
	detailsJSON, err := json.Marshal(defaultAuditDetails(event.Details))
	if err != nil {
		return err
	}
	query := auditBindSQL(s.dialect, `
INSERT INTO audit_events (
	id,
	request_id,
	trace_id,
	tenant_id,
	action,
	actor,
	role,
	auth_mechanism,
	auth_decision,
	endpoint,
	method,
	package_name,
	version,
	outcome,
	status_code,
	details_json,
	created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err = s.db.ExecContext(
		ctx,
		query,
		fmt.Sprintf("aud_%d", time.Now().UTC().UnixNano()),
		strings.TrimSpace(event.RequestID),
		strings.TrimSpace(event.TraceID),
		strings.TrimSpace(event.TenantID),
		strings.TrimSpace(event.Action),
		strings.TrimSpace(event.Actor),
		strings.TrimSpace(event.Role),
		strings.TrimSpace(event.AuthMechanism),
		strings.TrimSpace(string(event.AuthDecision)),
		strings.TrimSpace(event.Endpoint),
		strings.TrimSpace(event.Method),
		strings.TrimSpace(event.PackageName),
		nullableString(event.Version),
		strings.TrimSpace(event.Outcome),
		event.StatusCode,
		string(detailsJSON),
		auditTimestamp(event.CreatedAt),
	)
	return err
}

func (s *SQLAuditStore) List(ctx context.Context, query AuditQuery) (AuditPage, error) {
	if query.PageSize <= 0 {
		query.PageSize = 20
	}
	if query.PageSize > 100 {
		return AuditPage{}, catalog.NewError(400, "invalid_request", "pageSize must be less than or equal to 100.", map[string]any{"pageSize": query.PageSize})
	}

	queryText := s.listSQL(query)

	rows, err := s.db.QueryContext(
		ctx,
		queryText,
		s.listArgs(query)...,
	)
	if err != nil {
		return AuditPage{}, err
	}
	defer rows.Close()

	var items []AuditRecord
	for rows.Next() {
		var (
			record       AuditRecord
			version      sql.NullString
			detailsJSON  string
			createdAtRaw string
		)
		if err := rows.Scan(
			&record.ID,
			&record.RequestID,
			&record.TraceID,
			&record.TenantID,
			&record.Action,
			&record.Actor,
			&record.Role,
			&record.AuthMechanism,
			&record.AuthDecision,
			&record.Endpoint,
			&record.Method,
			&record.PackageName,
			&version,
			&record.Outcome,
			&record.StatusCode,
			&detailsJSON,
			&createdAtRaw,
		); err != nil {
			return AuditPage{}, err
		}
		if version.Valid && strings.TrimSpace(version.String) != "" {
			record.Version = stringPtr(version.String)
		}
		if err := json.Unmarshal([]byte(detailsJSON), &record.Details); err != nil {
			return AuditPage{}, err
		}
		record.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAtRaw)
		if err != nil {
			record.CreatedAt, err = time.Parse(time.RFC3339, createdAtRaw)
			if err != nil {
				return AuditPage{}, err
			}
		}
		items = append(items, record)
	}
	if err := rows.Err(); err != nil {
		return AuditPage{}, err
	}

	hasNextPage := len(items) > query.PageSize
	if hasNextPage {
		items = items[:query.PageSize]
	}

	var nextCursor *string
	if hasNextPage {
		last := items[len(items)-1]
		cursor := EncodeAuditCursor(auditTimestamp(last.CreatedAt), last.ID)
		nextCursor = &cursor
	}

	return AuditPage{
		Items: items,
		PageInfo: catalog.PageInfo{
			NextCursor:  nextCursor,
			HasNextPage: hasNextPage,
		},
	}, nil
}

func (s *SQLAuditStore) listSQL(query AuditQuery) string {
	parts := []string{`
SELECT
	id,
	request_id,
	trace_id,
	tenant_id,
	action,
	actor,
	role,
	auth_mechanism,
	auth_decision,
	endpoint,
	method,
	package_name,
	version,
	outcome,
	status_code,
	details_json,
	created_at
FROM audit_events
WHERE 1 = 1`}
	if strings.TrimSpace(query.Action) != "" {
		parts = append(parts, `AND action = ?`)
	}
	if strings.TrimSpace(query.Actor) != "" {
		parts = append(parts, `AND actor = ?`)
	}
	if strings.TrimSpace(query.AuthDecision) != "" {
		parts = append(parts, `AND auth_decision = ?`)
	}
	if strings.TrimSpace(query.PackageName) != "" {
		parts = append(parts, `AND package_name = ?`)
	}
	if strings.TrimSpace(query.Version) != "" {
		parts = append(parts, `AND version = ?`)
	}
	if strings.TrimSpace(query.Outcome) != "" {
		parts = append(parts, `AND outcome = ?`)
	}
	if query.TenantScoped {
		parts = append(parts, `AND tenant_id = ?`)
	}
	if !query.From.IsZero() {
		parts = append(parts, `AND created_at >= ?`)
	}
	if !query.To.IsZero() {
		parts = append(parts, `AND created_at <= ?`)
	}
	if !query.Cursor.IsZero() {
		parts = append(parts, `AND (created_at < ? OR (created_at = ? AND id < ?))`)
	}
	parts = append(parts, `ORDER BY created_at DESC, id DESC`, `LIMIT ?`)
	return auditBindSQL(s.dialect, strings.Join(parts, "\n"))
}

func (s *SQLAuditStore) listArgs(query AuditQuery) []any {
	args := make([]any, 0, 8)
	if strings.TrimSpace(query.Action) != "" {
		args = append(args, query.Action)
	}
	if strings.TrimSpace(query.Actor) != "" {
		args = append(args, query.Actor)
	}
	if strings.TrimSpace(query.AuthDecision) != "" {
		args = append(args, query.AuthDecision)
	}
	if strings.TrimSpace(query.PackageName) != "" {
		args = append(args, query.PackageName)
	}
	if strings.TrimSpace(query.Version) != "" {
		args = append(args, query.Version)
	}
	if strings.TrimSpace(query.Outcome) != "" {
		args = append(args, query.Outcome)
	}
	if query.TenantScoped {
		args = append(args, query.TenantID)
	}
	if !query.From.IsZero() {
		args = append(args, auditTimestamp(query.From))
	}
	if !query.To.IsZero() {
		args = append(args, auditTimestamp(query.To))
	}
	if !query.Cursor.IsZero() {
		args = append(args, query.Cursor.CreatedAt, query.Cursor.CreatedAt, query.Cursor.ID)
	}
	args = append(args, query.PageSize+1)
	return args
}

// Prune deletes the events created before the given instant and reports how
// many rows were removed.
func (s *SQLAuditStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, auditBindSQL(s.dialect, `DELETE FROM audit_events WHERE created_at < ?`), auditTimestamp(before))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *SQLAuditStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *SQLAuditStore) migrate(ctx context.Context) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS audit_events (
			id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL,
			trace_id TEXT NOT NULL DEFAULT '',
			tenant_id TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			actor TEXT NOT NULL,
			role TEXT NOT NULL,
			auth_mechanism TEXT NOT NULL,
			auth_decision TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL,
			method TEXT NOT NULL,
			package_name TEXT NOT NULL,
			version TEXT,
			outcome TEXT NOT NULL,
			status_code INTEGER NOT NULL,
			details_json TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_events_action_created_at ON audit_events(action, created_at)`,
	}
	for _, statement := range statements {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE audit_events ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''`); err != nil && !isIgnorableAddColumnError(err) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE audit_events ADD COLUMN auth_decision TEXT NOT NULL DEFAULT ''`); err != nil && !isIgnorableAddColumnError(err) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE audit_events ADD COLUMN tenant_id TEXT NOT NULL DEFAULT ''`); err != nil && !isIgnorableAddColumnError(err) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_audit_events_tenant_created_at ON audit_events(tenant_id, created_at)`); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_audit_events_created_at_id ON audit_events(created_at, id)`); err != nil {
		return err
	}
	return s.normalizeTimestamps(ctx)
}

// UntaggedTenantCount counts rows written before events carried a tenant. A
// tenant-scoped deployment never returns them, so the count is reported once
// at startup rather than left to be discovered as missing history.
func (s *SQLAuditStore) UntaggedTenantCount(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE tenant_id = ''`).Scan(&count)
	return count, err
}

func auditSQLDriverNameForURL(databaseURL string) string {
	lower := strings.ToLower(databaseURL)
	switch {
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return "pgx"
	default:
		return "sqlite"
	}
}

func auditSQLDialectForDriver(driver string) string {
	if driver == "pgx" {
		return "postgres"
	}
	return "sqlite"
}

func auditBindSQL(dialect string, query string) string {
	if dialect != "postgres" {
		return query
	}
	index := 1
	var builder strings.Builder
	for _, char := range query {
		if char == '?' {
			builder.WriteString(fmt.Sprintf("$%d", index))
			index++
			continue
		}
		builder.WriteRune(char)
	}
	return builder.String()
}

// auditTimestamp is fixed width so that stored timestamps order the same way
// as text comparison, which both the keyset cursor and retention rely on.
func auditTimestamp(value time.Time) string {
	if value.IsZero() {
		value = time.Now().UTC()
	}
	return value.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func (s *SQLAuditStore) normalizeTimestamps(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, created_at FROM audit_events`)
	if err != nil {
		return err
	}
	type legacyTimestamp struct {
		id        string
		createdAt string
	}
	var pending []legacyTimestamp
	for rows.Next() {
		var row legacyTimestamp
		if err := rows.Scan(&row.id, &row.createdAt); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, row := range pending {
		parsed, err := time.Parse(time.RFC3339Nano, row.createdAt)
		if err != nil {
			return err
		}
		normalized := auditTimestamp(parsed)
		if normalized == row.createdAt {
			continue
		}
		if _, err := s.db.ExecContext(ctx, auditBindSQL(s.dialect, `UPDATE audit_events SET created_at = ? WHERE id = ?`), normalized, row.id); err != nil {
			return err
		}
	}
	return nil
}

func nullableString(value *string) any {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return strings.TrimSpace(*value)
}

func defaultAuditDetails(details map[string]any) map[string]any {
	if details == nil {
		return map[string]any{}
	}
	return details
}

func stringPtr(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func isIgnorableAddColumnError(err error) bool {
	if err == nil {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "duplicate column") || strings.Contains(message, "already exists")
}
