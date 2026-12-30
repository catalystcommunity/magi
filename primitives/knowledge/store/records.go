package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// withSlashParts is the SQL text of the text expression t, followed by each
// word of t that has a slash, with spaces for the slashes. The english
// parser of PostgreSQL reads "CI/CD" as one token (a file), and a search
// for "ci" does not match it. "CI CD" after it gives the words "ci" and
// "cd". The original text stays, so a URL or a path matches as before.
// The function is in schema.sql, because the describe column of entities
// uses it too.
func withSlashParts(t string) string {
	return `knowledge_slash_parts(` + t + `)`
}

// entitySearch and claimSearch compute search_text in an UPDATE of the
// table (claims with the alias c).
var entitySearch = withSlashParts(`concat_ws(' ', kind, label, array_to_string(aliases, ' '), summary,
	(SELECT string_agg(value, ' ') FROM jsonb_each_text(properties)))`)
var claimSearch = withSlashParts(`concat_ws(' ',
	(SELECT label || ' ' || array_to_string(aliases, ' ') FROM entities WHERE id = c.subject),
	replace(c.relation, '-', ' '),
	(SELECT label || ' ' || array_to_string(aliases, ' ') FROM entities WHERE id = c.object),
	c.value)`)

const entityCols = `e.id, e.kind, e.label, e.aliases, e.summary, e.properties, e.ext_system, e.ext_locator, e.ext_context,
	e.owners, e.readers, e.confidence, e.merged_into, e.trust, e.created_ms, e.updated_ms`
const claimCols = `c.id, c.subject, c.relation, c.object, c.value, c.valid_from_ms, c.valid_to_ms, c.status, c.replaced_by,
	c.confidence, c.authored_by, c.derived_from, c.stale,
	(c.authored_by IS NOT NULL OR EXISTS (SELECT 1 FROM evidence v WHERE v.subject = c.id AND NOT v.retracted AND v.stance = 'supports')),
	c.owners, c.readers, c.trust, c.created_ms, c.updated_ms`
const episodeCols = `p.id, p.kind, p.title, p.summary, p.started_ms, p.ended_ms, p.participants, p.entities, p.refs, p.procedure,
	p.outcome, p.owners, p.readers, p.trust, p.created_ms, p.updated_ms`
const procedureCols = `r.id, r.name, r.goal, r.inputs, r.steps, r.definition, r.revision, r.status, r.entities, r.owners, r.readers,
	r.trust, r.created_ms, r.updated_ms,
	(SELECT coalesce(jsonb_object_agg(o, n), '{}') FROM (SELECT coalesce(outcome, 'unknown') o, count(*) n FROM episodes
		WHERE procedure = r.id AND status = 'current' GROUP BY 1) u)`
const evidenceCols = `v.id, v.subject, v.ref_kind, v.ref, v.ref_title, v.stance, v.note, v.created_ms`

func scanEntity(r pgx.Row) (api.Entity, error) {
	var e api.Entity
	var sys, loc, xctx *string
	err := r.Scan(&e.Id, &e.Kind, &e.Label, &e.Aliases, &e.Summary, &e.Properties, &sys, &loc, &xctx,
		&e.Owners, &e.Readers, &e.Confidence, &e.MergedInto, &e.Trust, &e.CreatedMs, &e.UpdatedMs)
	if sys != nil && loc != nil {
		e.External = &api.ExternalRef{System: *sys, Locator: *loc, Context: xctx}
	}
	if e.Properties == nil {
		e.Properties = map[string]string{}
	}
	return e, notFound(err)
}

func scanClaim(r pgx.Row) (api.Claim, error) {
	var c api.Claim
	err := r.Scan(&c.Id, &c.Subject, &c.Relation, &c.Object, &c.Value, &c.ValidFromMs, &c.ValidToMs, &c.Status, &c.ReplacedBy,
		&c.Confidence, &c.AuthoredBy, &c.DerivedFrom, &c.Stale, &c.Supported, &c.Owners, &c.Readers, &c.Trust, &c.CreatedMs, &c.UpdatedMs)
	return c, notFound(err)
}

func scanEpisode(r pgx.Row) (api.Episode, error) {
	var p api.Episode
	var refs []byte
	err := r.Scan(&p.Id, &p.Kind, &p.Title, &p.Summary, &p.StartedMs, &p.EndedMs, &p.Participants, &p.Entities, &refs, &p.Procedure,
		&p.Outcome, &p.Owners, &p.Readers, &p.Trust, &p.CreatedMs, &p.UpdatedMs)
	p.Refs = []api.Ref{}
	if err == nil {
		err = json.Unmarshal(refs, &p.Refs)
	}
	return p, notFound(err)
}

