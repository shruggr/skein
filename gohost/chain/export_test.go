package chain

import (
	"context"
	"fmt"

	"github.com/shruggr/skein/gohost/store"
)

// Hooked: every read s's module asks is seen by f first (the tests' look at `validated` and
// `verified`).
func Hooked(s *Service, f func(v []byte)) {
	s.mod = func(ctx context.Context, frame []byte) ([]byte, error) {
		p := pendingOf(ctx)
		return s.callWith(frame, func(view func() (store.View, error), v []byte) ([]byte, error) {
			f(v)
			return s.Read(viewWith(view, p), v)
		})
	}
}

// What the external tests (package chain_test) read of the package's insides.

// CodecBitcoinBlock: a header block's CID codec.
const CodecBitcoinBlock = codecBitcoinBlock

// OwedKey: the owed note a header write that moved the tip fact to version v leaves.
func OwedKey(v uint64) []byte { return owedKey(v) }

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
	return &memory{hs: append([]held(nil), s.mem.hs...), tip: s.mem.tip, tipH: s.mem.tipH, tipV: s.mem.tipV, tipC: s.mem.tipC}
}

// Equal: m holds the chain x holds.
func (m *memory) Equal(x *memory) bool { return m.equal(x) }

// Heights: how many heights memory holds a header fact of.
func (m *memory) Heights() int { return len(m.hs) }

// At: the version of the header fact at height h, whether it names a header (false: "no header").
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
