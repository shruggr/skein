package host

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/machine"
)

// headersRun is router.ts HEADERS_RUN: headers per `headers` frame of the one intake.
const headersRun = 2016

// recentRuns is how many runs the holder's dedupe remembers (wasm-kernel.ts:190).
const recentRuns = 64

type headersCall struct {
	done chan struct{}
	tip  machine.ChainTip
	err  error
}

// chainNetwork (router.ts:882-885): SKEIN_NETWORK, else the genesis defaults' walletNetwork, else main.
func (h *Host) chainNetwork() string {
	if h.o.Network != "" {
		return h.o.Network
	}
	if n := h.o.Defaults["walletNetwork"]; n != "" {
		return n
	}
	return "main"
}

// TakeHeaders is the ONE header intake (router.ts:834-854): a run of headers, parents first, at height
// at, into the host chain (the kernel validates and keeps them; runs of 2016), one run at a time; then
// every loaded instance its pointer event (chainBirth) and its early proofs offered again. Settled waits
// for those.
func (h *Host) TakeHeaders(raws [][]byte, at int64) error {
	h.intake.Lock()
	err := func() error {
		t0 := time.Now()
		var tip machine.ChainTip
		for i := 0; i < len(raws); i += headersRun {
			end := i + headersRun
			if end > len(raws) {
				end = len(raws)
			}
			var err error
			if tip, err = h.chainHeaders(raws[i:end]); err != nil {
				return err
			}
		}
		if len(raws) > headersRun {
			h.say("router", fmt.Sprintf("host chain: %d headers from %d (tip %d, %d ms)", len(raws), at, tip.Height, time.Since(t0).Milliseconds()))
		}
		return nil
	}()
	h.intake.Unlock()
	if err != nil {
		return err
	}
	h.mu.Lock()
	handles := h.loaded.keyList()
	h.mu.Unlock()
	for _, hd := range handles {
		hd := hd
		h.track(func() {
			if err := h.chainBirth(hd); err != nil {
				h.say(hd, "host chain: the chain event not sent: "+err.Error())
				return
			}
			h.retryProofs(hd)
		})
	}
	return nil
}

// chainHeaders is WasmHost.chainHeaders (wasm-kernel.ts:183-192): the same run asked for again while it
// is in flight or just answered is one call, its answer shared (the last 64 runs).
func (h *Host) chainHeaders(raws [][]byte) (machine.ChainTip, error) {
	var b strings.Builder
	for _, r := range raws {
		b.WriteString(hex.EncodeToString(r))
	}
	key := b.String()
	h.recentMu.Lock()
	if c, ok := h.recent.get(key); ok {
		h.recentMu.Unlock()
		<-c.done
		return c.tip, c.err
	}
	c := &headersCall{done: make(chan struct{})}
	h.recent.set(key, c)
	for h.recent.size() > recentRuns {
		h.recent.del(h.recent.keys[0])
	}
	h.recentMu.Unlock()
	c.tip, c.err = h.chain.ChainHeaders(raws)
	close(c.done)
	if c.err != nil {
		h.recentMu.Lock()
		if x, ok := h.recent.get(key); ok && x == c {
			h.recent.del(key)
		}
		h.recentMu.Unlock()
	}
	return c.tip, c.err
}

// FindHeader: a hash's height on the host chain's active line (the kernel's `chain-holds`).
func (h *Host) FindHeader(hash string) (int64, bool, error) { return h.chain.ChainHolds(hash) }

// HostTip: the host chain's record and tip; nil when empty.
func (h *Host) HostTip() (*machine.ChainTip, error) { return h.chain.ChainTip() }

// chainBirth (router.ts:907-914): the host chain's current record as the pointer event, unless sent
// already — for a loaded instance whose table takes the event `chain`.
func (h *Host) chainBirth(handle string) error {
	h.mu.Lock()
	l, ok := h.loaded.get(handle)
	h.mu.Unlock()
	if !ok || gone(l.Machine) {
		return nil
	}
	l.mu.Lock()
	rows, has := l.rows, l.hasRows
	l.mu.Unlock()
	if !has {
		var err error
		if _, rows, err = l.Machine.Routes(); err != nil {
			return err
		}
	}
	if !images.TakesEvent(rows, chainEventName) {
		return nil
	}
	tip, err := h.chain.ChainTip()
	if err != nil || tip == nil {
		return err
	}
	return h.chainEvent(handle, *tip)
}

// chainEvent (router.ts:894-904): the pointer event for handle through AdmitEvent, unless that record
// was sent already since its start.
func (h *Host) chainEvent(handle string, tip machine.ChainTip) error {
	key := cbor.CID(tip.Root).String()
	h.mu.Lock()
	if h.sentChain[handle] == key {
		h.mu.Unlock()
		return nil
	}
	h.sentChain[handle] = key
	h.mu.Unlock()
	if _, err := h.AdmitEvent(handle, chainEventName, chainRecord(tip)); err != nil {
		h.mu.Lock()
		if h.sentChain[handle] == key {
			delete(h.sentChain, handle)
		}
		h.mu.Unlock()
		return err
	}
	return nil
}
