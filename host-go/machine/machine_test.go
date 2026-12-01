package machine

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/store"
)

// The machine against the Node host: GH1's captured cases (host-go/testdata/kernel, and
// testdata/gen/kernel when present) replayed through Machine's typed calls over GH2's `mem:`
// engine — every call's result equal to the reply Node's worker gave (its ok value, or its error
// text), every emit/answered notice equal and in order, every wallet request equal, the state
// pointer after every call and every set at its close equal. `say` notices carry a duration from the
// clock, so only their order is compared here (package kernel compares them byte for byte).

var caseRoots = []string{"../testdata/kernel", "../testdata/gen/kernel"}

func kernelWasm(t testing.TB) []byte {
	p := os.Getenv("SKEIN_KERNEL_WASM")
	if p == "" {
		p = "../../kernel-zig/zig-out/web/skein-kernel.wasm"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("the kernel wasm (cd kernel-zig && mise exec -- zig build web --release): %v", err)
	}
	return b
}

func readLp(t testing.TB, b []byte) []map[string]any {
	var out []map[string]any
	for i := 0; i < len(b); {
		n := int(binary.LittleEndian.Uint32(b[i:]))
		i += 4
		v, err := cbor.Decode(b[i : i+n])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v.(map[string]any))
		i += n
	}
	return out
}

