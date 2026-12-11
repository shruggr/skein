package kernel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/store"
)

// THE TABLE of the kernel's 34 imports (kernel-zig/src/wasm_store.zig `shim`, engine_host.zig `shim`,
// wasm.zig `peer`): defined once per Engine. An import is added or changed here, and only here;
// NewEngine refuses a kernel whose import list differs.
//
// Each import finds its Kernel with c.Data(). A failure inside an import (an error returned by
// `impl`) unwinds the kernel's call and kills the Kernel (ErrDead): store errors where the import
// has no error answer (get, has, pointer_get, rollback, begin other than a view's refusal), an
// address outside the kernel's memory, a store id or program instance that does not exist.
func imports() []engine.HostDef {
	return []engine.HostDef{
		def("skein_store", "get", i32s(3), i32s(1), storeGet),
		def("skein_store", "take", i32s(1), nil, take),
		def("skein_store", "has", i32s(3), i32s(1), storeHas),
		def("skein_store", "put", i32s(5), i32s(1), storePut),
		def("skein_store", "begin", i32s(1), nil, storeBegin),
		def("skein_store", "commit", i32s(1), i32s(1), storeCommit),
		def("skein_store", "rollback", i32s(1), nil, storeRollback),
		def("skein_store", "pointer_get", i32s(3), i32s(1), pointerGet),
		def("skein_store", "pointer_set", i32s(7), i32s(1), pointerSet),
		def("skein_store", "key_get", i32s(3), i32s(1), keyGet),
		def("skein_store", "key_range", i32s(7), i32s(1), keyRange),
		def("skein_store", "key_put", i32s(5), i32s(1), keyPut),
		def("skein_store", "key_del", i32s(3), i32s(1), keyDel),
		def("skein_store", "key_clear", i32s(1), i32s(1), keyClear),
		def("skein_store", "source", i32s(2), i32s(1), storeSource),
		def("skein_store", "chain_part", i32s(3), i32s(1), chainPart),
		def("skein_store", "replay", i32s(1), i32s(1), storeReplay),
		def("skein_store", "hold", i32s(9), i32s(1), storeHold),
		def("skein_engine", "compile", i32s(4), i32s(1), engCompile),
		def("skein_engine", "imports", i32s(1), i32s(1), engImports),
		def("skein_engine", "take", i32s(1), nil, take),
		def("skein_engine", "instantiate", i32s(1), i32s(1), engInstantiate),
		def("skein_engine", "run", i32s(3), i32s(1), engRun),
		def("skein_engine", "release", i32s(1), nil, engRelease),
		def("skein_engine", "fuel_get", i32s(1), []engine.ValType{engine.I64}, fuelGet),
		def("skein_engine", "fuel_set", []engine.ValType{engine.I32, engine.I64}, nil, fuelSet),
		def("skein_engine", "mem_read", i32s(4), nil, memRead),
		def("skein_engine", "mem_write", i32s(4), nil, memWrite),
		def("skein_engine", "error_len", nil, i32s(1), errorLen),
		def("skein_engine", "error_take", i32s(1), nil, errorTake),
		def("skein_peer", "request", i32s(4), i32s(1), peerRequest),
		def("skein_peer", "notify", i32s(4), nil, peerNotify),
		def("skein_peer", "take", i32s(1), nil, take),
		def("skein_peer", "now_ms", nil, []engine.ValType{engine.F64}, nowMs),
	}
}

type impl func(k *Kernel, s []uint64) error

func def(module, name string, params, results []engine.ValType, f impl) engine.HostDef {
	where := module + "." + name
	return engine.HostDef{Module: module, Name: name, Params: params, Results: results, Fn: func(c engine.Caller, s []uint64) error {
		k := c.Data().(*Kernel)
		if err := f(k, s); err != nil {
			return k.failHost(fmt.Errorf("%s: %w", where, err))
		}
		return nil
	}}
}

// failHost: the kernel failed inside an import; its call unwinds and the Kernel is dead.
func (k *Kernel) failHost(err error) error {
	if k.fault == nil {
		k.fault = err
	}
	return k.fault
}

func i32s(n int) []engine.ValType {
	out := make([]engine.ValType, n)
	for i := range out {
		out[i] = engine.I32
	}
	return out
}

