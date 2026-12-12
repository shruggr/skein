// The fixture app `typed` (kernel-zig/test/call/typed; request types by hash): an app whose rows name
// types, written with the SDK, and two type modules of its own built outside the kernel with the SDK's
// `types` module (a custom type needs no custom kernel), beside the SDK's BRC-33 type. Zig 0.16.0,
// wasm32-wasi.
//
//   zig build bin   bin/typed.wasm (the app's program), bin/split.wasm and bin/lossy.wasm (its types,
//                   ReleaseSafe: their bytes are their names), bin/brc33.wasm (the SDK's); committed.
//                   etc/app.json names each type by the CID text of its file (the kernel's test checks
//                   them against the files).
const std = @import("std");

pub fn build(b: *std.Build) void {
    const wasi = b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .wasi });
    const sdk = b.dependency("skein_sdk", .{ .target = wasi, .optimize = .ReleaseSafe, .wallet = false, .chain = false });
    const imports = [_]std.Build.Module.Import{
        .{ .name = "cbor", .module = sdk.module("cbor") },
        .{ .name = "sk", .module = sdk.module("sk") },
        .{ .name = "types", .module = sdk.module("types") },
        .{ .name = "cid", .module = sdk.module("cid") },
    };
    const bin = b.addUpdateSourceFiles();
    for ([_][]const u8{ "typed", "split", "lossy" }) |name| {
        const exe = b.addExecutable(.{ .name = name, .root_module = b.createModule(.{
            .root_source_file = b.path(b.fmt("src/{s}.zig", .{name})),
            .target = wasi,
            .optimize = .ReleaseSafe,
            .single_threaded = true,
            .strip = true,
            .imports = &imports,
        }) });
        b.installArtifact(exe);
        bin.addCopyFileToSource(exe.getEmittedBin(), b.fmt("bin/{s}.wasm", .{name}));
    }
    bin.addCopyFileToSource(sdk.artifact("brc33").getEmittedBin(), "bin/brc33.wasm");
    b.step("bin", "write the modules into the app tree: bin/*.wasm").dependOn(&bin.step);
}
