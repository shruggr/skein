// Package authwasm is skein's BRC-103/104 library module (WP-Z1) the Go host loads: a committed copy
// of kernel-zig/zig-out/auth/skein-auth.wasm (`zig build auth --release`; a plain `zig build auth` is
// a debug build), embedded in the binary. Package gohost/auth loads and calls it.
//
// THE RULE: a commit that changes the module's sources (kernel-zig/src/auth_module.zig, auth.zig and
// the kernel files it shares: authfetch.zig, signer.zig, door.zig, json.zig) refreshes this copy
// (./update.sh) in the same commit — and, when the kernel's build changed too, gohost/kernelwasm's.
// authwasm_test.go fails when a fresh build in kernel-zig/zig-out differs from the copy.
package authwasm

import _ "embed"

//go:embed skein-auth.wasm
var wasm []byte

// Bytes: the module (do not modify the slice).
func Bytes() []byte { return wasm }
