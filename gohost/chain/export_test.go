package chain

import (
	"context"
	"fmt"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Hooked: every read s's module asks is seen by f first (the tests' look at `validated` and
// `verified`), then answered as production's run answers it (service.go run): the arrival's Passed
// note included (store.PassedIn). A call made with AfterOp's ctx runs its f once it returns.
func Hooked(s *Service, f func(v []byte)) {
	s.mod = func(ctx context.Context, frame []byte) ([]byte, error) {
		p, note := pendingOf(ctx), store.PassedIn(ctx)
		b, err := s.callWith(frame, func(view func() (store.View, error), v []byte) ([]byte, error) {
			f(v)
			return s.read(viewWith(view, p), v, note)
		})
		if a, ok := ctx.Value(afterKey{}).(*afterOp); ok {
			if m, e := dagcbor.Map(frame); e == nil && m["op"] == a.op {
				a.once.Do(a.f)
			}
		}
		return b, err
	}
}

type afterKey struct{}

type afterOp struct {
	op   string
	f    func()
	once sync.Once
}

// AfterOp: ctx whose first call of the module's op (a service hooked by Hooked) runs f once it
// returns, on the caller's goroutine, before the caller goes on: for `headers`, between the header
// method's reads and its write.
func AfterOp(ctx context.Context, op string, f func()) context.Context {
	return context.WithValue(ctx, afterKey{}, &afterOp{op: op, f: f})
}

// KeepValidated: s's shared validated set keeps at most n txids from now (0: none; what it holds
// beyond n is dropped), so a test can tell the arrival's Passed note from the shared set.
func KeepValidated(s *Service, n int) {
	r := &s.validated
	r.mu.Lock()
	defer r.mu.Unlock()
	r.max = n
	for len(r.order) > r.max {
		delete(r.set, r.order[0])
		r.order = r.order[1:]
	}
}

// What the external tests (package chain_test) read of the package's insides.

// CodecBitcoinBlock: a header block's CID codec.
const CodecBitcoinBlock = codecBitcoinBlock

// MemEqualsStore: nil when the chain the store holds, loaded as at start, is s's memory.
func MemEqualsStore(s *Service) error {
	m, err := load(s.st)
	if err != nil || m == nil {
		return fmt.Errorf("load: %v %v", m, err)
	}
	if !s.mem.equal(m) {
		live := s.mem
		live.mu.RLock()
		defer live.mu.RUnlock()
		return fmt.Errorf("memory (%d heights, tip %d#%d) is not the store's (%d heights, tip %d#%d)",
			len(live.hs), live.tip, live.tipV, len(m.hs), m.tip, m.tipV)
	}
	return nil
}

// Mem: a copy of s's memory.
func Mem(s *Service) *memory {
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	by := make(map[chainhash.Hash]uint32, len(s.mem.by))
	for k, v := range s.mem.by {
		by[k] = v
	}
	return &memory{hs: append([]held(nil), s.mem.hs...), by: by, tip: s.mem.tip, tipH: s.mem.tipH, tipV: s.mem.tipV, tipC: s.mem.tipC}
}

// Equal: m holds the chain x holds.
func (m *memory) Equal(x *memory) bool { return m.equal(x) }

// Heights: how many heights memory holds a header fact of.
func (m *memory) Heights() int { return len(m.hs) }

// At: the version of the header fact at height h, whether it names a header (false: the zero hash).
func (m *memory) At(h uint32) (version uint64, header bool) {
	if int(h) >= len(m.hs) {
		return 0, false
	}
	return m.hs[h].version, m.hs[h].header
}

// Stale: a header write's outcome is unknown; memory is reloaded before the next.
func Stale(s *Service) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mem.stale
}

// HeaderNow: the header fact at height h as a reader of memory finds it at this moment, without
// waiting: readable false while memory is held for a header write (a reader waits for it).
func HeaderNow(s *Service, h uint32) (header, readable bool) {
	if !s.mem.mu.TryRLock() {
		return false, false
	}
	defer s.mem.mu.RUnlock()
	return int(h) < len(s.mem.hs) && s.mem.hs[h].header, true
}

// OwedKey: the owed note a header write that moved the tip fact to version v leaves.
func OwedKey(v uint64) []byte { return owedKey(v) }
