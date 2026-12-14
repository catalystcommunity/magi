// Package store keeps entities, claims, episodes, procedures, evidence,
// changes, disputes, and groups in PostgreSQL (docs/knowledge.md).
//
// Access is part of each query: a Who gives the principals of the caller
// (the subject and its groups). A record is visible when its owners or
// readers contain a principal, and changeable when its owners do.
package store

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid")
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Store is the knowledge database.
type Store struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

// Who is the caller of an operation. Subject is the actor in the history.
// Principals are the subject and the groups that it is a member of. All
// permits every record (knowledge:admin). Via is the caller that acts for
// Subject (act_for), and Origin is the JSON object of the write request:
// the history keeps both, so that it tells which service and which turn
// made a change for a person. Untrusted is set when the origin says that
// the write is untrusted text (docs/knowledge.md, "Trust").
type Who struct {
	Subject    string
	Principals []string
	All        bool
	Via        string
	Origin     *string
	Untrusted  bool
}

// The values of the column trust.
const (
	TrustOwn       = "own"
	TrustUntrusted = "untrusted"
)

// trust is the trust of the records that w makes.
func (w Who) trust() string {
	if w.Untrusted {
		return TrustUntrusted
	}
	return TrustOwn
}

// mayChange refuses an untrusted write to a trusted record: else a page
// or a mail could change what the person told Magi.
func (w Who) mayChange(id, trust string) error {
	if w.Untrusted && trust != TrustUntrusted {
		return invalid("the record %s is trusted: an untrusted write cannot change it", id)
	}
	return nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Open connects to url and applies the schema.
func Open(ctx context.Context, url string) (*Store, error) {
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() { s.DB.Close() }

// The first schema had nodes, edges, and evidence. Its tables become
// legacy_*, and their rows become entities, claims, and evidence once.
const legacyRename = `DO $$ BEGIN
IF to_regclass('public.nodes') IS NOT NULL THEN
  ALTER TABLE nodes RENAME TO legacy_nodes;
  ALTER TABLE edges RENAME TO legacy_edges;
  ALTER TABLE evidence RENAME TO legacy_evidence;
  ALTER INDEX evidence_pkey RENAME TO legacy_evidence_pkey;
  ALTER INDEX evidence_subject_ref_kind_ref_key RENAME TO legacy_evidence_subject_ref_kind_ref_key;
END IF; END $$`

const legacyCopy = `DO $$ BEGIN
IF to_regclass('public.legacy_nodes') IS NOT NULL THEN
IF NOT EXISTS (SELECT 1 FROM entities e JOIN legacy_nodes n ON n.id = e.id) THEN
  INSERT INTO entities (id, kind, label, summary, properties, ext_system, ext_locator, ext_context, owners, confidence, created_ms, updated_ms)
    SELECT id, kind, label, summary, properties, ext_system, ext_locator, ext_context, ARRAY[owner], confidence, created_ms, updated_ms FROM legacy_nodes;
  INSERT INTO claims (id, subject, relation, object, confidence, owners, created_ms, updated_ms)
    SELECT id, from_node, relation, to_node, confidence, ARRAY[owner], created_ms, created_ms FROM legacy_edges;
  INSERT INTO evidence (id, subject, ref_kind, ref, stance, note, owners, created_ms)
    SELECT id, subject, ref_kind, ref, stance, note, ARRAY[owner], created_ms FROM legacy_evidence;
  INSERT INTO changes (id, record, operation, actor, reason, owners, at_ms)
    SELECT 'chg_legacy_' || id, id, 'create', owner, 'imported from the first knowledge schema', ARRAY[owner], created_ms FROM legacy_nodes;
END IF;
END IF; END $$`

func (s *Store) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7316001)"); err != nil {
			return err
		}
		for _, q := range []string{legacyRename, schema, legacyCopy} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		// A search_text with a slash can be of the form before withSlashParts.
		// Only these rows are computed again, and only a changed text is
		// written, so a start after the first one writes no rows.
		if _, err := tx.Exec(ctx, `UPDATE entities SET search_text = `+entitySearch+`
			WHERE search_text = '' OR (search_text LIKE '%/%' AND search_text <> `+entitySearch+`)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE claims c SET search_text = `+claimSearch+`
			WHERE c.search_text = '' OR (c.search_text LIKE '%/%' AND c.search_text <> `+claimSearch+`)`); err != nil {
			return err
		}
		// The rows of the schema before links and describe have NULL in
		// them. The triggers keep them after this (schema.sql).
		if _, err := tx.Exec(ctx, `WITH n AS (SELECT x id, count(*) n FROM claims c, LATERAL (VALUES (c.subject), (c.object)) v(x)
				WHERE c.status = 'current' AND c.object IS NOT NULL AND c.object <> c.subject GROUP BY x)
			UPDATE entities e SET links = coalesce(n.n, 0) FROM entities f LEFT JOIN n ON n.id = f.id
			WHERE f.id = e.id AND e.links IS NULL`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE entities SET describe = knowledge_describe(id, summary) WHERE describe IS NULL`)
		return err
	})
}

func (s *Store) now() uint64 {
	if s.Now != nil {
		return uint64(s.Now().UnixMilli())
	}
	return uint64(time.Now().UnixMilli())
}

// NewID returns a random URL-safe ID with prefix.
func NewID(prefix string) string {
	b := make([]byte, 15)
	rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return fmt.Errorf("%w: %s", ErrConflict, pe.ConstraintName)
	}
	return err
}

func collect[T any](ctx context.Context, db querier, scan func(pgx.Row) (T, error), sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Principals returns subject and the groups that have it as a member.
func (s *Store) Principals(ctx context.Context, subject string) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT id FROM groups WHERE members @> ARRAY[$1]`, subject)
	if err != nil {
		return nil, err
	}
	gs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return append([]string{subject}, gs...), err
}