func scanProcedure(r pgx.Row) (api.Procedure, error) {
	var p api.Procedure
	var uses map[string]uint64
	err := r.Scan(&p.Id, &p.Name, &p.Goal, &p.Inputs, &p.Steps, &p.Definition, &p.Revision, &p.Status, &p.Entities, &p.Owners, &p.Readers,
		&p.Trust, &p.CreatedMs, &p.UpdatedMs, &uses)
	p.Uses = uses
	if p.Uses == nil {
		p.Uses = map[string]uint64{}
	}
	if p.Inputs == nil {
		p.Inputs = map[string]string{}
	}
	return p, notFound(err)
}

func scanEvidence(r pgx.Row) (api.Evidence, error) {
	var v api.Evidence
	err := r.Scan(&v.Id, &v.Subject, &v.Ref.Kind, &v.Ref.Ref, &v.Ref.Title, &v.Stance, &v.Note, &v.CreatedMs)
	return v, notFound(err)
}

// ended sets the status "ended" on current claims whose valid_to_ms is past.
func (s *Store) ended(cs []api.Claim) []api.Claim {
	now := s.now()
	for i, c := range cs {
		if c.Status == "current" && c.ValidToMs != nil && *c.ValidToMs <= now {
			cs[i].Status = "ended"
		}
	}
	return cs
}

