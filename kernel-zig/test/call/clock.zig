//! The in-step clock probe (wasm32-wasi; kernel-zig/test/call/build-clock.sh builds it into clock.wasm,
//! committed; the Go host's tests and src/runtime_test.zig run it). Whatever it is called with: it
//! reads the WASI clock, counts a loop of 10000 iterations, reads the clock again, and writes the two
//! readings to STDERR as decimal text "<t0> <t1>" (a step keeps its stderr, so the readings are read
//! from the step that ran it; stdout stays empty). The clock in a step or a call is its stamp plus
//! 1 ns per unit of fuel used (syscalls.zig ThreadClock), so t1 - t0 is the loop's fuel, give or
//! take the few instructions around it.
const wasi = struct {
    extern "wasi_snapshot_preview1" fn clock_time_get(id: u32, precision: u64, time: *u64) u16;
    const Iovec = extern struct { buf: [*]const u8, len: usize };
    extern "wasi_snapshot_preview1" fn fd_write(fd: u32, iovs: [*]const Iovec, n: usize, written: *usize) u16;
};

pub const LOOP: u32 = 10000;

fn decimal(buf: []u8, v: u64) []const u8 {
    var i = buf.len;
    var x = v;
    while (true) {
        i -= 1;
        buf[i] = @intCast('0' + x % 10);
        x /= 10;
        if (x == 0) break;
    }
    return buf[i..];
}

pub fn main() void {
    var t0: u64 = 0;
    var t1: u64 = 0;
    _ = wasi.clock_time_get(0, 1, &t0);
    var acc: u32 = 0;
    var i: u32 = 0;
    while (i < LOOP) : (i += 1) {
        acc +%= i *% 2654435761;
        asm volatile ("" ::: .{ .memory = true });
    }
    _ = wasi.clock_time_get(0, 1, &t1);
    var b0: [20]u8 = undefined;
    var b1: [20]u8 = undefined;
    const s0 = decimal(&b0, t0);
    const s1 = decimal(&b1, t1);
    const iov = [_]wasi.Iovec{ .{ .buf = s0.ptr, .len = s0.len }, .{ .buf = " ", .len = 1 }, .{ .buf = s1.ptr, .len = s1.len } };
    var n: usize = 0;
    _ = wasi.fd_write(2, &iov, iov.len, &n);
    if (acc == 1) _ = wasi.fd_write(2, &iov, 1, &n); // keeps `acc` live
}
