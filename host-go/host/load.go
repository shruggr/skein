package host

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/wallet"
)

// chainEventName is the chain pointer event's name (router.ts CHAIN_EVENT = DEFAULT_BOX): the chain
// app's event row.
const chainEventName = "chain"

// Hydrate is the instance's machine, started (router.ts hydrate/load :1139-1212) if it is not loaded: one
// load per handle at a time, shared by every caller.
func (h *Host) Hydrate(handle string) (*Loaded, error) {
	h.mu.Lock()
	if l, ok := h.loaded.get(handle); ok && !gone(l.Machine) {
		h.mu.Unlock()
		return l, nil
	}
	if c := h.loading[handle]; c != nil {
		h.mu.Unlock()
		<-c.done
		return c.l, c.err
	}
	c := &loadCall{done: make(chan struct{})}
	h.loading[handle] = c
	h.mu.Unlock()
	c.l, c.err = h.load(handle)
	h.mu.Lock()
	delete(h.loading, handle)
	h.mu.Unlock()
	close(c.done)
	return c.l, c.err
}

// load (router.ts:1150-1212): the row (enabled, or being created), its signer's identity against the
// recorded one, its machine opened over its set, the store's genesis checked against the identity, the
// kernel started (what it resumes runs before its next call), the identity recorded, the first chain
// pointer event inside the load; then the route table followed and the announcement catch-up queued.
func (h *Host) load(handle string) (*Loaded, error) {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil, errors.New("the router is stopping")
	}
	h.announceHeld[handle] = true
	unpublished := h.unpublished[handle]
	h.mu.Unlock()
	row, ok, err := h.o.DB.Get(handle)
	if err != nil {
		return nil, err
	}
	if !ok || (row.Status != "enabled" && !unpublished) {
		return nil, fmt.Errorf("no enabled instance %s", handle)
	}
	w := h.o.Keys.Wallet(handle, h.rand)
	identity := w.IdentityKey()
	if row.Identity != nil && *row.Identity != "" && *row.Identity != identity {
		return nil, fmt.Errorf("its signer is %s, not the recorded identity %s", short(identity), short(*row.Identity))
	}
	m, err := h.open(row, w)
	if err != nil {
		return nil, err
	}
	g, err := h.started(handle, row, identity, m)
	if err != nil {
		_ = h.stopMachine(handle, m)
		return nil, err
	}
	// #119/#126/#138: the apps' subscriptions, beacons and liveness, read from the log (a libp2p host only).
	subs, beacons, live := h.foldMembership(handle)
	l := &Loaded{Row: row, Identity: identity, Wallet: w, Machine: m, Genesis: g, subs: subs, beacons: beacons, live: live}
	// Its node (its apps' membership). An admission the load's own steps announced found no node yet: the
	// catch-up, after the node, publishes it.
	h.syncDispatch(l, true)
	h.catchUpAnnouncements(l)
	h.mu.Lock()
	h.loaded.set(handle, l)
	h.mu.Unlock()
	// The settled sync design: the peers each overlay topic's beats came from (host.db), asked at once.
	if h.o.Sync != nil {
		go func() {
			if err := h.askKnownPeers(l); err != nil {
				h.say(handle, "sync: the known peers not asked: "+err.Error())
			}
		}()
	}
	h.say("router", fmt.Sprintf("hydrated %s (%s)", handle, short(identity)))
	return l, nil
}

