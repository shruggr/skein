package kernel

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/store"
)

// Peers: what the host answers for the instance a Kernel is open on. Called synchronously, on the
// goroutine that is calling the Kernel.
type Peers struct {
	// Wallet answers a BRC-100 request frame with a result frame (raw frames: the dag-cbor byte
	// string around them is this package's). Nil: "this host answers no wallet".
	Wallet func(frame []byte) ([]byte, error)
	// Chain answers the chain module's reads (kernel-zig/src/chain_peer.zig: header, tip, latest,
	// under, get, validated, verified): a dag-cbor request in, its answer out, or an error whose
	// text the kernel carries. `view` is the one chain view of the export running, opened by the
	// Kernel at the first read that asks for it (through Source(store.ChainSource)) and closed when
	// the export returns. Nil: "this host answers no chain".
	Chain func(view func() (store.View, error), v []byte) ([]byte, error)
	// Self: the instance's own name (its set, the handle): while a CHECK runs, its reads of the
	// instance's own keys are noted as another source's are (Reply.Reads, Source = Self) — design
	// 2b-2: what a check read of its own instance is a condition of its commit exactly as what it read
	// of another. Empty: none noted.
	Self string
	// Source answers skein_store.source (the one read): a read-only view of the committed, synced
	// state of another source, an instance by its handle or the chain (store.ChainSource); a nil
	// view: no such source. The Kernel closes it when the export call that opened it returns (there
	// is no close import). Nil: no source.
	Source func(name string) (store.View, error)
	// Notify: emit (dag-cbor), say and panic (text).
	Notify func(op string, v []byte)
}

// ErrDead: the Kernel must be discarded, never used again or returned to a pool: the kernel itself
// trapped, sent `panic`, or failed inside one of its imports (a store error where the import has no
// error answer, a bad address, a call into a program instance that does not exist). Methods of a dead
// Kernel answer an error wrapping ErrDead and the cause.
var ErrDead = errors.New("kernel: dead (discard it)")

// ErrDiscarded: a method of a discarded Kernel.
var ErrDiscarded = errors.New("kernel: discarded")

// Refusal: an export answered < 0 with its text (an open, a view, skein_boot, skein_put_block).
type Refusal struct{ Text string }

func (r *Refusal) Error() string { return "kernel: " + r.Text }

// Kernel: one instance of the wasm kernel. One goroutine at a time.
type Kernel struct {
	e    *Engine
	inst engine.Instance

	stores  [4]store.Store // by kernel store id (1..3); set by an open or Boot, cleared by Close
	sources []*noted       // skein_store.source's views, ids 4…; closed when the export call returns
	chainV  store.View     // the chain module's reads' one view (Peers.Chain); closed when the export call returns
	reads   []store.Range  // the reads made through them in the frame running (Reply.Reads)
	peers   Peers

	held      []byte // what `take` writes (store and peer answers)
	engineErr string // what error_len / error_take give
	progs     []*program
	guests    map[int32]engine.Instance
	next      int32
	aborted   bool

	fault     error // the first failure inside an import
	dead      error
	discarded bool
}

// NewKernel: one instance of the kernel. Cheap; nothing is open on it.
func (e *Engine) NewKernel() (*Kernel, error) {
	k := &Kernel{e: e, guests: map[int32]engine.Instance{}, next: 1}
	inst, err := e.kernel.Instantiate(e.hosts, k)
	if err != nil {
		return nil, fmt.Errorf("kernel: instantiating the kernel: %w", err)
	}
	k.inst = inst
	return k, nil
}

// Dead: non-nil when the Kernel must be discarded.
func (k *Kernel) Dead() error {
	if k.discarded {
		return ErrDiscarded
	}
	return k.dead
}

// MemorySize: the kernel's linear memory in bytes (it never shrinks).
func (k *Kernel) MemorySize() int {
	if k.discarded {
		return 0
	}
	return len(k.inst.Memory())
}

// Discard frees the Kernel (and any program instance a failure left).
func (k *Kernel) Discard() {
	if k.discarded {
		return
	}
	for id, g := range k.guests {
		g.Close()
		k.e.live.Add(-1)
		delete(k.guests, id)
	}
	k.inst.Close()
	k.discarded = true
	k.unbind()
}

func (k *Kernel) bind(p Peers, ss ...store.Store) {
	k.stores = [4]store.Store{}
	for i, s := range ss {
		k.stores[i+1] = s
	}
	k.peers = p
}

func (k *Kernel) unbind() { k.release(); k.stores = [4]store.Store{}; k.peers = Peers{} }