func (s *Store) refreshEntity(ctx context.Context, tx querier, id string) error {
	if _, err := tx.Exec(ctx, `UPDATE entities SET search_text = `+entitySearch+` WHERE id = $1`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE claims c SET search_text = `+claimSearch+` WHERE c.subject = $1 OR c.object = $1`, id)
	return err
}

func (s *Store) refreshClaim(ctx context.Context, tx querier, id string) error {
	_, err := tx.Exec(ctx, `UPDATE claims c SET search_text = `+claimSearch+` WHERE c.id = $1`, id)
	return err
}

// Entity returns a visible entity. A merged entity gives the entity that it
// was merged into.
func (s *Store) Entity(ctx context.Context, db querier, w Who, id string) (api.Entity, error) {
	for range 4 {
		args := []any{id}
		e, err := scanEntity(db.QueryRow(ctx, `SELECT `+entityCols+` FROM entities e WHERE e.id = $1 AND e.status IN ('current', 'merged') AND `+access(w, "e", false, &args), args...))
		if err != nil || e.MergedInto == nil {
			return e, err
		}
		id = *e.MergedInto
	}
	return api.Entity{}, ErrNotFound
}

// Entities returns the visible current entities of ids, in no order.
func (s *Store) Entities(ctx context.Context, db querier, w Who, ids []string) ([]api.Entity, error) {
	args := []any{Set(ids)}
	return collect(ctx, db, scanEntity, `SELECT `+entityCols+` FROM entities e WHERE e.id = ANY($1) AND e.status = 'current' AND `+access(w, "e", false, &args), args...)
}

// Claim returns a visible claim that is not retracted.
func (s *Store) Claim(ctx context.Context, db querier, w Who, id string) (api.Claim, error) {
	args := []any{id}
	c, err := scanClaim(db.QueryRow(ctx, `SELECT `+claimCols+` FROM claims c WHERE c.id = $1 AND c.status <> 'retracted' AND `+access(w, "c", false, &args), args...))
	if err == nil {
		c = s.ended([]api.Claim{c})[0]
	}
	return c, err
}

func (s *Store) Episode(ctx context.Context, db querier, w Who, id string) (api.Episode, error) {
	args := []any{id}
	return scanEpisode(db.QueryRow(ctx, `SELECT `+episodeCols+` FROM episodes p WHERE p.id = $1 AND p.status = 'current' AND `+access(w, "p", false, &args), args...))
}

func (s *Store) Procedure(ctx context.Context, db querier, w Who, id string) (api.Procedure, error) {
	args := []any{id}
	return scanProcedure(db.QueryRow(ctx, `SELECT `+procedureCols+` FROM procedures r WHERE r.id = $1 AND NOT r.retracted AND `+access(w, "r", false, &args), args...))
}

func (s *Store) EvidenceRecord(ctx context.Context, db querier, w Who, id string) (api.Evidence, error) {
	args := []any{id}
	return scanEvidence(db.QueryRow(ctx, `SELECT `+evidenceCols+` FROM evidence v WHERE v.id = $1 AND NOT v.retracted AND `+access(w, "v", true, &args),
		args...))
}

// EntityInput is a validated put-entity request.
type EntityInput struct {
	Kind, Label string
	Aliases     []string
	Summary     *string
	Properties  map[string]string
	External    *api.ExternalRef
	Owners      []string
	Readers     []string
	Confidence  *float64
	Utterance   *string
}

// PutEntity returns the entity with the same owners, trust, and external
// reference, or with the same owners, trust, kind, and label or alias
// (ignoring case), and adds the absent fields and the new aliases.
// Otherwise it makes one. A matching entity of kind "thing" takes the new
// kind. The trust must match: a trusted write that took an untrusted
// "Dana" would put the facts of the person on a record that no prompt
// shows, and an untrusted write must not change a trusted record.
func (s *Store) PutEntity(ctx context.Context, w Who, in EntityInput) (api.Entity, error) {
	in.Owners, in.Readers = Set(in.Owners), Set(in.Readers)
	var out api.Entity
	unchanged := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var id string
		var err error
		if x := in.External; x != nil {
			err = tx.QueryRow(ctx, `SELECT id FROM entities WHERE owners = $1 AND ext_system = $2 AND ext_locator = $3 AND status = 'current' AND trust = $4 LIMIT 1 FOR UPDATE`,
				in.Owners, x.System, x.Locator, w.trust()).Scan(&id)
		}
		if id == "" {
			err = tx.QueryRow(ctx, `SELECT id FROM entities WHERE owners = $1 AND (kind = $2 OR kind = 'thing' OR $2 = 'thing') AND status = 'current' AND trust = $4
				AND (lower(label) = lower($3) OR lower($3) = ANY(SELECT lower(a) FROM unnest(aliases) a))
				ORDER BY (kind = $2) DESC, created_ms LIMIT 1 FOR UPDATE`, in.Owners, in.Kind, in.Label, w.trust()).Scan(&id)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now := s.now()
		var props any
		if in.Properties != nil {
			props = in.Properties
		}
		var sys, loc, xctx *string
		if in.External != nil {
			sys, loc, xctx = &in.External.System, &in.External.Locator, in.External.Context
		}
		if id != "" {
			var changed bool
			changed, err = s.editEntity(ctx, tx, w, id, in, props, sys, loc, xctx, now)
			unchanged = !changed
		} else {
			id = NewID("ent_")
			conf := 1.0
			if in.Confidence != nil {
				conf = *in.Confidence
			}
			_, err = tx.Exec(ctx, `INSERT INTO entities (id, kind, label, aliases, summary, properties, ext_system, ext_locator, ext_context, owners, readers, confidence, trust, created_ms, updated_ms)
				VALUES ($1, $2, $3, $4, coalesce($5, ''), coalesce($6::jsonb, '{}'), $7, $8, $9, $10, $11, $12, $14, $13, $13)`,
				id, in.Kind, in.Label, Set(in.Aliases), in.Summary, props, sys, loc, xctx, in.Owners, in.Readers, conf, now, w.trust())
			if err == nil {
				_, _, err = s.change(ctx, tx, id, "create", w, in.Owners, nil, in.Utterance, nil, created(w, map[string]any{"kind": in.Kind, "label": in.Label}))
			}
			if err == nil && in.Utterance != nil {
				_, err = s.addEvidence(ctx, tx, id, in.Owners, api.Ref{Kind: "utterance", Ref: *in.Utterance}, "supports", nil)
			}
		}
		if err != nil {
			return err
		}
		if err := s.refreshEntity(ctx, tx, id); err != nil {
			return err
		}
		out, err = s.Entity(ctx, tx, Who{All: true}, id)
		return err
	})
	if err == nil && unchanged {
		out.Unchanged = &unchanged
	}
	return out, notFound(err)
}

// created is the after of a create: an untrusted record says so in the
// history.
func created(w Who, after map[string]any) map[string]any {
	if w.Untrusted {
		after["trust"] = TrustUntrusted
	}
	return after
}

// entityFields are the fields of an entity that a put can change in place.
const entityFields = `kind, aliases, summary, properties, ext_system, ext_locator, ext_context, readers`

func scanEntityFields(r pgx.Row) (map[string]any, error) {
	var kind, summary string
	var aliases, readers []string
	var props map[string]string
	var sys, loc, xctx *string
	if err := r.Scan(&kind, &aliases, &summary, &props, &sys, &loc, &xctx, &readers); err != nil {
		return nil, err
	}
	var ext map[string]any
	if sys != nil {
		ext = map[string]any{"system": sys, "locator": loc, "context": xctx}
	}
	return map[string]any{"kind": kind, "aliases": Set(aliases), "summary": summary, "properties": props, "external": ext, "readers": Set(readers)}, nil
}

// editEntity adds the new aliases, readers, and absent fields of in to
// entity id. It writes an "edit" row to the history only when a field
// changed, so that the same put again leaves no trace. It reports whether
// a field changed.
func (s *Store) editEntity(ctx context.Context, tx pgx.Tx, w Who, id string, in EntityInput, props any, sys, loc, xctx *string, now uint64) (bool, error) {
	before, err := scanEntityFields(tx.QueryRow(ctx, `SELECT `+entityFields+` FROM entities WHERE id = $1`, id))
	if err != nil {
		return false, err
	}
	after, err := scanEntityFields(tx.QueryRow(ctx, `UPDATE entities SET
		kind = CASE WHEN kind = 'thing' THEN $2 ELSE kind END,
		aliases = ARRAY(SELECT DISTINCT a FROM unnest(aliases || $3::text[]) a WHERE lower(a) <> lower(label) ORDER BY a),
		summary = CASE WHEN summary = '' THEN coalesce($4, '') ELSE summary END,
		properties = coalesce($5::jsonb, '{}') || properties,
		ext_system = coalesce(ext_system, $6), ext_locator = coalesce(ext_locator, $7), ext_context = coalesce(ext_context, $8),
		readers = ARRAY(SELECT DISTINCT r FROM unnest(readers || $9::text[]) r ORDER BY r)
		WHERE id = $1 RETURNING `+entityFields, id, in.Kind, nonNil(in.Aliases), in.Summary, props, sys, loc, xctx, in.Readers))
	if err != nil {
		return false, err
	}
	b, a := edits(before, after)
	if len(a) == 0 {
		return false, nil
	}
	var owners []string
	if err := tx.QueryRow(ctx, `UPDATE entities SET updated_ms = $2 WHERE id = $1 RETURNING owners`, id, now).Scan(&owners); err != nil {
		return false, err
	}
	_, _, err = s.change(ctx, tx, id, "edit", w, owners, nil, in.Utterance, b, a)
	return true, err
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// Self returns the trusted entity of kind person with the alias "me" that
// only subject owns, and makes it when there is none. An untrusted entity
// with the alias "me" is not the self: else a page could be the person.
func (s *Store) Self(ctx context.Context, w Who, subject, label string) (api.Entity, error) {
	var id string
	err := s.DB.QueryRow(ctx, `SELECT id FROM entities WHERE owners = ARRAY[$1] AND kind = 'person' AND 'me' = ANY(aliases) AND status = 'current' AND trust = 'own'
		ORDER BY created_ms LIMIT 1`, subject).Scan(&id)
	if err == nil {
		return s.Entity(ctx, s.DB, Who{All: true}, id)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return api.Entity{}, err
	}
	if w.Untrusted {
		return api.Entity{}, invalid("an untrusted write cannot make the self of %s", subject)
	}
	if label == "" {
		label = strings.TrimPrefix(subject, "user:")
	}
	id = NewID("ent_")
	now := s.now()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO entities (id, kind, label, aliases, owners, confidence, created_ms, updated_ms)
			VALUES ($1, 'person', $2, ARRAY['me', 'myself'], ARRAY[$3], 1, $4, $4)`, id, label, subject, now); err != nil {
			return err
		}
		if _, _, err := s.change(ctx, tx, id, "create", w, []string{subject}, nil, nil, nil, map[string]any{"kind": "person", "label": label, "self": true}); err != nil {
			return err
		}
		return s.refreshEntity(ctx, tx, id)
	})
	if err != nil {
		return api.Entity{}, err
	}
	return s.Entity(ctx, s.DB, Who{All: true}, id)
}

