package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// undoable are the operations that Undo reverts.
var undoable = []string{"create", "fix", "update", "retract", "merge", "promote"}

// undone is a change row that Undo reads.
type undone struct {
	id, record, op string
	before, after  *string
	owners         []string
	seq            int64
}

// Undo reverts change id of a record that w owns now (docs/knowledge.md,
// "Audit and undo"). The record gets the state that it had before the
// change, and the history gets a row with undoes = id.
func (s *Store) Undo(ctx context.Context, w Who, id string, reason *string) (api.Change, error) {
	var out api.Change
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		c := undone{id: id}
		// The lock of the change row makes two undos of one change wait
		// for each other: the second one finds the first.
		if err := tx.QueryRow(ctx, `SELECT record, operation, before, after, owners, seq FROM changes WHERE id = $1 FOR UPDATE`, id).
			Scan(&c.record, &c.op, &c.before, &c.after, &c.owners, &c.seq); err != nil {
			return err
		}
		if strings.HasPrefix(c.record, "group:") {
			if !w.owns(c.owners) {
				return ErrNotFound
			}
			return invalid("a change of a group cannot be undone; put the group again")
		}
		t, err := s.TypeOf(ctx, tx, c.record)
		if errors.Is(err, ErrNotFound) {
			// The record is gone: only an erase deletes rows.
			if !w.owns(c.owners) {
				return ErrNotFound
			}
			return invalid("the record %s was erased: an erase keeps nothing to restore, so its changes cannot be undone", c.record)
		}
		if err != nil {
			return err
		}
		// The current owners of the record decide, not the owners that the
		// change row kept. The lock comes before the check for later
		// changes: a change that waits for it comes after this undo, and a
		// change that has it is complete before the check.
		owners, err := s.lockRecord(ctx, tx, t, c.record)
		if err != nil {
			return err
		}
		if !w.owns(owners) {
			return ErrNotFound
		}
		trust, err := s.trustOf(ctx, tx, c.record)
		if err != nil {
			return err
		}
		if err := w.mayChange(c.record, trust); err != nil {
			return err
		}
		var by string
		err = tx.QueryRow(ctx, `SELECT id FROM changes WHERE undoes = $1 LIMIT 1`, id).Scan(&by)
		if err == nil {
			return invalid("the change %s is undone already (by the change %s)", id, by)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !slices.Contains(undoable, c.op) {
			return invalid("a change of the operation %s cannot be undone; Magi can undo %s", c.op, strings.Join(undoable, ", "))
		}
		var undo string
		switch c.op {
		case "fix":
			undo, err = s.undoFix(ctx, tx, w, t, owners, c, reason)
		case "update":
			undo, err = s.undoUpdate(ctx, tx, w, owners, c, reason)
		case "retract":
			undo, err = s.undoRetract(ctx, tx, w, owners, c, reason)
		case "create":
			undo, err = s.undoCreate(ctx, tx, w, t, owners, c, reason)
		case "promote":
			undo, err = s.undoPromote(ctx, tx, w, t, owners, c, reason)
		case "merge":
			if c.after == nil {
				return invalid("the merge %s keeps no record of what it moved", id)
			}
			var m merged
			if err := json.Unmarshal([]byte(*c.after), &m); err != nil {
				return err
			}
			if _, err := s.lockRecord(ctx, tx, "entity", m.Keep); err != nil {
				return err
			}
			if err := s.laterChange(ctx, tx, c, m.Merge, m.Keep); err != nil {
				return err
			}
			undo, err = s.unmerge(ctx, tx, w, id, m, owners, reason)
		}
		if err != nil {
			return err
		}
		out, err = scanChange(tx.QueryRow(ctx, `SELECT `+changeCols+` FROM changes h WHERE id = $1`, undo))
		return err
	})
	return out, notFound(err)
}

// lockRecord locks the row of record id of type t, and gives its owners.
func (s *Store) lockRecord(ctx context.Context, tx pgx.Tx, t, id string) ([]string, error) {
	var owners []string
	err := tx.QueryRow(ctx, `SELECT owners FROM `+columnOf(t)+` WHERE id = $1 FOR UPDATE`, id).Scan(&owners)
	return owners, notFound(err)
}

