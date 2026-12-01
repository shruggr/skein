package kernel

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The kernel driver against the Node host, case by case (plan D "GH1"): each case captured by
// fixtures/record.ts from an unchanged src/host test and replayed on kernel.js by
// fixtures/calls.ts is replayed here, machine by machine in frames.bin's order, over memSets
// loaded from the bundles, with wasm-worker.ts's handling of the frames: every reply byte-equal,
// every notice equal and in order, every wallet request equal (answered from the recorded pair),
// the state pointer after every call equal, each set equal to its after.bundle; with Trace on, the
// import-call transcript equal to calls.bin (the first differing call reported); Replay of each
// final instance set equal to kernel.js's report.

const chainSet = "host/chain"

// caseRoots: the committed cases and the generated ones (capture-kernel.sh; skipped when absent).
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

// checkKernel: the fixtures were made with this kernel wasm.
func checkKernel(t testing.TB, root string, wasm []byte) {
	want, err := os.ReadFile(filepath.Join(root, "kernel.sha256"))
	if err != nil {
		t.Fatalf("%s: %v", root, err)
	}
	sum := sha256.Sum256(wasm)
	if got := hex.EncodeToString(sum[:]); strings.TrimSpace(string(want)) != got {
		t.Fatalf("%s was captured with the kernel %s; this kernel is %s: run host-go/fixtures/capture-kernel.sh", root, strings.TrimSpace(string(want)), got)
	}
}

func caseDirs(t *testing.T) []string {
	var out []string
	for _, root := range caseRoots {
		ents, err := os.ReadDir(root)
		if err != nil {
			if root == caseRoots[0] {
				t.Fatalf("%s: %v", root, err)
			}
			t.Logf("%s absent: the generated cases skipped (host-go/fixtures/capture-kernel.sh makes them)", root)
			continue
		}
		for _, e := range ents {
			if e.IsDir() {
				if _, err := os.Stat(filepath.Join(root, e.Name(), "frames.bin")); err == nil {
					out = append(out, filepath.Join(root, e.Name()))
				}
			}
		}
	}
	return out
}

func readLp(b []byte) ([]map[string]any, error) {
	var out []map[string]any
	for i := 0; i < len(b); {
		n := int(binary.LittleEndian.Uint32(b[i:]))
		i += 4
		v, err := cborDecode(b[i : i+n])
		if err != nil {
			return nil, err
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("a record that is not a map")
		}
		out = append(out, m)
		i += n
	}
	return out, nil
}

// lpReader streams calls.bin (several GB for the largest case).
type lpReader struct {
	r   *bufio.Reader
	f   *os.File
	n   int
	buf []byte
}

func openLp(path string) (*lpReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &lpReader{r: bufio.NewReaderSize(f, 1<<20), f: f}, nil
}

func (l *lpReader) next() (map[string]any, error) {
	var h [4]byte
	if _, err := io.ReadFull(l.r, h[:]); err != nil {
		return nil, err
	}
	n := int(binary.LittleEndian.Uint32(h[:]))
	if cap(l.buf) < n {
		l.buf = make([]byte, n)
	}
	b := l.buf[:n]
	if _, err := io.ReadFull(l.r, b); err != nil {
		return nil, err
	}
	l.n++
	v, err := cborDecode(b)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

// ------------------------------------------------------------ the transcript

func eventOf(r map[string]any) TraceEvent {
	ev := TraceEvent{M: int(asInt(r["m"])), Ns: r["ns"].(string), Fn: r["fn"].(string), Args: []int64{}}
	for _, a := range r["args"].([]any) {
		ev.Args = append(ev.Args, asInt(a))
	}
	if b, ok := r["in"].([]byte); ok {
		ev.In = b
	}
	if b, ok := r["out"].([]byte); ok {
		ev.Out = b
	}
	if v, ok := r["ret"]; ok {
		ev.Ret = ret(asInt(v))
	}
	return ev
}

func asInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	}
	return -1 << 63
}

func evString(e TraceEvent) string {
	r := "-"
	if e.Ret != nil {
		r = fmt.Sprint(*e.Ret)
	}
	return fmt.Sprintf("m%d %s.%s%v in=%s out=%s ret=%s", e.M, e.Ns, e.Fn, e.Args, hx(e.In), hx(e.Out), r)
}

func evEqual(a, b TraceEvent) bool {
	if a.M != b.M || a.Ns != b.Ns || a.Fn != b.Fn || !reflect.DeepEqual(append([]int64{}, a.Args...), append([]int64{}, b.Args...)) {
		return false
	}
	if (a.In == nil) != (b.In == nil) || !bytes.Equal(a.In, b.In) || (a.Out == nil) != (b.Out == nil) || !bytes.Equal(a.Out, b.Out) {
		return false
	}
	if (a.Ret == nil) != (b.Ret == nil) || (a.Ret != nil && *a.Ret != *b.Ret) {
		return false
	}
	return true
}

