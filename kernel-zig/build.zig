// The skein kernel in Zig (issue #32): a wasm module the Go host embeds (gohost/kernelwasm). `zig build`
// builds it and the auth module (below); `zig build test` runs the unit tests natively (fixtures under
// test/).
//
// The kernel: `zig build wasm --release` → zig-out/wasm/skein-kernel.wasm (src/wasm.zig): the engine and the
// store are the host's imports (`skein_engine`, `skein_store`). Without `--release` every build here is a
// DEBUG build (Zig picks Debug when a preferred mode is set and --release is not given); `--release` is
// ReleaseSafe. Everything that runs the wasm kernel runs the release build.
//
// `zig build auth --release` → zig-out/auth/skein-auth.wasm: WP-Z1, skein's first library module
// (BRC-103/104; src/auth_module.zig), a wasm a host loads beside the kernel (gohost/authwasm).
//
// `zig build chain --release` → zig-out/chain/skein-chain.wasm: the chain module (kernel-app section 6;
// src/chain_module.zig over chain_methods.zig and the SDK's chain module), part of the host interface:
// the host runs it (gohost/chainwasm), never the kernel.
//
// `zig build signer --release` → zig-out/signer/skein-signer.wasm: skein's signer (plan-ka-signer;
// src/signer_module.zig over signer_ops.zig), the instance's wallet the host runs with the instance's
// key (gohost/signer, gohost/signerwasm); the key never enters the kernel.
//
// The tests' engine is wasmtime's C API (engine_wasmtime.zig), linked into the test binary only: the
// release, not vendored. Its directory comes from -Dwasmtime=<dir> or $WASMTIME_C_API, default
// ~/.local/wasmtime-c-api/wasmtime-v49.0.1-<arch>-<os>-c-api for the machine building
// (scripts/wasmtime-c-api.sh puts it there). The static libwasmtime.a is linked. The tests' stores are
// in memory (runtime_test.zig, index_test.zig).
//
// The codecs (cid, cbor, mst, secp) are the SDK's (shruggr/skein-sdk, a Zig package dependency by
// URL+hash in build.zig.zon, #75; with -Dwallet=false). The kernel links the SDK's chain codecs (a BEEF
// recognised, a proof checked); the chain's checking and stating are the chain module's. scripts/sdk-local.sh overrides the SDK with a sibling checkout for development.
const std = @import("std");

/// The wasmtime C API release the kernel is built against (scripts/wasmtime-c-api.sh fetches it).
const WASMTIME_VERSION = "v49.0.1";

