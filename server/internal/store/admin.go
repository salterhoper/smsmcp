package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Dashboard admin login. There is one admin token (`smsmcp dashboard` prints
// a new one); only its SHA-256 is stored. Logging in with it creates a
// browser session, also stored as a hash.

const settingAdminTokenHash = "admin_token_hash"

// SetAdminTokenHash replaces the dashboard login token and signs out every
// existing dashboard session.
func (s *Store) SetAdminTokenHash(ctx context.Context, hash string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, settingAdminTokenHash, hash); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM admin_sessions`)
		return err
	})
}

// HasAdminToken reports whether a dashboard login token has been created.
func (s *Store) HasAdminToken(ctx context.Context) (bool, error) {
	_, err := s.setting(ctx, settingAdminTokenHash)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// CheckAdminTokenHash reports whether hash matches the stored login token.
func (s *Store) CheckAdminTokenHash(ctx context.Context, hash string) (bool, error) {
	want, err := s.setting(ctx, settingAdminTokenHash)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(hash)) == 1, nil
}

func (s *Store) setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

func (s *Store) CreateAdminSession(ctx context.Context, hash string, ttl time.Duration) error {
	now := nowMs()
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin_sessions (hash, created_at, expires_at) VALUES (?, ?, ?)`,
		hash, now, now+ttl.Milliseconds())
	return err
}

func (s *Store) AdminSessionValid(ctx context.Context, hash string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM admin_sessions WHERE hash = ? AND expires_at > ?`, hash, nowMs()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) DeleteAdminSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE hash = ?`, hash)
	return err
}

// MCPRequest is one logged MCP call, shown on the dashboard.
type MCPRequest struct {
	ID         int64  `json:"id"`
	APIKeyID   string `json:"api_key_id"`
	APIKeyName string `json:"api_key_name,omitempty"`
	Method     string `json:"method"`
	Tool       string `json:"tool,omitempty"`
	Params     string `json:"params,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	CreatedAt  int64  `json:"created_at"`
}

func (s *Store) RecordMCPRequest(ctx context.Context, r MCPRequest) error {
	if r.CreatedAt == 0 {
		r.CreatedAt = nowMs()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO mcp_requests (api_key_id, method, tool, params, error, duration_ms, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, r.APIKeyID, r.Method, nullStr(r.Tool), nullStr(r.Params), nullStr(r.Error), r.DurationMs, r.CreatedAt)
	return err
}

type MCPFilter struct {
	APIKeyID   string
	Tool       string
	ErrorsOnly bool
	BeforeID   int64 // id < BeforeID; 0 = newest
	Limit      int
}

func (s *Store) ListMCPRequests(ctx context.Context, f MCPFilter) ([]MCPRequest, error) {
	var where []string
	var args []any
	if f.APIKeyID != "" {
		where, args = append(where, "r.api_key_id = ?"), append(args, f.APIKeyID)
	}
	if f.Tool != "" {
		where, args = append(where, "r.tool = ?"), append(args, f.Tool)
	}
	if f.ErrorsOnly {
		where = append(where, "r.error IS NOT NULL")
	}
	if f.BeforeID > 0 {
		where, args = append(where, "r.id < ?"), append(args, f.BeforeID)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	q := `SELECT r.id, r.api_key_id, COALESCE(k.name, ''), r.method, COALESCE(r.tool, ''), COALESCE(r.params, ''),
		COALESCE(r.error, ''), r.duration_ms, r.created_at
		FROM mcp_requests r LEFT JOIN api_keys k ON k.id = r.api_key_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY r.id DESC LIMIT ?"
	rows, err := s.db.QueryContext(ctx, q, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []MCPRequest{}
	for rows.Next() {
		var r MCPRequest
		if err := rows.Scan(&r.ID, &r.APIKeyID, &r.APIKeyName, &r.Method, &r.Tool, &r.Params, &r.Error, &r.DurationMs, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Overview is the dashboard's summary. Counts marked 24h cover the last day.
type Overview struct {
	Devices struct {
		Total    int `json:"total"`
		Active   int `json:"active"`
		Pending  int `json:"pending"`
		Disabled int `json:"disabled"`
	} `json:"devices"`
	Outbound24h map[string]int `json:"outbound_24h"` // by status
	Inbound24h  int            `json:"inbound_24h"`
	Backlog     int            `json:"backlog"`   // queued or dispatched: waiting for a phone
	InFlight    int            `json:"in_flight"` // accepted or sending: on the phone
	MCP24h      struct {
		Requests int `json:"requests"`
		Errors   int `json:"errors"`
		ToolCall int `json:"tool_calls"`
	} `json:"mcp_24h"`
	APIKeys struct {
		Active  int `json:"active"`
		Revoked int `json:"revoked"`
	} `json:"api_keys"`
	Webhooks struct {
		Endpoints int `json:"endpoints"`
		Pending   int `json:"pending"`
		Dead24h   int `json:"dead_24h"`
	} `json:"webhooks"`
}

func (s *Store) Overview(ctx context.Context) (Overview, error) {
	var o Overview
	o.Outbound24h = map[string]int{}
	since := nowMs() - 24*time.Hour.Milliseconds()

	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(status = 'active'), 0), COALESCE(SUM(status = 'pending_verification'), 0), COALESCE(SUM(status = 'disabled'), 0)
		FROM devices`).Scan(&o.Devices.Total, &o.Devices.Active, &o.Devices.Pending, &o.Devices.Disabled)
	if err != nil {
		return o, err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM messages
		WHERE direction = 'out' AND created_at > ? GROUP BY status`, since)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return o, err
		}
		o.Outbound24h[st] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return o, err
	}

	queries := []struct {
		q    string
		args []any
		dst  []any
	}{
		{`SELECT COUNT(*) FROM messages WHERE direction = 'in' AND updated_at > ?`, []any{since}, []any{&o.Inbound24h}},
		{`SELECT COALESCE(SUM(status IN ('queued','dispatched')), 0), COALESCE(SUM(status IN ('accepted','sending')), 0)
			FROM messages WHERE direction = 'out' AND status_rank < 4`, nil, []any{&o.Backlog, &o.InFlight}},
		{`SELECT COUNT(*), COALESCE(SUM(error IS NOT NULL), 0), COALESCE(SUM(method = 'tools/call'), 0)
			FROM mcp_requests WHERE created_at > ?`, []any{since}, []any{&o.MCP24h.Requests, &o.MCP24h.Errors, &o.MCP24h.ToolCall}},
		{`SELECT COALESCE(SUM(revoked_at IS NULL), 0), COALESCE(SUM(revoked_at IS NOT NULL), 0) FROM api_keys`, nil,
			[]any{&o.APIKeys.Active, &o.APIKeys.Revoked}},
		{`SELECT COUNT(*) FROM webhook_endpoints WHERE disabled_at IS NULL`, nil, []any{&o.Webhooks.Endpoints}},
		{`SELECT COALESCE(SUM(d.status = 'pending'), 0),
			COALESCE(SUM(d.status = 'dead' AND o.created_at > ?), 0)
			FROM webhook_deliveries d JOIN events_outbox o ON o.id = d.event_id`, []any{since},
			[]any{&o.Webhooks.Pending, &o.Webhooks.Dead24h}},
	}
	for _, q := range queries {
		if err := s.db.QueryRowContext(ctx, q.q, q.args...).Scan(q.dst...); err != nil {
			return o, err
		}
	}
	return o, nil
}

