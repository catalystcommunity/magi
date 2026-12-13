package store

import (
	"context"
	"encoding/json"
	"errors"

	api "github.com/catalystcommunity/magi/primitives/conversation/api"
	"github.com/jackc/pgx/v5"
)

// Devices and notices. The service checks the person; these tables have
// no row-level security.

// NoticeKey is the NOTIFY payload (on Channel) for a new or changed notice
// of person.
func NoticeKey(person string) string { return "notice:" + person }

const devCols = "person, id, kind, name, can, active, hands_free, seen_ms, created_ms, app_version, app_build, update_error, health"

// reportDays is how long the reports of a device are kept.
const reportDays = 14

func scanDevice(r pgx.Row) (api.Device, error) {
	var d api.Device
	var seen, created, build int64
	var version, failure string
	var health []byte
	err := r.Scan(&d.Person, &d.Id, &d.Kind, &d.Name, &d.Can, &d.Active, &d.HandsFree, &seen, &created, &version, &build, &failure, &health)
	if len(health) > 0 {
		var h api.DeviceHealth
		if json.Unmarshal(health, &h) == nil {
			d.Health = &h
		}
	}
	d.SeenMs, d.CreatedMs = uint64(seen), uint64(created)
	if version != "" {
		d.AppVersion = &version
	}
	if build > 0 {
		b := uint64(build)
		d.AppBuild = &b
	}
	if failure != "" {
		d.UpdateError = &failure
	}
	if d.Can == nil {
		d.Can = []string{}
	}
	return d, err
}

// PutDevice adds the device or updates it; created_ms stays. A nil
// version field keeps the value of a device that is there: a client that
// does not send its version does not remove it. With d.Health, the
// device gets that report, and the report is also kept with the time
// d.SeenMs for reportDays days.
func (db *DB) PutDevice(ctx context.Context, d api.Device) (api.Device, error) {
	if d.Can == nil {
		d.Can = []string{}
	}
	var build *int64
	if d.AppBuild != nil {
		b := int64(*d.AppBuild)
		build = &b
	}
	var health []byte
	if d.Health != nil {
		var err error
		if health, err = json.Marshal(d.Health); err != nil {
			return api.Device{}, err
		}
	}
	var out api.Device
	err := pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		var err error
		out, err = one(scanDevice(tx.QueryRow(ctx, `INSERT INTO devices (`+devCols+`)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, COALESCE($9, ''), COALESCE($10, 0), COALESCE($11, ''), $12)
ON CONFLICT (person, id) DO UPDATE SET kind = EXCLUDED.kind, name = EXCLUDED.name, can = EXCLUDED.can,
  active = EXCLUDED.active, hands_free = EXCLUDED.hands_free, seen_ms = EXCLUDED.seen_ms,
  app_version = COALESCE($9, devices.app_version), app_build = COALESCE($10, devices.app_build),
  update_error = COALESCE($11, devices.update_error), health = COALESCE($12, devices.health)
RETURNING `+devCols, d.Person, d.Id, d.Kind, d.Name, d.Can, d.Active, d.HandsFree, int64(d.SeenMs), d.AppVersion, build, d.UpdateError, health)))
		if err != nil || health == nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO device_reports (person, device, at_ms, health) VALUES ($1, $2, $3, $4)
ON CONFLICT (person, device, at_ms) DO UPDATE SET health = EXCLUDED.health`, d.Person, d.Id, int64(d.SeenMs), health); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM device_reports WHERE person = $1 AND device = $2 AND at_ms < $3`,
			d.Person, d.Id, int64(d.SeenMs)-reportDays*24*3600*1000)
		return err
	})
	return out, err
}

// DeviceReports returns the newest limit reports of a device with at_ms
// of since or later, oldest first.
func (db *DB) DeviceReports(ctx context.Context, person, device string, since uint64, limit int) ([]api.DeviceReport, error) {
	rows, err := db.pool.Query(ctx, `SELECT at_ms, health FROM (
  SELECT at_ms, health FROM device_reports WHERE person = $1 AND device = $2 AND at_ms >= $3 ORDER BY at_ms DESC LIMIT $4
) r ORDER BY at_ms`, person, device, int64(since), limit)
	return many(rows, err, func(r pgx.Row) (api.DeviceReport, error) {
		var rep api.DeviceReport
		var at int64
		var health []byte
		if err := r.Scan(&at, &health); err != nil {
			return rep, err
		}
		rep.AtMs = uint64(at)
		return rep, json.Unmarshal(health, &rep.Health)
	})
}

