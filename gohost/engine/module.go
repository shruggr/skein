package engine

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// The wiring the host's library modules (gohost/chain, gohost/auth, gohost/signer) share: the check
// of a module's imports, the pool of idle instances, and the `skein_peer.take` / `skein_peer.notify`
// imports over the PeerState an instance embeds. What each module's calls answer, and its
// `skein_peer.request`, stay the module's own.

// CheckImports: nil when every function import of a module (got) is one of defs, by module, name and
// type; else the error "<who>: the module's imports are not this host's: …" naming each other one.
func CheckImports(who string, got []FuncImport, defs []HostDef) error {
	sig := func(mod, name string, ps, rs []ValType) string {
		return fmt.Sprintf("%s.%s%v%v", mod, name, ps, rs)
	}
	want := map[string]string{}
	for _, d := range defs {
		want[d.Module+"."+d.Name] = sig(d.Module, d.Name, d.Params, d.Results)
	}
	var diff []string
	for _, f := range got {
		s := sig(f.Module, f.Name, f.Params, f.Results)
		if w, ok := want[f.Module+"."+f.Name]; !ok || w != s {
			diff = append(diff, "the module imports "+s)
		}
	}
	if len(diff) > 0 {
		sort.Strings(diff)
		return fmt.Errorf("%s: the module's imports are not this host's: %s", who, strings.Join(diff, "; "))
	}
	return nil
}

// Span: mem[p : p+n], or an error when that is outside it.
func Span(mem []byte, p, n uint32) ([]byte, error) {
	if uint64(p)+uint64(n) > uint64(len(mem)) {
		return nil, fmt.Errorf("[%d, %d) is outside the module's %d bytes", p, uint64(p)+uint64(n), len(mem))
	}
	return mem[p : p+n], nil
}

// PeerState: what a module instance's skein_peer imports keep — the instance, the answer held for
// `take`, and the fault that discards the instance (set by an import; the call reads it).
type PeerState struct {
	Inst  Instance
	Held  []byte
	Fault error
}

// Peer: the state (an instance type that embeds PeerState is Peered).
func (p *PeerState) Peer() *PeerState { return p }

// Peered: an instance type that embeds PeerState; its imports' Caller.Data is it.
type Peered interface{ Peer() *PeerState }

// PeerTake: the skein_peer.take(ptr) import — the held answer into the module's memory. prefix
// leads the fault's text.
func PeerTake(prefix string) HostFunc {
	return func(c Caller, s []uint64) error {
		in := c.Data().(Peered).Peer()
		d, err := Span(in.Inst.Memory(), uint32(s[0]), uint32(len(in.Held)))
		if err != nil {
			in.Fault = fmt.Errorf("%sskein_peer.take: %w", prefix, err)
			return in.Fault
		}
		copy(d, in.Held)
		return nil
	}
}

// PeerNotify: the skein_peer.notify(op, n, v, vn) import — `panic` (the module traps next: its text,
// after prefix, the fault); anything else is ignored.
func PeerNotify(prefix string) HostFunc {
	return func(c Caller, s []uint64) error {
		in := c.Data().(Peered).Peer()
		mem := in.Inst.Memory()
		op, err := Span(mem, uint32(s[0]), uint32(s[1]))
		if err != nil {
			return nil
		}
		if string(op) == "panic" {
			v, _ := Span(mem, uint32(s[2]), uint32(s[3]))
			in.Fault = fmt.Errorf("%s%s", prefix, v)
		}
		return nil
	}
}

// Idle: a module's idle instances, kept for the next call — at most GOMAXPROCS, none whose memory
// grew past maxMemory. Safe for concurrent use.
type Idle[T Peered] struct {
	maxMemory int
	errClosed error

	mu     sync.Mutex
	idle   []T
	max    int
	closed bool
}

// NewIdle: an empty pool; a Borrow after Close fails with errClosed.
func NewIdle[T Peered](maxMemory int, errClosed error) *Idle[T] {
	return &Idle[T]{maxMemory: maxMemory, errClosed: errClosed, max: runtime.GOMAXPROCS(0)}
}

// Borrow: an idle instance, or a new one from fresh.
func (p *Idle[T]) Borrow(fresh func() (T, error)) (T, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		var zero T
		return zero, p.errClosed
	}
	if n := len(p.idle); n > 0 {
		in := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return in, nil
	}
	p.mu.Unlock()
	return fresh()
}

// GiveBack: the instance kept idle when its call went well (ok), the pool is open and not full, and
// its memory is within maxMemory; else closed.
func (p *Idle[T]) GiveBack(in T, ok bool) {
	inst := in.Peer().Inst
	p.mu.Lock()
	keep := ok && !p.closed && len(p.idle) < p.max && len(inst.Memory()) <= p.maxMemory
	if keep {
		p.idle = append(p.idle, in)
	}
	p.mu.Unlock()
	if !keep {
		inst.Close()
	}
}

// Close: every idle instance closed; later Borrows fail. Calls running finish.
func (p *Idle[T]) Close() {
	p.mu.Lock()
	idle := p.idle
	p.idle, p.closed = nil, true
	p.mu.Unlock()
	for _, in := range idle {
		in.Peer().Inst.Close()
	}
}
