package kernel

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/store"
)

// THE TABLE of the kernel's 23 imports (kernel-zig/src/wasm_store.zig `shim`, engine_host.zig `shim`,
// wasm.zig `peer`): defined once per Engine. An import is added or changed here, and only here;
// a kernel whose import list differs is refused at its first use (Engine.NewKernel).
//
// Each import finds its Kernel with c.Data(). A failure inside an import (an error returned by
// `impl`) unwinds the kernel's call and kills the Kernel (ErrDead): store errors where the import
// has no error answer (get, has), an
// address outside the kernel's memory, a store id or program instance that does not exist.
func imports() []engine.HostDef {
	return []engine.HostDef{
		def("skein_store", "get", i32s(3), i32s(1), storeGet),
		def("skein_store", "take", i32s(1), nil, take),
		def("skein_store", "has", i32s(3), i32s(1), storeHas),
		def("skein_store", "put", i32s(5), i32s(1), storePut),
		def("skein_store", "key_get", i32s(3), i32s(1), keyGet),
		def("skein_store", "key_range", i32s(7), i32s(1), keyRange),
		def("skein_store", "key_put", i32s(5), i32s(1), keyPut),
		def("skein_store", "source", i32s(2), i32s(1), storeSource),
		def("skein_engine", "compile", i32s(4), i32s(1), engCompile),
		def("skein_engine", "imports", i32s(1), i32s(1), engImports),
		def("skein_engine", "take", i32s(1), nil, take),
		def("skein_engine", "instantiate", i32s(1), i32s(1), engInstantiate),
		def("skein_engine", "run", []engine.ValType{engine.I32, engine.I32, engine.I32, engine.I64}, i32s(1), engRun),
		def("skein_engine", "release", i32s(1), nil, engRelease),
		def("skein_engine", "fuel_left", i32s(1), []engine.ValType{engine.I64}, fuelLeft),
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

// reader: the store id a key read goes through — the call's own store (id 1) noted (plan-ka-stage5:
// every read the call makes of its own keys, on a view or the writer, is a condition of its write).
func (k *Kernel) reader(id uint32) (store.Store, error) {
	st, err := k.store(id)
	if err != nil || id != 1 {
		return st, err
	}
	return &noted{Store: st, k: k, own: true}, nil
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
	b, ok, err := k.own(arg(s, 0), c)
	if !ok && err == nil {
		b, ok, err = st.Get(c)
	}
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
	_, ok, err := k.own(arg(s, 0), c)
	if !ok && err == nil {
		ok, err = st.Has(c)
	}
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

// own: a block the call put (its buffer) or was given (an image's input and files), read before
// the call's store — of store id 1 only.
func (k *Kernel) own(id uint32, c []byte) ([]byte, bool, error) {
	if id != 1 {
		return nil, false, nil
	}
	if b, ok := k.buf.blocks[string(c)]; ok {
		return b, true, nil
	}
	b, ok := k.given[string(c)]
	return b, ok, nil
}

// put: 0 put — the call's own store's (id 1) into the call's buffer (Entered.Writes), never the store;
// -1 refused (another source).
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
	if arg(s, 0) != 1 {
		answer(s, st.Put(c, b))
		return nil
	}
	k.buf.putBlock(c, b)
	set(s, 0)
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

// noted: a store as the kernel reads it, every key read noted on the Kernel (Entered.Reads) by the
// names and versions it found, its fact keys (store.Range.Got; design-agreed-2026-12-05 section 2b-2,
// narrowed 2026-12-08: what a call read is a condition of its write; kernel-app-agreed-2026-12-10
// section 3: "its version was x"): another source's view (the host serves every read of another source,
// so the host notes it), and the call's own store (reader: own, filed as the instance's own,
// Range.Own, whatever its width). A read of another source across more than one fact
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

// note: r among the call's reads, once (a read made again that found the same keys adds nothing).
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

// ------------------------------------------------------------------ the index operations (plan-facts-index R-b)

// key_get: the value's length (its bytes by take), or -1 absent. A store error has no answer (-1
// would read as "absent"): it fails the call.
func keyGet(k *Kernel, s []uint64) error {
	st, err := k.reader(arg(s, 0))
	if err != nil {
		return err
	}
	key, err := k.memCopy(arg(s, 1), arg(s, 2))
	if err != nil {
		return err
	}
	v, ok := k.buf.keys[string(key)]
	if !ok || arg(s, 0) != 1 {
		var err error
		if v, ok, err = st.Key(key); err != nil {
			return err
		}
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
	st, err := k.reader(arg(s, 0))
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

// key_put: the call's own store's (id 1) into the call's buffer (Entered.Writes); 0, or -1 (another
// source).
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
	if arg(s, 0) != 1 {
		answer(s, st.PutKey(key, v))
		return nil
	}
	k.buf.putKey(key, v)
	set(s, 0)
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