// release: every source the kernel bound in the call just ended, closed, and the chain reads' view.
func (k *Kernel) release() {
	for _, v := range k.sources {
		v.Store.(store.View).Close()
	}
	k.sources = nil
	if k.chainV != nil {
		k.chainV.Close()
		k.chainV = nil
	}
}

// chainView: the chain reads' one view of the export running (opened at its first use).
func (k *Kernel) chainView() (store.View, error) {
	if k.chainV != nil {
		return k.chainV, nil
	}
	if k.peers.Source == nil {
		return nil, errors.New("this host gives no chain view")
	}
	v, err := k.peers.Source(store.ChainSource)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("this host gives no chain view")
	}
	k.chainV = v
	return v, nil
}

// ------------------------------------------------------------------ calling the kernel's exports

func (k *Kernel) usable() error {
	if k.discarded {
		return ErrDiscarded
	}
	if k.dead != nil {
		return k.dead
	}
	return nil
}

func (k *Kernel) die(cause error) error {
	if k.dead == nil {
		k.dead = fmt.Errorf("%w: %w", ErrDead, cause)
	}
	return k.dead
}

// x calls an export. A failure of the call (the kernel trapped, or an import failed) kills the Kernel.
func (k *Kernel) x(name string, args ...int32) (int32, error) {
	if err := k.usable(); err != nil {
		return 0, err
	}
	a := make([]uint64, len(args))
	for i, v := range args {
		a[i] = uint64(uint32(v))
	}
	r, err := k.inst.Call(name, a...)
	k.release() // a source is bound for the rest of the op only
	if err != nil {
		if k.fault != nil {
			return 0, k.die(k.fault)
		}
		return 0, k.die(fmt.Errorf("%s: %w", name, err))
	}
	if k.dead != nil { // a `panic` notice the kernel survived
		return 0, k.dead
	}
	if len(r) == 0 {
		return 0, nil
	}
	return int32(uint32(r[0])), nil
}

func (k *Kernel) push(b []byte) (int32, int32, error) {
	if len(b) == 0 {
		return 0, 0, nil
	}
	p, err := k.x("skein_alloc", int32(len(b)))
	if err != nil {
		return 0, 0, err
	}
	if p == 0 {
		return 0, 0, k.die(errors.New("skein_alloc: out of memory"))
	}
	m := k.inst.Memory()
	if uint64(uint32(p))+uint64(len(b)) > uint64(len(m)) {
		return 0, 0, k.die(errors.New("skein_alloc: an address outside the kernel's memory"))
	}
	copy(m[uint32(p):], b)
	return p, int32(len(b)), nil
}

func (k *Kernel) free(p, n int32) error {
	if n == 0 {
		return nil
	}
	_, err := k.x("skein_free", p, n)
	return err
}

// result: the kernel's result buffer, n bytes, copied out.
func (k *Kernel) result(n int32) ([]byte, error) {
	p, err := k.x("skein_result")
	if err != nil {
		return nil, err
	}
	m := k.inst.Memory()
	if uint64(uint32(p))+uint64(uint32(n)) > uint64(len(m)) {
		return nil, k.die(errors.New("skein_result: an address outside the kernel's memory"))
	}
	return append([]byte(nil), m[uint32(p):uint32(p)+uint32(n)]...), nil
}

// status: a < 0 answer as its Refusal.
func (k *Kernel) status(r int32) error {
	if r >= 0 {
		return nil
	}
	b, err := k.result(-r - 1)
	if err != nil {
		return err
	}
	return &Refusal{Text: string(b)}
}

func (k *Kernel) frame(r int32, err error) (Reply, error) {
	if err != nil {
		return Reply{}, err
	}
	if r < 0 {
		return Reply{}, k.die(fmt.Errorf("a frame answer of %d", r))
	}
	b, err := k.result(r)
	if err != nil {
		return Reply{}, err
	}
	rep, err := parseReply(b)
	if err != nil {
		return Reply{}, k.die(err)
	}
	return rep, nil
}

// ------------------------------------------------------------------ opening

// Open: a WRITER over s at its `log` pointer (skein_open). Refused (*Refusal) while anything is
// open ("already open") or for a store the kernel cannot open; then nothing is open.
func (k *Kernel) Open(s store.Store, p Peers) error {
	return k.open(p, func() (int32, error) { return k.x("skein_open", 1) }, s)
}

// OpenView: a VIEW of v (skein_open_view): its keys and pointers at v's snapshot; reads, CHECK,
// `call`; ops that write answer "a view writes nothing". The caller closes v after this kernel.
func (k *Kernel) OpenView(v store.View, p Peers) error {
	return k.open(p, func() (int32, error) { return k.x("skein_open_view", 1) }, v)
}

