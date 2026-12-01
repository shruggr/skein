package wallet

import (
	"errors"

	"github.com/shruggr/skein/host-go/cbor"
)

// KernelHook is the answer to the kernel's `wallet` import (kernel.Hooks.Wallet): the request is a
// dag-cbor byte string holding a wire frame, the answer the wire's answer frame as a dag-cbor byte
// string (wasm-kernel.ts:265-271: `encode(transmitToWallet([...decode(v)]))`). A request that is not
// a byte string, or a frame over MaxFrame, is refused as transmitToWallet refuses it.
func (w *Wallet) KernelHook() func(req []byte) ([]byte, error) {
	return func(req []byte) ([]byte, error) {
		v, err := cbor.Decode(req)
		if err != nil {
			return nil, err
		}
		frame, isBytes := v.([]byte)
		if !isBytes {
			return nil, errors.New("Wallet Wire request must be a dense byte array")
		}
		if len(frame) > MaxFrame {
			return nil, errors.New("Wallet Wire request exceeds the maximum permitted size")
		}
		return cbor.Encode(w.process(frame))
	}
}