func (h *Host) started(handle string, row hostdb.Row, identity string, m *machine.Machine) (map[string]any, error) {
	tip, err := m.Tip()
	if err != nil {
		return nil, err
	}
	if tip == nil {
		return nil, errors.New("its store is empty: an instance starts from a tree (an image, or skein-host add --image/--boot/--packet), and none was loaded into it")
	}
	g, err := m.Genesis()
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, errors.New("the store's log does not start with a genesis this kernel reads (format 3, #40): start a new store (re-genesis)")
	}
	if gid := keyHex(g["identity"]); gid != identity {
		return nil, fmt.Errorf("the signer (%s) is not this instance's identity (%s)", short(identity), short(gid))
	}
	if err := m.Start(); err != nil {
		return nil, err
	}
	h.say(handle, fmt.Sprintf("skein runtime %s (%s@%s) · wasm kernel · db %s", identity, row.Handle, row.Domain, storeSpec(row)))
	go func() { _ = m.Idle() }() // busy until what start resumed is done
	if row.Identity == nil || *row.Identity == "" {
		if _, err := h.o.DB.Add(handle, hostdb.Fields{Identity: &identity}); err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	delete(h.sentChain, handle)
	h.mu.Unlock()
	if err := h.firstChainEvent(handle, m); err != nil {
		return nil, err
	}
	return g, nil
}

// storeSpec is index-store.ts storeSpec: a set of the host's store is `<store>#<handle>`.
func storeSpec(row hostdb.Row) string { return row.Store + "#" + row.Handle }

// keyHex is genesis.ts keyHex: bytes as hex, else String(k).
func keyHex(k any) string {
	switch x := k.(type) {
	case []byte:
		return hex.EncodeToString(x)
	case cbor.CID:
		return hex.EncodeToString(x)
	case nil:
		return "undefined"
	}
	return jsString(k)
}

// open is WasmHost.open (wasm-kernel.ts:146-162): the instance's machine over its set of the host's
// store; a machine of the handle being stopped is waited for, one running is refused.
func (h *Host) open(row hostdb.Row, w *wallet.Wallet) (*machine.Machine, error) {
	handle := row.Handle
	if row.Store != h.o.Spec {
		return nil, fmt.Errorf("its store %s is no set of this host's store (%s)", storeSpec(row), h.o.Spec)
	}
	h.mu.Lock()
	had := h.views[handle]
	h.mu.Unlock()
	if had != nil && !gone(had.m) {
		if !had.stopping.Load() {
			return nil, fmt.Errorf("kernel %s: open already", handle)
		}
		<-had.m.Done()
	}
	set, err := h.o.Store.Set(handle, false)
	if err != nil {
		return nil, err
	}
	hooks := kernel.Hooks{Notify: func(op string, v []byte) { h.notify(handle, op, v) }}
	if w != nil {
		hooks.Wallet = w.KernelHook()
	}
	m, err := machine.Open(h.o.Kernel, set, hooks)
	if err != nil {
		return nil, err
	}
	v := &view{m: m}
	h.mu.Lock()
	h.views[handle] = v
	h.mu.Unlock()
	go h.watch(handle, v)
	return m, nil
}

// watch: the machine's end (the worker's `exited`, router.ts:1164-1167) — off the loaded instances;
// an end the host did not ask for (a panic) is a line.
func (h *Host) watch(handle string, v *view) {
	<-v.m.Done()
	h.mu.Lock()
	if l, ok := h.loaded.get(handle); ok && l.Machine == v.m {
		h.loaded.del(handle)
	}
	if h.views[handle] == v {
		delete(h.views, handle)
	}
	h.mu.Unlock()
	if !v.stopping.Load() {
		h.say(handle, "kernel exited (code 1)")
	}
}

// stopMachine stops a machine the host holds (WasmKernel.stop): marked stopping first, so a reopen of
// the handle waits for its end.
func (h *Host) stopMachine(handle string, m *machine.Machine) error {
	h.mu.Lock()
	if v := h.views[handle]; v != nil && v.m == m {
		v.stopping.Store(true)
	}
	h.mu.Unlock()
	return m.Stop()
}

// notify: a notice from the instance's machine (WasmKernel.onNotify, wasm-kernel.ts:274-279), on its
// goroutine, in order.
func (h *Host) notify(handle, op string, v []byte) {
	switch op {
	case "emit":
		d, err := cbor.Decode(v)
		if err != nil {
			h.say(handle, "router: emit: "+err.Error())
			return
		}
		out, _ := d.(map[string]any)
		h.deliver(handle, out)
	case "answered":
		a, err := machine.AnsweredOf(v)
		if err != nil {
			h.say(handle, "router: answered: "+err.Error())
			return
		}
		h.answers.Notice(a)
	case "say", "panic":
		h.say(handle, string(v))
	}
}