// bundleContent: a bundle's blocks and pointers as one comparable text.
func bundleContent(b []byte) string {
	var lines []string
	i := 0
	u32 := func() int { n := int(binary.LittleEndian.Uint32(b[i:])); i += 4; return n }
	for i < len(b) {
		n := u32()
		if n == 0 {
			break
		}
		cid := b[i : i+n]
		i += n
		m := u32()
		lines = append(lines, "block "+hex.EncodeToString(cid)+" "+hex.EncodeToString(b[i:i+m]))
		i += m
	}
	for i < len(b) {
		n := u32()
		name := string(b[i : i+n])
		i += n
		m := u32()
		lines = append(lines, "ptr "+name+" "+hex.EncodeToString(b[i:i+m]))
		i += m
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func enc(t testing.TB, v any) string {
	b, err := cbor.Encode(v)
	if err != nil {
		t.Fatalf("encode %v: %v", v, err)
	}
	return hex.EncodeToString(b)
}

func cidV(v any) []byte { c, _ := v.(cbor.CID); return c }

func TestMachineCases(t *testing.T) {
	wasm := kernelWasm(t)
	var dirs []string
	for _, root := range caseRoots {
		ents, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if _, err := os.Stat(filepath.Join(root, e.Name(), "frames.bin")); err == nil {
				dirs = append(dirs, filepath.Join(root, e.Name()))
			}
		}
	}
	if len(dirs) == 0 {
		t.Fatal("no cases")
	}
	e, err := kernel.NewEngine(wasm, kernel.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, dir := range dirs {
		dir := dir
		t.Run(filepath.Base(dir), func(t *testing.T) { runCase(t, e, dir) })
	}
}

type mc struct {
	m    *Machine
	set  string
	mode string
}

func runCase(t *testing.T, e *kernel.Engine, dir string) {
	fb, err := os.ReadFile(filepath.Join(dir, "frames.bin"))
	if err != nil {
		t.Fatal(err)
	}
	records := readLp(t, fb)
	var mu sync.Mutex
	notices := map[int][]map[string]any{}
	wallets := map[int][]map[string]any{}
	for _, r := range records {
		m := int(r["m"].(int64))
		switch r["t"] {
		case "notice":
			notices[m] = append(notices[m], r)
		case "wallet":
			wallets[m] = append(wallets[m], r)
		}
	}
	eng, err := store.Open("mem:")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	var problem string
	fail := func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		if problem == "" {
			problem = fmt.Sprintf(format, a...)
		}
	}
	loaded := map[string]bool{}
	machines := map[int]*mc{}
	defer func() {
		for _, x := range machines {
			_ = x.m.Stop()
		}
	}()
	walletBusy := 0
	var current *Machine
	hooks := func(m int) kernel.Hooks {
		return kernel.Hooks{
			Wallet: func(req []byte) ([]byte, error) {
				mu.Lock()
				q := wallets[m]
				if len(q) == 0 {
					mu.Unlock()
					fail("m%d: an unrecorded wallet request", m)
					return nil, errors.New("unrecorded")
				}
				w := q[0]
				wallets[m] = q[1:]
				mu.Unlock()
				if current != nil && current.Busy() != 2 {
					fail("m%d: Busy %d during a wallet request (a call and the request)", m, current.Busy())
				}
				walletBusy++
				if !bytes.Equal(w["req"].([]byte), req) {
					fail("m%d: the wallet request differs", m)
				}
				if a, ok := w["ans"].([]byte); ok {
					return a, nil
				}
				return nil, errors.New(w["error"].(string))
			},
			Notify: func(op string, v []byte) {
				mu.Lock()
				q := notices[m]
				if len(q) == 0 {
					mu.Unlock()
					fail("m%d: an unrecorded notice %s", m, op)
					return
				}
				n := q[0]
				notices[m] = q[1:]
				mu.Unlock()
				if n["op"] != op || (op != "say" && !bytes.Equal(n["v"].([]byte), v)) {
					fail("m%d: notice %s differs: go %q node %s %q", m, op, v, n["op"], n["v"])
				}
				if op == "answered" {
					a, err := AnsweredOf(v)
					if err != nil || a.Entry == nil || a.State == "" {
						fail("m%d: AnsweredOf: %v %+v", m, err, a)
					}
				}
			},
		}
	}
	for idx, r := range records {
		if problem != "" {
			break
		}
		m := int(r["m"].(int64))
		at := fmt.Sprintf("record %d (%s m%d)", idx, r["t"], m)
		switch r["t"] {
		case "open":
			name := r["set"].(string)
			if !loaded[name] {
				b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("m%d", m), "before.bundle"))
				if err != nil {
					t.Fatal(err)
				}
				if err := store.ReadBundle(eng, name, b); err != nil {
					t.Fatal(err)
				}
				loaded[name] = true
			}
			s, err := eng.Set(name, false)
			if err != nil {
				t.Fatal(err)
			}
			var x *Machine
			if r["mode"] == "chain" {
				x, err = OpenChain(e, s, r["network"].(string), hooks(m))
			} else {
				x, err = Open(e, s, hooks(m))
			}
			if err != nil {
				t.Fatalf("%s: %v", at, err)
			}
			machines[m] = &mc{m: x, set: name, mode: r["mode"].(string)}
		case "call":
			x := machines[m]
			current = x.m
			fv, _ := cbor.Decode(r["frame"].([]byte))
			f := fv.(map[string]any)
			op := f["op"].(string)
			v := f["v"]
			rv, _ := cbor.Decode(r["reply"].([]byte))
			reply := rv.(map[string]any)
			wantErr, isErr := reply["error"].(string)
			ok := reply["ok"]
			var gerr error
			check := func(cond bool, what string, a ...any) {
				if !cond {
					fail("%s %s: %s", at, op, fmt.Sprintf(what, a...))
				}
			}
			switch op {
			case "start":
				gerr = x.m.Start()
				if gerr == nil {
					gerr = x.m.Idle() // behind the drain the runner does after a start
				}
			case "idle":
				gerr = x.m.Idle()
			case "stop":
				gerr = x.m.Stop()
				<-x.m.Done()
				if _, err := x.m.Call("idle", nil); err == nil || err.Error() != "the kernel's worker is gone" {
					fail("%s: a call after the stop: %v", at, err)
				}
			case "tip":
				var c []byte
				c, gerr = x.m.Tip()
				check(gerr != nil || bytes.Equal(c, cidV(ok)), "tip %x", c)
			case "has":
				var h bool
				h, gerr = x.m.HasBlock(cidV(v))
				check(gerr != nil || h == (ok == true), "has %v", h)
			case "putblock":
				pv := v.(map[string]any)
				gerr = x.m.PutBlock(cidV(pv["cid"]), pv["bytes"].([]byte))
			case "put":
				var c []byte
				c, gerr = x.m.Put(v)
				check(gerr != nil || bytes.Equal(c, cidV(ok)), "put %x", c)
			case "append":
				var c []byte
				c, gerr = x.m.Append(v.(map[string]any))
				check(gerr != nil || bytes.Equal(c, cidV(ok)), "append %x", c)
			case "genesis":
				var g map[string]any
				g, gerr = x.m.Genesis()
				check(gerr != nil || enc(t, g) == enc(t, ok), "genesis")
			case "routes":
				var tip []byte
				var rows []map[string]any
				tip, rows, gerr = x.m.Routes()
				if gerr == nil {
					o := ok.(map[string]any)
					check(bytes.Equal(tip, cidV(o["tip"])), "routes tip")
					check(enc(t, rows) == enc(t, o["rows"]), "routes rows")
				}
			case "get":
				var g any
				var found bool
				g, found, gerr = x.m.Get(cidV(v))
				check(gerr != nil || found == (ok != nil), "get found %v", found)
				if gerr == nil && found {
					check(enc(t, g) == enc(t, ok), "get value")
				}
			case "chain":
				var tip *ChainTip
				tip, gerr = x.m.ChainTip()
				if gerr == nil {
					check((tip == nil) == (ok == nil), "chain nil %v", tip == nil)
					if tip != nil {
						checkTip(check, *tip, ok)
					}
				}
			case "headers":
				var raws [][]byte
				for _, b := range v.(map[string]any)["raws"].([]any) {
					raws = append(raws, b.([]byte))
				}
				var tip ChainTip
				tip, gerr = x.m.ChainHeaders(raws)
				if gerr == nil {
					checkTip(check, tip, ok)
				}
			case "check":
				cv := v.(map[string]any)
				a := Arrival{}
				if req, has := cv["request"]; has {
					a.Request = req.(map[string]any)
					if b, has := cv["base"]; has {
						a.Base = int(b.(int64))
					}
				} else {
					a.Event = cv["event"].(map[string]any)
					a.Name = cv["name"].(string)
				}
				tm := cv["time"].([]any)
				var c CheckResult
				c, gerr = x.m.Check(a, Stamp{tm[0].(int64), tm[1].(int64)})
				if gerr == nil {
					o := ok.(map[string]any)
					switch {
					case o["refused"] != nil:
						check(c.Refused != nil && c.Read == nil && c.Ready == nil, "refused")
						checkRefusal(check, c.Refused, o["refused"])
					case o["read"] != nil:
						check(c.Read != nil && c.Refused == nil && c.Ready == nil, "read")
						rd := o["read"].(map[string]any)
						check(c.Read.Fuel == rd["fuel"].(int64), "read fuel")
						checkAnswer(check, c.Read.Answer, rd["answer"])
					default:
						check(c.Ready != nil && enc(t, c.Ready) == enc(t, o["ready"]), "ready")
					}
				}
			case "commit":
				var c CommitResult
				c, gerr = x.m.Commit(v.(map[string]any))
				if gerr == nil {
					o := ok.(map[string]any)
					if o["refused"] != nil {
						check(c.Refused != nil, "refused")
						checkRefusal(check, c.Refused, o["refused"])
					} else {
						cm := o["committed"].(map[string]any)
						check(c.Refused == nil && bytes.Equal(c.Entry, cidV(cm["entry"])) && c.State == cm["state"], "committed %+v", c)
						check(bytes.Equal(c.Thread, cidV(cm["thread"])), "thread")
						check((c.Answer == nil) == (cm["answer"] == nil), "answer present")
						if c.Answer != nil {
							checkAnswer(check, *c.Answer, cm["answer"])
						}
					}
				}
			default:
				var got any
				got, gerr = x.m.Call(op, v)
				check(gerr != nil || enc(t, got) == enc(t, ok), "ok value")
			}
			if isErr {
				if gerr == nil || gerr.Error() != wantErr {
					fail("%s %s: the error: go %v node %q", at, op, gerr, wantErr)
				}
				var rj *Rejected
				if rr, has := reply["rejected"].(string); has && (!errors.As(gerr, &rj) || rj.Reason != rr) {
					fail("%s %s: not Rejected %q: %v", at, op, rr, gerr)
				}
			} else if gerr != nil {
				fail("%s %s: %v", at, op, gerr)
			}
			if x.m.Busy() != 0 {
				fail("%s: Busy %d after the call", at, x.m.Busy())
			}
			if x.mode == "instance" && op != "start" && op != "stop" {
				s, _ := eng.Set(x.set, true)
				st, _, _ := s.Pointer("state")
				want, _ := r["state"].([]byte)
				if !bytes.Equal(st, want) {
					fail("%s %s: the state pointer: go %x node %x", at, op, st, want)
				}
			}
		case "close":
			x := machines[m]
			_ = x.m.Stop()
			after, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("m%d", m), "after.bundle"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := store.WriteBundle(eng, x.set)
			if err != nil {
				t.Fatal(err)
			}
			if bundleContent(got) != bundleContent(after) {
				fail("%s: set %s differs from its after.bundle", at, x.set)
			}
			delete(machines, m)
		}
	}
	for m, q := range notices {
		if problem == "" && len(q) > 0 {
			fail("m%d: %d recorded notices never came", m, len(q))
		}
	}
	if problem != "" {
		t.Fatal(problem)
	}
	t.Logf("equal (%d wallet requests answered)", walletBusy)
}