// WebhookStat is an endpoint with its delivery counts.
type WebhookStat struct {
	WebhookEndpoint
	Delivered int    `json:"delivered"`
	Pending   int    `json:"pending"`
	Dead      int    `json:"dead"`
	LastError string `json:"last_error,omitempty"`
}

func (s *Store) WebhookStats(ctx context.Context) ([]WebhookStat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id, e.url, e.created_at,
		COALESCE(SUM(d.status = 'delivered'), 0), COALESCE(SUM(d.status = 'pending'), 0), COALESCE(SUM(d.status = 'dead'), 0),
		COALESCE((SELECT last_error FROM webhook_deliveries x WHERE x.endpoint_id = e.id AND x.last_error IS NOT NULL
			ORDER BY x.next_attempt_at DESC LIMIT 1), '')
		FROM webhook_endpoints e LEFT JOIN webhook_deliveries d ON d.endpoint_id = e.id
		WHERE e.disabled_at IS NULL GROUP BY e.id ORDER BY e.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookStat{}
	for rows.Next() {
		var w WebhookStat
		if err := rows.Scan(&w.ID, &w.URL, &w.CreatedAt, &w.Delivered, &w.Pending, &w.Dead, &w.LastError); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Prune deletes rows that only matter for a while. It never touches messages.
//   - inbound_seen after 90 days: phones re-send an inbound SMS only until
//     the server acks it, which happens within seconds of reconnecting.
//   - outbox events after 30 days, once every delivery is done.
//   - MCP request log after 30 days; expired pairing tokens and sessions.
func (s *Store) Prune(ctx context.Context) error {
	now := nowMs()
	day := 24 * time.Hour.Milliseconds()
	stmts := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM inbound_seen WHERE received_at < ?`, []any{now - 90*day}},
		{`DELETE FROM webhook_deliveries WHERE event_id IN (
			SELECT o.id FROM events_outbox o WHERE o.created_at < ?
			AND NOT EXISTS (SELECT 1 FROM webhook_deliveries d WHERE d.event_id = o.id AND d.status = 'pending'))`, []any{now - 30*day}},
		{`DELETE FROM events_outbox WHERE created_at < ?
			AND NOT EXISTS (SELECT 1 FROM webhook_deliveries d WHERE d.event_id = events_outbox.id)`, []any{now - 30*day}},
		{`DELETE FROM mcp_requests WHERE created_at < ?`, []any{now - 30*day}},
		{`DELETE FROM pairing_tokens WHERE expires_at < ?`, []any{now - day}},
		{`DELETE FROM admin_sessions WHERE expires_at < ?`, []any{now}},
	}
	for _, st := range stmts {
		if _, err := s.db.ExecContext(ctx, st.q, st.args...); err != nil {
			return err
		}
	}
	return nil
}
