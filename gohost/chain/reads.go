package chain

import (
	"errors"
	"fmt"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Read: the module's reads (plan-chain-module.md 5.2.0; kernel-zig/src/chain_methods.zig): a dag-cbor
// request {op, …} → its answer. `header`, `height` and `tip` from memory; `latest`, `versions`, `under` and `get` from the
// one chain view of the module's call (view: opened at its first read, closed when the call
// returns); `validated` and `verified` the host's validated set (Q-F: only ever a reason to skip
// running scripts again, never a fact). None of these reads is a Range: the module states what it
// relied on itself.
func (s *Service) Read(view func() (store.View, error), v []byte) ([]byte, error) {
	return s.read(view, v, nil)
}

// read: Read, `validated` asking the arrival's Passed note first and `verified` adding to it too
// (note nil: none; plan-ka-stage5 A-2).
func (s *Service) read(view func() (store.View, error), v []byte, note *store.Passed) ([]byte, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return nil, err
	}
	op, _ := m["op"].(string)
	switch op {
	case "header":
		h, ok := asUint(m["height"])
		if !ok || h > 1<<32-1 {
			return nil, fmt.Errorf("chain: header: want {height}")
		}
		x, ok := s.mem.at(uint32(h))
		if !ok {
			return dagcbor.Encode(nil)
		}
		a := map[string]any{"version": x.version, "cid": mustCID(x.cid)}
		if x.header {
			a["header"] = map[string]any{"hash": x.hash[:], "root": x.root[:], "time": uint64(x.time), "bits": uint64(x.bits)}
		}
		return dagcbor.Encode(a)
	case "height":
		hash, ok := asHash(m["hash"])
		if !ok {
			return nil, errors.New("chain: height: want {hash}")
		}
		h, ok := s.mem.heightOf(hash)
		if !ok {
			return dagcbor.Encode(nil)
		}
		return dagcbor.Encode(uint64(h))
	case "tip":
		tp, ver, c := s.mem.tipNow()
		if ver == 0 {
			return dagcbor.Encode(nil)
		}
		return dagcbor.Encode(map[string]any{"height": uint64(tp.Height), "hash": tp.Hash[:], "version": ver, "cid": mustCID(c)})
	case "latest":
		name, _ := m["name"].(string)
		if n, ok, found := s.mem.namedFact(name); ok {
			if !found {
				return dagcbor.Encode(nil)
			}
			return dagcbor.Encode(map[string]any{"name": name, "version": n.version, "cid": mustCID(n.cid)})
		}
		cv, err := view()
		if err != nil {
			return nil, err
		}
		r, err := latestOf(cv, name)
		if err != nil {
			return nil, err
		}
		if r == nil {
			return dagcbor.Encode(nil)
		}
		return dagcbor.Encode(factValue(r))
	case "versions":
		name, _ := m["name"].(string)
		cv, err := view()
		if err != nil {
			return nil, err
		}
		fs, err := versionsOf(cv, name)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(fs))
		for i, f := range fs {
			out[i] = factValue(f)
		}
		return dagcbor.Encode(out)
	case "under":
		prefix, _ := m["prefix"].(string)
		cv, err := view()
		if err != nil {
			return nil, err
		}
		fs, err := underOf(cv, prefix)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(fs))
		for i, f := range fs {
			out[i] = factValue(f)
		}
		return dagcbor.Encode(out)
	case "get":
		c, ok := m["cid"].(cid.Cid)
		if !ok {
			return nil, errors.New("chain: get: want {cid}")
		}
		cv, err := view()
		if err != nil {
			return nil, err
		}
		b, ok, err := cv.Get(c.Bytes())
		if err != nil {
			return nil, err
		}
		if !ok {
			return dagcbor.Encode(nil)
		}
		return dagcbor.Encode(b)
	case "validated":
		t, ok := asHash(m["txid"])
		if !ok {
			return nil, errors.New("chain: validated: want {txid}")
		}
		return dagcbor.Encode(note.Has(t) || s.validated.has(t))
	case "verified":
		for _, x := range asList(m["txids"]) {
			t, ok := asHash(x)
			if !ok {
				return nil, errors.New("chain: verified: want {txids: [bytes(32)]}")
			}
			note.Add(t)
			s.validated.add(t)
		}
		return dagcbor.Encode(nil)
	}
	return nil, fmt.Errorf("chain: no read %q", op)
}

func mustCID(b []byte) cid.Cid {
	c, err := cid.Cast(b)
	if err != nil {
		panic(err) // memory holds the CIDs the store's records were read under
	}
	return c
}

func factValue(r *Record) map[string]any {
	return map[string]any{"name": r.Name, "version": r.Version, "cid": r.CID}
}

// recent: a bounded set, the oldest dropped first.
type recent[K comparable] struct {
	mu    sync.Mutex
	max   int
	set   map[K]struct{}
	order []K
}

// add: whether k was not in the set (it is now).
func (r *recent[K]) add(k K) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.set == nil {
		r.set = map[K]struct{}{}
	}
	if _, ok := r.set[k]; ok {
		return false
	}
	r.set[k] = struct{}{}
	r.order = append(r.order, k)
	for len(r.order) > r.max {
		delete(r.set, r.order[0])
		r.order = r.order[1:]
	}
	return true
}

func (r *recent[K]) has(k K) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.set[k]
	return ok
}

// SeenMax: the txids whose scripts this host's module passed lately (the validated set) it keeps.
const SeenMax = 1 << 16

var _ = chainhash.Hash{}
