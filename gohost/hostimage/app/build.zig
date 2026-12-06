// The stock host's host-instance app (gohost/hostimage: its image, embedded in the binary). Zig
// 0.16.0, wasm32-wasi, over the SDK (`cbor`, `sk`, `check`, `dagjson`), as every app.
//
//   zig build        → zig-out/bin/host.wasm
//   zig build bin    the same, written to bin/host.wasm (the app tree's module; committed, embedded)
//   zig build test   natively: the bodies, the decisions, the facts, the reads, the manifest
//
// The build is reproducible: bin/host.wasm is what `zig build bin` writes (hostimage_test.go checks a
// fresh build against it).
const std = @import("std");

pub fn build(b: *std.Build) void {
    const wasi = b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .wasi });
    const exe = b.addExecutable(.{ .name = "host", .root_module = module(b, wasi, .ReleaseSmall, true) });
    b.installArtifact(exe);

    const bin = b.addUpdateSourceFiles();
    bin.addCopyFileToSource(exe.getEmittedBin(), "bin/host.wasm");
    b.step("bin", "write the module into the app tree: bin/host.wasm").dependOn(&bin.step);

    const wf = b.addWriteFiles();
    _ = wf.addCopyFile(b.path("etc/app.json"), "app.json");
    const app_json = wf.add("app_json.zig",
        \\//! etc/app.json (copied at build time).
        \\pub const text = @embedFile("app.json");
        \\
    );
    const test_mod = module(b, b.standardTargetOptions(.{}), .Debug, false);
    test_mod.addImport("app_json", b.createModule(.{ .root_source_file = app_json }));
    const tests = b.addTest(.{ .root_module = test_mod });
    b.step("test", "natively: the bodies, the decisions, the facts, the reads, the manifest").dependOn(&b.addRunArtifact(tests).step);
}

fn module(b: *std.Build, t: std.Build.ResolvedTarget, o: std.builtin.OptimizeMode, strip: bool) *std.Build.Module {
    // No wallet and no chain: the codecs and the program helpers (bsvz is never fetched).
    const sdk = b.dependency("skein_sdk", .{ .target = t, .optimize = o, .wallet = false, .chain = false });
    return b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = t,
        .optimize = o,
        .strip = strip,
        .imports = &.{
            .{ .name = "cbor", .module = sdk.module("cbor") },
            .{ .name = "sk", .module = sdk.module("sk") },
            .{ .name = "check", .module = sdk.module("check") },
            .{ .name = "dagjson", .module = sdk.module("dagjson") },
        },
    });
}