func arg(s []uint64, i int) uint32 { return uint32(s[i]) }
func set(s []uint64, v int32)      { s[0] = uint64(uint32(v)) }

// mem: kernel memory [p, p+n), checked.
func (k *Kernel) mem(p, n uint32) ([]byte, error) {
	m := k.inst.Memory()
	if uint64(p)+uint64(n) > uint64(len(m)) {
		return nil, fmt.Errorf("kernel memory [%d, %d) is outside its %d bytes", p, uint64(p)+uint64(n), len(m))
	}
	return m[p : p+n], nil
}

func (k *Kernel) memCopy(p, n uint32) ([]byte, error) {
	b, err := k.mem(p, n)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), b...), nil
}

func (k *Kernel) store(id uint32) (store.Store, error) {
	n := uint32(len(k.stores))
	if id >= n && id-n < uint32(len(k.sources)) {
		return k.sources[id-n], nil
	}
	if id == 0 || id >= n || k.stores[id] == nil {
		return nil, fmt.Errorf("no store %d is bound", id)
	}
	return k.stores[id], nil
}

func (k *Kernel) hold(b []byte) int32 { k.held = b; return int32(len(b)) }

// ------------------------------------------------------------------ skein_store

func storeGet(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	c, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	b, ok, err := st.Get(c)
	if err != nil {
		return err // no error answer: -1 would read as "absent"
	}
	if !ok {
		set(s, -1)
		return nil
	}
	set(s, k.hold(b))
	return nil
}

func take(k *Kernel, s []uint64) error {
	d, err := k.mem(arg(s, 0), uint32(len(k.held)))
	if err != nil {
		return err
	}
	copy(d, k.held)
	return nil
}

func storeHas(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	c, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	ok, err := st.Has(c)
	if err != nil {
		return err
	}
	if ok {
		set(s, 1)
	} else {
		set(s, 0)
	}
	return nil
}

// put: 0 stored; -1 refused or failed (the kernel's error.Store).
func storePut(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	c, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	b, err := k.memCopy(arg(s, 3), arg(s, 4))
	if err != nil {
		return err
	}
	if st.Put(c, b) != nil {
		set(s, -1)
	} else {
		set(s, 0)
	}
	return nil
}

// begin has no answer: a view's refusal is let through (the batch's writes answer it); any other
// error fails the call.
func storeBegin(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	if err := st.Begin(); err != nil && !errors.Is(err, store.ErrReadOnly) {
		return err
	}
	return nil
}

// commit: 0 written; -1 a store error (a view's refusal included); -2 a pointer moved (WP-K2); -3
// refused by the chain (store.ErrRefused: a condition of the chain's part no longer held), nothing of
// the batch written.
func storeCommit(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	// The reads of other sources this frame made so far are the write's conditions too (the COMMIT's
	// own reads, e.g. a ping's fact at the tip).
	if c, ok := st.(store.Conditional); ok && len(k.reads) > 0 {
		if err := c.Hold(k.reads...); err != nil {
			set(s, -1)
			return nil
		}
	}
	switch err := st.Commit(); {
	case err == nil:
		set(s, 0)
	case errors.Is(err, store.ErrPointerMoved):
		set(s, -2)
	case errors.Is(err, store.ErrRefused):
		set(s, -3)
	default:
		set(s, -1)
	}
	return nil
}

// source (the one read): a read-only store id over another source's committed state
// (Peers.Source), bound until the export call returns; -1: no such source (or the host serves none).
// A store error fails the call: -1 would read as "no such source".
func storeSource(k *Kernel, s []uint64) error {
	name, err := k.memCopy(arg(s, 0), arg(s, 1))
	if err != nil {
		return err
	}
	if k.peers.Source == nil {
		set(s, -1)
		return nil
	}
	v, err := k.peers.Source(string(name))
	if err != nil {
		return err
	}
	if v == nil {
		set(s, -1)
		return nil
	}
	k.sources = append(k.sources, &noted{Store: v, k: k, name: string(name)})
	set(s, int32(len(k.stores)+len(k.sources)-1))
	return nil
}

