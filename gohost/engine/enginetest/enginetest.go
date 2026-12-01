package enginetest

import (
	"errors"
	"testing"

	"github.com/shruggr/skein/gohost/engine"
)

// probeModule: imports env.h (i32, i64) -> i64; exports memory (1 page), a mutable i64 global "n"
// (7), "f" () -> i64 = env.h(-5, 9) + n, "g" () -> () = unreachable, "w" (i32) -> () storing the
// i32 at address 0, and "again" (i32) -> i32 = env.r(x) (a host function that may call back in).
func probeModule() []byte {
	b := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0}
	types := vec(
		[]byte{0x60, 2, 0x7f, 0x7e, 1, 0x7e}, // 0: (i32 i64) -> i64
		[]byte{0x60, 0, 1, 0x7e},             // 1: () -> i64
		[]byte{0x60, 0, 0},                   // 2: () -> ()
		[]byte{0x60, 1, 0x7f, 0},             // 3: (i32) -> ()
		[]byte{0x60, 1, 0x7f, 1, 0x7f},       // 4: (i32) -> i32
	)
	b = append(b, section(1, types)...)
	imports := vec(
		cat(name("env"), name("h"), []byte{0, 0}),
		cat(name("env"), name("r"), []byte{0, 4}),
	)
	b = append(b, section(2, imports)...)
	b = append(b, section(3, vec([]byte{1}, []byte{2}, []byte{3}, []byte{4}))...) // funcs 2..5
	b = append(b, section(5, vec([]byte{0, 1}))...)
	b = append(b, section(6, vec([]byte{0x7e, 1, 0x42, 7, 0x0b}))...)
	exports := vec(
		cat(name("memory"), []byte{2, 0}),
		cat(name("n"), []byte{3, 0}),
		cat(name("f"), []byte{0, 2}),
		cat(name("g"), []byte{0, 3}),
		cat(name("w"), []byte{0, 4}),
		cat(name("again"), []byte{0, 5}),
	)
	b = append(b, section(7, exports)...)
	bodies := vec(
		body([]byte{0x41, 0x7b, 0x42, 9, 0x10, 0, 0x23, 0, 0x7c, 0x0b}), // i32.const -5, i64.const 9, call h, global.get n, i64.add
		body([]byte{0x00, 0x0b}),
		body([]byte{0x41, 0, 0x20, 0, 0x36, 2, 0, 0x0b}), // i32.const 0, local.get 0, i32.store
		body([]byte{0x20, 0, 0x10, 1, 0x0b}),             // local.get 0, call r
	)
	return append(b, section(10, bodies)...)
}

func body(code []byte) []byte { return cat(leb(uint32(len(code)+1)), []byte{0}, code) }
func name(s string) []byte    { return cat(leb(uint32(len(s))), []byte(s)) }
func section(id byte, c []byte) []byte {
	return cat([]byte{id}, leb(uint32(len(c))), c)
}
func vec(items ...[]byte) []byte { return cat(append([][]byte{leb(uint32(len(items)))}, items...)...) }
func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

type probeData struct {
	tag   string
	again func(x int32) (int32, error)
}

var errHost = errors.New("the host refused")

