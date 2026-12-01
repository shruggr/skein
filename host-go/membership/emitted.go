package membership

import (
	"sort"

	"github.com/shruggr/skein/host-go/cbor"
)

// Log is what EmittedEvents reads of an instance's set: a block by CID, every thread's origin (index-store.ts
// `edges.query({kind: "thread"})`), and a thread's history — the origin then its updates in order
// (`chains.history`). The index reader gives it (R-index).
type Log interface {
	Get(cid []byte) ([]byte, bool, error)
	Threads() ([][]byte, error)
	History(origin []byte) ([][]byte, error)
}

// EmittedEvents is p2p.ts emittedEvents: the event records the steps' updates list in `emitted` that `read`
// takes, in the kernel's fold order (subscriptions.zig): the update's step number (`ord`), then the record's
// place in `emitted` (a stable sort: ties keep the threads' order). A record that is not a map of kind "event",
// or a block missing or not dag-cbor, is skipped as Node skips it; a missing update is an error (Node throws).
func EmittedEvents(l Log, read func(rec map[string]any) (any, bool)) ([]any, error) {
	type found struct {
		s, i float64
		e    any
	}
	var out []found
	threads, err := l.Threads()
	if err != nil {
		return nil, err
	}
	for _, origin := range threads {
		hist, err := l.History(origin)
		if err != nil {
			return nil, err
		}
		for _, c := range hist {
			if string(c) == string(origin) {
				continue
			}
			b, ok, err := l.Get(c)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errMissing(c)
			}
			uv, err := cbor.Decode(b)
			if err != nil {
				return nil, err
			}
			u, _ := uv.(map[string]any)
			emitted, _ := u["emitted"].([]any)
			if len(emitted) == 0 {
				continue
			}
			for i, x := range emitted {
				xc, ok := x.(cbor.CID)
				if !ok {
					continue
				}
				rb, ok, err := l.Get(xc)
				if err != nil || !ok {
					continue // Node: store.get(x).catch(() => undefined)
				}
				rv, err := cbor.Decode(rb)
				if err != nil {
					continue
				}
				rec, _ := rv.(map[string]any)
				if rec["kind"] != "event" {
					continue
				}
				e, ok := read(rec)
				if !ok {
					continue
				}
				out = append(out, found{s: ordOf(u["ord"]), i: float64(i), e: e})
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].s != out[b].s {
			return out[a].s < out[b].s
		}
		return out[a].i < out[b].i
	})
	evs := make([]any, len(out))
	for i, f := range out {
		evs[i] = f.e
	}
	return evs, nil
}

// ordOf is `Number(u.ord ?? 0)` for an update's step number.
func ordOf(v any) float64 {
	if v == nil {
		return 0
	}
	if f, ok := number(v); ok {
		return f
	}
	return 0
}

type missingError string

func (e missingError) Error() string { return string(e) }

func errMissing(c []byte) error { return missingError("block not found: " + cbor.CID(c).String()) }