func (k *Kernel) open(p Peers, call func() (int32, error), ss ...store.Store) error {
	if err := k.usable(); err != nil {
		return err
	}
	k.bind(p, ss...)
	r, err := call()
	if err == nil {
		err = k.status(r)
	}
	if err != nil {
		k.unbind()
	}
	return err
}

// Close drops what is open without writing (skein_close); the kernel's compiled programs stay.
func (k *Kernel) Close() error {
	_, err := k.x("skein_close")
	k.unbind()
	return err
}

// Boot: skein_boot (WP-K6b). src holds the files as git blob objects, dst is the new instance's
// writer, args the dag-cbor arguments. Nothing may be open before; nothing is open after. The
// answer's dag-cbor ({entry, genesis, tree, apps} | {need: [...]}), or a *Refusal: a rule's
// text (nothing written) or "boot: <Error>" (the caller deletes dst).
func (k *Kernel) Boot(src, dst store.Store, args []byte, p Peers) ([]byte, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	k.bind(p, src, dst)
	defer k.unbind()
	ap, an, err := k.push(args)
	if err != nil {
		return nil, err
	}
	r, err := k.x("skein_boot", 1, 2, ap, an)
	if err != nil {
		return nil, err
	}
	if err := k.free(ap, an); err != nil {
		return nil, err
	}
	if r < 0 {
		return nil, k.status(r)
	}
	return k.result(r)
}

// Chain: skein_chain — one of the chain module's public methods (headers, follow, proof, network),
// with nothing open before or after: a frame {op, v} → its answer {ok} | {refused} (dag-cbor); a
// *Refusal for a frame that is not one or a method that failed (a read's failure text included).
// Its reads go to p.Chain, over the chain view it opens at the first (closed when it returns).
func (k *Kernel) Chain(frame []byte, p Peers) ([]byte, error) {
	if err := k.usable(); err != nil {
		return nil, err
	}
	k.bind(p)
	defer k.unbind()
	fp, fn, err := k.push(frame)
	if err != nil {
		return nil, err
	}
	r, err := k.x("skein_chain", fp, fn)
	if err != nil {
		return nil, err
	}
	if err := k.free(fp, fn); err != nil {
		return nil, err
	}
	if r < 0 {
		return nil, k.status(r)
	}
	return k.result(r)
}

// ------------------------------------------------------------------ the frame exports

// Start: skein_start — once per instance per host process, right after its first writer open.
func (k *Kernel) Start() (Reply, error) { return k.frame(k.x("skein_start")) }

// Drain: skein_drain.
func (k *Kernel) Drain() (Reply, error) { return k.frame(k.x("skein_drain")) }

// State: skein_state — {log, cursor}.
func (k *Kernel) State() (Reply, error) { return k.frame(k.x("skein_state")) }

// Op: skein_call with the frame {op, v}; v any dagcbor value (nil is null).
func (k *Kernel) Op(op string, v any) (Reply, error) {
	f, err := dagcbor.Encode(map[string]any{"op": op, "v": v})
	if err != nil {
		return Reply{}, err
	}
	p, n, err := k.push(f)
	if err != nil {
		return Reply{}, err
	}
	k.reads = nil
	r, err := k.x("skein_call", p, n)
	if err != nil {
		return Reply{}, err
	}
	rep, err := k.frame(r, nil)
	if err != nil {
		return Reply{}, err
	}
	rep.Reads, k.reads = k.reads, nil
	return rep, k.free(p, n)
}

// PutBlock: skein_put_block (checked against its CID; refused on a view).
func (k *Kernel) PutBlock(cid, b []byte) error {
	cp, cn, err := k.push(cid)
	if err != nil {
		return err
	}
	bp, bn, err := k.push(b)
	if err != nil {
		return err
	}
	r, err := k.x("skein_put_block", cp, cn, bp, bn)
	if err != nil {
		return err
	}
	if err := k.status(r); err != nil {
		return err
	}
	if err := k.free(cp, cn); err != nil {
		return err
	}
	return k.free(bp, bn)
}

// GetBlock: skein_get_block.
func (k *Kernel) GetBlock(cid []byte) ([]byte, bool, error) {
	cp, cn, err := k.push(cid)
	if err != nil {
		return nil, false, err
	}
	r, err := k.x("skein_get_block", cp, cn)
	if err != nil {
		return nil, false, err
	}
	if err := k.free(cp, cn); err != nil {
		return nil, false, err
	}
	if r == -1 {
		return nil, false, nil
	}
	if r < 0 {
		return nil, false, k.status(r)
	}
	b, err := k.result(r)
	return b, err == nil, err
}
