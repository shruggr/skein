package hostdb

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/shruggr/skein/host-go/door"
)

// The broadcaster's three (#58, #65, arc.ts; instances.ts:324-390): the last event id taken from
// each SSE stream, the statuses already routed, the queue of broadcasts Arcade has not taken yet.

// Cursor: the last event id taken from an SSE stream, if any.
func (d *DB) Cursor(stream string) (string, bool, error) {
	var v string
	err := d.db.QueryRow("SELECT last_id FROM stream_cursor WHERE stream = ?", stream).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetCursor: the last event id taken from stream.
func (d *DB) SetCursor(stream, id string) error {
	_, err := d.db.Exec("INSERT INTO stream_cursor (stream, last_id, updated_at) VALUES (?, ?, ?) ON CONFLICT (stream) DO UPDATE SET last_id = excluded.last_id, updated_at = excluded.updated_at", stream, id, isoNow())
	return err
}

// MarkStatus: a status noted as routed; false: it was already.
func (d *DB) MarkStatus(txid, status string) (bool, error) {
	return changed(d.db.Exec("INSERT OR IGNORE INTO status_seen (txid, status, at) VALUES (?, ?, ?)", txid, status, isoNow()))
}

// HasStatus: whether the status was noted.
func (d *DB) HasStatus(txid, status string) (bool, error) {
	var one int
	err := d.db.QueryRow("SELECT 1 FROM status_seen WHERE txid = ? AND status = ?", txid, status).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// StatusesOf: the statuses seen for txid (each `txStatus blockHash`), in no order.
func (d *DB) StatusesOf(txid string) ([]string, error) {
	rows, err := d.db.Query("SELECT status FROM status_seen WHERE txid = ?", txid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// QueueBroadcast: a broadcast queued, due now; one already queued keeps its schedule (the earlier
// of the two) and gains instance.
func (d *DB) QueueBroadcast(txid string, body []byte, instance string, now int64) error {
	var had string
	err := d.db.QueryRow("SELECT instances FROM broadcast_queue WHERE txid = ?", txid).Scan(&had)
	if err == nil {
		var l []string
		_ = json.Unmarshal([]byte(had), &l)
		seen := map[string]bool{}
		hs := []string{}
		for _, h := range append(l, instance) {
			if !seen[h] {
				seen[h] = true
				hs = append(hs, h)
			}
		}
		_, err = d.db.Exec("UPDATE broadcast_queue SET instances = ?, next_at = MIN(next_at, ?) WHERE txid = ?", string(door.Stringify(hs)), now, txid)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if body == nil {
		body = []byte{}
	}
	_, err = d.db.Exec("INSERT INTO broadcast_queue (txid, body, instances, attempts, next_at, since) VALUES (?, ?, ?, 0, ?, ?)", txid, body, string(door.Stringify([]string{instance})), now, now)
	return err
}

// Queued is a queued broadcast due (dueBroadcasts, :361-367).
type Queued struct {
	Txid      string
	Body      []byte
	Instances []string
	Attempts  int
	Since     int64
}

// DueBroadcasts: the queued broadcasts due at now, oldest first.
func (d *DB) DueBroadcasts(now int64) ([]Queued, error) {
	rows, err := d.db.Query("SELECT txid, body, instances, attempts, since FROM broadcast_queue WHERE next_at <= ? ORDER BY next_at, txid", now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Queued{}
	for rows.Next() {
		var q Queued
		var inst string
		if err := rows.Scan(&q.Txid, &q.Body, &inst, &q.Attempts, &q.Since); err != nil {
			return nil, err
		}
		if q.Body == nil {
			q.Body = []byte{}
		}
		_ = json.Unmarshal([]byte(inst), &q.Instances)
		out = append(out, q)
	}
	return out, rows.Err()
}

// NextBroadcastAt: when the next queued broadcast is due (ms), if any.
func (d *DB) NextBroadcastAt() (int64, bool, error) {
	var n sql.NullInt64
	if err := d.db.QueryRow("SELECT MIN(next_at) AS n FROM broadcast_queue").Scan(&n); err != nil {
		return 0, false, err
	}
	return n.Int64, n.Valid, nil
}

// RetryBroadcast: a queued broadcast Arcade did not take — one more attempt, posted again at next.
func (d *DB) RetryBroadcast(txid string, next int64, err string) error {
	_, e := d.db.Exec("UPDATE broadcast_queue SET attempts = attempts + 1, next_at = ?, last_error = ? WHERE txid = ?", next, err, txid)
	return e
}

// UnqueueBroadcast: a broadcast Arcade answered (or one given up), off the queue.
func (d *DB) UnqueueBroadcast(txid string) error {
	_, err := d.db.Exec("DELETE FROM broadcast_queue WHERE txid = ?", txid)
	return err
}

// Broadcast is a row of the queue as it stands (broadcasts, :385-390); Error "": none.
type Broadcast struct {
	Txid     string
	Attempts int
	Next     int64
	Error    string
}

// Broadcasts: the queue as it stands.
func (d *DB) Broadcasts() ([]Broadcast, error) {
	rows, err := d.db.Query("SELECT txid, attempts, next_at, last_error FROM broadcast_queue ORDER BY next_at, txid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Broadcast{}
	for rows.Next() {
		var b Broadcast
		var e sql.NullString
		if err := rows.Scan(&b.Txid, &b.Attempts, &b.Next, &e); err != nil {
			return nil, err
		}
		b.Error = e.String
		out = append(out, b)
	}
	return out, rows.Err()
}
