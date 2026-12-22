// The fixture app `updated` (kernel-zig/test/call/updated): one app in two versions, for an app updated in a running instance.
// Zig 0.16.0, wasm32-wasi, over the SDK (`cbor`, `sk`).
//
//   zig build bin    writes old/bin/updated.wasm and new/bin/updated.wasm (the two versions' app
//                    folders) and broken/<version>.wasm (src/main.zig `Version`); all committed
const std = @import("std");

pub fn build(b: *std.Build) void {
    const wasi = b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .wasi });
    const sdk = b.dependency("skein_sdk", .{ .target = wasi, .optimize = .ReleaseSmall, .wallet = false });
    const bin = b.addUpdateSourceFiles();
    for ([_][2][]const u8{
        .{ "old", "old/bin/updated.wasm" },
        .{ "new", "new/bin/updated.wasm" },
        .{ "noclass", "broken/noclass.wasm" },
        .{ "nomethod", "broken/nomethod.wasm" },
        .{ "nodefault", "broken/nodefault.wasm" },
    }) |v| {
        const options = b.addOptions();
        options.addOption([]const u8, "version", v[0]);
        const exe = b.addExecutable(.{ .name = v[0], .root_module = b.createModule(.{
            .root_source_file = b.path("src/main.zig"),
            .target = wasi,
            .optimize = .ReleaseSmall,
            .strip = true,
            .imports = &.{
                .{ .name = "cbor", .module = sdk.module("cbor") },
                .{ .name = "sk", .module = sdk.module("sk") },
                .{ .name = "options", .module = options.createModule() },
            },
        }) });
        bin.addCopyFileToSource(exe.getEmittedBin(), v[1]);
    }
    b.step("bin", "write the modules into the app folders").dependOn(&bin.step);
}
