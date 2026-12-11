// Package chainwasm is the chain module (kernel-app section 6) the Go host runs: a committed copy of
// kernel-zig/zig-out/chain/skein-chain.wasm (`zig build chain --release`; a plain `zig build chain`
// is a debug build), embedded in the binary. Package gohost/chain loads and calls it.
//
// THE RULE: a commit that changes the module's sources (kernel-zig/src/chain_module.zig,
// chain_methods.zig, or the SDK's chain module) refreshes this copy (./update.sh) in the same commit.
// chainwasm_test.go fails when a fresh build in kernel-zig/zig-out differs from the copy.
package chainwasm

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

//go:embed skein-chain.wasm
var wasm []byte

// Bytes: the module (do not modify the slice).
func Bytes() []byte { return wasm }

// SHA256: the copy's sha256, hex.
func SHA256() string {
	s := sha256.Sum256(wasm)
	return hex.EncodeToString(s[:])
}
