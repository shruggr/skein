// Package fuelwasm is the fuel compiler (kernel-app fuel stage) the Go host runs: a committed copy of
// kernel-zig/zig-out/fuel/skein-fuel.wasm (`zig build fuel`, always the ReleaseSafe build; source
// kernel-zig/src/fuel_module.zig over wasm_fuel.zig), embedded in the binary. Package gohost/fuel loads
// and runs it.
//
// Its name is the raw CIDv1 of these bytes (fuel.RawCID): an instance declares the compiler its code is
// counted with in its fact `kernel/fuel`.
//
// THE RULE: a commit that changes the module's sources refreshes this copy (./update.sh) in the same
// commit. fuelwasm_test.go fails when a fresh build in kernel-zig/zig-out differs from the copy.
package fuelwasm

import _ "embed"

//go:embed skein-fuel.wasm
var wasm []byte

// Bytes: the module (do not modify the slice).
func Bytes() []byte { return wasm }
