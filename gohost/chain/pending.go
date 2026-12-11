package chain

import (
	"bytes"
	"context"
	"sort"

	"github.com/shruggr/skein/gohost/store"
)

// THE FRAME'S PENDING HALF (plan-ka-chain 8.2, A-11). A step (or a check) may hand the chain any
// number of BEEFs; each call's half rides the same write. So a later call is worked out over the
// chain as it stands PLUS what the earlier calls of the same frame would record: a transaction an
// earlier BEEF carried is held, its outputs spent by it, its facts at their new versions. The module
// is not told: its reads of the chain area (latest, under, get) are answered over the committed view
// with the pending half on top — a pending put shadows the committed value of the same key, a pending
// delete hides it, a pending block is found. Headers and the tip come from memory, and the validated
// set is the host's: a half never writes either.

type pendingKey struct{}

// withPending: ctx carrying the frame's pending half (nil or empty: none).
func withPending(ctx context.Context, p *store.ChainPart) context.Context {
	if p == nil || p.Empty() {
		return ctx
	}
	return context.WithValue(ctx, pendingKey{}, p)
}

// pendingOf: the pending half ctx carries, or nil.
func pendingOf(ctx context.Context) *store.ChainPart {
	p, _ := ctx.Value(pendingKey{}).(*store.ChainPart)
	return p
}

// viewWith: the call's chain view (view) with the pending half on top, made at its first use; p nil:
// view itself.
func viewWith(view func() (store.View, error), p *store.ChainPart) func() (store.View, error) {
	if p == nil {
		return view
	}
	var o *overView
	return func() (store.View, error) {
		if o == nil {
			v, err := view()
			if err != nil {
				return nil, err
			}
			o = over(v, p)
		}
		return o, nil
	}
}

// overView: a chain view with a pending half on top (read only, as every chain view).
type overView struct {
	store.View
	keys   []store.KV          // the pending puts, in key order, the last put of a key kept
	gone   map[string]struct{} // the pending deletes (a later put of the key wins)
	blocks map[string][]byte
}

func over(v store.View, p *store.ChainPart) *overView {
	o := &overView{View: v, gone: map[string]struct{}{}, blocks: map[string][]byte{}}
	put := map[string][]byte{}
	for _, kv := range p.Puts {
		put[string(kv.Key)] = kv.Value
		delete(o.gone, string(kv.Key))
	}
	for _, k := range p.Dels {
		delete(put, string(k))
		o.gone[string(k)] = struct{}{}
	}
	for k, v := range put {
		o.keys = append(o.keys, store.KV{Key: []byte(k), Value: v})
	}
	sort.Slice(o.keys, func(i, j int) bool { return bytes.Compare(o.keys[i].Key, o.keys[j].Key) < 0 })
	for _, b := range p.Blocks {
		o.blocks[string(b.Key)] = b.Value
	}
	return o
}

func (o *overView) Get(c []byte) ([]byte, bool, error) {
	if b, ok := o.blocks[string(c)]; ok {
		return append([]byte(nil), b...), true, nil
	}
	return o.View.Get(c)
}

func (o *overView) Has(c []byte) (bool, error) {
	if _, ok := o.blocks[string(c)]; ok {
		return true, nil
	}
	return o.View.Has(c)
}

func (o *overView) pending(k []byte) ([]byte, bool) {
	i := sort.Search(len(o.keys), func(i int) bool { return bytes.Compare(o.keys[i].Key, k) >= 0 })
	if i < len(o.keys) && bytes.Equal(o.keys[i].Key, k) {
		return o.keys[i].Value, true
	}
	return nil, false
}

func (o *overView) Key(k []byte) ([]byte, bool, error) {
	if v, ok := o.pending(k); ok {
		return append([]byte(nil), v...), true, nil
	}
	if _, ok := o.gone[string(k)]; ok {
		return nil, false, nil
	}
	return o.View.Key(k)
}

// Keys: the committed rows in [lo, hi) and the pending puts there, merged in key order (a pending put
// in place of the committed row of its key; a pending delete hides it), reverse and limit kept.
func (o *overView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	in := func(k []byte) bool {
		return bytes.Compare(k, lo) >= 0 && (hi == nil || bytes.Compare(k, hi) < 0)
	}
	// Enough committed rows: the hidden ones (deleted or replaced) may be among the first `limit`.
	want := limit
	if want > 0 {
		want += len(o.gone) + len(o.keys)
	}
	rows, err := o.View.Keys(lo, hi, want, reverse)
	if err != nil {
		return nil, err
	}
	merged := map[string][]byte{}
	for _, r := range rows {
		if _, ok := o.gone[string(r.Key)]; ok {
			continue
		}
		merged[string(r.Key)] = r.Value
	}
	for _, kv := range o.keys {
		if in(kv.Key) {
			merged[string(kv.Key)] = kv.Value
		}
	}
	out := make([]store.KV, 0, len(merged))
	for k, v := range merged {
		out = append(out, store.KV{Key: []byte(k), Value: append([]byte(nil), v...)})
	}
	sort.Slice(out, func(i, j int) bool {
		c := bytes.Compare(out[i].Key, out[j].Key)
		if reverse {
			return c > 0
		}
		return c < 0
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