// Set returns the sorted, unique, non-empty items of v. It sorts first:
// About gives it thousands of IDs for an entity with many links.
func Set(v []string) []string {
	out := []string{}
	for _, x := range v {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// access is an SQL condition on the columns owners and readers of alias t.
// The arguments are appended to args.
func access(w Who, t string, write bool, args *[]any) string {
	if w.All {
		return "true"
	}
	*args = append(*args, w.Principals)
	n := len(*args)
	if write {
		return fmt.Sprintf("%s.owners && $%d", t, n)
	}
	return fmt.Sprintf("(%s.owners && $%d OR %s.readers && $%d)", t, n, t, n)
}

func (w Who) owns(owners []string) bool {
	return w.All || slices.ContainsFunc(owners, func(o string) bool { return slices.Contains(w.Principals, o) })
}

func (w Who) reads(owners, readers []string) bool {
	return w.owns(owners) || slices.ContainsFunc(readers, func(o string) bool { return slices.Contains(w.Principals, o) })
}

func jsonText(v any) *string {
	b, _ := json.Marshal(v)
	s := string(b)
	return &s
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }

// change writes one row of the history.
func (s *Store) change(ctx context.Context, tx querier, record, op string, w Who, owners []string, reason, utterance *string, before, after any) (string, uint64, error) {
	id, at := NewID("chg_"), s.now()
	var b, a *string
	if before != nil {
		b = jsonText(before)
	}
	if after != nil {
		a = jsonText(after)
	}
	_, err := tx.Exec(ctx, `INSERT INTO changes (id, record, operation, actor, via, reason, before, after, utterance, origin, owners, at_ms)
		VALUES ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, $10::jsonb, $11, $12)`, id, record, op, w.Subject, w.Via, reason, b, a, utterance, w.Origin, owners, at)
	return id, at, err
}

// edits returns the fields of after that differ from before, with the old
// and the new values. A put that changes no field gives no history row.
func edits(before, after map[string]any) (map[string]any, map[string]any) {
	b, a := map[string]any{}, map[string]any{}
	for k, v := range after {
		if !reflect.DeepEqual(before[k], v) {
			b[k], a[k] = before[k], v
		}
	}
	return b, a
}

// TypeOf returns the record type of id: entity, claim, episode, procedure,
// or evidence.
func (s *Store) TypeOf(ctx context.Context, db querier, id string) (string, error) {
	var t string
	err := db.QueryRow(ctx, `SELECT 'entity' FROM entities WHERE id = $1
		UNION ALL SELECT 'claim' FROM claims WHERE id = $1
		UNION ALL SELECT 'episode' FROM episodes WHERE id = $1
		UNION ALL SELECT 'procedure' FROM procedures WHERE id = $1
		UNION ALL SELECT 'evidence' FROM evidence WHERE id = $1 LIMIT 1`, id).Scan(&t)
	return t, notFound(err)
}

// trustOf returns the trust of a record of any type. Evidence has the
// trust of the record that it is about.
func (s *Store) trustOf(ctx context.Context, db querier, id string) (string, error) {
	var trust, subject *string
	err := db.QueryRow(ctx, `SELECT trust, NULL FROM entities WHERE id = $1
		UNION ALL SELECT trust, NULL FROM claims WHERE id = $1
		UNION ALL SELECT trust, NULL FROM episodes WHERE id = $1
		UNION ALL SELECT trust, NULL FROM procedures WHERE id = $1
		UNION ALL SELECT NULL, subject FROM evidence WHERE id = $1 LIMIT 1`, id).Scan(&trust, &subject)
	switch {
	case err != nil:
		return "", notFound(err)
	case trust != nil:
		return *trust, nil
	}
	// Evidence of evidence does not occur: the subject is a record.
	var t string
	err = db.QueryRow(ctx, `SELECT trust FROM entities WHERE id = $1
		UNION ALL SELECT trust FROM claims WHERE id = $1
		UNION ALL SELECT trust FROM episodes WHERE id = $1
		UNION ALL SELECT trust FROM procedures WHERE id = $1 LIMIT 1`, *subject).Scan(&t)
	return t, notFound(err)
}

// ownersOf returns the owners and readers of a record of any type, and
// whether it is retracted.
func (s *Store) ownersOf(ctx context.Context, db querier, id string) (owners, readers []string, gone bool, err error) {
	err = db.QueryRow(ctx, `SELECT owners, readers, status = 'retracted' FROM entities WHERE id = $1
		UNION ALL SELECT owners, readers, status = 'retracted' FROM claims WHERE id = $1
		UNION ALL SELECT owners, readers, status = 'retracted' FROM episodes WHERE id = $1
		UNION ALL SELECT owners, readers, retracted FROM procedures WHERE id = $1
		UNION ALL SELECT owners, '{}'::text[], retracted FROM evidence WHERE id = $1 LIMIT 1`, id).Scan(&owners, &readers, &gone)
	return owners, readers, gone, notFound(err)
}
