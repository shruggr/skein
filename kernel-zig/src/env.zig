// The process environment, for the native tests' switches (SKEIN_*): libc's
// getenv (the test build links libc), as std.posix.getenv read it before
// Zig 0.16. Not in the wasm kernel.
const std = @import("std");

pub fn get(name: [:0]const u8) ?[]const u8 {
    const v = std.c.getenv(name) orelse return null;
    return std.mem.span(v);
}