// ClaimInput is a validated assert-claim request. Subject and Object are
// visible entities.
type ClaimInput struct {
	Subject, Relation  string
	Object, Value      *string
	ValidFrom, ValidTo *uint64
	Confidence         *float64
	AuthoredBy         *string
	DerivedFrom        []string
	Evidence           []api.Ref
	Owners, Readers    []string
	Utterance          *string
}

// Assert returns the current claim with the same owners, trust, subject,
// relation, and object or value (ignoring case), with the new evidence.
// Otherwise it makes one. A person who says a fact that is there as an
// untrusted claim gets a trusted claim: the untrusted one does not change.
// The answer has Unchanged when the claim was there and the request added
// no evidence.
func (s *Store) Assert(ctx context.Context, w Who, in ClaimInput) (api.Claim, error) {
	in.Owners, in.Readers = Set(in.Owners), Set(in.Readers)
	var id string
	changed := false
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if !w.Untrusted {
			if err := trustedEntities(ctx, tx, &in.Subject, in.Object); err != nil {
				return err
			}
		}
		err := tx.QueryRow(ctx, `SELECT id FROM claims WHERE owners = $1 AND subject = $2 AND relation = $3 AND status = 'current' AND trust = $6
			AND (object = $4 OR lower(value) = lower($5)) LIMIT 1 FOR UPDATE`, in.Owners, in.Subject, in.Relation, in.Object, in.Value, w.trust()).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if id == "" {
			changed = true
			id = NewID("clm_")
			conf := 1.0
			if in.Confidence != nil {
				conf = *in.Confidence
			}
			now := s.now()
			if _, err := tx.Exec(ctx, `INSERT INTO claims (id, subject, relation, object, value, valid_from_ms, valid_to_ms, confidence, authored_by, derived_from, owners, readers, trust, created_ms, updated_ms)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $14, $13, $13)`,
				id, in.Subject, in.Relation, in.Object, in.Value, in.ValidFrom, in.ValidTo, conf, in.AuthoredBy, Set(in.DerivedFrom), in.Owners, in.Readers, now, w.trust()); err != nil {
				return err
			}
			after := created(w, map[string]any{"subject": in.Subject, "relation": in.Relation, "object": in.Object, "value": in.Value})
			if _, _, err := s.change(ctx, tx, id, "create", w, in.Owners, nil, in.Utterance, nil, after); err != nil {
				return err
			}
			if err := s.refreshClaim(ctx, tx, id); err != nil {
				return err
			}
		}
		refs := in.Evidence
		if in.Utterance != nil {
			refs = append(refs, api.Ref{Kind: "utterance", Ref: *in.Utterance})
		}
		for _, r := range refs {
			added, err := s.addEvidence(ctx, tx, id, in.Owners, r, "supports", nil)
			if err != nil {
				return err
			}
			changed = changed || added
		}
		return nil
	})
	if err != nil {
		return api.Claim{}, notFound(err)
	}
	c, err := s.Claim(ctx, s.DB, Who{All: true}, id)
	if err == nil && !changed {
		c.Unchanged = ptrTo(true)
	}
	return c, err
}

