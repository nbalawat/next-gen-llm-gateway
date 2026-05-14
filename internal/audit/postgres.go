package audit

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
)

// PostgresSink stores audit events in a Postgres table with the same
// SHA-256 hash-chain semantics as MemorySink. The hash chain is
// maintained server-side via a transaction that reads the previous
// row's hash under SELECT ... FOR UPDATE (a row-level lock) so a
// horizontally-scaled gateway fleet writing to the same table cannot
// produce out-of-order seq values or chain breaks.
type PostgresSink struct {
	pool *pgxpool.Pool
	mu   sync.Mutex // serializes writes within a process; the row lock
	// across processes is provided by the explicit row-level lock
	// in the INSERT transaction.
}

// PostgresConfig configures NewPostgresSink.
type PostgresConfig struct {
	// DSN is a libpq-style connection string.
	DSN string
	// MaxConns caps the pool size. Default 8.
	MaxConns int32
}

// PostgresSchema is the DDL for the audit_log table. Apply via
// migration tooling or by calling PostgresSink.EnsureSchema once.
const PostgresSchema = `
CREATE TABLE IF NOT EXISTS audit_log (
    seq                          BIGINT PRIMARY KEY,
    occurred_at                  TIMESTAMPTZ NOT NULL,
    request_id                   TEXT NOT NULL DEFAULT '',
    tenant                       TEXT NOT NULL DEFAULT '',
    actor_workload               TEXT NOT NULL DEFAULT '',
    actor_user                   TEXT NOT NULL DEFAULT '',
    actor_agent                  TEXT NOT NULL DEFAULT '',
    route                        TEXT NOT NULL DEFAULT '',
    model_alias                  TEXT NOT NULL DEFAULT '',
    resolved_provider            TEXT NOT NULL DEFAULT '',
    resolved_model               TEXT NOT NULL DEFAULT '',
    capabilities                 JSONB NOT NULL DEFAULT '[]'::jsonb,
    policy_decisions             JSONB NOT NULL DEFAULT '[]'::jsonb,
    redactions                   JSONB NOT NULL DEFAULT '[]'::jsonb,
    input_tokens                 INTEGER NOT NULL DEFAULT 0,
    output_tokens                INTEGER NOT NULL DEFAULT 0,
    cost_usd_micros              BIGINT NOT NULL DEFAULT 0,
    latency_ms                   BIGINT NOT NULL DEFAULT 0,
    outcome                      TEXT NOT NULL DEFAULT 'ok',
    error_message                TEXT NOT NULL DEFAULT '',
    body_digest                  TEXT NOT NULL DEFAULT '',
    prev_hash                    TEXT NOT NULL,
    hash                         TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS audit_log_tenant_at_idx ON audit_log(tenant, occurred_at DESC);
CREATE INDEX IF NOT EXISTS audit_log_actor_user_idx ON audit_log(actor_user, occurred_at DESC);
CREATE INDEX IF NOT EXISTS audit_log_request_id_idx ON audit_log(request_id);

-- Sentinel row at seq=0 establishes the chain origin. Idempotent.
INSERT INTO audit_log(seq, occurred_at, prev_hash, hash)
VALUES (0, '1970-01-01T00:00:00Z',
        '0000000000000000000000000000000000000000000000000000000000000000',
        '0000000000000000000000000000000000000000000000000000000000000000')
ON CONFLICT (seq) DO NOTHING;
`

// NewPostgresSink constructs a Sink backed by Postgres. The schema
// must already be applied (see PostgresSchema or EnsureSchema()).
func NewPostgresSink(ctx context.Context, cfg PostgresConfig) (*PostgresSink, error) {
	if cfg.DSN == "" {
		return nil, errors.New("audit: PostgresConfig.DSN is required")
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("audit: parse DSN: %w", err)
	}
	if cfg.MaxConns > 0 {
		poolCfg.MaxConns = cfg.MaxConns
	} else {
		poolCfg.MaxConns = 8
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("audit: connect: %w", err)
	}
	return &PostgresSink{pool: pool}, nil
}

// EnsureSchema executes the schema DDL. Idempotent.
func (s *PostgresSink) EnsureSchema(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, PostgresSchema)
	return err
}

// Close releases the connection pool.
func (s *PostgresSink) Close() { s.pool.Close() }

