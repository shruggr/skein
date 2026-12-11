package kernel

import (
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// The skein_call ops as methods: one line each. A new op is one more line here (or none: Op takes
// any op).

// Check: CHECK of an arrival (`check`): {refused} | {ready} | {read} | {thread} (the same request's
// thread, there already). An arrival is a request
// {request, time, base?} or a ping {name: <route>, event: {source, fact}, time}.
func (k *Kernel) Check(arrival any) (Reply, error) {
	// Design 2b-2: the CHECK's reads of the instance's own keys are noted (Reply.Reads, Range.Own) by
	// the same wrapping as another source's, on a view and on a writer alike.
	if own := k.stores[1]; own != nil {
		k.stores[1] = &noted{Store: own, k: k, own: true}
		defer func() { k.stores[1] = own }()
	}
	return k.Op("check", arrival)
}

// Commit: COMMIT of the READY a check made, handed back as the kernel encoded it.
func (k *Kernel) Commit(ready dagcbor.Raw) (Reply, error) { return k.Op("commit", ready) }

// CallProgram: the kernel's `call` op: {program, fn, arg, caller?, now}.
func (k *Kernel) CallProgram(v any) (Reply, error) { return k.Op("call", v) }

func (k *Kernel) Tip() (Reply, error)             { return k.Op("tip", nil) }
func (k *Kernel) Get(c cid.Cid) (Reply, error)    { return k.Op("get", c) }
func (k *Kernel) Has(c cid.Cid) (Reply, error)    { return k.Op("has", c) }
func (k *Kernel) Head(name string) (Reply, error) { return k.Op("head", name) }
func (k *Kernel) Genesis() (Reply, error)         { return k.Op("genesis", nil) }
func (k *Kernel) Routes() (Reply, error)          { return k.Op("routes", nil) }

// Events: `events` {name | prefix, after?, limit?, latest?, source?}; with source, the rows of that
// source's facts (the one read).
func (k *Kernel) Events(q any) (Reply, error) { return k.Op("events", q) }
