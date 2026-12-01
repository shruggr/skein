package hostdb

import (
	"encoding/json"

	"github.com/shruggr/skein/host-go/door"
)

// The liveness tool's beats (#138), overlay sync's peers, and the fuel ledger (#40)
// (instances.ts:270-322).

// Beat is a liveness beat kept: its sender (hex), its own time (ms), the peer that published it,
// the frame as received. Topic: the liveness topic (read back; PutBeat takes it apart).
type Beat struct {
	Topic, Sender string
	At            int64
	From          string
	Frame         []byte
}

// PutBeat: the sender's row on handle's topic replaced (b.Topic unused).
func (d *DB) PutBeat(handle, topic string, b Beat) error {
	frame := b.Frame
	if frame == nil {
		frame = []byte{}
	}
	_, err := d.db.Exec("INSERT INTO live_beats (handle, topic, sender, at, peer_id, frame) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (handle, topic, sender) DO UPDATE SET at = excluded.at, peer_id = excluded.peer_id, frame = excluded.frame",
		handle, topic, b.Sender, b.At, b.From, frame)
	return err
}

// BeatsOf: the beats kept for handle (on topic only, when given).
func (d *DB) BeatsOf(handle string, topic *string) ([]Beat, error) {
	q, args := "SELECT topic, sender, at, peer_id, frame FROM live_beats WHERE handle = ? ORDER BY topic, sender", []any{handle}
	if topic != nil {
		q, args = "SELECT topic, sender, at, peer_id, frame FROM live_beats WHERE handle = ? AND topic = ? ORDER BY sender", []any{handle, *topic}
	}
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Beat{}
	for rows.Next() {
		var b Beat
		if err := rows.Scan(&b.Topic, &b.Sender, &b.At, &b.From, &b.Frame); err != nil {
			return nil, err
		}
		if b.Frame == nil {
			b.Frame = []byte{}
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DropBeats: handle's beats forgotten — all (topic nil), a topic's (sender nil), or one sender's on
// a topic.
func (d *DB) DropBeats(handle string, topic, sender *string) error {
	var err error
	switch {
	case topic == nil:
		_, err = d.db.Exec("DELETE FROM live_beats WHERE handle = ?", handle)
	case sender == nil:
		_, err = d.db.Exec("DELETE FROM live_beats WHERE handle = ? AND topic = ?", handle, *topic)
	default:
		_, err = d.db.Exec("DELETE FROM live_beats WHERE handle = ? AND topic = ? AND sender = ?", handle, *topic, *sender)
	}
	return err
}

// PruneBeats: the beats dated before before (ms) forgotten; how many rows went.
func (d *DB) PruneBeats(before int64) (int64, error) {
	return count(d.db.Exec("DELETE FROM live_beats WHERE at < ?", before))
}

// SeenPeer: a beat kept from peer on handle's overlay topic — upserted with its addresses (kept
// when none are known now).
func (d *DB) SeenPeer(handle, topic, peer string, addrs []string, now int64) error {
	if addrs == nil {
		addrs = []string{}
	}
	_, err := d.db.Exec("INSERT INTO topic_peers (handle, topic, peer_id, addrs, last_seen) VALUES (?, ?, ?, ?, ?) ON CONFLICT (handle, topic, peer_id) DO UPDATE SET addrs = CASE WHEN excluded.addrs = '[]' THEN addrs ELSE excluded.addrs END, last_seen = excluded.last_seen",
		handle, topic, peer, string(door.Stringify(addrs)), now)
	return err
}

// Peer is a peer an overlay topic heard beats from.
type Peer struct {
	Peer     string
	Addrs    []string
	LastSeen int64
}

// TopicPeers: the peers handle's overlay topic heard beats from, the latest first.
func (d *DB) TopicPeers(handle, topic string) ([]Peer, error) {
	rows, err := d.db.Query("SELECT peer_id, addrs, last_seen FROM topic_peers WHERE handle = ? AND topic = ? ORDER BY last_seen DESC, peer_id", handle, topic)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Peer{}
	for rows.Next() {
		var p Peer
		var addrs string
		if err := rows.Scan(&p.Peer, &addrs, &p.LastSeen); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(addrs), &p.Addrs)
		out = append(out, p)
	}
	return out, rows.Err()
}

// PrunePeers: the peers not heard from since before (ms) forgotten; how many rows went.
func (d *DB) PrunePeers(before int64) (int64, error) {
	return count(d.db.Exec("DELETE FROM topic_peers WHERE last_seen < ?", before))
}

// Charge is a row added to the fuel ledger: calls and fuel of (instance, caller, op).
type Charge struct {
	Instance, Caller, Op string
	Calls, Fuel          int64
}

// Charge: calls and fuel added to the ledger, aggregated by (instance, caller, op).
func (d *DB) Charge(rows []Charge) error {
	now := isoNow()
	for _, r := range rows {
		if _, err := d.db.Exec("INSERT INTO fuel_ledger (instance, caller, op, calls, fuel, updated_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (instance, caller, op) DO UPDATE SET calls = calls + excluded.calls, fuel = fuel + excluded.fuel, updated_at = excluded.updated_at",
			r.Instance, r.Caller, r.Op, r.Calls, r.Fuel, now); err != nil {
			return err
		}
	}
	return nil
}

// Ledger is one row of the fuel ledger.
type Ledger struct {
	Instance, Caller, Op string
	Calls, Fuel          int64
	UpdatedAt            string
}

// Ledger: the ledger's rows — instance's by fuel (most first), or every instance's ("").
func (d *DB) Ledger(instance string) ([]Ledger, error) {
	q, args := "SELECT instance, caller, op, calls, fuel, updated_at FROM fuel_ledger ORDER BY instance, fuel DESC", []any{}
	if instance != "" {
		q, args = "SELECT instance, caller, op, calls, fuel, updated_at FROM fuel_ledger WHERE instance = ? ORDER BY fuel DESC", []any{instance}
	}
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ledger{}
	for rows.Next() {
		var l Ledger
		if err := rows.Scan(&l.Instance, &l.Caller, &l.Op, &l.Calls, &l.Fuel, &l.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