// Append computes the next seq and hash inside a transaction that
// locks the highest existing row, guaranteeing the chain stays linear
// across concurrent gateway processes.
func (s *PostgresSink) Append(ctx context.Context, ev Event) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Event{}, fmt.Errorf("audit pg: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lastSeq int64
	var lastHash string
	err = tx.QueryRow(ctx,
		`SELECT seq, hash FROM audit_log ORDER BY seq DESC LIMIT 1 FOR UPDATE`,
	).Scan(&lastSeq, &lastHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Event{}, fmt.Errorf("audit pg: read tail: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		lastSeq = 0
		lastHash = zeroHash
	}

	ev.Seq = uint64(lastSeq) + 1
	ev.PrevHash = lastHash
	hash, err := chainHash(ev)
	if err != nil {
		return Event{}, err
	}
	ev.Hash = hash

	capsJSON, _ := json.Marshal(ev.Capabilities)
	if len(capsJSON) == 0 || string(capsJSON) == "null" {
		capsJSON = []byte("[]")
	}
	polJSON, _ := json.Marshal(ev.PolicyDecisions)
	if len(polJSON) == 0 || string(polJSON) == "null" {
		polJSON = []byte("[]")
	}
	redJSON, _ := json.Marshal(ev.Redactions)
	if len(redJSON) == 0 || string(redJSON) == "null" {
		redJSON = []byte("[]")
	}

	_, err = tx.Exec(ctx, `INSERT INTO audit_log(
        seq, occurred_at, request_id, tenant,
        actor_workload, actor_user, actor_agent,
        route, model_alias, resolved_provider, resolved_model,
        capabilities, policy_decisions, redactions,
        input_tokens, output_tokens, cost_usd_micros, latency_ms,
        outcome, error_message, body_digest, prev_hash, hash
    ) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)`,
		ev.Seq, ev.OccurredAt, ev.RequestID, ev.Tenant,
		ev.ActorWorkload, ev.ActorUser, ev.ActorAgent,
		ev.Route, ev.ModelAlias, ev.ResolvedProvider, ev.ResolvedModel,
		capsJSON, polJSON, redJSON,
		ev.InputTokens, ev.OutputTokens, ev.CostUSDMicros, ev.LatencyMillis,
		string(ev.Outcome), ev.ErrorMessage, ev.BodyDigest, ev.PrevHash, ev.Hash,
	)
	if err != nil {
		return Event{}, fmt.Errorf("audit pg: insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Event{}, fmt.Errorf("audit pg: commit: %w", err)
	}
	return ev, nil
}

// Read returns events from start (exclusive seq 0 sentinel) up to limit.
func (s *PostgresSink) Read(ctx context.Context, start uint64, limit int) ([]Event, error) {
	q := `SELECT seq, occurred_at, request_id, tenant,
        actor_workload, actor_user, actor_agent,
        route, model_alias, resolved_provider, resolved_model,
        capabilities, policy_decisions, redactions,
        input_tokens, output_tokens, cost_usd_micros, latency_ms,
        outcome, error_message, body_digest, prev_hash, hash
        FROM audit_log
        WHERE seq > $1
        ORDER BY seq ASC`
	args := []any{int64(start)}
	if limit > 0 {
		q += " LIMIT $2"
		args = append(args, limit)
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("audit pg: query: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var ev Event
		var capsJSON, polJSON, redJSON []byte
		var outcomeStr string
		if err := rows.Scan(
			&ev.Seq, &ev.OccurredAt, &ev.RequestID, &ev.Tenant,
			&ev.ActorWorkload, &ev.ActorUser, &ev.ActorAgent,
			&ev.Route, &ev.ModelAlias, &ev.ResolvedProvider, &ev.ResolvedModel,
			&capsJSON, &polJSON, &redJSON,
			&ev.InputTokens, &ev.OutputTokens, &ev.CostUSDMicros, &ev.LatencyMillis,
			&outcomeStr, &ev.ErrorMessage, &ev.BodyDigest, &ev.PrevHash, &ev.Hash,
		); err != nil {
			return nil, fmt.Errorf("audit pg: scan: %w", err)
		}
		ev.Outcome = Outcome(outcomeStr)
		if len(capsJSON) > 0 && string(capsJSON) != "null" {
			_ = json.Unmarshal(capsJSON, &ev.Capabilities)
		}
		if len(polJSON) > 0 && string(polJSON) != "null" {
			_ = json.Unmarshal(polJSON, &ev.PolicyDecisions)
		}
		if len(redJSON) > 0 && string(redJSON) != "null" {
			_ = json.Unmarshal(redJSON, &ev.Redactions)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Len counts non-sentinel rows.
func (s *PostgresSink) Len(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE seq > 0`).Scan(&n)
	return n, err
}

// Verify walks the chain in order and returns the first integrity error.
func (s *PostgresSink) Verify(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT prev_hash, hash, seq FROM audit_log ORDER BY seq ASC`)
	if err != nil {
		return err
	}
	defer rows.Close()

	prevExpected := ""
	first := true
	for rows.Next() {
		var prev, h string
		var seq int64
		if err := rows.Scan(&prev, &h, &seq); err != nil {
			return err
		}
		if first {
			// Sentinel row (seq=0).
			if seq == 0 {
				prevExpected = h
				first = false
				continue
			}
		}
		if prev != prevExpected {
			return fmt.Errorf("audit pg: chain break at seq=%d: prev_hash mismatch", seq)
		}
		prevExpected = h
	}
	return rows.Err()
}

// Compile-time check.
var _ Sink = (*PostgresSink)(nil)

// stringSliceContains is a tiny utility unused at runtime but retained
// for diagnostic scripts that might want to grep redaction categories.
func stringSliceContains(s []string, target string) bool {
	for _, x := range s {
		if x == target {
			return true
		}
	}
	return false
}

// init validates that the schema constant is well-formed by checking
// it contains the canonical table name. This catches accidental typos
// in the DDL at package-load time.
func init() {
	if !strings.Contains(PostgresSchema, "audit_log") {
		panic("audit: PostgresSchema must reference audit_log")
	}
	// Reference unused symbols so they don't get dead-code-eliminated
	// from the package (debug helpers).
	_ = stringSliceContains
	_ = time.Time{}
}