// transcript compares Trace's stream with calls.bin as it comes, keeping the first difference.
type transcript struct {
	l      *lpReader
	n      int
	recent []string
	diff   string
	more   bool
}

func (tr *transcript) take(ev TraceEvent) {
	tr.n++
	if tr.diff != "" {
		return
	}
	got := evString(ev)
	r, err := tr.l.next()
	if err != nil {
		tr.diff = fmt.Sprintf("call %d: Go made %s; calls.bin has no more (%v)", tr.n, got, err)
		return
	}
	want := eventOf(r)
	if !evEqual(ev, want) {
		tr.diff = fmt.Sprintf("the first differing call, %d:\n  go:   %s\n  node: %s\n  before it:\n    %s", tr.n, got, evString(want), strings.Join(tr.recent, "\n    "))
		return
	}
	tr.recent = append(tr.recent, got)
	if len(tr.recent) > 6 {
		tr.recent = tr.recent[1:]
	}
}

// ------------------------------------------------------------ a case

type caseResult struct {
	calls      int
	goMs       []callTime
	transcript int
	replays    int
}

type callTime struct {
	idx int // the record's index in frames.bin (-1: a replay)
	m   int
	op  string
	ms  float64
}

type machine struct {
	r    *Runner
	set  *memSet
	mode string
}