// TouchDevice sets seen_ms of a device that waits for notices.
func (db *DB) TouchDevice(ctx context.Context, person, id string, ms uint64) error {
	_, err := db.pool.Exec(ctx, `UPDATE devices SET seen_ms = GREATEST(seen_ms, $3) WHERE person = $1 AND id = $2`, person, id, int64(ms))
	return err
}

func (db *DB) GetDevice(ctx context.Context, person, id string) (api.Device, error) {
	return one(scanDevice(db.pool.QueryRow(ctx, `SELECT `+devCols+` FROM devices WHERE person = $1 AND id = $2`, person, id)))
}

func (db *DB) ListDevices(ctx context.Context, person string) ([]api.Device, error) {
	rows, err := db.pool.Query(ctx, `SELECT `+devCols+` FROM devices WHERE person = $1 ORDER BY seen_ms DESC, id`, person)
	return many(rows, err, scanDevice)
}

// AllDevices returns the devices of all people.
func (db *DB) AllDevices(ctx context.Context) ([]api.Device, error) {
	rows, err := db.pool.Query(ctx, `SELECT `+devCols+` FROM devices ORDER BY person, seen_ms DESC, id`)
	return many(rows, err, scanDevice)
}

// RemoveDevice removes the device and its reports.
func (db *DB) RemoveDevice(ctx context.Context, person, id string) (api.Device, error) {
	d, err := one(scanDevice(db.pool.QueryRow(ctx, `DELETE FROM devices WHERE person = $1 AND id = $2 RETURNING `+devCols, person, id)))
	if err != nil {
		return d, err
	}
	_, err = db.pool.Exec(ctx, `DELETE FROM device_reports WHERE person = $1 AND device = $2`, person, id)
	return d, err
}

const noticeCols = "id, person, persona, stream, utterance, title, text, urgency, device, created_ms, acked_ms, acked_by, deliver_after_ms"

func scanNotice(r pgx.Row) (api.Notice, error) {
	var n api.Notice
	var created, after int64
	var acked *int64
	err := r.Scan(&n.Id, &n.Person, &n.Persona, &n.Stream, &n.Utterance, &n.Title, &n.Text, &n.Urgency, &n.Device, &created, &acked, &n.AckedBy, &after)
	n.CreatedMs = uint64(created)
	if acked != nil {
		n.AckedMs = ptr(uint64(*acked))
	}
	if after > 0 {
		n.DeliverAfterMs = ptr(uint64(after))
	}
	n.Deliveries = []api.NoticeDelivery{}
	return n, err
}

// deliveries fills the deliveries of the notices.
func (db *DB) deliveries(ctx context.Context, ns []api.Notice) ([]api.Notice, error) {
	if len(ns) == 0 {
		return ns, nil
	}
	ids := make([]string, len(ns))
	at := map[string]int{}
	for i, n := range ns {
		ids[i], at[n.Id] = n.Id, i
	}
	rows, err := db.pool.Query(ctx, `SELECT notice, device, how, at_ms FROM notice_deliveries WHERE notice = ANY($1) ORDER BY at_ms, device`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var d api.NoticeDelivery
		var ms int64
		if err := rows.Scan(&id, &d.Device, &d.How, &ms); err != nil {
			return nil, err
		}
		d.AtMs = uint64(ms)
		ns[at[id]].Deliveries = append(ns[at[id]].Deliveries, d)
	}
	return ns, rows.Err()
}

func (db *DB) PutNotice(ctx context.Context, n api.Notice) (api.Notice, error) {
	err := pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO notices (`+noticeCols+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULL, NULL, $11)`,
			n.Id, n.Person, n.Persona, n.Stream, n.Utterance, n.Title, n.Text, n.Urgency, n.Device, int64(n.CreatedMs), int64(deref(n.DeliverAfterMs))); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, Channel, NoticeKey(n.Person))
		return err
	})
	n.Deliveries = []api.NoticeDelivery{}
	return n, err
}

