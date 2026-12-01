// Package machine is one instance's machine as the host holds it: the port of the Node host's
// KernelSurface (src/host/kernel.ts:82-153) and WasmKernel / Machine (src/host/wasm-kernel.ts:46-309)
// over a kernel.Runner (the worker's equivalent: kernel.Runner.Frame is wasm-worker.ts's handle()).
//
// Calls are frames dag-cbor {op, v}; the reply {ok} | {error, rejected?} is settled as the Node
// host's Machine settles it (wasm-kernel.ts:105-109). Busy counts the calls in flight both ways
// (the kernel's wallet requests included: wasm-kernel.ts:268-270, :286-289), Last the time of the
// last call's start or end (the host's idle reap reads both).
package machine

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/kernel"
)

// Stamp is a log stamp [sec, nsec] (src/runtime/syscalls.ts:18).
type Stamp [2]int64

// MsStamp is msStamp (syscalls.ts:21): [floor(ms/1000), (ms%1000)*1e6].
func MsStamp(ms int64) Stamp {
	sec := ms / 1000
	if ms%1000 != 0 && ms < 0 {
		sec--
	}
	return Stamp{sec, (ms % 1000) * 1_000_000}
}

// Rejected is a reply {error, rejected} (wasm-kernel.ts:105-109: the runtime's Rejected); Error()
// is the error text.
type Rejected struct{ Reason, Message string }

func (r *Rejected) Error() string { return r.Message }

// Machine is one machine: an instance's, or the host chain's holder.
type Machine struct {
	r      *kernel.Runner
	calls  atomic.Int64
	wallet atomic.Int64
	mu     sync.Mutex
	last   time.Time
}

// Open makes an instance's machine over s (the worker's `kernel.open(1)`). h.Wallet, when given, is
// counted in Busy while it runs.
func Open(e *kernel.Engine, s kernel.Store, h kernel.Hooks) (*Machine, error) {
	m := &Machine{last: time.Now()}
	r, err := e.Run(s, m.hooks(h))
	if err != nil {
		return nil, err
	}
	m.r = r
	return m, nil
}

// OpenChain makes the host chain's holder over s (the worker's chain mode: skein_open_chain(1,
// network)).
func OpenChain(e *kernel.Engine, s kernel.Store, network string, h kernel.Hooks) (*Machine, error) {
	m := &Machine{last: time.Now()}
	r, err := e.RunChain(s, network, m.hooks(h))
	if err != nil {
		return nil, err
	}
	m.r = r
	return m, nil
}

func (m *Machine) hooks(h kernel.Hooks) kernel.Hooks {
	if h.Wallet == nil {
		return h
	}
	w := h.Wallet
	h.Wallet = func(req []byte) ([]byte, error) {
		m.wallet.Add(1)
		defer func() { m.wallet.Add(-1); m.touch() }()
		return w(req)
	}
	return h
}

func (m *Machine) touch() {
	m.mu.Lock()
	m.last = time.Now()
	m.mu.Unlock()
}

// Busy: the calls in flight in both directions (the host stops a machine only at 0).
func (m *Machine) Busy() int { return int(m.calls.Load() + m.wallet.Load()) }

// Last: when a call last started or ended.
func (m *Machine) Last() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

// Done is closed when the machine has ended (stopped, or its instance panicked).
func (m *Machine) Done() <-chan struct{} { return m.r.Done() }

// Call sends {op, v} (v nil: null) and settles the reply: {ok} → ok; {error, rejected} →
// *Rejected; {error} → an error with that text. The machine gone: "the kernel's worker exited
// (<code>)" for a call that was pending (1 after a panic, 0 after a stop), "the kernel's worker is
// gone" for a call made after (wasm-kernel.ts:86-96).
func (m *Machine) Call(op string, v any) (any, error) {
	select {
	case <-m.r.Done():
		return nil, errors.New("the kernel's worker is gone")
	default:
	}
	m.calls.Add(1)
	m.touch()
	defer func() { m.calls.Add(-1); m.touch() }()
	return m.frame(op, v)
}

func (m *Machine) frame(op string, v any) (any, error) {
	frame, err := cbor.Encode(map[string]any{"op": op, "v": v})
	if err != nil {
		return nil, err
	}
	reply, err := m.r.Frame(frame)
	if err != nil {
		code := 0
		if errors.Is(err, kernel.ErrDead) {
			code = 1
		}
		return nil, fmt.Errorf("the kernel's worker exited (%d)", code)
	}
	d, err := cbor.Decode(reply)
	if err != nil {
		return nil, err
	}
	f, _ := d.(map[string]any)
	if rej, ok := f["rejected"].(string); ok {
		return nil, &Rejected{Reason: rej, Message: jsString(f["error"])}
	}
	if e, ok := f["error"].(string); ok {
		return nil, errors.New(e)
	}
	return f["ok"], nil
}

// Stop ends the machine: the "stop" frame (what is queued before it finishes), then the runner's
// end awaited (WasmKernel.stop, wasm-kernel.ts:301-306). The caller closes the Set.
func (m *Machine) Stop() error {
	select {
	case <-m.r.Done():
		return nil
	default:
	}
	_, _ = m.frame("stop", nil) // it exited: nothing to do
	return m.r.Stop()
}

// jsString: String(x) for the values a reply's error can hold.
func jsString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "undefined"
	}
	return fmt.Sprint(v)
}
