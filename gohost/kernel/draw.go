package kernel

import "errors"

// draw: the next n bytes of the random stream of the wallet call this kernel is inside
// (kernel-zig/src/wasm.zig `skein_draw`; the signing step's stream, plan-ka-signer 3) — asked by the
// host's wallet (gohost/signer) while the kernel is suspended in its `wallet` request, so it
// re-enters this same kernel instance. Outside such a call the kernel refuses it (an error, the
// kernel unharmed).
func (k *Kernel) draw(n int) ([]byte, error) {
	r, err := k.x("skein_draw", int32(n))
	if err != nil {
		return nil, err
	}
	if r < 0 {
		msg, err := k.result(-r - 1)
		if err != nil {
			return nil, err
		}
		return nil, errors.New("skein_draw: " + string(msg))
	}
	return k.result(r)
}