// laterChange refuses the undo of c when one of records has a change
// after c that is not undone. An undo after it would remove that change
// too. A dispute changes no record.
func (s *Store) laterChange(ctx context.Context, tx pgx.Tx, c undone, records ...string) error {
	var id, op, record string
	err := tx.QueryRow(ctx, `SELECT h.id, h.operation, h.record FROM changes h WHERE h.record = ANY($1) AND h.seq > $2
		AND h.undoes IS NULL AND h.operation <> 'dispute' AND NOT EXISTS (SELECT 1 FROM changes u WHERE u.undoes = h.id)
		ORDER BY h.seq DESC LIMIT 1`, records, c.seq).Scan(&id, &op, &record)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return invalid("the record %s has the later change %s (%s) that is not undone: undo the later changes first, newest first", record, id, op)
}

// writeUndo writes the history row of an undo of change, and gives its id.
func (s *Store) writeUndo(ctx context.Context, tx pgx.Tx, record, op string, w Who, owners []string, reason *string, before, after any, change string) (string, error) {
	id, _, err := s.change(ctx, tx, record, op, w, owners, reason, nil, before, after)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE changes SET undoes = $2 WHERE id = $1`, id, change)
	return id, err
}

// raw is the stored JSON text v, or nil.
func raw(v *string) any {
	if v == nil {
		return nil
	}
	return json.RawMessage(*v)
}

// clearStale takes away the stale marks that a change set (its "stale"
// list): the record that the claims came from is as it was.
func clearStale(ctx context.Context, tx pgx.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE claims SET stale = false WHERE id = ANY($1)`, ids)
	return err
}

// undoFix writes the old values of a fix back. A fix keeps them as text
// (the ::text of the column, or of the property): json_populate_record
// reads each with the input function of its column, also an array.
func (s *Store) undoFix(ctx context.Context, tx pgx.Tx, w Who, t string, owners []string, c undone, reason *string) (string, error) {
	if c.before == nil || c.after == nil {
		return "", invalid("the fix %s keeps no old values", c.id)
	}
	var before map[string]*string
	if err := json.Unmarshal([]byte(*c.before), &before); err != nil {
		return "", err
	}
	var after struct {
		Removed []string `json:"removed"`
		Stale   []string `json:"stale"`
	}
	if err := json.Unmarshal([]byte(*c.after), &after); err != nil {
		return "", err
	}
	if err := s.laterChange(ctx, tx, c, c.record); err != nil {
		return "", err
	}
	table := columnOf(t)
	cols, props := map[string]*string{}, map[string]*string{}
	var sets []string
	for _, k := range slices.Sorted(maps.Keys(before)) {
		// The keys come from the history: only a field that a fix can
		// set goes into the SQL text.
		if !allowed(t, k) {
			return "", invalid("the fix %s has the field %q that Magi cannot restore", c.id, k)
		}
		if name, ok := strings.CutPrefix(k, "property."); ok {
			props[name] = before[k]
			continue
		}
		cols[k] = before[k]
		sets = append(sets, k+" = r."+k)
	}
	if len(sets) > 0 {
		b, _ := json.Marshal(cols)
		// One statement: a claim has an object or a value, and the check
		// holds after each statement.
		if _, err := tx.Exec(ctx, `UPDATE `+table+` x SET `+strings.Join(sets, ", ")+` FROM json_populate_record(NULL::`+table+`, $2::json) r WHERE x.id = $1`,
			c.record, string(b)); err != nil {
			return "", err
		}
	}
	if len(props) > 0 {
		b, _ := json.Marshal(props)
		if _, err := tx.Exec(ctx, `UPDATE entities SET properties = jsonb_strip_nulls(properties || $2::jsonb) WHERE id = $1`, c.record, string(b)); err != nil {
			return "", err
		}
	}
	now := s.now()
	if t != "evidence" {
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET updated_ms = $2 WHERE id = $1`, c.record, now); err != nil {
			return "", err
		}
	}
	// The old object that the fix removed is a thing again.
	if len(after.Removed) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE entities SET status = 'current', updated_ms = $2 WHERE id = ANY($1) AND status = 'retracted'`, after.Removed, now); err != nil {
			return "", err
		}
		for _, e := range after.Removed {
			if err := s.refreshEntity(ctx, tx, e); err != nil {
				return "", err
			}
		}
	}
	if err := s.reindex(ctx, tx, t, c.record); err != nil {
		return "", err
	}
	if err := clearStale(ctx, tx, after.Stale); err != nil {
		return "", err
	}
	return s.writeUndo(ctx, tx, c.record, "undo", w, owners, reason, raw(c.after), raw(c.before), c.id)
}

