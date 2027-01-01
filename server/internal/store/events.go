// SPDX-License-Identifier: Apache-2.0

package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The event outbox (docs/SERVER.md, "Events and webhooks"): every event is a row here first, so delivery survives
// a restart and the pull feed (GET /v1/admin/events) reads the same rows. seq is the feed cursor (AUTOINCREMENT:
// never reused, even after pruning); id is the event's stable identity (the Webhook-Id header).
const eventsSchema = `
CREATE TABLE IF NOT EXISTS events (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  id           TEXT NOT NULL UNIQUE,
  type         TEXT NOT NULL,
  owner_id     INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  body         TEXT NOT NULL,
  attempts     INTEGER NOT NULL DEFAULT 0,
  next_at      INTEGER NOT NULL DEFAULT 0,
  last_status  INTEGER NOT NULL DEFAULT 0,
  delivered_at INTEGER,
  failed_at    INTEGER
);
CREATE INDEX IF NOT EXISTS events_due ON events(next_at) WHERE delivered_at IS NULL AND failed_at IS NULL;
CREATE INDEX IF NOT EXISTS events_created ON events(created_at);
`

// MaxEventBody bounds one event's JSON (ids, counts and timestamps only: far below this).
const MaxEventBody = 16 << 10

// Event delivery states (the pull feed's "delivery.state").
const (
	EventPending   = "pending"
	EventDelivered = "delivered"
	EventFailed    = "failed"
)

// Event is the JSON body of one event, as delivered and as the pull feed returns it.
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Owner     int64           `json:"owner"`
	Data      json.RawMessage `json:"data"`
}

// OutboxEvent is one outbox row.
type OutboxEvent struct {
	Seq         int64
	ID          string
	Type        string
	Owner       int64
	Body        []byte // the exact bytes that are signed and sent
	Attempts    int
	LastStatus  int
	DeliveredAt *time.Time
	FailedAt    *time.Time
}

// State is the row's delivery state.
func (e OutboxEvent) State() string {
	switch {
	case e.DeliveredAt != nil:
		return EventDelivered
	case e.FailedAt != nil:
		return EventFailed
	}
	return EventPending
}

// RandomEventID is a fresh event id ("evt_" and 32 hex digits).
func RandomEventID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "evt_" + hex.EncodeToString(b[:])
}

// DerivedEventID is the id of an event that must exist at most once for its parts (for example one usage.daily
// per owner and day): the same parts always give the same id, so recording it twice keeps one row.
func DerivedEventID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "evt_" + hex.EncodeToString(h[:16])
}

var errEventBody = errors.New("event body too large")

// AddEvent records an event in the outbox. data is marshalled as the event's "data". An event whose id already
// exists is not recorded again (added false), which makes recording idempotent.
func (s *Store) AddEvent(id, typ string, owner int64, at time.Time, data any) (bool, error) {
	return addEvent(s.db, id, typ, owner, at, data)
}

// addEventTx records an event inside a transaction (the credits ledger writes its events with the entries they
// describe, so an entry never exists without its event). The caller wakes the deliverer after the commit.
func addEventTx(tx *sql.Tx, id, typ string, owner int64, at time.Time, data any) (bool, error) {
	return addEvent(tx, id, typ, owner, at, data)
}

func addEvent(db interface {
	Exec(string, ...any) (sql.Result, error)
}, id, typ string, owner int64, at time.Time, data any) (bool, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return false, err
	}
	body, err := json.Marshal(Event{ID: id, Type: typ, Timestamp: at.UTC().Truncate(time.Second), Owner: owner, Data: raw})
	if err != nil {
		return false, err
	}
	if len(body) > MaxEventBody {
		return false, errEventBody
	}
	res, err := db.Exec(`INSERT INTO events(id,type,owner_id,created_at,body) VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
		id, typ, owner, at.UnixMilli(), string(body))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

const outboxCols = `seq,id,type,owner_id,body,attempts,last_status,delivered_at,failed_at`

func scanOutbox(rows *sql.Rows) ([]OutboxEvent, error) {
	defer rows.Close()
	var out []OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		var body string
		var del, fail sql.NullInt64
		if err := rows.Scan(&e.Seq, &e.ID, &e.Type, &e.Owner, &body, &e.Attempts, &e.LastStatus, &del, &fail); err != nil {
			return nil, err
		}
		e.Body = []byte(body)
		if del.Valid {
			t := time.UnixMilli(del.Int64).UTC()
			e.DeliveredAt = &t
		}
		if fail.Valid {
			t := time.UnixMilli(fail.Int64).UTC()
			e.FailedAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// dueEvents is in the order of the index on waiting events, so the delivered ones are not read at all.
const dueEvents = `SELECT ` + outboxCols + ` FROM events WHERE delivered_at IS NULL AND failed_at IS NULL AND next_at<=?
	ORDER BY next_at, seq LIMIT ?`

// DueEvents returns up to limit undelivered events whose next attempt is due at now: new ones first, in the order
// they were recorded, then retries by the time they fell due.
func (s *Store) DueEvents(now time.Time, limit int) ([]OutboxEvent, error) {
	rows, err := s.db.Query(dueEvents, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	return scanOutbox(rows)
}

// EventDelivered marks event seq delivered (status: the receiver's answer).
func (s *Store) EventDelivered(seq int64, status int, at time.Time) error {
	_, err := s.db.Exec(`UPDATE events SET delivered_at=?, attempts=attempts+1, last_status=? WHERE seq=?`, at.UnixMilli(), status, seq)
	return err
}

// EventRetry records a failed attempt (status 0: no answer) and when to try again.
func (s *Store) EventRetry(seq int64, status int, next time.Time) error {
	_, err := s.db.Exec(`UPDATE events SET attempts=attempts+1, last_status=?, next_at=? WHERE seq=?`, status, next.UnixMilli(), seq)
	return err
}

// EventFailed gives up on event seq: it stays in the pull feed with state failed.
func (s *Store) EventFailed(seq int64, status int, at time.Time) error {
	_, err := s.db.Exec(`UPDATE events SET attempts=attempts+1, last_status=?, failed_at=? WHERE seq=?`, status, at.UnixMilli(), seq)
	return err
}

// EventsAfter is the pull feed: up to limit events with seq > after, oldest first; owner AllOwners selects all.
func (s *Store) EventsAfter(after int64, limit int, owner int64) ([]OutboxEvent, error) {
	where, args := `seq>?`, []any{after}
	if owner != AllOwners {
		where += ` AND owner_id=?`
		args = append(args, owner)
	}
	rows, err := s.db.Query(`SELECT `+outboxCols+` FROM events WHERE `+where+` ORDER BY seq LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	return scanOutbox(rows)
}

// PruneEvents deletes events recorded more than days days before now, delivered or not.
func (s *Store) PruneEvents(days int, now time.Time) (int64, error) {
	if days <= 0 {
		return 0, fmt.Errorf("retention: %d days", days)
	}
	res, err := s.db.Exec(`DELETE FROM events WHERE created_at<?`, now.AddDate(0, 0, -days).UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// NextEventDue is when the earliest undelivered event is due (ok false when none is waiting).
func (s *Store) NextEventDue() (time.Time, bool) {
	var n sql.NullInt64
	if err := s.db.QueryRow(`SELECT MIN(next_at) FROM events WHERE delivered_at IS NULL AND failed_at IS NULL`).Scan(&n); err != nil || !n.Valid {
		return time.Time{}, false
	}
	return time.UnixMilli(n.Int64), true
}