func ptrTo[T any](v T) *T { return &v }

// trustedEntities refuses an untrusted entity in ids (nil is no entity):
// a trusted fact on an untrusted thing is in no prompt.
func trustedEntities(ctx context.Context, db querier, ids ...*string) error {
	var want []string
	for _, id := range ids {
		if id != nil {
			want = append(want, *id)
		}
	}
	var id string
	err := db.QueryRow(ctx, `SELECT id FROM entities WHERE id = ANY($1) AND trust <> 'own' ORDER BY id LIMIT 1`, nonNil(want)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return invalid("the entity %s is untrusted: a trusted fact needs a trusted subject and object; the person can promote the entity", id)
}

// addEvidence adds or changes evidence, and reports whether a row changed:
// the same evidence again changes nothing.
func (s *Store) addEvidence(ctx context.Context, tx querier, subject string, owners []string, r api.Ref, stance string, note *string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO evidence (id, subject, ref_kind, ref, ref_title, stance, note, owners, created_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (subject, ref_kind, ref) DO UPDATE SET stance = $6, note = coalesce($7, evidence.note), retracted = false
		WHERE (evidence.stance, evidence.note, evidence.retracted) IS DISTINCT FROM ($6::text, coalesce($7::text, evidence.note), false)`,
		NewID("evd_"), subject, r.Kind, r.Ref, r.Title, stance, note, owners, s.now())
	return err == nil && tag.RowsAffected() > 0, err
}

// LinkEvidence adds or changes evidence of a record that w owns. New
// evidence writes a "create" row to the history, and a change of existing
// evidence an "edit" row. The same link again writes no row.
func (s *Store) LinkEvidence(ctx context.Context, w Who, subject string, r api.Ref, stance string, note *string) (api.Evidence, error) {
	var out api.Evidence
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		owners, _, gone, err := s.ownersOf(ctx, tx, subject)
		if err != nil || gone || !w.owns(owners) {
			return ErrNotFound
		}
		trust, err := s.trustOf(ctx, tx, subject)
		if err != nil {
			return err
		}
		if err := w.mayChange(subject, trust); err != nil {
			return err
		}
		fields := func() (map[string]any, error) {
			var st string
			var n *string
			var retracted bool
			err := tx.QueryRow(ctx, `SELECT stance, note, retracted FROM evidence WHERE subject = $1 AND ref_kind = $2 AND ref = $3 FOR UPDATE`,
				subject, r.Kind, r.Ref).Scan(&st, &n, &retracted)
			if err != nil {
				return nil, err
			}
			return map[string]any{"stance": st, "note": n, "retracted": retracted}, nil
		}
		before, err := fields()
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := s.addEvidence(ctx, tx, subject, owners, r, stance, note); err != nil {
			return err
		}
		if out, err = scanEvidence(tx.QueryRow(ctx, `SELECT `+evidenceCols+` FROM evidence v WHERE subject = $1 AND ref_kind = $2 AND ref = $3`,
			subject, r.Kind, r.Ref)); err != nil {
			return err
		}
		if before == nil {
			_, _, err = s.change(ctx, tx, out.Id, "create", w, owners, nil, nil, nil,
				map[string]any{"subject": subject, "ref": r, "stance": stance, "note": note})
			return err
		}
		after, err := fields()
		if err != nil {
			return err
		}
		if b, a := edits(before, after); len(a) > 0 {
			_, _, err = s.change(ctx, tx, out.Id, "edit", w, owners, nil, nil, b, a)
		}
		return err
	})
	return out, notFound(err)
}

// EpisodeInput is a validated record-episode request. With ID, the episode
// is changed: the given fields replace the stored ones, and lists are
// added. With Key, a new episode is recorded one time: a second request
// with the key gives the first episode.
type EpisodeInput struct {
	ID, Key                string
	Kind, Title            string
	Summary                *string
	Started, Ended         *uint64
	Participants, Entities []string
	Refs                   []api.Ref
	Procedure, Outcome     *string
	Owners, Readers        []string
}

func (s *Store) RecordEpisode(ctx context.Context, w Who, in EpisodeInput) (api.Episode, error) {
	in.Owners, in.Readers = Set(in.Owners), Set(in.Readers)
	refs := in.Refs
	if refs == nil {
		refs = []api.Ref{}
	}
	rb, _ := json.Marshal(refs)
	now := s.now()
	id := in.ID
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if id != "" {
			return s.editEpisode(ctx, tx, w, id, in, rb, now)
		}
		if in.Key != "" {
			// A caller that stopped before it got the answer sends the
			// request again. The second request records nothing.
			args := []any{in.Key}
			err := tx.QueryRow(ctx, `SELECT p.id FROM episodes p WHERE p.key = $1 AND p.status = 'current' AND `+access(w, "p", false, &args), args...).Scan(&id)
			if err == nil {
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		id = NewID("epi_")
		started := now
		if in.Started != nil {
			started = *in.Started
		}
		summary := ""
		if in.Summary != nil {
			summary = *in.Summary
		}
		if _, err := tx.Exec(ctx, `INSERT INTO episodes (id, kind, title, summary, started_ms, ended_ms, participants, entities, refs, procedure, outcome, owners, readers, created_ms, updated_ms, search_text, key, trust)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14, concat_ws(' ', $2::text, $3::text, $4::text), nullif($15, ''), $16)`,
			id, in.Kind, in.Title, summary, started, in.Ended, Set(in.Participants), Set(in.Entities), rb, in.Procedure, in.Outcome, in.Owners, in.Readers, now, in.Key, w.trust()); err != nil {
			return err
		}
		_, _, err := s.change(ctx, tx, id, "create", w, in.Owners, nil, nil, nil, created(w, map[string]any{"kind": in.Kind, "title": in.Title}))
		return err
	})
	if err != nil {
		return api.Episode{}, notFound(err)
	}
	return s.Episode(ctx, s.DB, Who{All: true}, id)
}

// episodeFields are the fields of an episode that record-episode with an
// id can change.
const episodeFields = `title, summary, ended_ms, outcome, procedure, participants, entities, refs`

func scanEpisodeFields(r pgx.Row) (map[string]any, []string, error) {
	var title, summary string
	var ended *uint64
	var outcome, procedure *string
	var participants, entities, owners []string
	var refs []byte
	if err := r.Scan(&title, &summary, &ended, &outcome, &procedure, &participants, &entities, &refs, &owners); err != nil {
		return nil, nil, err
	}
	rs := []api.Ref{}
	if err := json.Unmarshal(refs, &rs); err != nil {
		return nil, nil, err
	}
	return map[string]any{"title": title, "summary": summary, "ended_ms": ended, "outcome": outcome, "procedure": procedure,
		"participants": Set(participants), "entities": Set(entities), "refs": rs}, owners, nil
}

// editEpisode changes episode id: the given fields replace the stored
// ones, and the lists take the new items. It writes an "edit" row to the
// history only when a field changed.
func (s *Store) editEpisode(ctx context.Context, tx pgx.Tx, w Who, id string, in EpisodeInput, refs []byte, now uint64) error {
	args := []any{id}
	before, owners, err := scanEpisodeFields(tx.QueryRow(ctx, `SELECT `+episodeFields+`, owners FROM episodes p
		WHERE id = $1 AND status = 'current' AND `+access(w, "p", true, &args)+` FOR UPDATE`, args...))
	if err != nil {
		return notFound(err)
	}
	// The episode keeps its trust: an edit never makes it more trusted.
	trust, err := s.trustOf(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := w.mayChange(id, trust); err != nil {
		return err
	}
	// A ref that the episode has is not added again: a second request with
	// the same refs changes nothing.
	after, _, err := scanEpisodeFields(tx.QueryRow(ctx, `UPDATE episodes SET title = coalesce(nullif($2::text, ''), title), summary = coalesce($3::text, summary),
		ended_ms = coalesce($4, ended_ms), outcome = coalesce($5, outcome), procedure = coalesce($6, procedure),
		participants = ARRAY(SELECT DISTINCT x FROM unnest(participants || $7::text[]) x ORDER BY x),
		entities = ARRAY(SELECT DISTINCT x FROM unnest(entities || $8::text[]) x ORDER BY x),
		refs = refs || (SELECT coalesce(jsonb_agg(r ORDER BY n), '[]') FROM jsonb_array_elements($9::jsonb) WITH ORDINALITY x(r, n)
			WHERE NOT refs @> jsonb_build_array(r)),
		search_text = concat_ws(' ', kind, coalesce(nullif($2, ''), title), coalesce($3, summary))
		WHERE id = $1 RETURNING `+episodeFields+`, owners`,
		id, in.Title, in.Summary, in.Ended, in.Outcome, in.Procedure, nonNil(in.Participants), nonNil(in.Entities), refs))
	if err != nil {
		return err
	}
	b, a := edits(before, after)
	if len(a) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE episodes SET updated_ms = $2 WHERE id = $1`, id, now); err != nil {
		return err
	}
	_, _, err = s.change(ctx, tx, id, "edit", w, owners, nil, nil, b, a)
	return err
}

