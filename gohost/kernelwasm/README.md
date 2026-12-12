# gohost/kernelwasm

The kernel skein ships (the stock host adds it to an image that carries none, and `version` prints it; an
instance runs the kernel its `kernel/code` names): a committed copy of `kernel-zig/zig-out/wasm/skein-kernel.wasm`
(`cd kernel-zig && zig build wasm --release`, the release build; a plain `zig build wasm` is a DEBUG build and
must not be copied here). The build is reproducible: the same commit gives the same bytes in any directory.

**Rule: a commit that changes the kernel refreshes this copy in the same commit** — run `./update.sh`
(it rebuilds the kernel and copies it here). `go test ./kernelwasm` fails when a fresh build in
`kernel-zig/zig-out` (newer than every kernel source file) differs from the copy; a build older than the
sources is stale and is not compared.

`kernel.Engine.NewKernel` also checks that a kernel's import list is exactly the one the Go host defines, so
a kernel whose imports changed is refused at its first use with the import named.
