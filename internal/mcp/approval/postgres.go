package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/tenant"
)

// PostgresStore persists approval requests so they survive gateway
// restarts. Wait() uses Postgres LISTEN/NOTIFY to receive real-time
// decision events without polling: when Decide() writes the decision,
// the same transaction issues NOTIFY appr_<id>, and a listener
// connection unblocks the corresponding Wait() goroutine.
type PostgresStore struct {
	pool *pgxpool.Pool

	mu      sync.Mutex
	waiters map[string]chan Request

	listenerCancel context.CancelFunc
}

// PostgresConfig configures NewPostgresStore.
type PostgresConfig struct {
	DSN      string
	MaxConns int32
}

// PostgresSchema is the DDL. Apply via migration tooling or
// EnsureSchema. Idempotent.
const PostgresSchema = `
CREATE TABLE IF NOT EXISTS mcp_approvals (
    id           TEXT PRIMARY KEY,
    tenant       TEXT NOT NULL DEFAULT '',
    actor        JSONB NOT NULL DEFAULT '{}'::jsonb,
    server_id    TEXT NOT NULL,
    tool         TEXT NOT NULL,
    args         JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at   TIMESTAMPTZ NOT NULL,
    expires_at   TIMESTAMPTZ,
    decision     TEXT NOT NULL DEFAULT 'pending',
    decision_by  TEXT NOT NULL DEFAULT '',
    decision_at  TIMESTAMPTZ,
    reason       TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS mcp_approvals_tenant_decision_idx ON mcp_approvals(tenant, decision);
CREATE INDEX IF NOT EXISTS mcp_approvals_server_decision_idx ON mcp_approvals(server_id, decision);
CREATE INDEX IF NOT EXISTS mcp_approvals_created_idx ON mcp_approvals(created_at);
`

// NewPostgresStore constructs the Store and starts a background
// listener goroutine that dispatches NOTIFY messages to in-process Wait callers.
func NewPostgresStore(ctx context.Context, cfg PostgresConfig) (*PostgresStore, error) {
	if cfg.DSN == "" {
		return nil, errors.New("approval: PostgresConfig.DSN required")
	}
	pcfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("approval: parse DSN: %w", err)
	}
	if cfg.MaxConns > 0 {
		pcfg.MaxConns = cfg.MaxConns
	} else {
		pcfg.MaxConns = 8
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("approval: connect: %w", err)
	}
	s := &PostgresStore{
		pool:    pool,
		waiters: map[string]chan Request{},
	}
	listenerCtx, cancel := context.WithCancel(context.Background())
	s.listenerCancel = cancel
	go s.runListener(listenerCtx)
	return s, nil
}

// EnsureSchema applies the schema DDL.
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, PostgresSchema)
	return err
}

// Close terminates the listener goroutine and releases the pool.
func (s *PostgresStore) Close() {
	if s.listenerCancel != nil {
		s.listenerCancel()
	}
	s.pool.Close()
}

