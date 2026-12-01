package host

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/machine"
)

// Carry is one arrival through the instance (router.ts carryIn :570-577): hydrated, CHECK then COMMIT
// (door.Carry; ctx the client's connection, the wait ending when the host stops), a read's or a
// refusal's fuel to the ledger, a committed step followed (settle). The front's calls are counted
// in flight (Close waits for them).
func (h *Host) Carry(ctx context.Context, handle string, a machine.Arrival) (door.Outcome, error) {
	h.inflight.add(1)
	defer h.inflight.add(-1)
	return h.carryIn(ctx, handle, a)
}

func (h *Host) carryIn(ctx context.Context, handle string, a machine.Arrival) (door.Outcome, error) {
	l, err := h.Hydrate(handle)
	if err != nil {
		return door.Outcome{}, err
	}
	o, err := door.Carry(ctx, l.Machine, a, h.now(), &h.answers, h.stopping)
	if err != nil {
		return door.Outcome{}, err
	}
	switch o.Kind {
	case "read":
		h.charge(handle, hexOr(o.Principal), "read", o.Fuel)
	case "refused":
		h.charge(handle, hexOr(o.Refusal.Principal), "refused", o.Refusal.Fuel)
	default:
		h.settle(l)
	}
	return o, nil
}

func hexOr(b []byte) string {
	if b == nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// AdmitEvent is an event from the host's own wiring (router.ts:585-592: the chain pointer, a merkle
// proof, a deploy BEEF): {event, name} through CHECK then COMMIT, in the order the host made them
// (Serial). The entry; refused (nothing written): *door.Refused.
func (h *Host) AdmitEvent(handle, name string, ev map[string]any) ([]byte, error) {
	var entry []byte
	err := h.Serial(handle, func() error {
		o, err := h.carryIn(context.Background(), handle, machine.Arrival{Event: ev, Name: name})
		if err != nil {
			return err
		}
		switch o.Kind {
		case "refused":
			return &door.Refused{Answer: o.Refusal}
		case "read":
			return fmt.Errorf("%s: an event row answered as a read", name)
		}
		entry = o.Entry
		return nil
	})
	return entry, err
}

// ------------------------------------------------------------------ the fuel ledger (router.ts:1646-1660)

func (h *Host) charge(instance, caller, op string, fuel int64) {
	k := instance + "\x00" + caller + "\x00" + op
	h.mu.Lock()
	defer h.mu.Unlock()
	x, ok := h.owed.get(k)
	if !ok {
		x = &hostdb.Charge{Instance: instance, Caller: caller, Op: op}
		h.owed.set(k, x)
	}
	x.Calls++
	x.Fuel += fuel
}

// flushLedger writes what calls cost since the last flush (host.db, never the log).
func (h *Host) flushLedger() {
	h.mu.Lock()
	if h.owed.size() == 0 {
		h.mu.Unlock()
		return
	}
	var rows []hostdb.Charge
	for _, c := range h.owed.values() {
		rows = append(rows, *c)
	}
	h.owed = newOrdered[*hostdb.Charge]()
	h.mu.Unlock()
	if err := h.o.DB.Charge(rows); err != nil {
		h.say("router", "ledger: "+err.Error())
	}
}
