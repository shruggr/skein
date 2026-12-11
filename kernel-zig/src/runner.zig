// Running WASI modules: the engine, compiled modules by code CID and fuel compiler (cached for the
// life of the process), and runModule: instantiate, run to exit, record a trap by its class (engine.zig `Trap`).
// A module is a preview1 core module (skein next: the WASI 0.2 component runner moved out of the
// kernel, to extras/component-runner/).
const std = @import("std");
const engine = @import("engine.zig");
const wasi = @import("wasi.zig");
const cidm = @import("cid");
const vfsm = @import("vfs.zig");
const program = @import("program.zig");
const Store = @import("store.zig").Store;

/// The reason a step that ran out of fuel records (issue #5).
pub const FUEL_EXHAUSTED = "fuel exhausted";

pub const Compiled = struct {
    /// A preview1 core module.
    mod: *engine.Module,
    prog_bindings: []wasi.Fn = &.{},
};

pub const Runner = struct {
    gpa: std.mem.Allocator,
    eng: engine.Engine,
    cache: std.StringHashMap(*Compiled),

    pub fn init(gpa: std.mem.Allocator) !*Runner {
        const r = try gpa.create(Runner);
        r.* = .{ .gpa = gpa, .eng = try engine.Engine.init(), .cache = std.StringHashMap(*Compiled).init(gpa) };
        return r;
    }

    /// `compiler`: the fuel compiler the host counts the code with (the instance's `kernel/fuel`).
    pub fn compile(r: *Runner, bytes: []const u8, compiler: []const u8, err_msg: *[]const u8) !*Compiled {
        const mod = try engine.Module.compile(&r.eng, r.gpa, bytes, compiler, err_msg);
        const c = try r.gpa.create(Compiled);
        c.* = .{
            .mod = mod,
            .prog_bindings = try r.gpa.alloc(wasi.Fn, mod.imports.len),
        };
        for (mod.imports, 0..) |imp, i| c.prog_bindings[i] = wasi.bind(imp.module, imp.name, true);
        return c;
    }

    pub const LoadError = error{ NotInStore, BadHash, Compile, OutOfMemory, Store };

    /// A module from the store by CID, counted with the fuel compiler `compiler` (a raw CID) and
    /// compiled once per the two: code counted by one compiler is never run for another (kernel-app
    /// fuel stage). `msg` gets the message on failure.
    pub fn load(r: *Runner, s: Store, a: std.mem.Allocator, cid: []const u8, compiler: []const u8, msg: *[]const u8) LoadError!*Compiled {
        const k = cidm.format(a, cid) catch return error.OutOfMemory;
        const key = std.mem.concat(a, u8, &.{ cid, compiler }) catch return error.OutOfMemory;
        if (r.cache.get(key)) |c| {
            // WP-K1: a hit answers as a miss would — the module must be in this store (a kernel's answer
            // never depends on the instances it served before; the bytes were hashed on the miss).
            if (!(s.has(cid) catch return error.Store)) {
                msg.* = std.fmt.allocPrint(a, "module not in store: {s}", .{k}) catch "module not in store";
                return error.NotInStore;
            }
            return c;
        }
        const bytes = (s.bytes(a, cid) catch return error.Store) orelse {
            msg.* = std.fmt.allocPrint(a, "module not in store: {s}", .{k}) catch "module not in store";
            return error.NotInStore;
        };
        const raw = cidm.ofRaw(a, bytes) catch return error.OutOfMemory;
        if (!std.mem.eql(u8, raw, cid)) {
            msg.* = std.fmt.allocPrint(a, "module {s}: bytes do not match the CID", .{k}) catch "bad module";
            return error.BadHash;
        }
        var em: []const u8 = "";
        const c = r.compile(bytes, compiler, &em) catch {
            msg.* = std.fmt.allocPrint(a, "WebAssembly.compile(): {s}", .{em}) catch "compile failed";
            return error.Compile;
        };
        r.cache.put(r.gpa.dupe(u8, key) catch return error.OutOfMemory, c) catch return error.OutOfMemory;
        return c;
    }

    /// Instantiate and run a program (a WASI command with the skein imports) to exit. Exit
    /// code, or Fatal with the reason in svc.state.
    pub fn runModule(r: *Runner, alloc: std.mem.Allocator, c: *Compiled, v: *vfsm.Vfs, args: []const []const u8, env: []const []const u8, stdio: [3]*wasi.Desc, svc: *wasi.Services, prog: *program.Imports) wasi.Stop!i32 {
        const p = try wasi.Process.init(alloc, v, args, env, stdio, svc);
        p.prog = prog;
        p.bindings = c.prog_bindings;
        var em: []const u8 = "";
        const outcome = c.mod.run(&r.eng, p, wasi.Process.call, &em, alloc, svc.state.meter) catch {
            return p.fail(em);
        };
        switch (outcome) {
            .returned => return 0,
            .aborted => {
                if (svc.state.parked) return error.Park;
                if (svc.state.fatal != null) return error.Fatal;
                if (p.exit_code) |code| return code;
                return p.fail("aborted");
            },
            .trapped => |t| {
                if (t == .out_of_fuel) {
                    // Not the program's trap: the step ends, whatever instance was running (issue #5).
                    svc.state.fatal = .{ .kind = .fuel, .message = FUEL_EXHAUSTED };
                    return error.Fatal;
                }
                if (t == .stack_overflow) return p.fail(t.text()); // a stack overflow, its own class
                const line = try std.fmt.allocPrint(alloc, "{s}: trapped: {s}\n", .{ args[0], t.text() });
                wasi.writeTo(stdio[2], line);
                return 134;
            },
        }
    }
};