// noted: a store as the kernel reads it, every key read noted on the Kernel (Reply.Reads) by the
// names and versions it found, its fact keys (store.Range.Got; design-agreed-2026-12-05 section 2b-2,
// narrowed 2026-12-08: what a check read is a condition of its commit; kernel-app-agreed-2026-12-10
// section 3: "its version was x"): another source's view (the host serves every read of another source,
// so the host notes it), and the instance's own store while a CHECK runs (Check: own, filed as the
// instance's own, Range.Own, whatever its width). A read of another source across more than one fact
// (a prefix: store.FactOf false) is NOT noted: it is not compared and holds nothing (the owner,
// plan-chain-instance.md section 9: "Dependant atomic writes dependant on a fact must read that fact
// explicitly. Ranges can be used to locate which facts are present."). Blocks need none: they never
// change.
type noted struct {
	store.Store
	k    *Kernel
	own  bool   // the instance's own store
	name string // another source's name (not own)
}

// rangeOf: the Range a read made, filed as the instance's own or under the source's name.
func (n *noted) rangeOf(r store.Range) store.Range {
	if n.own {
		r.Own, r.Source = true, ""
	} else {
		r.Source = n.name
	}
	return r
}

func (n *noted) Key(key []byte) ([]byte, bool, error) {
	v, ok, err := n.Store.Key(key)
	if err == nil {
		// The same rule as Keys: of another source only a fact's key is held.
		r := n.rangeOf(store.KeyRange("", key, ok))
		if _, one := store.FactOf(r); r.Own || one {
			n.k.note(r)
		}
	}
	return v, ok, err
}

func (n *noted) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	rows, err := n.Store.Keys(lo, hi, limit, reverse)
	if err == nil {
		r := n.rangeOf(store.Range{Lo: append([]byte(nil), lo...), Limit: limit, Reverse: reverse, Got: store.Found(rows)})
		if hi != nil {
			r.Hi = append([]byte(nil), hi...)
		}
		if _, one := store.FactOf(r); r.Own || one {
			n.k.note(r)
		}
	}
	return rows, err
}

// note: r among the frame's reads, once (a read made again that found the same keys adds nothing).
func (k *Kernel) note(r store.Range) {
	for _, x := range k.reads {
		if x.Own == r.Own && x.Source == r.Source && x.Limit == r.Limit && x.Reverse == r.Reverse && sameKeys(x.Got, r.Got) &&
			bytes.Equal(x.Lo, r.Lo) && bytes.Equal(x.Hi, r.Hi) && (x.Hi == nil) == (r.Hi == nil) {
			return
		}
	}
	k.reads = append(k.reads, r)
}

// sameKeys: the same keys in the same order.
func sameKeys(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// ChainPartTaker: a writer that takes skein_store.chain_part — the host's join (pool), which turns
// the chain module's part into the store's conditions and commits it with the batch.
type ChainPartTaker interface {
	ChainPart(part []byte) error
}

// chain_part: the chain module's part of the open batch (its recording at a COMMIT, dag-cbor): 0, or
// -1 (a store that joins no chain, a second part, no batch).
func chainPart(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	b, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	n, ok := st.(ChainPartTaker)
	if !ok {
		set(s, -1)
		return nil
	}
	answer(s, n.ChainPart(b))
	return nil
}

func storeRollback(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	return st.Rollback()
}

func pointerGet(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	name, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	c, ok, err := st.Pointer(string(name))
	if err != nil {
		return err
	}
	if !ok {
		set(s, -1)
		return nil
	}
	set(s, k.hold(c))
	return nil
}

// pointer_set (WP-K2): the move with the CID it expects (length 0: the pointer must not exist).
func pointerSet(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	name, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	c, err := k.memCopy(arg(s, 3), arg(s, 4))
	if err != nil {
		return err
	}
	var expected []byte
	if arg(s, 6) > 0 {
		if expected, err = k.memCopy(arg(s, 5), arg(s, 6)); err != nil {
			return err
		}
	}
	if st.SetPointer(string(name), c, expected) != nil {
		set(s, -1)
	} else {
		set(s, 0)
	}
	return nil
}

// ------------------------------------------------------------------ the index operations (plan-facts-index R-b)

// key_get: the value's length (its bytes by take), or -1 absent. A store error has no answer (-1
// would read as "absent"): it fails the call.
func keyGet(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	key, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	v, ok, err := st.Key(key)
	if err != nil {
		return err
	}
	if !ok {
		set(s, -1)
		return nil
	}
	set(s, k.hold(v))
	return nil
}

// key_range: the keys in [lo, hi) (hi length 0: no upper bound), in order or reverse (1), at most
// limit (0: all), as rows u32le klen ‖ key ‖ u32le vlen ‖ value: their length (the bytes by take);
// -1 a store error.
func keyRange(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	lo, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	var hi []byte
	if arg(s, 4) > 0 {
		if hi, err = k.memCopy(arg(s, 3), arg(s, 4)); err != nil {
			return err
		}
	}
	rows, err := st.Keys(lo, hi, int(arg(s, 5)), arg(s, 6) != 0)
	if err != nil {
		set(s, -1)
		return nil
	}
	n := 0
	for _, r := range rows {
		n += 8 + len(r.Key) + len(r.Value)
	}
	if n > math.MaxInt32 {
		set(s, -1)
		return nil
	}
	out := make([]byte, 0, n)
	for _, r := range rows {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(r.Key)))
		out = append(out, r.Key...)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(r.Value)))
		out = append(out, r.Value...)
	}
	set(s, k.hold(out))
	return nil
}

