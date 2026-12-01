package index

import (
	"bytes"
	"fmt"
	"sort"
)

// Place is an event's place (kernel-zig/src/store.zig Place): the step number of the update listing
// it (S), its index in that update's `emitted` (I), the thread's origin (binary CID).
type Place struct {
	S, I   int64
	Thread []byte
}

// EventsQuery is a read of the event index (store.zig EventsQuery): the events under Name exactly,
// or (Prefix) every name starting with it; only those strictly after After; with Latest, the last per
// name; at most Limit (the first, in place order; Limit <= 0: no limit).
type EventsQuery struct {
	Name   string
	Prefix bool
	After  *Place
	Limit  int
	Latest bool
}

// EventRow is one indexed event: its name, its place, its record's CID.
type EventRow struct {
	Name   string
	Place  Place
	Record []byte
}

func placeKey(p Place) []byte {
	k := append(be64(p.S), be64(p.I)...)
	return append(k, p.Thread...)
}

// Events reads the event index (index.zig eventsRead, index-store.ts readEvents): newest last.
func (r *Reader) Events(q EventsQuery) ([]EventRow, error) {
	root, err := r.root("events")
	if err != nil {
		return nil, err
	}
	prefix := []byte(q.Name)
	if !q.Prefix {
		prefix = append(prefix, 0)
	}
	var after []byte
	if q.After != nil {
		after = placeKey(*q.After)
	}
	type row struct {
		EventRow
		key []byte
	}
	var rows []row
	err = r.prefixed(root, prefix, func(k []byte, v any) error {
		z := bytes.IndexByte(k, 0)
		if z < 0 || len(k)-z-1 < 16 {
			return fmt.Errorf("index: an event key %x", k)
		}
		rest := k[z+1:]
		if after != nil && bytes.Compare(rest, after) <= 0 {
			return nil
		}
		x := row{EventRow{Name: string(k[:z]), Place: Place{S: readBe64(rest[0:8]), I: readBe64(rest[8:16]), Thread: append([]byte(nil), rest[16:]...)}, Record: cidOf(v)}, rest}
		if q.Latest && len(rows) > 0 && rows[len(rows)-1].Name == x.Name {
			rows[len(rows)-1] = x
			return nil
		}
		rows = append(rows, x)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return bytes.Compare(rows[i].key, rows[j].key) < 0 })
	n := len(rows)
	if q.Limit > 0 && q.Limit < n {
		n = q.Limit
	}
	out := make([]EventRow, n)
	for i := range out {
		out[i] = rows[i].EventRow
	}
	return out, nil
}
