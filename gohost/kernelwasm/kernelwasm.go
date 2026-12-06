// Package kernelwasm is the wasm kernel the Go host runs: a committed copy of
// kernel-zig/zig-out/wasm/skein-kernel.wasm (`zig build wasm --release`; a plain `zig build wasm` is a debug build), embedded in the binary.
//
// THE RULE: a commit that changes the kernel refreshes this copy (./update.sh) in the same commit.
// kernelwasm_test.go fails when a fresh build in kernel-zig/zig-out differs from the copy.
package kernelwasm

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

//go:embed skein-kernel.wasm
var wasm []byte

// Bytes: the kernel module (do not modify the slice).
func Bytes() []byte { return wasm }

// SHA256: the copy's sha256, hex (what `version` prints).
func SHA256() string {
	s := sha256.Sum256(wasm)
	return hex.EncodeToString(s[:])
}
