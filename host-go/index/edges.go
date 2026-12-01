package index

import (
	"bytes"
	"fmt"
	"math"
	"sort"
)

// The threads and their history (plan-go-host-g3-g5.md I.17 R-index): what membership.EmittedEvents reads to
// fold an instance's subscriptions, beacons and liveness from its log (p2p.ts emittedEvents), as the
// TypeScript reader answers them (src/runtime/index-store.ts):
//   - Threads is `edges.query({kind: "thread"})` (:588-601): the `chains` map's origins whose row is of kind
//     "thread", newest first by the origin's `at` (an origin whose `at` is no number last), ties by the CID's
//     bytes, greater first;
//   - History is `chains.history(origin)` (:512-516): the origin, then its updates (the `updates` map's values
//     under the origin's bytes, in key order); an origin with no chain is ErrNotFound.

// Threads: every thread's origin (binary CIDs), in the TypeScript reader's order.
func (r *Reader) Threads() ([][]byte, error) {
	root, err := r.root("chains")
	if err != nil {
		return nil, err
	}
	type meta struct {
		cid []byte
		at  float64 // -Inf: no number
	}
	var ms []meta
	err = r.walk(root, nil, nil, func(k []byte, v any) error {
		row, _ := v.(map[string]any)
		if kind, _ := row["kind"].(string); kind != "thread" {
			return nil
		}
		c := append([]byte(nil), k...)
		b, ok, err := r.s.Get(c)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %x", ErrNotFound, c)
		}
		o, err := decode(b)
		if err != nil {
			return fmt.Errorf("index: the thread origin %x: %w", c, err)
		}
		m, _ := o.(map[string]any)
		ms = append(ms, meta{cid: c, at: jsNumber(m["at"])})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// (key(b) ?? -Infinity) - (key(a) ?? -Infinity) || compare(b, a): -Inf - -Inf is NaN, falsy → the bytes.
	sort.SliceStable(ms, func(i, j int) bool {
		a, b := ms[i], ms[j]
		if d := b.at - a.at; !math.IsNaN(d) && d != 0 {
			return d < 0
		}
		return bytes.Compare(b.cid, a.cid) < 0
	})
	out := make([][]byte, len(ms))
	for i, m := range ms {
		out[i] = m.cid
	}
	return out, nil
}

// History: the origin, then its updates in order; ErrNotFound when the origin has no chain.
func (r *Reader) History(origin []byte) ([][]byte, error) {
	chains, err := r.root("chains")
	if err != nil {
		return nil, err
	}
	if _, ok, err := r.lookup(chains, origin); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%w: no chain %x", ErrNotFound, origin)
	}
	updates, err := r.root("updates")
	if err != nil {
		return nil, err
	}
	out := [][]byte{append([]byte(nil), origin...)}
	err = r.prefixed(updates, origin, func(_ []byte, v any) error {
		c := cidOf(v)
		if c == nil {
			return fmt.Errorf("index: an update of %x is not a CID", origin)
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// jsNumber: `typeof v === "number" ? v : null` over a dag-cbor value as @ipld/dag-cbor decodes it (an integer
// beyond 2^53 - 1 is a bigint, no number); -Inf for null.
func jsNumber(v any) float64 {
	const safe = 1<<53 - 1
	switch x := v.(type) {
	case uint64:
		if x <= safe {
			return float64(x)
		}
	case int64:
		if x >= -safe && x <= safe {
			return float64(x)
		}
	case float64:
		return x
	case float32:
		return float64(x)
	}
	return math.Inf(-1)
}
