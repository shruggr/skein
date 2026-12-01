package host

import "github.com/shruggr/skein/host-go/hostdb"

// The fuel ledger (router.ts:1646-1660): what reads and refusals cost, by instance, caller and op, kept in
// memory and written to host.db every LedgerMs (and at Close), never to a log.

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