func (db *DB) GetNotice(ctx context.Context, id string) (api.Notice, error) {
	n, err := one(scanNotice(db.pool.QueryRow(ctx, `SELECT `+noticeCols+` FROM notices WHERE id = $1`, id)))
	if err != nil {
		return n, err
	}
	ns, err := db.deliveries(ctx, []api.Notice{n})
	if err != nil {
		return n, err
	}
	return ns[0], nil
}

// PendingNotices returns the open notices of person since sinceMs for
// device (or for all devices) that the device did not get yet, oldest
// first. A notice that the attention settings hold is not pending before
// its time, and its 24 hours start at that time.
func (db *DB) PendingNotices(ctx context.Context, person, device string, sinceMs, nowMs uint64) ([]api.Notice, error) {
	rows, err := db.pool.Query(ctx, `SELECT `+noticeCols+` FROM notices n
WHERE person = $1 AND acked_ms IS NULL AND GREATEST(created_ms, deliver_after_ms) >= $3 AND deliver_after_ms <= $4
  AND (device IS NULL OR device = $2)
  AND NOT EXISTS (SELECT 1 FROM notice_deliveries d WHERE d.notice = n.id AND d.device = $2)
ORDER BY created_ms, id LIMIT 50`, person, device, int64(sinceMs), int64(nowMs))
	ns, err := many(rows, err, scanNotice)
	if err != nil {
		return nil, err
	}
	return db.deliveries(ctx, ns)
}

// ListNotices returns notices of person, newest first. persona, when it is
// not "", gives only the notices of that persona (or of the system feed).
func (db *DB) ListNotices(ctx context.Context, person, persona string, open bool, limit int) ([]api.Notice, error) {
	rows, err := db.pool.Query(ctx, `SELECT `+noticeCols+` FROM notices WHERE person = $1 AND (NOT $2 OR acked_ms IS NULL)
AND ($4 = '' OR persona = $4) ORDER BY created_ms DESC, id LIMIT $3`, person, open, limit, persona)
	ns, err := many(rows, err, scanNotice)
	if err != nil {
		return nil, err
	}
	return db.deliveries(ctx, ns)
}

// DeliverNotice records that device got the notice. A second delivery to
// the same device keeps the first.
func (db *DB) DeliverNotice(ctx context.Context, id, device, how string, ms uint64) error {
	_, err := db.pool.Exec(ctx, `INSERT INTO notice_deliveries (notice, device, how, at_ms) VALUES ($1, $2, $3, $4)
ON CONFLICT (notice, device) DO NOTHING`, id, device, how, int64(ms))
	return err
}