pub fn build(b: *std.Build) void {
    const target = b.standardTargetOptions(.{});
    const optimize = b.standardOptimizeOption(.{ .preferred_optimize_mode = .ReleaseSafe });

    const wasm_target = if (target.result.cpu.arch.isWasm()) target else b.resolveTargetQuery(.{ .cpu_arch = .wasm32, .os_tag = .freestanding });
    const kernel = wasmKernel(b, wasm_target, optimize, "wasm");
    sdkImports(b, kernel.artifact.root_module, wasm_target, optimize);
    b.step("wasm", "the wasm kernel the Go host embeds: zig-out/wasm/skein-kernel.wasm").dependOn(&kernel.step);
    const auth = authModule(b, wasm_target, optimize);
    sdkImports(b, auth.artifact.root_module, wasm_target, optimize);
    b.step("auth", "the BRC-103/104 library module (WP-Z1): zig-out/auth/skein-auth.wasm").dependOn(&auth.step);
    const chain = chainModule(b, wasm_target, optimize);
    sdkImports(b, chain.artifact.root_module, wasm_target, optimize);
    b.step("chain", "the chain module the host runs (kernel-app section 6): zig-out/chain/skein-chain.wasm").dependOn(&chain.step);
    const signer = signerModule(b, wasm_target, optimize);
    sdkImports(b, signer.artifact.root_module, wasm_target, optimize);
    b.step("signer", "skein's signer, the wallet the host runs (plan-ka-signer): zig-out/signer/skein-signer.wasm").dependOn(&signer.step);
    const fuel = fuelModule(b, wasm_target);
    b.step("fuel", "the fuel compiler (kernel-app fuel stage): zig-out/fuel/skein-fuel.wasm").dependOn(&fuel.step);
    // The compiler's name as a constant the kernel imports (`fuel_compiler`): its first step declares it.
    const fuel_name = fuelName(b, fuel);
    kernel.artifact.root_module.addAnonymousImport("fuel_compiler", .{ .root_source_file = fuel_name });
    b.getInstallStep().dependOn(&kernel.step);
    b.getInstallStep().dependOn(&auth.step);
    b.getInstallStep().dependOn(&chain.step);
    b.getInstallStep().dependOn(&signer.step);
    b.getInstallStep().dependOn(&fuel.step);
    if (target.result.cpu.arch.isWasm()) return;

    const home = b.graph.environ_map.get("HOME") orelse "/root";
    const host = b.graph.host.result;
    const default_wt = b.fmt("{s}/.local/wasmtime-c-api/wasmtime-{s}-{s}-{s}-c-api", .{ home, WASMTIME_VERSION, @tagName(host.cpu.arch), if (host.os.tag == .macos) "macos" else @tagName(host.os.tag) });
    const env_wt = b.graph.environ_map.get("WASMTIME_C_API");
    const wt = b.option([]const u8, "wasmtime", "wasmtime C API directory (include/, lib/)") orelse env_wt orelse default_wt;

    const tmod = b.createModule(.{
        .root_source_file = b.path("src/tests.zig"),
        .target = target,
        .optimize = optimize,
        .link_libc = true,
    });
    link(b, tmod, wt);
    sdkImports(b, tmod, target, optimize);
    // The tests' host runs the fuel compiler module (fuel_host.zig): its bytes, as built; the kernel its name.
    tmod.addAnonymousImport("fuel_compiler_wasm", .{ .root_source_file = fuel.artifact.getEmittedBin() });
    tmod.addAnonymousImport("fuel_compiler", .{ .root_source_file = fuel_name });
    // The signer's tests (signer_ops.zig) answer bsvz's own BRC-100 conformance fixtures, taken from
    // the bsvz the SDK pins (not copied).
    const bsvz_dep = b.dependency("skein_sdk", .{ .target = target, .optimize = optimize, .wallet = false, .chain = true }).builder.dependency("bsvz", .{ .target = target, .optimize = optimize });
    for ([_][]const u8{ "getpublickey.json", "createsignature.json", "createhmac.json", "decrypt.json", "encrypt.json", "verifyhmac.json", "verifysignature.json" }) |f| {
        tmod.addAnonymousImport(b.fmt("bsvz_fixture_{s}", .{f}), .{ .root_source_file = bsvz_dep.path(b.fmt("src/wallet/fixtures/{s}", .{f})) });
    }
    // LLVM and LLD in every mode: Zig's own x86_64 backend and linker (its Debug default there)
    // leave every symbol of the static libwasmtime.a undefined.
    const tests = b.addTest(.{ .root_module = tmod, .use_llvm = true, .use_lld = true });
    const trun = b.addRunArtifact(tests);
    trun.setCwd(b.path("."));
    b.step("test", "run the unit tests").dependOn(&trun.step);
}

/// The wasm kernel, installed under zig-out/<dir>.
fn wasmKernel(b: *std.Build, target: std.Build.ResolvedTarget, optimize: std.builtin.OptimizeMode, dir: []const u8) *std.Build.Step.InstallArtifact {
    const mod = b.createModule(.{
        .root_source_file = b.path("src/wasm.zig"),
        .target = target,
        .optimize = optimize,
        .single_threaded = true,
        // No DWARF in the module (4.2 → 2.7 MB); panics still report their message.
        .strip = true,
    });
    const exe = b.addExecutable(.{ .name = "skein-kernel", .root_module = mod, .use_llvm = true, .use_lld = true });
    exe.entry = .disabled;
    exe.rdynamic = true;
    // The kernel's own stack (its shadow stack in linear memory): deep enough for the scheduler's recursion.
    exe.stack_size = 8 << 20;
    return b.addInstallArtifact(exe, .{ .dest_dir = .{ .override = .{ .custom = dir } } });
}

/// WP-Z1: skein's first library module, BRC-103's handshake answer and BRC-104's request gathering
/// and reply signing (src/auth_module.zig, over the kernel's own authfetch.zig and signer.zig) →
/// zig-out/auth/skein-auth.wasm. `zig build auth --release`, as the kernel: a plain build is Debug.
fn authModule(b: *std.Build, target: std.Build.ResolvedTarget, optimize: std.builtin.OptimizeMode) *std.Build.Step.InstallArtifact {
    const mod = b.createModule(.{
        .root_source_file = b.path("src/auth_module.zig"),
        .target = target,
        .optimize = optimize,
        .single_threaded = true,
        .strip = true,
    });
    const exe = b.addExecutable(.{ .name = "skein-auth", .root_module = mod, .use_llvm = true, .use_lld = true });
    exe.entry = .disabled;
    exe.rdynamic = true;
    return b.addInstallArtifact(exe, .{ .dest_dir = .{ .override = .{ .custom = "auth" } } });
}

