package host

// The facts service (BUILD-pool-services S1; the planner's rulings Q1-Q3 on plan-pool-services.md): a
// check, a read row or a kernel call of an instance P reads the facts of ONE other instance T of this
// host by the kernel's `facts` import (an `events` query, {name | prefix, after?, limit?, latest?}). The
// app holds the service by its manifest (`services: ["facts"]`) and the kernel checks that grant; a
// step and a recheck are refused by the kernel. WHICH instance P reads is the HOST's wiring, as the
// chain node is: the host's own record of P, FactsKey(P) → dag-cbor {instance: T}, written when the host
// makes P (CreateReading or CreateReadingGranting: in process, and the admin socket's create with
// "facts") and nowhere else. The
// kernel's request names no instance.
//
// The answer: the kernel's `events` with the query on a NESTED view of T (no slot, never waits; no code
// of T runs; nothing is written in T or the node) → {rows}. Refused (the kernel carries the text): no
// instance wired to P; T stopped (BUILD-host H5: a stopped instance is not read); T has no state. A
// kernel borrowed by that view has no facts peer (no read through a read).

import (
	"context"
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// factsTag: the host record of an instance's wired facts instance, 'f' ‖ handle (dag-cbor {instance}).
const factsTag = 'f'

// FactsKey: the host record naming the instance whose facts handle reads.
func FactsKey(handle string) []byte { return append([]byte{factsTag}, handle...) }

// ErrFactsWiring: a facts wiring the host does not take (no instance named).
var ErrFactsWiring = errors.New("host: the facts wiring names no instance")

// CreateReading: the instance handle made from image (Maker.Create), then wired to read the facts of
// the instance facts (its host record written). facts need not exist yet: a read of an instance that
// is not there is refused at the read. A failure after the making: the instance exists, unwired (its
// reads are refused); the error says so.
func (h *Host) CreateReading(ctx context.Context, handle, image, facts string) (boot.Instance, error) {
	return h.CreateReadingGranting(ctx, handle, image, facts, nil)
}

// CreateReadingGranting (BUILD-host-2 K1): CreateReading, with grants written at the making
// (Maker.CreateGranting: {role: [identity key hex, …]} added to the image's etc/config.json as the
// kernel reads it). A product that makes an instance for itself names its own key under "root": the
// kernel then makes the instance owned from its first entry and drops its claim row
// (kernel-zig/src/boot_rules.zig:367-379), so it is never unclaimed. Nil or empty grants: exactly
// CreateReading.
func (h *Host) CreateReadingGranting(ctx context.Context, handle, image, facts string, grants map[string][]string) (boot.Instance, error) {
	if facts == "" {
		return boot.Instance{}, ErrFactsWiring
	}
	in, err := h.m.CreateGranting(ctx, handle, image, grants)
	if err != nil {
		return in, err
	}
	if err := h.st.PutRecords(store.KV{Key: FactsKey(handle), Value: dagcbor.MustEncode(map[string]any{"instance": facts})}); err != nil {
		return in, fmt.Errorf("host: %s was made; its facts wiring (%s) was not written: %w", handle, facts, err)
	}
	return in, nil
}

// FactsOf: the instance whose facts handle reads (false: none wired).
func (h *Host) FactsOf(handle string) (string, bool, error) {
	v, ok, err := h.st.Record(FactsKey(handle))
	if err != nil || !ok {
		return "", false, err
	}
	m, err := dagcbor.Map(v)
	if err != nil {
		return "", false, fmt.Errorf("host: the facts record of %s: %w", handle, err)
	}
	t, _ := m["instance"].(string)
	if t == "" {
		return "", false, fmt.Errorf("host: the facts record of %s names no instance", handle)
	}
	return t, true, nil
}

// answerFacts: pool.Config.Facts — the asking instance's wired instance read (see the file comment).
func (h *Host) answerFacts(ctx context.Context, from *pool.Asker, v []byte) ([]byte, error) {
	q, err := dagcbor.Map(v)
	if err != nil {
		return nil, errors.New("facts: the query is not a dag-cbor map")
	}
	p := from.Handle()
	t, ok, err := h.FactsOf(p)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no instance is wired to %s", p)
	}
	if h.Stopped(t) {
		return nil, fmt.Errorf("the instance %s wired to %s is stopped", t, p)
	}
	var r kernel.Reply
	err = from.View(ctx, t, func(c *pool.Call) error {
		var err error
		r, err = c.Op("events", q)
		return err
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, fmt.Errorf("the instance %s wired to %s has no state", t, p)
	}
	if err != nil {
		return nil, fmt.Errorf("the events of %s: %w", t, err)
	}
	if r.Error != "" {
		return nil, fmt.Errorf("the events of %s: %s", t, r.Error)
	}
	return dagcbor.Encode(map[string]any{"rows": dagcbor.Raw(r.OK)})
}