// AckNotice closes a notice and wakes the devices of the person, so that
// they remove it.
func (db *DB) AckNotice(ctx context.Context, n api.Notice, by string, ms uint64) error {
	return pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE notices SET acked_ms = $2, acked_by = $3 WHERE id = $1 AND acked_ms IS NULL`, n.Id, int64(ms), by); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, Channel, NoticeKey(n.Person))
		return err
	})
}

// ClosedNotices returns the ids of notices of person that device got and
// that were acknowledged after ms.
func (db *DB) ClosedNotices(ctx context.Context, person, device string, ms uint64) ([]string, error) {
	rows, err := db.pool.Query(ctx, `SELECT n.id FROM notices n JOIN notice_deliveries d ON d.notice = n.id AND d.device = $2
WHERE n.person = $1 AND n.acked_ms > $3 ORDER BY n.acked_ms LIMIT 100`, person, device, int64(ms))
	return many(rows, err, func(r pgx.Row) (string, error) {
		var id string
		return id, r.Scan(&id)
	})
}

// GetAttention returns the attention settings of person. A person with
// no settings has no quiet mode and no hours.
func (db *DB) GetAttention(ctx context.Context, person string) (api.Attention, error) {
	a := api.Attention{Person: person, Zone: "UTC", Hours: []api.AttentionHours{}}
	var quiet, updated int64
	var hours []byte
	err := db.pool.QueryRow(ctx, `SELECT quiet_until_ms, zone, hours, updated_ms FROM attention WHERE person = $1`, person).Scan(&quiet, &a.Zone, &hours, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	if quiet > 0 {
		a.QuietUntilMs = ptr(uint64(quiet))
	}
	a.UpdatedMs = uint64(updated)
	if err := json.Unmarshal(hours, &a.Hours); err != nil {
		return a, err
	}
	return a, nil
}

func (db *DB) PutAttention(ctx context.Context, a api.Attention) error {
	hours, err := json.Marshal(a.Hours)
	if err != nil {
		return err
	}
	_, err = db.pool.Exec(ctx, `INSERT INTO attention (person, quiet_until_ms, zone, hours, updated_ms) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (person) DO UPDATE SET quiet_until_ms = EXCLUDED.quiet_until_ms, zone = EXCLUDED.zone, hours = EXCLUDED.hours, updated_ms = EXCLUDED.updated_ms`,
		a.Person, int64(deref(a.QuietUntilMs)), a.Zone, hours, int64(a.UpdatedMs))
	return err
}

// WaitingNotices returns the open notices of person that no device got:
// the notices that a change of the attention settings can hold or release.
func (db *DB) WaitingNotices(ctx context.Context, person string, sinceMs uint64) ([]api.Notice, error) {
	rows, err := db.pool.Query(ctx, `SELECT `+noticeCols+` FROM notices n
WHERE person = $1 AND acked_ms IS NULL AND GREATEST(created_ms, deliver_after_ms) >= $2
  AND NOT EXISTS (SELECT 1 FROM notice_deliveries d WHERE d.notice = n.id)
ORDER BY created_ms, id LIMIT 500`, person, int64(sinceMs))
	return many(rows, err, scanNotice)
}

// HoldNotice sets the time before which the notice goes to no device (0:
// no hold) and wakes the devices of the person.
func (db *DB) HoldNotice(ctx context.Context, n api.Notice, afterMs uint64) error {
	return pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE notices SET deliver_after_ms = $2 WHERE id = $1`, n.Id, int64(afterMs)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, Channel, NoticeKey(n.Person))
		return err
	})
}

// AllPeople is the person of the choice for all users of a persona.
const AllPeople = "*"

// PersonaModels returns the model choice of person for persona, and the
// choice for all users of persona. A nil value: no such choice.
func (db *DB) PersonaModels(ctx context.Context, persona, person string) (mine, all *api.PersonaModel, err error) {
	rows, err := db.pool.Query(ctx, `SELECT persona, person, model, thinking, set_by, updated_ms FROM persona_models
WHERE persona = $1 AND person IN ($2, $3)`, persona, person, AllPeople)
	list, err := many(rows, err, func(r pgx.Row) (api.PersonaModel, error) {
		var m api.PersonaModel
		var thinking string
		var updated int64
		err := r.Scan(&m.Persona, &m.Person, &m.Model, &thinking, &m.By, &updated)
		if thinking != "" {
			m.Thinking = &thinking
		}
		m.UpdatedMs = uint64(updated)
		return m, err
	})
	if err != nil {
		return nil, nil, err
	}
	for i := range list {
		if list[i].Person == AllPeople {
			all = &list[i]
		} else {
			mine = &list[i]
		}
	}
	return mine, all, nil
}

// PutPersonaModel adds or replaces the choice of m.Person for m.Persona.
func (db *DB) PutPersonaModel(ctx context.Context, m api.PersonaModel) error {
	_, err := db.pool.Exec(ctx, `INSERT INTO persona_models (persona, person, model, thinking, set_by, updated_ms) VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (persona, person) DO UPDATE SET model = EXCLUDED.model, thinking = EXCLUDED.thinking, set_by = EXCLUDED.set_by, updated_ms = EXCLUDED.updated_ms`,
		m.Persona, m.Person, m.Model, deref(m.Thinking), m.By, int64(m.UpdatedMs))
	return err
}

// DeletePersonaModel removes the choice of person for persona. No choice
// is no error.
func (db *DB) DeletePersonaModel(ctx context.Context, persona, person string) error {
	_, err := db.pool.Exec(ctx, `DELETE FROM persona_models WHERE persona = $1 AND person = $2`, persona, person)
	return err
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