// ProcedureInput is a validated put-procedure request.
type ProcedureInput struct {
	Name, Goal, Steps string
	Inputs            map[string]string
	Definition        *string
	Status            string
	Entities          []string
	Owners, Readers   []string
	Reason            *string
}

// PutProcedure adds the next revision of the procedure with the same name
// and owners.
func (s *Store) PutProcedure(ctx context.Context, w Who, in ProcedureInput) (api.Procedure, error) {
	in.Owners, in.Readers = Set(in.Owners), Set(in.Readers)
	id, now := NewID("prc_"), s.now()
	inputs := in.Inputs
	if inputs == nil {
		inputs = map[string]string{}
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, in.Name); err != nil {
			return err
		}
		var rev uint64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(revision), 0) + 1 FROM procedures WHERE name = $1 AND owners = $2`, in.Name, in.Owners).Scan(&rev); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO procedures (id, name, goal, inputs, steps, definition, revision, status, entities, owners, readers, created_ms, updated_ms, search_text, trust)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12, concat_ws(' ', replace($2::text, '-', ' '), $3::text, $5::text), $13)`,
			id, in.Name, in.Goal, inputs, in.Steps, in.Definition, rev, in.Status, Set(in.Entities), in.Owners, in.Readers, now, w.trust()); err != nil {
			return err
		}
		_, _, err := s.change(ctx, tx, id, "create", w, in.Owners, in.Reason, nil, nil, created(w, map[string]any{"name": in.Name, "revision": rev}))
		return err
	})
	if err != nil {
		return api.Procedure{}, notFound(err)
	}
	return s.Procedure(ctx, s.DB, Who{All: true}, id)
}