// undoUpdate makes the ended claim current again and retracts the claim
// that replaced it.
func (s *Store) undoUpdate(ctx context.Context, tx pgx.Tx, w Who, owners []string, c undone, reason *string) (string, error) {
	if c.before == nil || c.after == nil {
		return "", invalid("the update %s keeps no old values", c.id)
	}
	var before struct {
		ValidToMs *uint64 `json:"valid_to_ms"`
	}
	var after struct {
		ReplacedBy string   `json:"replaced_by"`
		Stale      []string `json:"stale"`
	}
	if err := errors.Join(json.Unmarshal([]byte(*c.before), &before), json.Unmarshal([]byte(*c.after), &after)); err != nil {
		return "", err
	}
	if _, err := s.lockRecord(ctx, tx, "claim", after.ReplacedBy); errors.Is(err, ErrNotFound) {
		return "", invalid("the fact %s that the update made was erased: the update cannot be undone", after.ReplacedBy)
	} else if err != nil {
		return "", err
	}
	if err := s.laterChange(ctx, tx, c, c.record, after.ReplacedBy); err != nil {
		return "", err
	}
	var status string
	var replacedBy *string
	if err := tx.QueryRow(ctx, `SELECT status, replaced_by FROM claims WHERE id = $1`, c.record).Scan(&status, &replacedBy); err != nil {
		return "", err
	}
	if status != "ended" || replacedBy == nil || *replacedBy != after.ReplacedBy {
		return "", invalid("the fact %s is not in the state that the update %s left", c.record, c.id)
	}
	now := s.now()
	if _, err := tx.Exec(ctx, `UPDATE claims SET status = 'current', valid_to_ms = $2, replaced_by = NULL, updated_ms = $3 WHERE id = $1`, c.record, before.ValidToMs, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE claims SET status = 'retracted', updated_ms = $2 WHERE id = $1`, after.ReplacedBy, now); err != nil {
		return "", err
	}
	for _, id := range []string{c.record, after.ReplacedBy} {
		if err := s.refreshClaim(ctx, tx, id); err != nil {
			return "", err
		}
	}
	if err := clearStale(ctx, tx, after.Stale); err != nil {
		return "", err
	}
	if _, err := s.markStale(ctx, tx, []string{after.ReplacedBy}); err != nil {
		return "", err
	}
	return s.writeUndo(ctx, tx, c.record, "undo", w, owners, reason, raw(c.after),
		map[string]any{"records": []string{c.record, after.ReplacedBy}, "status": map[string]string{c.record: "current", after.ReplacedBy: "retracted"}}, c.id)
}

// undoRetract gives each record of a retraction the status that it had
// before.
func (s *Store) undoRetract(ctx context.Context, tx pgx.Tx, w Who, owners []string, c undone, reason *string) (string, error) {
	var after struct {
		Erased bool     `json:"erased"`
		Stale  []string `json:"stale"`
	}
	if c.after != nil {
		if err := json.Unmarshal([]byte(*c.after), &after); err != nil {
			return "", err
		}
	}
	if c.before == nil || after.Erased {
		return "", invalid("the retraction %s was an erase: an erase keeps nothing to restore, so it cannot be undone", c.id)
	}
	var before struct {
		Status map[string]string `json:"status"`
	}
	if err := json.Unmarshal([]byte(*c.before), &before); err != nil {
		return "", err
	}
	ids := slices.Sorted(maps.Keys(before.Status))
	types := map[string]string{}
	for _, id := range ids {
		t, err := s.TypeOf(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			return "", invalid("the record %s of the retraction was erased: the retraction cannot be undone", id)
		}
		if err != nil {
			return "", err
		}
		if _, err := s.lockRecord(ctx, tx, t, id); err != nil {
			return "", err
		}
		types[id] = t
	}
	if err := s.laterChange(ctx, tx, c, append(ids, c.record)...); err != nil {
		return "", err
	}
	now := s.now()
	for _, id := range ids {
		var err error
		switch t := types[id]; t {
		case "procedure", "evidence":
			_, err = tx.Exec(ctx, `UPDATE `+columnOf(t)+` SET retracted = false WHERE id = $1`, id)
		default:
			_, err = tx.Exec(ctx, `UPDATE `+columnOf(t)+` SET status = $2, updated_ms = $3 WHERE id = $1`, id, before.Status[id], now)
		}
		if err == nil {
			err = s.reindex(ctx, tx, types[id], id)
		}
		if err != nil {
			return "", err
		}
	}
	if err := clearStale(ctx, tx, after.Stale); err != nil {
		return "", err
	}
	return s.writeUndo(ctx, tx, c.record, "undo", w, owners, reason, raw(c.after), map[string]any{"records": ids, "status": before.Status}, c.id)
}

// undoCreate retracts the record that the change made. An entity that a
// fact or a merge still needs stays.
func (s *Store) undoCreate(ctx context.Context, tx pgx.Tx, w Who, t string, owners []string, c undone, reason *string) (string, error) {
	var after struct {
		Replaces *string `json:"replaces"`
	}
	if c.after != nil {
		if err := json.Unmarshal([]byte(*c.after), &after); err != nil {
			return "", err
		}
	}
	if after.Replaces != nil {
		var update string
		if err := tx.QueryRow(ctx, `SELECT id FROM changes WHERE record = $1 AND operation = 'update' AND after::jsonb->>'replaced_by' = $2 LIMIT 1`,
			*after.Replaces, c.record).Scan(&update); err != nil {
			return "", notFound(err)
		}
		return "", invalid("the fact %s is a part of the update %s: undo the update", c.record, update)
	}
	if err := s.laterChange(ctx, tx, c, c.record); err != nil {
		return "", err
	}
	if t == "entity" {
		var other string
		err := tx.QueryRow(ctx, `SELECT id FROM claims WHERE (subject = $1 OR object = $1) AND status <> 'retracted' ORDER BY created_ms, id LIMIT 1`, c.record).Scan(&other)
		if err == nil {
			return "", invalid("the fact %s depends on the entity %s: undo or retract that fact first", other, c.record)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		err = tx.QueryRow(ctx, `SELECT id FROM entities WHERE merged_into = $1 AND status = 'merged' LIMIT 1`, c.record).Scan(&other)
		if err == nil {
			return "", invalid("the entity %s was merged into the entity %s: undo the merge first", other, c.record)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	// A retraction after the create is a later change, so the record is
	// not retracted now.
	status := "current"
	switch t {
	case "procedure", "evidence":
		if _, err := tx.Exec(ctx, `UPDATE `+columnOf(t)+` SET retracted = true WHERE id = $1`, c.record); err != nil {
			return "", err
		}
	default:
		if err := tx.QueryRow(ctx, `SELECT status FROM `+columnOf(t)+` WHERE id = $1`, c.record).Scan(&status); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+columnOf(t)+` SET status = 'retracted', updated_ms = $2 WHERE id = $1`, c.record, s.now()); err != nil {
			return "", err
		}
	}
	if t == "claim" {
		if _, err := s.markStale(ctx, tx, []string{c.record}); err != nil {
			return "", err
		}
	}
	return s.writeUndo(ctx, tx, c.record, "undo", w, owners, reason, map[string]any{"status": map[string]string{c.record: status}},
		map[string]any{"status": map[string]string{c.record: "retracted"}}, c.id)
}

// undoPromote makes the record that the change promoted untrusted again.
// An entity that a trusted fact needs stays trusted: else that fact is on
// an untrusted thing, which no prompt shows.
func (s *Store) undoPromote(ctx context.Context, tx pgx.Tx, w Who, t string, owners []string, c undone, reason *string) (string, error) {
	if err := s.laterChange(ctx, tx, c, c.record); err != nil {
		return "", err
	}
	if t == "entity" {
		var other string
		err := tx.QueryRow(ctx, `SELECT id FROM claims WHERE (subject = $1 OR object = $1) AND status <> 'retracted' AND trust = 'own'
			ORDER BY created_ms, id LIMIT 1`, c.record).Scan(&other)
		if err == nil {
			return "", invalid("the trusted fact %s depends on the entity %s: undo or retract that fact first", other, c.record)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE `+columnOf(t)+` SET trust = 'untrusted', updated_ms = $2 WHERE id = $1`, c.record, s.now()); err != nil {
		return "", err
	}
	return s.writeUndo(ctx, tx, c.record, "undo", w, owners, reason, raw(c.after), raw(c.before), c.id)
}
