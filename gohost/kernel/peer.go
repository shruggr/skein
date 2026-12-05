package kernel

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/gohost/dagcbor"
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
	if rerr != nil {
		set(s, -k.hold([]byte(rerr.Error()))-1)
		return nil
	}
	set(s, k.hold(ans))
	return nil
}

func (k *Kernel) request(op string, v []byte) ([]byte, error) {
	switch op {
	case "wallet":
		// The kernel sends the BRC-100 frame as a dag-cbor byte string and reads one back
		// (web.zig pWallet); Peers.Wallet sees raw frames.
		if k.peers.Wallet == nil {
			return nil, errors.New("this host answers no wallet")
		}
		x, err := dagcbor.Decode(v)
		frame, ok := x.([]byte)
		if err != nil || !ok {
			return nil, errors.New("wallet: the request is not a byte string")
		}
		ans, err := k.peers.Wallet(frame)
		if err != nil {
			return nil, err
		}
		return dagcbor.Encode(ans)
	case "chain":
		// WP-K5: a dag-cbor map each way, handed through as it is.
		if k.peers.Chain == nil {
			return nil, errors.New("this host answers no chain")
		}
		return k.peers.Chain(v)
	case "facts":
		// The facts service: the program's `events` query in, {rows} out, as they are.
		if k.peers.Facts == nil {
			return nil, errors.New("this host answers no facts")
		}
		return k.peers.Facts(v)
	}
	return nil, fmt.Errorf("this host answers no %s", op)
}

// skein_peer.notify(op, n, v, vn): emit, answered (dag-cbor), say, panic (text). After `panic` the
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
