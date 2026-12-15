// Package store keeps encrypted credentials in PostgreSQL.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// ErrNotFound means no record matches.
var ErrNotFound = errors.New("not found")

// ErrConflict means the stored revision is not the expected one.
var ErrConflict = errors.New("conflict")

// migrationLock is the advisory lock of all migration runners of this
// store on one database.
const migrationLock = 7311013

// CopyIdentity is the name of the migration that copies the rows of the
// identity primitive (identity_credentials) into credentials.
const CopyIdentity = "copy-identity-credentials"

// DB holds credentials.
type DB struct {
	pool *pgxpool.Pool
	// afterCheck runs after the pending check of a migration, under the
	// lock (tests).
	afterCheck func(name string)
}

// Open connects to url, applies the schema, and runs the migrations.
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	db := &DB{pool: pool}
	if err := db.migrate(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return db, nil
}

func (db *DB) Close()                         { db.pool.Close() }
func (db *DB) Ping(ctx context.Context) error { return db.pool.Ping(ctx) }

// migrate applies the schema and the one-time migrations in one
// transaction under an advisory lock. Replicas that start together wait
// for the lock, so the check that a migration is pending and the
// migration itself are one step for all of them.
func (db *DB) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, schema); err != nil {
			return err
		}
		return db.copyIdentity(ctx, tx)
	})
}

// copyIdentity copies the rows of identity_credentials (the table of the
// identity primitive before this primitive) when that table is in the same
// database. The ciphertext stays as it is: the key and the additional data
// are the same. The copy runs once. A later start does not copy again, so
// a credential that the owner forgot here does not come back. Without the
// table the migration does nothing and is not recorded.
func (db *DB) copyIdentity(ctx context.Context, tx pgx.Tx) error {
	var done, present bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM credentials_migrations WHERE name = $1),
	  to_regclass('identity_credentials') IS NOT NULL`, CopyIdentity).Scan(&done, &present); err != nil {
		return err
	}
	if db.afterCheck != nil {
		db.afterCheck(CopyIdentity)
	}
	if done || !present {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO credentials (owner, system, label, value_enc, revision, expires_ms, updated_ms)
	  SELECT owner, system, label, value_enc, revision, expires_ms, updated_ms FROM identity_credentials
	  ON CONFLICT (owner, system) DO NOTHING`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO credentials_migrations (name, applied_ms) VALUES ($1, $2)`, CopyIdentity, time.Now().UnixMilli())
	return err
}

// Credential is a stored credential. ValueEnc is encrypted.
type Credential struct {
	Owner, System, Label string
	ValueEnc             []byte
	Revision             int64
	ExpiresMs, UpdatedMs int64
}

// Put stores c. With expected >= 0 the stored revision must be expected
// (0: no stored row), else ErrConflict. It returns the new revision.
func (db *DB) Put(ctx context.Context, c Credential, expected int64) (int64, error) {
	var rev int64
	var err error
	if expected == 0 {
		err = db.pool.QueryRow(ctx, `INSERT INTO credentials (owner, system, label, value_enc, revision, expires_ms, updated_ms)
		  VALUES ($1,$2,$3,$4,1,$5,$6) ON CONFLICT DO NOTHING RETURNING revision`,
			c.Owner, c.System, c.Label, c.ValueEnc, c.ExpiresMs, c.UpdatedMs).Scan(&rev)
	} else {
		err = db.pool.QueryRow(ctx, `INSERT INTO credentials (owner, system, label, value_enc, revision, expires_ms, updated_ms)
		  VALUES ($1,$2,$3,$4,1,$5,$6)
		  ON CONFLICT (owner, system) DO UPDATE SET label = $3, value_enc = $4, revision = credentials.revision + 1,
		    expires_ms = $5, updated_ms = $6 WHERE $7 < 0 OR credentials.revision = $7
		  RETURNING revision`, c.Owner, c.System, c.Label, c.ValueEnc, c.ExpiresMs, c.UpdatedMs, expected).Scan(&rev)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrConflict
	}
	return rev, err
}

// Get returns one credential.
func (db *DB) Get(ctx context.Context, owner, system string) (Credential, error) {
	c := Credential{Owner: owner, System: system}
	err := db.pool.QueryRow(ctx, `SELECT label, value_enc, revision, expires_ms, updated_ms FROM credentials
	  WHERE owner = $1 AND system = $2`, owner, system).Scan(&c.Label, &c.ValueEnc, &c.Revision, &c.ExpiresMs, &c.UpdatedMs)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// List returns the credentials of owner (all when empty) without values.
func (db *DB) List(ctx context.Context, owner string) ([]Credential, error) {
	rows, err := db.pool.Query(ctx, `SELECT owner, system, label, revision, expires_ms, updated_ms FROM credentials
	  WHERE $1 = '' OR owner = $1 ORDER BY owner, system LIMIT 500`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		var c Credential
		if err := rows.Scan(&c.Owner, &c.System, &c.Label, &c.Revision, &c.ExpiresMs, &c.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Delete removes one credential.
func (db *DB) Delete(ctx context.Context, owner, system string) error {
	tag, err := db.pool.Exec(ctx, `DELETE FROM credentials WHERE owner = $1 AND system = $2`, owner, system)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