/// The chain module (kernel-app section 6; src/chain_module.zig over chain_methods.zig) →
/// zig-out/chain/skein-chain.wasm. `zig build chain --release`, as the kernel: a plain build is Debug.
fn chainModule(b: *std.Build, target: std.Build.ResolvedTarget, optimize: std.builtin.OptimizeMode) *std.Build.Step.InstallArtifact {
    const mod = b.createModule(.{
        .root_source_file = b.path("src/chain_module.zig"),
        .target = target,
        .optimize = optimize,
        .single_threaded = true,
        .strip = true,
    });
    const exe = b.addExecutable(.{ .name = "skein-chain", .root_module = mod, .use_llvm = true, .use_lld = true });
    exe.entry = .disabled;
    exe.rdynamic = true;
    exe.stack_size = 8 << 20;
    return b.addInstallArtifact(exe, .{ .dest_dir = .{ .override = .{ .custom = "chain" } } });
}

/// skein's signer (plan-ka-signer; src/signer_module.zig over signer_ops.zig) →
/// zig-out/signer/skein-signer.wasm. `zig build signer --release`, as the kernel: a plain build is Debug.
fn signerModule(b: *std.Build, target: std.Build.ResolvedTarget, optimize: std.builtin.OptimizeMode) *std.Build.Step.InstallArtifact {
    const mod = b.createModule(.{
        .root_source_file = b.path("src/signer_module.zig"),
        .target = target,
        .optimize = optimize,
        .single_threaded = true,
        .strip = true,
    });
    const exe = b.addExecutable(.{ .name = "skein-signer", .root_module = mod, .use_llvm = true, .use_lld = true });
    exe.entry = .disabled;
    exe.rdynamic = true;
    return b.addInstallArtifact(exe, .{ .dest_dir = .{ .override = .{ .custom = "signer" } } });
}

/// The fuel compiler (kernel-app fuel stage; src/fuel_module.zig, over wasm_fuel.zig) →
/// zig-out/fuel/skein-fuel.wasm. ALWAYS ReleaseSafe, whatever the build's mode: the module's bytes are
/// its name (the raw CID an instance's `kernel/fuel` declares), so a debug `zig build test` and the
/// release kernel name the same compiler. (The bytes also follow the Zig version: mise pins it.)
fn fuelModule(b: *std.Build, target: std.Build.ResolvedTarget) *std.Build.Step.InstallArtifact {
    const mod = b.createModule(.{
        .root_source_file = b.path("src/fuel_module.zig"),
        .target = target,
        .optimize = .ReleaseSafe,
        .single_threaded = true,
        .strip = true,
    });
    const exe = b.addExecutable(.{ .name = "skein-fuel", .root_module = mod, .use_llvm = true, .use_lld = true });
    exe.entry = .disabled;
    exe.rdynamic = true;
    return b.addInstallArtifact(exe, .{ .dest_dir = .{ .override = .{ .custom = "fuel" } } });
}

/// The fuel compiler's name (src/fuel_name.zig, run on the build machine): a generated Zig file,
/// `pub const cid = "<the raw CIDv1 of the module's bytes>";`.
fn fuelName(b: *std.Build, fuel: *std.Build.Step.InstallArtifact) std.Build.LazyPath {
    const tool = b.addExecutable(.{ .name = "fuel_name", .root_module = b.createModule(.{
        .root_source_file = b.path("src/fuel_name.zig"),
        .target = b.graph.host,
        .optimize = .Debug,
    }) });
    const run = b.addRunArtifact(tool);
    run.addFileArg(fuel.artifact.getEmittedBin());
    return run.addOutputFileArg("fuel_compiler.zig");
}

/// The SDK's codecs, as the modules the kernel imports by name.
fn sdkImports(b: *std.Build, m: *std.Build.Module, target: std.Build.ResolvedTarget, optimize: std.builtin.OptimizeMode) void {
    const sdk = b.dependency("skein_sdk", .{ .target = target, .optimize = optimize, .wallet = false, .chain = true });
    for ([_][]const u8{ "cid", "cbor", "mst", "bsvz", "brc100", "chain" }) |name| m.addImport(name, sdk.module(name));
}

fn link(b: *std.Build, m: *std.Build.Module, wt: []const u8) void {
    m.addIncludePath(.{ .cwd_relative = b.fmt("{s}/include", .{wt}) });
    m.addObjectFile(.{ .cwd_relative = b.fmt("{s}/lib/libwasmtime.a", .{wt}) });
    m.linkSystemLibrary("pthread", .{});
    m.linkSystemLibrary("dl", .{});
    m.linkSystemLibrary("m", .{});
    m.linkSystemLibrary("gcc_s", .{});
}