// Run is the conformance suite one backend must pass.
func Run(t *testing.T, b Backend) {
	rt := b.New()
	defer rt.Close()

	hs, err := rt.Hosts([]engine.HostDef{
		{Module: "env", Name: "h", Params: []engine.ValType{engine.I32, engine.I64}, Results: []engine.ValType{engine.I64}, Fn: func(c engine.Caller, s []uint64) error {
			d := c.Data().(*probeData)
			if d.tag != "a" && d.tag != "b" {
				return errHost
			}
			s[0] = uint64(int64(int32(uint32(s[0]))) * int64(s[1])) // -5 * 9
			if d.tag == "b" {
				s[0] = uint64(int64(s[0]) * 2)
			}
			return nil
		}},
		{Module: "env", Name: "r", Params: []engine.ValType{engine.I32}, Results: []engine.ValType{engine.I32}, Fn: func(c engine.Caller, s []uint64) error {
			r, err := c.Data().(*probeData).again(int32(uint32(s[0])))
			s[0] = uint64(uint32(r))
			return err
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hs.Close()
	m, err := rt.Compile(probeModule())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	t.Run("imports", func(t *testing.T) {
		fi := m.FuncImports()
		if len(fi) != 2 || fi[0].Module != "env" || fi[0].Name != "h" || len(fi[0].Params) != 2 || fi[0].Params[1] != engine.I64 || fi[0].Results[0] != engine.I64 || fi[1].Name != "r" {
			t.Fatalf("imports %+v", fi)
		}
	})

	da, db := &probeData{tag: "a"}, &probeData{tag: "b"}
	ia, err := m.Instantiate(hs, da)
	if err != nil {
		t.Fatal(err)
	}
	ib, err := m.Instantiate(hs, db)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a host function finds its instance's data", func(t *testing.T) {
		ra, err := ia.Call("f")
		if err != nil || int64(ra[0]) != -45+7 {
			t.Fatalf("a: %v %v", ra, err)
		}
		rb, err := ib.Call("f")
		if err != nil || int64(rb[0]) != -90+7 {
			t.Fatalf("b: %v %v", rb, err)
		}
	})

	t.Run("globals and memory; two instances apart", func(t *testing.T) {
		if v, ok := ia.GlobalGet("n"); !ok || v != 7 {
			t.Fatalf("n %v %v", v, ok)
		}
		if !ia.GlobalSet("n", 100) {
			t.Fatal("set n")
		}
		if v, _ := ib.GlobalGet("n"); v != 7 {
			t.Fatalf("b's n moved: %d", v)
		}
		if _, err := ia.Call("w", 0x01020304); err != nil {
			t.Fatal(err)
		}
		if m := ia.Memory(); len(m) != 65536 || m[0] != 4 || m[3] != 1 {
			t.Fatalf("memory %d % x", len(m), m[:4])
		}
		if ib.Memory()[0] != 0 {
			t.Fatal("b's memory changed")
		}
		ia.Memory()[8] = 0xab // the host writes
		if ia.Memory()[8] != 0xab {
			t.Fatal("write")
		}
		if !ia.HasExport("f") || ia.HasExport("nope") {
			t.Fatal("HasExport")
		}
		if _, err := ia.Call("nope"); err == nil {
			t.Fatal("call of a missing export")
		}
	})

	t.Run("a host error unwinds and is not a trap", func(t *testing.T) {
		ic, err := m.Instantiate(hs, &probeData{tag: "c"})
		if err != nil {
			t.Fatal(err)
		}
		defer ic.Close()
		_, err = ic.Call("f")
		if err == nil {
			t.Fatal("no error")
		}
		if _, ok := rt.TrapClass(err); ok {
			t.Fatalf("a host error read as a trap: %v", err)
		}
		if _, err := ic.Call("w", 1); err != nil { // the instance is still usable
			t.Fatal(err)
		}
	})

	t.Run("a trap is a trap", func(t *testing.T) {
		_, err := ia.Call("g")
		c, ok := rt.TrapClass(err)
		if !ok || c != engine.TrapUnreachable {
			t.Fatalf("%v %v %v", c, ok, err)
		}
	})

	t.Run("re-entry: a host function calls back into the instance", func(t *testing.T) {
		depth := 0
		da.again = func(x int32) (int32, error) {
			depth++
			if x == 0 {
				return 100, nil
			}
			r, err := ia.Call("again", uint64(uint32(x-1)))
			if err != nil {
				return 0, err
			}
			return int32(uint32(r[0])) + 1, nil
		}
		r, err := ia.Call("again", 3)
		if err != nil || int32(uint32(r[0])) != 103 || depth != 4 {
			t.Fatalf("%v %v depth %d", r, err, depth)
		}
	})

	t.Run("close", func(t *testing.T) {
		if err := ia.Close(); err != nil {
			t.Fatal(err)
		}
		if err := ib.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("traps", func(t *testing.T) {
		th, err := rt.Hosts(TrapHosts())
		if err != nil {
			t.Fatal(err)
		}
		defer th.Close()
		for _, c := range TrapCases {
			t.Run(c.Name, func(t *testing.T) {
				tm, err := rt.Compile(c.Module())
				if err != nil {
					t.Fatalf("compile: %v", err)
				}
				defer tm.Close()
				in, err := tm.Instantiate(th, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
				_, err = in.Call("_start")
				got, ok := rt.TrapClass(err)
				if !ok || got != c.Class {
					t.Fatalf("class %d (%v), want %d: %v", got, ok, c.Class, err)
				}
			})
		}
		em, err := rt.Compile(EmptyModule())
		if err != nil {
			t.Fatal(err)
		}
		in, err := em.Instantiate(th, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Call("_start"); err != nil {
			t.Fatal(err)
		}
		in.Close()
		em.Close()
	})
}
