package kernel

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/store"
)

// Peers: what the host answers for the instance a Kernel is open on. Called synchronously, on the
// goroutine that is calling the Kernel.
type Peers struct {
	// Wallet answers a BRC-100 request frame with a result frame (raw frames: the dag-cbor byte
	// string around them is this package's): the kernel's key work, asked mid-call. draw is this
	// kernel's: the next bytes of the random stream of the wallet call in progress (an encrypt's
	// number, plan-ka-signer 3), asked re-entrantly while the kernel is inside the call; outside a
	// signing step's call the kernel refuses it. Nil: the host has no wallet for the instance — a
	// call that asks it fails (the host's fault), nothing written.
	Wallet func(frame []byte, draw func(n int) ([]byte, error)) ([]byte, error)
	// ChainCheck: the chain's one host function, `chain.check` (kernel-app section 6;
	// kernel-zig/src/scheduler.zig chainSubmit): a dag-cbor request ({beef} or {reject}) in, the
	// answer ({pass} or {refused}) out, or an error whose text the kernel carries; with a pass, the
	// chain's whole half as the store's conditions — kept on the call running and handed out with
	// its answer (Entered.Half), for the write of the step it belongs to. Nil: "this host answers no
	// chain".
	// A call may ask it any number of times (a step's submits; a check's): each is handed the
	// call's half so far (pending), and its own half is joined to it (store.JoinChain) — one half,
	// the call's, written with the call's step or dropped with it (plan-ka-chain 8).
	ChainCheck func(v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error)
	// Source answers skein_store.source (the one read): a read-only view of the committed
	// state of the chain area (store.ChainSource); a nil view: no such source (no instance reads
	// another: the kernel asks for no other name). The Kernel closes it when the call that opened it
	// returns (there is no close import). Nil: no source.
	Source func(name string) (store.View, error)
	// Notify: say and panic (text). The kernel hands the host no fact: the store reports every save.
	Notify func(op string, v []byte)
	// BRC104: the host's signer of the kernel's answers to brc104 requests, the kernel's named call
	// `brc104.sign` (plan-ka-brc104 2.1; auth.Signer.Answer), asked only by a brc104 thread's ending
	// step: the answer as stated, dag-cbor {peer, peer_nonce, request_id, status, headers, body} (peer
	// and peer_nonce from the instance's session fact) → {version, identityKey, nonce, signature}.
	// An error is carried to the kernel as its text (the answer then stands unsigned). Nil: "this host
	// answers no brc104.sign".
	BRC104 func(v []byte) ([]byte, error)
}

// ErrDead: the Kernel must be discarded, never used again or returned to a pool: the kernel itself
// trapped, sent `panic`, or failed inside one of its imports (a store error where the import has no
// error answer, a bad address, a call into a program instance that does not exist). Methods of a dead
// Kernel answer an error wrapping ErrDead and the cause.
var ErrDead = errors.New("kernel: dead (discard it)")

// ErrDiscarded: a method of a discarded Kernel.
var ErrDiscarded = errors.New("kernel: discarded")

// Refusal: skein_enter answered < 0 with its text: the call failed (an arrival the kernel cannot
// take, a store in another format, a failure inside); nothing it was handed counts.
type Refusal struct{ Text string }

func (r *Refusal) Error() string { return "kernel: " + r.Text }

// Kernel: one instance of the wasm kernel. One goroutine at a time.
type Kernel struct {
	e    *Engine
	inst engine.Instance
	code []byte // the kernel's code: its raw CID bytes (Code)

	// THE CALL'S NOTES (plan-ka-stage5 section 5), set by Enter for its one call and handed out with
	// its answer (Entered): the store it reads (id 1) and the sources it opened, the reads it made, the
	// chain's half, the write buffer (what it put), the given read side.
	st      store.Store       // the call's store (kernel store id 1); bound by Enter, cleared after it
	sources []*noted          // skein_store.source's views, ids firstSource…; closed when the outermost export call returns
	depth   int               // export calls in progress: >1 while one re-enters the kernel from an import
	half    *store.ChainPart  // the chain's half of the call running (Peers.ChainCheck; Entered.Half)
	reads   []store.Range     // the reads the call made (Entered.Reads): of its own store's keys and of other sources
	buf     buffer            // what the call put (Entered.Writes)
	given   map[string][]byte // the call's given read side (blocks by CID bytes): readable, never written
	peers   Peers

	held      []byte // what `take` writes (store, peer and engine answers)
	engineErr string // what error_len / error_take give
	progs     []*program
	guests    map[int32]engine.Instance
	runs      []engine.Instance // the program runs in progress, innermost last (engRun)
	next      int32
	aborted   bool

	fault     error // the first failure inside an import
	dead      error
	discarded bool
}

