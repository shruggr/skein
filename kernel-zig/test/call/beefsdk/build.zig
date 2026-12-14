// The fixture app `beefsdk` (kernel-zig/test/call/beefsdk): a BEEF row naming chain.beef, written with the SDK.
// Zig 0.16.0, wasm32-wasi, over the SDK (`cbor`, `sk`, `chain`).
//
//   zig build        → zig-out/bin/beefsdk.wasm
//   zig build bin    the same, written to bin/beefsdk.wasm (the app tree's module; committed), and
//                    the SDK's BEEF type module to bin/beef.wasm (the row's `type`)
const std = @import("std");

pub fn build(b: *std.Build) void {
    const wasi = b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .wasi });
    // No wallet: the codecs, the program helpers and the chain library.
    const sdk = b.dependency("skein_sdk", .{ .target = wasi, .optimize = .ReleaseSmall, .wallet = false });
    const exe = b.addExecutable(.{ .name = "beefsdk", .root_module = b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = wasi,
        .optimize = .ReleaseSmall,
        .strip = true,
        .imports = &.{
            .{ .name = "cbor", .module = sdk.module("cbor") },
            .{ .name = "sk", .module = sdk.module("sk") },
            .{ .name = "chain", .module = sdk.module("chain") },
        },
    }) });
    b.installArtifact(exe);

    const bin = b.addUpdateSourceFiles();
    bin.addCopyFileToSource(exe.getEmittedBin(), "bin/beefsdk.wasm");
    bin.addCopyFileToSource(sdk.artifact("beef").getEmittedBin(), "bin/beef.wasm");
    b.step("bin", "write the module into the app tree: bin/beefsdk.wasm").dependOn(&bin.step);
}
