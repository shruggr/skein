package kernel

import (
	"fmt"

	"github.com/bytecodealliance/wasmtime-go/v51"
)

// skein_peer: the host (kernel.js:161-177, wasm-worker.ts request/notify, wasm-kernel.ts
// onRequest/onNotify).

// peerRequest: request(op, v) → the answer's length (its bytes via take), or -(the error's length)
// - 1. The kernel asks one thing, `wallet` (blocking): Hooks.Wallet. Anything else, or no wallet,
// is answered with the Node host's texts (wasm-kernel.ts onRequest).
func (i *Instance) peerRequest(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_peer", "request", argsOf(a)...)
	defer i.emit(ev)
	op, t := i.bytesAt(c, a[0].I32(), a[1].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	o := decodeUTF8(op)
	op = clone(op)
	v, t := i.bytesAt(c, a[2].I32(), a[3].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	v = clone(v)
	if ev != nil {
		ev.In = cat(op, v)
	}
	ans, err := i.answer(o, v)
	var r int32
	if err == nil {
		r = i.hold(ans)
	} else {
		r = -i.hold([]byte(err.Error())) - 1
	}
	if ev != nil {
		ev.Ret = ret(int64(r))
	}
	return vI32(r), nil
}

func (i *Instance) answer(op string, v []byte) (ans []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			ans, err = nil, fmt.Errorf("%v", p)
		}
	}()
	if op != "wallet" {
		return nil, fmt.Errorf("this host answers no %s", op)
	}
	if i.h.Wallet == nil {
		return nil, fmt.Errorf("no wallet")
	}
	return i.h.Wallet(v)
}

// peerNotify: notify(op, v) — emit | answered | say | panic, to Hooks.Notify (a failure there is
// the host's problem, as in kernel.js). A panic notice: the instance is dead after this call.
func (i *Instance) peerNotify(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_peer", "notify", argsOf(a)...)
	defer i.emit(ev)
	op, t := i.bytesAt(c, a[0].I32(), a[1].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	o := decodeUTF8(op)
	op = clone(op)
	v, t := i.bytesAt(c, a[2].I32(), a[3].I32())
	if t != nil {
		return nil, i.throw(t)
	}
	v = clone(v)
	if ev != nil {
		ev.In = cat(op, v)
	}
	if o == "panic" {
		i.dead = true
	}
	if i.h.Notify != nil {
		func() {
			defer func() { _ = recover() }()
			i.h.Notify(o, v)
		}()
	}
	return nil, nil
}

// peerNow: now_ms — a monotonic clock in ms, for a step line's duration only (never recorded).
func (i *Instance) peerNow(c *wasmtime.Caller, a []wasmtime.Val) ([]wasmtime.Val, *wasmtime.Trap) {
	ev := i.ev("skein_peer", "now_ms")
	defer i.emit(ev)
	return []wasmtime.Val{wasmtime.ValF64(i.now())}, nil
}
