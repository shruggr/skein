package store

import (
	"context"
	"sync"
)

// Passed: the txids whose scripts the chain's check passed during ONE arrival's calls — its view pass
// and every rerun of its job (plan-ka-stage5 A-2, C-4). A rerun works the chain's half out again from
// a fresh read; the scripts it already ran are not run again: the chain's `validated` read asks this
// note before the host's shared validated set, and `verified` adds to both. Only ever a reason to
// skip running scripts again, never a fact. It lives on the arrival's context (WithPassed).
type Passed struct {
	mu  sync.Mutex
	ids map[[32]byte]struct{}
}

type passedKey struct{}

// WithPassed: ctx carrying a Passed note — the one it carries already, else a new empty one.
func WithPassed(ctx context.Context) context.Context {
	if PassedIn(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, passedKey{}, &Passed{})
}

// PassedIn: the note ctx carries, or nil.
func PassedIn(ctx context.Context) *Passed {
	p, _ := ctx.Value(passedKey{}).(*Passed)
	return p
}

// Has: whether txid's scripts passed in this arrival's calls (a nil note: none).
func (p *Passed) Has(txid [32]byte) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.ids[txid]
	return ok
}

// Add: txid's scripts passed (a nil note: nothing kept).
func (p *Passed) Add(txid [32]byte) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ids == nil {
		p.ids = map[[32]byte]struct{}{}
	}
	p.ids[txid] = struct{}{}
}