func checkTip(check func(bool, string, ...any), tip ChainTip, ok any) {
	o := ok.(map[string]any)
	check(bytes.Equal(tip.Root, cidV(o["root"])) && tip.Height == o["height"].(int64) && tip.Hash == o["hash"], "tip %+v", tip)
	if a, has := o["added"]; has {
		check(tip.Added != nil && *tip.Added == a.(int64), "added")
	} else {
		check(tip.Added == nil, "added")
	}
	if a, has := o["replaced"]; has {
		check(tip.Replaced != nil && *tip.Replaced == a.(int64), "replaced")
	} else {
		check(tip.Replaced == nil, "replaced")
	}
}

func checkRefusal(check func(bool, string, ...any), r *Refusal, v any) {
	o := v.(map[string]any)
	check(int64(r.Status) == o["status"].(int64) && r.Fuel == o["fuel"].(int64), "refusal status/fuel %+v", r)
	code, _ := o["code"].(string)
	reason, _ := o["reason"].(string)
	p, _ := o["principal"].([]byte)
	check(r.Code == code && r.Reason == reason && bytes.Equal(r.Principal, p), "refusal %+v", r)
}

func checkAnswer(check func(bool, string, ...any), a Answer, v any) {
	o := v.(map[string]any)
	check(int64(a.Status) == o["status"].(int64), "answer status")
	b, _ := o["body"].([]byte)
	if s, ok := o["body"].(string); ok {
		b = []byte(s)
	}
	check(bytes.Equal(a.Body, b), "answer body")
	ty, _ := o["type"].(string)
	check(a.Type == ty, "answer type")
	h, has := o["headers"].(map[string]any)
	check(a.HasHeaders == has && len(a.Headers) == len(h), "answer headers")
}

// TestMsStamp: msStamp (syscalls.ts:21).
func TestMsStamp(t *testing.T) {
	for _, c := range []struct {
		ms   int64
		want Stamp
	}{{0, Stamp{0, 0}}, {1764547200123, Stamp{1764547200, 123000000}}, {999, Stamp{0, 999000000}}, {1000, Stamp{1, 0}}} {
		if got := MsStamp(c.ms); got != c.want {
			t.Errorf("%d: %v", c.ms, got)
		}
	}
}

// TestCallTexts: the runner gone — a call made after: "the kernel's worker is gone"; Stop twice.
func TestCallTexts(t *testing.T) {
	e, err := kernel.NewEngine(kernelWasm(t), kernel.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	eng, _ := store.Open("mem:")
	s, _ := eng.Set("a", false)
	m, err := Open(e, s, kernel.Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if tip, err := m.Tip(); err != nil || tip != nil {
		t.Fatalf("an empty set's tip: %x %v", tip, err)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
	if _, err := m.Tip(); err == nil || err.Error() != "the kernel's worker is gone" {
		t.Fatalf("after the stop: %v", err)
	}
	if err := m.Stop(); err != nil {
		t.Fatal(err)
	}
}