// Create inserts the request as pending.
func (s *PostgresStore) Create(ctx context.Context, r Request) error {
	if r.Decision == "" {
		r.Decision = DecisionPending
	}
	actorJSON, _ := json.Marshal(r.Actor)
	argsJSON, _ := json.Marshal(r.Args)
	_, err := s.pool.Exec(ctx, `INSERT INTO mcp_approvals(
        id, tenant, actor, server_id, tool, args, created_at, expires_at,
        decision, decision_by, decision_at, reason
    ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		r.ID, r.Tenant, actorJSON, r.ServerID, r.Tool, argsJSON,
		r.CreatedAt, nullableTime(r.ExpiresAt),
		string(r.Decision), r.DecisionBy, nullableTime(r.DecisionAt), r.Reason,
	)
	if err != nil {
		return fmt.Errorf("approval pg: insert: %w", err)
	}
	// Pre-create the in-memory waiter slot so a Wait() arriving before
	// the listener does has a channel ready.
	s.mu.Lock()
	if _, ok := s.waiters[r.ID]; !ok {
		s.waiters[r.ID] = make(chan Request, 1)
	}
	s.mu.Unlock()
	return nil
}

func (s *PostgresStore) Get(ctx context.Context, id string) (Request, error) {
	row := s.pool.QueryRow(ctx, `SELECT id, tenant, actor, server_id, tool, args,
        created_at, expires_at, decision, decision_by, decision_at, reason
        FROM mcp_approvals WHERE id = $1`, id)
	return scanApproval(row)
}

// Decide records the decision and issues a NOTIFY to wake up any Wait
// callers in any gateway process.
func (s *PostgresStore) Decide(ctx context.Context, id string, dec Decision, by, reason string) (Request, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Request{}, fmt.Errorf("approval pg: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Read current state under row lock.
	row := tx.QueryRow(ctx, `SELECT id, tenant, actor, server_id, tool, args,
        created_at, expires_at, decision, decision_by, decision_at, reason
        FROM mcp_approvals WHERE id = $1 FOR UPDATE`, id)
	cur, err := scanApproval(row)
	if err != nil {
		return Request{}, err
	}
	if cur.IsTerminal() {
		return cur, ErrAlreadyDecided
	}

	now := time.Now().UTC()
	_, err = tx.Exec(ctx, `UPDATE mcp_approvals
        SET decision=$2, decision_by=$3, decision_at=$4, reason=$5
        WHERE id=$1`, id, string(dec), by, now, reason)
	if err != nil {
		return Request{}, fmt.Errorf("approval pg: update: %w", err)
	}

	// NOTIFY inside the transaction so listeners see the decision when
	// committed. Use pg_notify() with bind parameters rather than
	// interpolating the channel/payload into SQL text — the id is
	// gateway-generated (crypto/rand hex), but parameterizing keeps the
	// codebase free of any string-built SQL on principle.
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", channelName(), id); err != nil {
		return Request{}, fmt.Errorf("approval pg: notify: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Request{}, fmt.Errorf("approval pg: commit: %w", err)
	}

	cur.Decision = dec
	cur.DecisionBy = by
	cur.DecisionAt = now
	cur.Reason = reason
	return cur, nil
}

// Wait blocks until the request is decided, the context is cancelled,
// or (defensively) a periodic re-read confirms a decision the listener missed.
func (s *PostgresStore) Wait(ctx context.Context, id string) (Request, error) {
	// Fast path: if already terminal, return immediately.
	cur, err := s.Get(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if cur.IsTerminal() {
		return cur, nil
	}

	s.mu.Lock()
	ch, ok := s.waiters[id]
	if !ok {
		ch = make(chan Request, 1)
		s.waiters[id] = ch
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
	}()

	// Re-read on a slow timer as a safety net (NOTIFY delivery is reliable
	// but if the listener reconnects mid-flight a NOTIFY between reconnects
	// could be missed).
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case r, open := <-ch:
			if !open {
				// Channel closed; re-read.
				return s.Get(ctx, id)
			}
			return r, nil
		case <-ticker.C:
			cur, err := s.Get(ctx, id)
			if err == nil && cur.IsTerminal() {
				return cur, nil
			}
		case <-ctx.Done():
			// Mark expired.
			_, _ = s.Decide(context.Background(), id, DecisionExpired, "", "ctx expired")
			return Request{}, ctx.Err()
		}
	}
}

// List returns approvals matching the filter.
func (s *PostgresStore) List(ctx context.Context, f Filter) ([]Request, error) {
	q := `SELECT id, tenant, actor, server_id, tool, args,
        created_at, expires_at, decision, decision_by, decision_at, reason
        FROM mcp_approvals WHERE 1=1`
	args := []any{}
	if f.Tenant != "" {
		args = append(args, f.Tenant)
		q += fmt.Sprintf(" AND tenant = $%d", len(args))
	}
	if f.ServerID != "" {
		args = append(args, f.ServerID)
		q += fmt.Sprintf(" AND server_id = $%d", len(args))
	}
	if f.OnlyOpen {
		args = append(args, string(DecisionPending))
		q += fmt.Sprintf(" AND decision = $%d", len(args))
	} else if f.Decision != "" {
		args = append(args, string(f.Decision))
		q += fmt.Sprintf(" AND decision = $%d", len(args))
	}
	q += " ORDER BY created_at DESC"

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("approval pg: list: %w", err)
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		r, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// runListener pumps NOTIFY events into in-process waiter channels.
func (s *PostgresStore) runListener(ctx context.Context) {
	for {
		if err := s.listenOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			// Backoff before reconnect.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (s *PostgresStore) listenOnce(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+channelName()); err != nil {
		return err
	}
	for {
		notif, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		s.deliver(notif.Payload)
	}
}

func (s *PostgresStore) deliver(id string) {
	if id == "" {
		return
	}
	req, err := s.Get(context.Background(), id)
	if err != nil {
		return
	}
	if !req.IsTerminal() {
		return
	}
	s.mu.Lock()
	ch, ok := s.waiters[id]
	if ok {
		// Non-blocking send; the channel has capacity 1.
		select {
		case ch <- req:
		default:
		}
	}
	s.mu.Unlock()
}

// ---- helpers ----

type rowScanner interface {
	Scan(dest ...any) error
}

func scanApproval(row rowScanner) (Request, error) {
	var r Request
	var actorJSON, argsJSON []byte
	var decision string
	var expiresAt, decisionAt *time.Time
	if err := row.Scan(
		&r.ID, &r.Tenant, &actorJSON, &r.ServerID, &r.Tool, &argsJSON,
		&r.CreatedAt, &expiresAt, &decision, &r.DecisionBy, &decisionAt, &r.Reason,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Request{}, ErrNotFound
		}
		return Request{}, err
	}
	if len(actorJSON) > 0 {
		_ = json.Unmarshal(actorJSON, &r.Actor)
	}
	if len(argsJSON) > 0 {
		_ = json.Unmarshal(argsJSON, &r.Args)
	}
	if expiresAt != nil {
		r.ExpiresAt = *expiresAt
	}
	if decisionAt != nil {
		r.DecisionAt = *decisionAt
	}
	r.Decision = Decision(decision)
	return r, nil
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// channelName is the LISTEN/NOTIFY channel. Postgres lower-cases
// unquoted identifiers, so we keep it lower-case to avoid quoting.
func channelName() string { return "mcp_approval_decided" }

// Compile-time check.
var _ Store = (*PostgresStore)(nil)

// init validates the schema constant references the expected table.
func init() {
	if !strings.Contains(PostgresSchema, "mcp_approvals") {
		panic("approval: PostgresSchema must reference mcp_approvals")
	}
	// Reference unused symbols to keep them in the package surface for
	// future tests/diagnostics.
	_ = tenant.Actor{}
}