// key_put, key_del, key_clear: into the open batch; 0, or -1 (no batch, a view, a store error).
func keyPut(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	key, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	v, err := k.memCopy(arg(s, 3), arg(s, 4))
	if err != nil {
		return err
	}
	answer(s, st.PutKey(key, v))
	return nil
}

func keyDel(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	key, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	answer(s, st.DeleteKey(key))
	return nil
}

func keyClear(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	answer(s, st.ClearKeys())
	return nil
}

// replay (plan-host-events.md section 11): the open batch is a rebuild's write, marked so before
// its commit; the writer counts no save of it (store.Store Replay). 0, or -1 (no batch, a view).
func storeReplay(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	answer(s, st.Replay())
	return nil
}

// hold: a read of the instance's own keys the open batch relies on — the keys in [lo, hi) (hi_len 0:
// no upper bound), at most limit (0: all), in key order or reverse, that found the keys at got (rows
// u32le klen ‖ key, the framing key_range answers in, without values; got_len 0: none) — held on the
// writer as an own Range (store.Conditional, Got): its commit reads the same keys again and is
// refused (-3) when they are other keys. 0, or -1 (no batch, a view, a store that holds no
// conditions). Keys not so framed: the kernel's defect, the call fails.
func storeHold(k *Kernel, s []uint64) error {
	st, err := k.store(arg(s, 0))
	if err != nil {
		return err
	}
	lo, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	var hi []byte
	if arg(s, 4) > 0 {
		if hi, err = k.memCopy(arg(s, 3), arg(s, 4)); err != nil {
			return err
		}
	}
	b, err := k.memCopy(arg(s, 7), arg(s, 8))
	if err != nil {
		return err
	}
	var got [][]byte
	for len(b) > 0 {
		if len(b) < 4 || uint64(len(b)-4) < uint64(binary.LittleEndian.Uint32(b)) {
			return errors.New("the keys held are not rows u32le klen ‖ key")
		}
		n := binary.LittleEndian.Uint32(b)
		got = append(got, b[4:4+n])
		b = b[4+n:]
	}
	c, ok := st.(store.Conditional)
	if !ok {
		set(s, -1)
		return nil
	}
	r := store.Range{Own: true, Lo: lo, Hi: hi, Limit: int(arg(s, 5)), Reverse: arg(s, 6) != 0, Got: got}
	answer(s, c.Hold(r))
	return nil
}

// answer: 0 for nil, -1 for an error.
func answer(s []uint64, err error) {
	if err != nil {
		set(s, -1)
	} else {
		set(s, 0)
	}
}

// ------------------------------------------------------------------ skein_engine (programs.go runs them)

func errorLen(k *Kernel, s []uint64) error { set(s, int32(len(k.engineErr))); return nil }

func errorTake(k *Kernel, s []uint64) error {
	d, err := k.mem(arg(s, 0), uint32(len(k.engineErr)))
	if err != nil {
		return err
	}
	copy(d, k.engineErr)
	return nil
}

// ------------------------------------------------------------------ skein_peer (peer.go answers)

func nowMs(k *Kernel, s []uint64) error {
	s[0] = math.Float64bits(float64(time.Since(k.e.t0).Nanoseconds()) / 1e6)
	return nil
}