// firstChainEvent (router.ts:921-929): when the instance's table takes the event `chain` and the host
// chain holds a tip, the pointer event through CHECK and COMMIT on the machine being loaded (not through
// Serial: that would hydrate, and wait on this load), recorded as sent. A refusal fails the load.
func (h *Host) firstChainEvent(handle string, m *machine.Machine) error {
	_, rows, err := m.Routes()
	if err != nil {
		return err
	}
	if !images.TakesEvent(rows, chainEventName) {
		return nil
	}
	tip, err := h.chain.ChainTip()
	if err != nil || tip == nil {
		return err
	}
	o, err := door.Carry(context.Background(), m, machine.Arrival{Event: chainRecord(*tip), Name: chainEventName}, h.now(), nil, nil)
	if err != nil {
		return err
	}
	if o.Kind == "refused" {
		return &door.Refused{Answer: o.Refusal}
	}
	h.mu.Lock()
	h.sentChain[handle] = cbor.CID(tip.Root).String()
	h.mu.Unlock()
	return nil
}

// chainRecord: the chain pointer event (SPEC 4 [D]): {kind: "chain", root, height}.
func chainRecord(tip machine.ChainTip) map[string]any {
	return map[string]any{"kind": "chain", "root": cbor.CID(tip.Root), "height": tip.Height}
}

// syncDispatch (router.ts:1392-1408): the route table read; when it moved since it was last followed
// (or `first`), the rows kept and — not `first`: the load sent it — an app taking the event `chain`
// installed into the running instance gets the chain pointer event now; with a libp2p host, an uninstalled
// app's beacons and liveness stop and the node is declared again (followRows). A failure is a line.
func (h *Host) syncDispatch(l *Loaded, first bool) {
	if gone(l.Machine) {
		return
	}
	handle := l.Row.Handle
	tip, rows, err := l.Machine.Routes()
	if err != nil {
		h.say(handle, "the route table not read: "+err.Error())
		return
	}
	key := ""
	if tip != nil {
		key = cbor.CID(tip).String()
	}
	l.mu.Lock()
	if !first && key == l.dispatchTip {
		l.mu.Unlock()
		return
	}
	l.dispatchTip = key
	l.rows = rows
	l.hasRows = true
	l.mu.Unlock()
	if !first && images.TakesEvent(rows, chainEventName) {
		h.track(func() {
			if err := h.chainBirth(handle); err != nil {
				h.say(handle, "host chain: the install event not sent: "+err.Error())
			}
		})
	}
	h.followRows(l, first)
}

// settle (router.ts:1379-1383): the machine busy until it has processed what was committed (its
// `idle`), then the route table followed.
func (h *Host) settle(l *Loaded) {
	h.track(func() {
		if err := l.Machine.Idle(); err != nil {
			h.say(l.Row.Handle, "the route table not followed: "+err.Error())
			return
		}
		h.syncDispatch(l, false)
	})
}

// SyncRows: the paths of the instance's sync rows (router.ts:1874-1876) — each app's `/<app>/sync`
// its table holds a request row at: the host's, not offered over HTTP.
func (h *Host) SyncRows(handle string) map[string]bool {
	out := map[string]bool{}
	h.mu.Lock()
	l, ok := h.loaded.get(handle)
	h.mu.Unlock()
	if !ok {
		return out
	}
	l.mu.Lock()
	rows := l.rows
	l.mu.Unlock()
	for _, r := range rows {
		p, _ := r["path"].(string)
		if r["kind"] == "request" && p == "/"+images.RowApp(r)+"/sync" {
			out[p] = true
		}
	}
	return out
}
