package kernel

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// skein_peer.request(op, n, v, vn) → the answer's length (bytes via take) | -(len+1) with the error
// text. A new request op is one more case in request.
func peerRequest(k *Kernel, s []uint64) error {
	op, err := k.memCopy(arg(s, 0), arg(s, 1))
	if err != nil {
		return err
	}
	v, err := k.memCopy(arg(s, 2), arg(s, 3))
	if err != nil {
		return err
	}
	ans, rerr := k.request(string(op), v)
	if errors.Is(rerr, errNoWallet) || errors.Is(rerr, errWalletFault) {
		return rerr // the host's fault: the kernel's call fails, nothing is written
	}
	if rerr != nil {
		set(s, -k.hold([]byte(rerr.Error()))-1)
		return nil
	}
	set(s, k.hold(ans))
	return nil
}

// errNoWallet: the host has no wallet for the instance — the import fails the kernel's call (as a
// missing fuel compiler does): nothing is written, and the thread stays due.
var errNoWallet = errors.New("this host answers no wallet")

// errWalletFault: the host's wallet failed (Peers.Wallet's error: the signer's module, the
// instance's key, the draw) — the host's fault, as errNoWallet: the import fails the kernel's call,
// nothing is written, the thread stays due (plan-ka-signer 3.2).
var errWalletFault = errors.New("the host's wallet failed")

func (k *Kernel) request(op string, v []byte) ([]byte, error) {
	switch op {
	case "wallet":
		// The kernel's key work: a BRC-100 frame as a dag-cbor byte string, one read back (wasm.zig
		// pWallet) — the door's getPublicKey for a brc104 request, and a signing thread's one step
		// (kernel-app stage 8); Peers.Wallet sees raw frames, and draws from this kernel (k.draw:
		// the signing step's stream, plan-ka-signer 3). A host with no wallet for the
		// instance is the host's fault (errNoWallet), not an answer the kernel records.
		if k.peers.Wallet == nil {
			return nil, errNoWallet
		}
		x, err := dagcbor.Decode(v)
		frame, ok := x.([]byte)
		if err != nil || !ok {
			return nil, errors.New("wallet: the request is not a byte string")
		}
		ans, err := k.peers.Wallet(frame, k.draw)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errWalletFault, err)
		}
		return dagcbor.Encode(ans)
	case "chain.check":
		// The chain's one host function (Peers.ChainCheck): the half of a pass joined to the call's
		// half so far (store.JoinChain; plan-ka-chain 8.2) — the call's one half, its step's write's
		// (Entered.Half). A refusal adds nothing.
		if k.peers.ChainCheck == nil {
			return nil, errors.New("this host answers no chain")
		}
		ans, half, err := k.peers.ChainCheck(v, k.half)
		if err != nil {
			return nil, err
		}
		if half != nil {
			j, err := store.JoinChain(k.half, half)
			if err != nil {
				return nil, err
			}
			k.half = j
		}
		return ans, nil
	case "brc104.sign":
		// The host's signer of a brc104 request's answer (Peers.BRC104; plan-ka-brc104 2.1), asked by
		// the thread's ending step only: a fixed call, answered before the kernel goes on; a failure is
		// its text (the answer stands unsigned).
		if k.peers.BRC104 == nil {
			return nil, errors.New("this host answers no brc104.sign")
		}
		return k.peers.BRC104(v)
	case "chain.drop":
		// plan-ka-chain 8 (M-15): the step running made chain calls and ends failed — what they
		// would record goes with it (the kernel says so before it writes the step).
		k.half = nil
		return nil, nil
	}
	return nil, fmt.Errorf("this host answers no %s", op)
}

// skein_peer.notify(op, n, v, vn): say, panic (text). After `panic` the
// kernel traps: the Kernel is dead.
func peerNotify(k *Kernel, s []uint64) error {
	op, err := k.memCopy(arg(s, 0), arg(s, 1))
	if err != nil {
		return err
	}
	v, err := k.memCopy(arg(s, 2), arg(s, 3))
	if err != nil {
		return err
	}
	if string(op) == "panic" {
		k.die(fmt.Errorf("%s", v))
	}
	if k.peers.Notify != nil {
		k.peers.Notify(string(op), v)
	}
	return nil
}