// NewKernel: one instance of the kernel whose code is code (its raw CID bytes), compiled from bytes()
// once per code per Engine (bytes is asked only then). Cheap once compiled; nothing is open on it. A
// kernel this host cannot compile, or whose imports are not this host's, is refused here, named.
func (e *Engine) NewKernel(code []byte, bytes func() ([]byte, error)) (*Kernel, error) {
	km := e.kernelModule(code, bytes)
	if km.err != nil {
		return nil, km.err
	}
	k := &Kernel{e: e, code: code, guests: map[int32]engine.Instance{}, next: 1}
	inst, err := km.mod.Instantiate(e.hosts, k)
	if err != nil {
		return nil, fmt.Errorf("kernel: instantiating the kernel: %w", err)
	}
	k.inst = inst
	return k, nil
}

// Code: the kernel's code, its raw CID bytes (the `kernel/code` it was made for).
func (k *Kernel) Code() []byte { return k.code }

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

// firstSource: the kernel store id of the first view skein_store.source opens (1 is the call's store).
const firstSource = 4

func (k *Kernel) bind(p Peers, st store.Store) {
	k.st, k.peers = st, p
}

func (k *Kernel) unbind() {
	k.release()
	k.st, k.peers = nil, Peers{}
	k.reads, k.half, k.buf, k.given = nil, nil, buffer{}, nil
}

// release: every source the kernel bound in the call just ended, closed.
func (k *Kernel) release() {
	for _, v := range k.sources {
		v.Store.(store.View).Close()
	}
	k.sources = nil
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
	k.depth++
	r, err := k.inst.Call(name, a...)
	k.depth--
	if k.depth == 0 {
		// A source is bound for the rest of the op only: released when the outermost call returns,
		// never by one that re-enters the kernel while an op is in progress (a program's import, the
		// wallet's draw).
		k.release()
	}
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

// ------------------------------------------------------------------ the one call

// Enter: ONE CALL (skein_enter, plan-ka-stage5) — in the dag-cbor {arrival, time (ns)} — over st,
// the call's store (a view, or the instance's writer: the kernel writes neither), with the given read
// side (blocks by their CID bytes: an image's input and files; nil: none). Its answer and the call's
// notes: the reads it made, the chain's half, what it put (Entered.Writes). The host writes Writes and
// the answer's step in one write held to Reads and Half, or drops them. A *Refusal: the call failed
// (nothing it returned counts).
func (k *Kernel) Enter(st store.Store, in []byte, given map[string][]byte, p Peers) (Entered, error) {
	if err := k.usable(); err != nil {
		return Entered{}, err
	}
	k.bind(p, st)
	k.given = given
	defer k.unbind()
	ip, n, err := k.push(in)
	if err != nil {
		return Entered{}, err
	}
	r, err := k.x("skein_enter", 1, ip, n)
	if err != nil {
		return Entered{}, err
	}
	if err := k.free(ip, n); err != nil {
		return Entered{}, err
	}
	if r < 0 {
		return Entered{}, k.status(r)
	}
	b, err := k.result(r)
	if err != nil {
		return Entered{}, err
	}
	out, err := parseOut(b)
	if err != nil {
		return Entered{}, k.die(err)
	}
	return Entered{Out: out, Reads: k.reads, Half: k.half, Writes: k.buf.writes()}, nil
}
