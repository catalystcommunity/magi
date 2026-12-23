// Package store keeps the identity state in PostgreSQL: login sessions,
// machines, act-as grants, and roles.
package store

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// ErrNotFound means no record matches, or the record is not in the
// required state.
var ErrNotFound = errors.New("not found")

// Hash returns the stored form of a secret.
func Hash(secret string) string {
	s := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(s[:])
}

// Session is one login session.
type Session struct {
	ID, Subject, UserID, Domain, Name string
	AuthenticatedMs, ExpiresMs        int64
}

// DB holds identity state.
type DB struct{ pool *pgxpool.Pool }

// Open connects to url and applies the schema.
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	db := &DB{pool: pool}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7311009)"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return db, nil
}

func (db *DB) Close()                         { db.pool.Close() }
func (db *DB) Ping(ctx context.Context) error { return db.pool.Ping(ctx) }

// CreateSession inserts a login session.
func (db *DB) CreateSession(ctx context.Context, s Session) error {
	_, err := db.pool.Exec(ctx, `INSERT INTO identity_sessions (session_id, subject, user_id, domain, name, authenticated_ms, expires_ms)
	  VALUES ($1,$2,$3,$4,$5,$6,$7)`, s.ID, s.Subject, s.UserID, s.Domain, s.Name, s.AuthenticatedMs, s.ExpiresMs)
	return err
}

// TouchSession moves the end of an unrevoked session to expiresMs, when
// that is later than its end now.
func (db *DB) TouchSession(ctx context.Context, id string, expiresMs int64) error {
	_, err := db.pool.Exec(ctx, `UPDATE identity_sessions SET expires_ms = GREATEST(expires_ms, $2)
	  WHERE session_id = $1 AND revoked_ms IS NULL`, id, expiresMs)
	return err
}

// ActiveSession returns the newest unrevoked session of subject that is
// live at nowMs and started at or before issuedMs.
func (db *DB) ActiveSession(ctx context.Context, subject string, issuedMs, nowMs int64) (Session, error) {
	var s Session
	err := db.pool.QueryRow(ctx, `SELECT session_id, subject, user_id, domain, name, authenticated_ms, expires_ms
	  FROM identity_sessions WHERE subject = $1 AND revoked_ms IS NULL AND expires_ms > $2 AND authenticated_ms <= $3
	  ORDER BY authenticated_ms DESC LIMIT 1`, subject, nowMs, issuedMs).
		Scan(&s.ID, &s.Subject, &s.UserID, &s.Domain, &s.Name, &s.AuthenticatedMs, &s.ExpiresMs)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// Prune deletes grant requests that expired before cutoffMs and sessions
// that ended before cutoffMs.
func (db *DB) Prune(ctx context.Context, cutoffMs int64) error {
	if _, err := db.pool.Exec(ctx, "DELETE FROM identity_grant_requests WHERE expires_ms < $1", cutoffMs); err != nil {
		return err
	}
	_, err := db.pool.Exec(ctx, "DELETE FROM identity_sessions WHERE expires_ms < $1", cutoffMs)
	return err
}

// ErrMachineStopped: the token of a machine was issued before its
// not_before_ms.
var ErrMachineStopped = errors.New("machine renewal is stopped")

// RenewMachine records a renewal of subject by a token issued at issuedMs.
// It returns ErrMachineStopped when the token was issued before the
// not_before_ms of the subject.
func (db *DB) RenewMachine(ctx context.Context, subject string, issuedMs, nowMs int64) error {
	var notBefore int64
	err := db.pool.QueryRow(ctx, `INSERT INTO identity_machines (subject, first_ms, renewed_ms) VALUES ($1, $2, $2)
	  ON CONFLICT (subject) DO UPDATE SET renewed_ms = CASE WHEN identity_machines.not_before_ms <= $3 THEN $2 ELSE identity_machines.renewed_ms END
	  RETURNING not_before_ms`, subject, nowMs, issuedMs).Scan(&notBefore)
	if err != nil {
		return err
	}
	if issuedMs < notBefore {
		return ErrMachineStopped
	}
	return nil
}

// StopMachine refuses renewal to every token of subject issued before nowMs.
func (db *DB) StopMachine(ctx context.Context, subject string, nowMs int64) error {
	_, err := db.pool.Exec(ctx, `INSERT INTO identity_machines (subject, first_ms, renewed_ms, not_before_ms) VALUES ($1, $2, $2, $2)
	  ON CONFLICT (subject) DO UPDATE SET not_before_ms = $2`, subject, nowMs)
	return err
}
