// Package signerwasm is skein's signer (plan-ka-signer), the instance's wallet the Go host runs: a committed copy of
// kernel-zig/zig-out/signer/skein-signer.wasm (`zig build signer --release`; a plain `zig build signer`
// is a debug build), embedded in the binary. Package gohost/signer loads and calls it.
//
// THE RULE: a commit that changes the module's sources (kernel-zig/src/signer_module.zig,
// signer_ops.zig, the SDK's brc100 module or its bsvz pin) refreshes this copy (./update.sh) in the same commit.
// signerwasm_test.go fails when a fresh build in kernel-zig/zig-out differs from the copy.
package signerwasm

import _ "embed"

//go:embed skein-signer.wasm
var wasm []byte

// Bytes: the module (do not modify the slice).
func Bytes() []byte { return wasm }