// runCase replays one case; trace: compare with calls.bin. A difference fails t (the first one).
func runCase(t *testing.T, dir string, wasm []byte, trace bool) caseResult {
	var res caseResult
	fb, err := os.ReadFile(filepath.Join(dir, "frames.bin"))
	if err != nil {
		t.Fatal(err)
	}
	records, err := readLp(fb)
	if err != nil {
		t.Fatalf("frames.bin: %v", err)
	}
	var clocks map[string][]float64
	if b, err := os.ReadFile(filepath.Join(dir, "now.json")); err == nil {
		if err := json.Unmarshal(b, &clocks); err != nil {
			t.Fatalf("now.json: %v", err)
		}
	}
	notices := map[int][]map[string]any{}
	wallets := map[int][]map[string]any{}
	for _, r := range records {
		m := int(asInt(r["m"]))
		switch r["t"] {
		case "notice":
			notices[m] = append(notices[m], r)
		case "wallet":
			wallets[m] = append(wallets[m], r)
		}
	}
	var tr *transcript
	// The state pointer at a start's reply (before the drain the runner does after it, as the worker
	// does): taken on the runner's goroutine when skein_start returns (the export's trace record).
	var setsMu sync.Mutex
	setByM := map[int]*memSet{}
	startState := map[int][]byte{}
	o := EngineOptions{Trace: func(ev TraceEvent) {
		if ev.Ns == "export" && ev.Fn == "skein_start" {
			setsMu.Lock()
			if s := setByM[ev.M]; s != nil {
				startState[ev.M] = append([]byte(nil), s.ptrs["state"]...)
				if s.ptrs["state"] == nil {
					startState[ev.M] = nil
				}
			}
			setsMu.Unlock()
		}
		if tr != nil {
			tr.take(ev)
		}
	}}
	if trace {
		l, err := openLp(filepath.Join(dir, "calls.bin"))
		if err != nil {
			t.Fatalf("calls.bin: %v", err)
		}
		defer l.f.Close()
		tr = &transcript{l: l}
	}
	e, err := NewEngine(wasm, o)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.clock = func(m int) func() float64 {
		q, ok := clocks[fmt.Sprint(m)]
		if !ok {
			return nil
		}
		return func() float64 {
			if len(q) == 0 {
				t.Errorf("m%d: the recorded clock ran out", m)
				return 0
			}
			v := q[0]
			q = q[1:]
			clocks[fmt.Sprint(m)] = q
			return v
		}
	}

	var problem string
	fail := func(format string, a ...any) {
		if problem == "" {
			problem = fmt.Sprintf(format, a...)
		}
	}
	sets := map[string]*memSet{}
	chain := func() *memSet {
		if sets[chainSet] == nil {
			sets[chainSet] = newMemSet(chainSet, nil)
		}
		return sets[chainSet]
	}
	setOf := func(name string) *memSet {
		if sets[name] == nil {
			if name == chainSet {
				return chain()
			}
			sets[name] = newMemSet(name, chain())
		}
		return sets[name]
	}
	var order []string
	machines := map[int]*machine{}
	defer func() {
		for _, mc := range machines {
			_ = mc.r.Stop()
		}
	}()
	// barrier: a job behind everything the runner has (a start's drain included).
	barrier := func(r *Runner) { _, _ = r.Do(func(*Instance) ([]byte, error) { return nil, nil }) }
	hooks := func(m int) Hooks {
		return Hooks{
			Wallet: func(req []byte) ([]byte, error) {
				q := wallets[m]
				if len(q) == 0 {
					fail("m%d: an unrecorded wallet request %s", m, hx(req))
					return nil, errors.New("unrecorded")
				}
				w := q[0]
				wallets[m] = q[1:]
				if !bytes.Equal(w["req"].([]byte), req) {
					fail("m%d: the wallet request differs: go %s node %s", m, hx(req), hx(w["req"].([]byte)))
				}
				if a, ok := w["ans"].([]byte); ok {
					return a, nil
				}
				return nil, errors.New(w["error"].(string))
			},
			Notify: func(op string, v []byte) {
				q := notices[m]
				if len(q) == 0 {
					fail("m%d: an unrecorded notice %s %q", m, op, v)
					return
				}
				n := q[0]
				notices[m] = q[1:]
				if n["op"] != op || !bytes.Equal(n["v"].([]byte), v) {
					fail("m%d: notice %s differs:\n  go:   %q\n  node: %s %q", m, op, v, n["op"], n["v"])
				}
			},
		}
	}

	for idx, r := range records {
		if problem != "" {
			break
		}
		m := int(asInt(r["m"]))
		at := fmt.Sprintf("record %d (%s m%d)", idx, r["t"], m)
		switch r["t"] {
		case "open":
			name := r["set"].(string)
			s := setOf(name)
			before, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("m%d", m), "before.bundle"))
			if err != nil {
				t.Fatal(err)
			}
			if !contains(order, name) {
				if err := loadBundle(s, before); err != nil {
					t.Fatal(err)
				}
				order = append(order, name)
			} else if want, _ := bundleContent(before); s.content() != want {
				fail("%s: set %s differs from its before.bundle: %s", at, name, firstDiff(s.content(), want))
				continue
			}
			setsMu.Lock()
			setByM[m] = s
			setsMu.Unlock()
			var run *Runner
			if r["mode"] == "chain" {
				run, err = e.RunChain(s, r["network"].(string), hooks(m))
			} else {
				run, err = e.Run(s, hooks(m))
			}
			if err != nil {
				fail("%s: open: %v", at, err)
				continue
			}
			got := 0
			_, _ = run.Do(func(i *Instance) ([]byte, error) { got = i.m; return nil, nil })
			if got != m {
				fail("%s: the engine numbered this machine %d", at, got)
			}
			machines[m] = &machine{r: run, set: s, mode: r["mode"].(string)}
		case "call":
			mc := machines[m]
			frame := r["frame"].([]byte)
			fv, err := cborDecode(frame)
			if err != nil {
				t.Fatal(err)
			}
			op, _ := fv.(map[string]any)["op"].(string)
			if op == "chain-import" {
				fail("%s: chain-import is not replayed (no case has one)", at)
				continue
			}
			t0 := time.Now()
			// The worker's handling of the frame: Runner.Frame (K1).
			reply, ferr := mc.r.Frame(frame)
			if ferr != nil {
				fail("%s %s: the runner is gone: %v", at, op, ferr)
				continue
			}
			if want, _ := r["reply"].([]byte); !bytes.Equal(reply, want) {
				fail("%s %s: the reply differs:\n  go:   %s\n  node: %s", at, op, hx(reply), hx(want))
			}
			if op == "stop" {
				<-mc.r.Done()
			} else {
				barrier(mc.r)
			}
			if mc.mode == "instance" {
				st := mc.set.ptrs["state"]
				if op == "start" {
					setsMu.Lock()
					st = startState[m]
					setsMu.Unlock()
				}
				want, _ := r["state"].([]byte)
				if !bytes.Equal(st, want) || (st == nil) != (want == nil) {
					fail("%s %s: the state pointer differs: go %s node %s", at, op, hx(st), hx(want))
				}
			}
			res.goMs = append(res.goMs, callTime{idx, m, op, float64(time.Since(t0).Microseconds()) / 1000})
			res.calls++
		case "close":
			mc := machines[m]
			after, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("m%d", m), "after.bundle"))
			if err != nil {
				t.Fatal(err)
			}
			if want, _ := bundleContent(after); mc.set.content() != want {
				fail("%s: set %s differs from its after.bundle: %s", at, mc.set.name, firstDiff(mc.set.content(), want))
			}
			_ = mc.r.Stop()
			delete(machines, m)
		}
	}
	if problem == "" {
		for m, q := range notices {
			if len(q) > 0 {
				fail("m%d: %d recorded notices never came (the first %s %q)", m, len(q), q[0]["op"], q[0]["v"])
			}
		}
		for m, q := range wallets {
			if len(q) > 0 {
				fail("m%d: %d recorded wallet requests never came", m, len(q))
			}
		}
	}

	// Replay of each instance set (first-open order), as calls.ts.
	if problem == "" {
		var want []struct {
			Set    string `json:"set"`
			M      int    `json:"m"`
			Report string `json:"report"`
		}
		rb, err := os.ReadFile(filepath.Join(dir, "replays.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(rb, &want); err != nil {
			t.Fatal(err)
		}
		k := 0
		for _, name := range order {
			if name == chainSet {
				continue
			}
			final := setOf(name)
			src := final.readOnlyView()
			dst := newMemSet(name, chain())
			for cid, b := range src.blocks {
				if codecOf([]byte(cid)) == 0x55 {
					_ = dst.Put([]byte(cid), b)
				}
			}
			t0 := time.Now()
			rep, err := e.Replay(src, dst)
			got := string(rep)
			if err != nil {
				got = "error: " + err.Error()
			}
			res.goMs = append(res.goMs, callTime{-1, 0, "replay " + name, float64(time.Since(t0).Microseconds()) / 1000})
			if k >= len(want) || want[k].Set != name || want[k].Report != got {
				w := ""
				if k < len(want) {
					w = want[k].Report
				}
				fail("replay of %s differs:\n  go:   %.600s\n  node: %.600s", name, got, w)
			}
			k++
			res.replays++
		}
	}
	if tr != nil {
		res.transcript = tr.n
		if problem == "" && tr.diff != "" {
			problem = "transcript: " + tr.diff
		}
		if problem == "" {
			if r, err := tr.l.next(); err == nil {
				problem = fmt.Sprintf("transcript: calls.bin has more calls after Go's %d (the next %s)", tr.n, evString(eventOf(r)))
			}
		}
	}
	if problem != "" {
		if tr != nil && tr.diff != "" && !strings.HasPrefix(problem, "transcript") {
			problem += "\ntranscript: " + tr.diff
		}
		t.Fatal(problem)
	}
	return res
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------ tests

func TestCases(t *testing.T) {
	wasm := kernelWasm(t)
	checkKernel(t, caseRoots[0], wasm)
	if _, err := os.Stat(filepath.Join(caseRoots[1], "kernel.sha256")); err == nil {
		checkKernel(t, caseRoots[1], wasm)
	}
	trace := os.Getenv("SKEIN_GH1_NOTRACE") == ""
	for _, dir := range caseDirs(t) {
		dir := dir
		t.Run(filepath.Base(dir), func(t *testing.T) {
			t0 := time.Now()
			res := runCase(t, dir, wasm, trace)
			total, replays, largest := 0.0, 0.0, callTime{}
			for _, c := range res.goMs {
				if c.idx < 0 {
					replays += c.ms
					continue
				}
				total += c.ms
				if c.ms > largest.ms {
					largest = c
				}
			}
			t.Logf("equal: %d calls, %d replays, transcript %d calls (trace %v); Go %.0f ms in calls (largest: record %d, m%d %s, %.1f ms), %.0f ms in replays; wall %.1f s; Node: %s",
				res.calls, res.replays, res.transcript, trace, total, largest.idx, largest.m, largest.op, largest.ms, replays, time.Since(t0).Seconds(), nodeTimes(dir))
		})
	}
}

// nodeTimes: the live run's call times (timings.json, send-to-reply on the host's main thread)
// and kernel.js's on one thread (kjs-timings.json, calls.ts with its tracing on).
func nodeTimes(dir string) string {
	sum := func(name string) (float64, float64, string) {
		var ts []struct {
			M  int     `json:"m"`
			Op string  `json:"op"`
			Ms float64 `json:"ms"`
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || json.Unmarshal(b, &ts) != nil {
			return 0, 0, "?"
		}
		total, big, op := 0.0, 0.0, ""
		for _, x := range ts {
			if x.Op == "replay" {
				continue
			}
			total += x.Ms
			if x.Ms > big {
				big, op = x.Ms, fmt.Sprintf("m%d %s", x.M, x.Op)
			}
		}
		return total, big, op
	}
	lt, lb, lo := sum("timings.json")
	kt, kb, ko := sum("kjs-timings.json")
	return fmt.Sprintf("live %.0f ms in calls (largest %s %.1f ms), kernel.js traced %.0f ms in calls (largest %s %.1f ms)", lt, lo, lb, kt, ko, kb)
}

var _ = sort.Strings