// PutGroup makes a group, or changes one that w owns. A new group writes a
// "create" row to the history, and a change of a group an "edit" row: the
// members of a group decide who reads the records of the group.
func (s *Store) PutGroup(ctx context.Context, w Who, id, label string, members, owners []string) (api.Group, error) {
	var g api.Group
	members, owners = Set(members), Set(owners)
	if w.Untrusted {
		// The members of a group decide who reads its records.
		return g, invalid("an untrusted write cannot change a group")
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var cur api.Group
		err := tx.QueryRow(ctx, `SELECT label, members, owners FROM groups WHERE id = $1 FOR UPDATE`, id).Scan(&cur.Label, &cur.Members, &cur.Owners)
		found := err == nil
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		case !w.All && !slices.Contains(cur.Owners, w.Subject):
			return ErrNotFound
		}
		after := map[string]any{"label": label, "members": members, "owners": owners}
		op, before := "create", map[string]any(nil)
		if found {
			op = "edit"
			before, after = edits(map[string]any{"label": cur.Label, "members": Set(cur.Members), "owners": Set(cur.Owners)}, after)
			if len(after) == 0 {
				return tx.QueryRow(ctx, `SELECT id, label, members, owners, updated_ms FROM groups WHERE id = $1`, id).
					Scan(&g.Id, &g.Label, &g.Members, &g.Owners, &g.UpdatedMs)
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO groups (id, label, members, owners, updated_ms) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO UPDATE SET label = $2, members = $3, owners = $4, updated_ms = $5
			RETURNING id, label, members, owners, updated_ms`, id, label, members, owners, s.now()).
			Scan(&g.Id, &g.Label, &g.Members, &g.Owners, &g.UpdatedMs); err != nil {
			return err
		}
		// An owner that the change removes still reads the history of it.
		var b any
		if before != nil {
			b = before
		}
		_, _, err = s.change(ctx, tx, id, op, w, Set(slices.Concat(owners, cur.Owners)), nil, nil, b, after)
		return err
	})
	return g, notFound(err)
}

// Group gives the group id to its owners and its members (also through a
// group). With all, it gives each group.
func (s *Store) Group(ctx context.Context, w Who, id string, all bool) (api.Group, error) {
	var g api.Group
	err := s.DB.QueryRow(ctx, `SELECT id, label, members, owners, updated_ms FROM groups WHERE id = $1 AND ($2 OR owners && $3 OR members && $3)`,
		id, all || w.All, w.Principals).Scan(&g.Id, &g.Label, &g.Members, &g.Owners, &g.UpdatedMs)
	return g, notFound(err)
}

func scanDispute(r pgx.Row) (api.Dispute, error) {
	var d api.Dispute
	err := r.Scan(&d.Id, &d.Record, &d.By, &d.Reason, &d.Proposed, &d.State, &d.Resolution, &d.Owners, &d.CreatedMs, &d.UpdatedMs)
	return d, notFound(err)
}

const disputeCols = `d.id, d.record, d.by_subject, d.reason, d.proposed, d.state, d.resolution, d.owners, d.created_ms, d.updated_ms`

// Dispute records that w does not agree with a record that w can read.
func (s *Store) Dispute(ctx context.Context, w Who, record, reason string, proposed *string) (api.Dispute, error) {
	if w.Untrusted {
		// The prompt of each reader shows the reason, and a dispute has no
		// trust: text of others must not get into a prompt this way.
		return api.Dispute{}, invalid("an untrusted write cannot dispute a record: each reader sees the reason")
	}
	owners, readers, gone, err := s.ownersOf(ctx, s.DB, record)
	if err != nil || gone || !w.reads(owners, readers) {
		return api.Dispute{}, ErrNotFound
	}
	now := s.now()
	var d api.Dispute
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		d, err = scanDispute(tx.QueryRow(ctx, `INSERT INTO disputes AS d (id, record, by_subject, reason, proposed, state, owners, created_ms, updated_ms)
			VALUES ($1, $2, $3, $4, $5, 'open', $6, $7, $7) RETURNING `+disputeCols, NewID("dsp_"), record, w.Subject, reason, proposed, owners, now))
		if err != nil {
			return err
		}
		_, _, err = s.change(ctx, tx, record, "dispute", w, owners, &reason, nil, nil, map[string]any{"dispute": d.Id, "proposed": proposed})
		return err
	})
	return d, err
}

// ResolveDispute closes an open dispute of a record that w owns.
func (s *Store) ResolveDispute(ctx context.Context, w Who, id string, accept bool, resolution *string) (api.Dispute, error) {
	state := map[bool]string{true: "accepted", false: "rejected"}[accept]
	args := []any{id, state, resolution, s.now()}
	return scanDispute(s.DB.QueryRow(ctx, `UPDATE disputes d SET state = $2, resolution = $3, updated_ms = $4
		WHERE id = $1 AND state = 'open' AND `+access(w, "d", true, &args)+` RETURNING `+disputeCols, args...))
}

// OpenDisputes gives the open disputes of the records ids that w can read,
// the oldest first. Each reader of a record sees them, also the disputes of
// other readers: the owner decided on 2026-12-30 that a reader can treat a
// disputed record as suspect. One query serves all the lines of a prompt
// context.
func (s *Store) OpenDisputes(ctx context.Context, w Who, ids []string) ([]api.Dispute, error) {
	args := []any{ids}
	readable := func(table, t, live string) string {
		return `SELECT 1 FROM ` + table + ` ` + t + ` WHERE ` + t + `.id = d.record AND ` + live + ` AND ` + access(w, t, false, &args)
	}
	return collect(ctx, s.DB, scanDispute, `SELECT `+disputeCols+` FROM disputes d WHERE d.record = ANY($1) AND d.state = 'open' AND EXISTS (`+
		readable("claims", "c", "c.status <> 'retracted'")+` UNION ALL `+readable("entities", "e", "e.status <> 'retracted'")+
		` UNION ALL `+readable("episodes", "p", "p.status <> 'retracted'")+` UNION ALL `+readable("procedures", "r", "NOT r.retracted")+
		`) ORDER BY d.created_ms, d.id`, args...)
}

// Disputes returns the disputes of records that w owns, and those that w made.
func (s *Store) Disputes(ctx context.Context, w Who, state string) ([]api.Dispute, error) {
	args := []any{state, w.Subject}
	return collect(ctx, s.DB, scanDispute, `SELECT `+disputeCols+` FROM disputes d WHERE ($1 = '' OR state = $1)
		AND (by_subject = $2 OR `+access(w, "d", true, &args)+`) ORDER BY created_ms DESC LIMIT 200`, args...)
}
