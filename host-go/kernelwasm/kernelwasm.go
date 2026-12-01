// Package kernelwasm carries the wasm kernel (kernel-zig, `zig build web`: skein-kernel.wasm) inside
// the executable: the binary runs the kernel it was built and tested with. scripts/build.sh copies the
// file in from kernel-zig/zig-out/web/ before any build (go:embed cannot reach outside the module).
package kernelwasm

import (
	_ "embed"
	"fmt"
	"os"
)

//go:embed skein-kernel.wasm
var embedded []byte

// Env names a kernel file that replaces the embedded one.
const Env = "SKEIN_KERNEL_WASM"

// Bytes is the kernel: the file SKEIN_KERNEL_WASM names when it is set, else the embedded one. A
// named file that cannot be read is a configuration error at start: Bytes panics with its path.
func Bytes() []byte {
	if p := os.Getenv(Env); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			panic(fmt.Sprintf("kernelwasm: %s=%s: %v", Env, p, err))
		}
		return b
	}
	return embedded
}
