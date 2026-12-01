package door

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/store"
)

// The door against the Node host's door.ts: testdata/door/*.json (fixtures/door-vectors.ts) —
// request records, payload headers, every HTTP answer, JSON.stringify's text, the Answers' order —
// and Carry over a real machine with GH1's awaiting-handler case (request-5).

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../testdata/door", name))
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings host-go/fixtures/door-vectors.ts)", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecords(t *testing.T) {
	var cases []struct {
		Name, Method, Path, Query string
		Headers                   map[string]string
		Body                      string
		PayloadHeaders            map[string]string `json:"payloadHeaders"`
		Signature                 *string
		Record                    string
	}
	load(t, "records.json", &cases)
	for _, c := range cases {
		if got := PayloadHeaders(c.Headers); !reflect.DeepEqual(got, c.PayloadHeaders) {
			t.Errorf("%s: payload headers %v, node %v", c.Name, got, c.PayloadHeaders)
		}
		var sig map[string]any
		if c.Signature != nil {
			v, err := cbor.Decode(unhex(t, *c.Signature))
			if err != nil {
				t.Fatal(err)
			}
			sig = v.(map[string]any)
		}
		rec := Record(Payload{Method: c.Method, Path: c.Path, Query: c.Query, Headers: c.Headers, Body: unhex(t, c.Body)}, sig)
		b, err := cbor.Encode(rec)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(b) != c.Record {
			t.Errorf("%s: record\n  go   %x\n  node %s", c.Name, b, c.Record)
		}
	}
	t.Logf("%d records equal", len(cases))
}

type answerV struct {
	Status  int
	Type    *string
	Headers map[string]string
	Body    string
}

func (a answerV) machine(t *testing.T) machine.Answer {
	m := machine.Answer{Status: a.Status, Body: unhex(t, a.Body)}
	if a.Type != nil {
		m.Type = *a.Type
	}
	if a.Headers != nil {
		m.Headers, m.HasHeaders = a.Headers, true
	}
	return m
}

type httpV struct {
	Status  int
	Headers map[string]string
	Body    string
}

func sameHTTP(t *testing.T, what string, got HTTPAnswer, want httpV) {
	t.Helper()
	if got.Status != want.Status || !reflect.DeepEqual(got.Headers, want.Headers) || hex.EncodeToString(got.Body) != want.Body {
		t.Errorf("%s:\n  go   %d %v %q\n  node %d %v %q", what, got.Status, got.Headers, got.Body, want.Status, want.Headers, unhex(t, want.Body))
	}
}

func TestHTTP(t *testing.T) {
	var v struct {
		HTTPOf []struct {
			Name    string
			Outcome struct {
				Kind    string
				Refusal *struct {
					Status       int
					Code, Reason *string
					Fuel         int64
					Principal    *string
				}
				Answer *answerV
				Fuel   int64
				Entry  string
				State  string
				Thread *string
			}
			HTTP httpV `json:"http"`
		} `json:"httpOf"`
		Unavailable []struct {
			Description string
			HTTP        httpV `json:"http"`
		}
		AnswerHTTP []struct {
			Answer answerV
			HTTP   httpV `json:"http"`
		} `json:"answerHttp"`
	}
	load(t, "http.json", &v)
	for _, c := range v.HTTPOf {
		o := Outcome{Kind: c.Outcome.Kind, Fuel: c.Outcome.Fuel, Entry: unhex(t, c.Outcome.Entry), State: c.Outcome.State}
		if r := c.Outcome.Refusal; r != nil {
			o.Refusal = machine.Refusal{Status: r.Status, Fuel: r.Fuel}
			if r.Code != nil {
				o.Refusal.Code = *r.Code
			}
			if r.Reason != nil {
				o.Refusal.Reason = *r.Reason
			}
			if r.Principal != nil {
				o.Refusal.Principal = unhex(t, *r.Principal)
			}
		}
		if c.Outcome.Answer != nil {
			a := c.Outcome.Answer.machine(t)
			o.Answer = &a
		}
		if c.Outcome.Thread != nil {
			o.Thread = unhex(t, *c.Outcome.Thread)
		}
		sameHTTP(t, c.Name, HTTPOf(o), c.HTTP)
	}
	for _, c := range v.Unavailable {
		sameHTTP(t, "unavailable "+c.Description, Unavailable(c.Description), c.HTTP)
	}
	for i, c := range v.AnswerHTTP {
		sameHTTP(t, fmt.Sprint("answerHttp ", i), AnswerHTTP(c.Answer.machine(t)), c.HTTP)
	}
	t.Logf("%d outcomes, %d unavailable, %d answers equal", len(v.HTTPOf), len(v.Unavailable), len(v.AnswerHTTP))
}

type typedV struct {
	T  string
	V  json.RawMessage
	KV [][2]json.RawMessage
}

func fromTyped(t *testing.T, x typedV) any {
	switch x.T {
	case "null":
		return nil
	case "bool":
		var b bool
		_ = json.Unmarshal(x.V, &b)
		return b
	case "num":
		var s string
		_ = json.Unmarshal(x.V, &s)
		return math.Float64frombits(binary.BigEndian.Uint64(unhex(t, s)))
	case "str":
		var s string
		_ = json.Unmarshal(x.V, &s)
		return string(unhex(t, s))
	case "bytes":
		var s string
		_ = json.Unmarshal(x.V, &s)
		return unhex(t, s)
	case "arr":
		var l []typedV
		_ = json.Unmarshal(x.V, &l)
		out := []any{}
		for _, e := range l {
			out = append(out, fromTyped(t, e))
		}
		return out
	case "obj":
		o := Obj{}
		for _, kv := range x.KV {
			var k string
			var v typedV
			_ = json.Unmarshal(kv[0], &k)
			_ = json.Unmarshal(kv[1], &v)
			o = append(o, KV{string(unhex(t, k)), fromTyped(t, v)})
		}
		return o
	}
	t.Fatalf("type %s", x.T)
	return nil
}

func TestStringify(t *testing.T) {
	var cases []struct {
		Input typedV
		JSON  string `json:"json"`
	}
	load(t, "stringify.json", &cases)
	for _, c := range cases {
		v := fromTyped(t, c.Input)
		if got := Stringify(v); hex.EncodeToString(got) != c.JSON {
			t.Errorf("JSON.stringify %v:\n  go   %s\n  node %s", v, got, unhex(t, c.JSON))
		}
	}
	// Go values JavaScript's would print the same: integers, maps (index keys first), slices.
	for _, c := range []struct {
		v    any
		want string
	}{
		{int64(1) << 53, "9007199254740992"}, {uint64(1) << 63, "9223372036854776000"}, {int32(-7), "-7"},
		{map[string]string{"b": "1", "a": "2", "10": "x", "2": "y"}, `{"2":"y","10":"x","a":"2","b":"1"}`},
		{[]string{"a", "ü"}, `["a","ü"]`}, {map[string]any{"k": []int{1, 2}}, `{"k":[1,2]}`},
		{(*string)(nil), "null"}, {string([]byte{0xff, 'a'}), "\"\uFFFDa\""},
	} {
		if got := string(Stringify(c.v)); got != c.want {
			t.Errorf("%#v: %s, want %s", c.v, got, c.want)
		}
	}
	t.Logf("%d JSON texts equal", len(cases))
}

func answeredN(n int) machine.Answered {
	e, _ := cbor.Encode(map[string]any{"entry": n})
	th, _ := cbor.Encode(map[string]any{"entry": 100000 + n})
	return machine.Answered{Entry: cbor.OfDagCbor(e), Thread: cbor.OfDagCbor(th), State: "finished"}
}

// now: a wait that is answered at once (an early notice), else false (it stays waiting).
func now(a *Answers, entry []byte) (machine.Answered, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	return a.Wait(ctx, entry, nil)
}

func TestAnswers(t *testing.T) {
	var script []map[string]any
	load(t, "answers.json", &script)
	var got []map[string]any
	a := &Answers{}
	for n := 1; n <= 300; n++ {
		a.Notice(answeredN(n))
	}
	for n := 1; n <= 300; n++ {
		_, ok := now(a, answeredN(n).Entry)
		got = append(got, map[string]any{"step": "early", "n": float64(n), "kept": ok})
	}
	b := &Answers{}
	for n := 1; n <= 256; n++ {
		b.Notice(answeredN(n))
	}
	again := answeredN(1)
	again.State = "errored"
	b.Notice(again)
	b.Notice(answeredN(257))
	for _, n := range []int{1, 2, 257} {
		w, ok := now(b, answeredN(n).Entry)
		var st any
		if ok {
			st = w.State
		}
		got = append(got, map[string]any{"step": "again", "n": float64(n), "kept": ok, "state": st})
	}
	c := &Answers{}
	res := make(chan string, 2)
	for k := 0; k < 2; k++ {
		go func() { w, _ := c.Wait(context.Background(), answeredN(9).Entry, nil); res <- w.State }()
	}
	for {
		c.mu.Lock()
		n := len(c.waiting[string(answeredN(9).Entry)])
		c.mu.Unlock()
		if n == 2 {
			break
		}
		runtime.Gosched()
	}
	c.Notice(answeredN(9))
	got = append(got, map[string]any{"step": "two waits", "answered": []any{<-res, <-res}})
	_, ok := now(c, answeredN(9).Entry)
	got = append(got, map[string]any{"step": "after", "kept": ok})
	d := &Answers{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { _, ok := d.Wait(ctx, answeredN(11).Entry, nil); done <- ok }()
	for {
		d.mu.Lock()
		n := len(d.waiting)
		d.mu.Unlock()
		if n == 1 {
			break
		}
		runtime.Gosched()
	}
	cancel()
	if <-done {
		t.Fatal("an aborted wait answered")
	}
	got = append(got, map[string]any{"step": "aborted", "got": nil})
	d.Notice(answeredN(11))
	_, ok = now(d, answeredN(11).Entry)
	got = append(got, map[string]any{"step": "kept after abort", "kept": ok})
	_, ok = d.Wait(ctx, answeredN(12).Entry, nil)
	if ok {
		t.Fatal("an aborted-before wait answered")
	}
	got = append(got, map[string]any{"step": "aborted before", "got": nil})
	stop := make(chan struct{})
	close(stop)
	if _, ok = d.Wait(context.Background(), answeredN(13).Entry, stop); ok {
		t.Fatal("a stopped wait answered")
	}
	got = append(got, map[string]any{"step": "stopped", "got": nil})
	gb, _ := json.Marshal(got)
	var g []map[string]any
	_ = json.Unmarshal(gb, &g)
	if !reflect.DeepEqual(g, script) {
		for i := range script {
			if i >= len(g) || !reflect.DeepEqual(g[i], script[i]) {
				t.Fatalf("step %d: go %v node %v", i, g[min(i, len(g)-1)], script[i])
			}
		}
	}
	t.Logf("%d steps equal", len(script))
}

func TestRefused(t *testing.T) {
	for _, c := range []struct {
		r    machine.Refusal
		want string
	}{{machine.Refusal{Status: 403, Reason: "no"}, "refused: 403 no"}, {machine.Refusal{Status: 409}, "refused: 409"}} {
		var err error = &Refused{Answer: c.r}
		if err.Error() != c.want {
			t.Errorf("%q", err.Error())
		}
	}
}

// TestCarry: request-5 (an awaiting handler, request.test.ts:158-170) through Carry over a real
// machine: the first request commits "waiting" and is answered by the `answered` notice that comes
// in the second request's step; the second is answered at once. Every machine call's reply equal to
// Node's (the other records replayed as calls).
func TestCarry(t *testing.T) {
	dir := "../testdata/kernel/request-5"
	wasm, err := os.ReadFile("../../kernel-zig/zig-out/web/skein-kernel.wasm")
	if err != nil {
		t.Fatal(err)
	}
	e, err := kernel.NewEngine(wasm, kernel.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	fb, err := os.ReadFile(filepath.Join(dir, "frames.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for i := 0; i < len(fb); {
		n := int(binary.LittleEndian.Uint32(fb[i:]))
		v, err := cbor.Decode(fb[i+4 : i+4+n])
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, v.(map[string]any))
		i += 4 + n
	}
	var wallets []map[string]any
	for _, r := range records {
		if r["t"] == "wallet" {
			wallets = append(wallets, r)
		}
	}
	eng, _ := store.Open("mem:")
	ans := &Answers{}
	hooks := kernel.Hooks{
		Wallet: func(req []byte) ([]byte, error) {
			w := wallets[0]
			wallets = wallets[1:]
			if !bytes.Equal(w["req"].([]byte), req) {
				return nil, errors.New("the wallet request differs")
			}
			return w["ans"].([]byte), nil
		},
		Notify: func(op string, v []byte) {
			if op == "answered" {
				a, err := machine.AnsweredOf(v)
				if err != nil {
					t.Error(err)
				}
				ans.Notice(a)
			}
		},
	}
	machines := map[int64]*machine.Machine{}
	type carried struct {
		o   Outcome
		err error
	}
	var outs []chan carried
	loaded := map[string]bool{}
	for idx := 0; idx < len(records); idx++ {
		r := records[idx]
		m := r["m"].(int64)
		switch r["t"] {
		case "open":
			name := r["set"].(string)
			if !loaded[name] {
				b, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("m%d", m), "before.bundle"))
				if err := store.ReadBundle(eng, name, b); err != nil {
					t.Fatal(err)
				}
				loaded[name] = true
			}
			s, _ := eng.Set(name, false)
			x, err := machine.Open(e, s, hooks)
			if err != nil {
				t.Fatal(err)
			}
			machines[m] = x
		case "close":
			_ = machines[m].Stop()
		case "call":
			x := machines[m]
			fv, _ := cbor.Decode(r["frame"].([]byte))
			op := fv.(map[string]any)["op"].(string)
			v := fv.(map[string]any)["v"]
			switch op {
			case "start":
				if err := x.Start(); err != nil {
					t.Fatal(err)
				}
				_ = x.Idle()
				continue
			case "stop":
				_ = x.Stop()
				continue
			case "check":
				cv := v.(map[string]any)
				a := machine.Arrival{Request: cv["request"].(map[string]any)}
				if b, ok := cv["base"].(int64); ok {
					a.Base = int(b)
				}
				tm := cv["time"].([]any)
				waiters := func() int {
					ans.mu.Lock()
					defer ans.mu.Unlock()
					n := 0
					for _, l := range ans.waiting {
						n += len(l)
					}
					return n
				}
				w0 := waiters()
				ch := make(chan carried, 1)
				outs = append(outs, ch)
				go func() {
					o, err := Carry(context.Background(), x, a, machine.Stamp{tm[0].(int64), tm[1].(int64)}, ans, nil)
					ch <- carried{o, err}
				}()
				// On to the record after its commit once the carry has committed (answered, or waiting).
				for waiters() <= w0 && len(ch) == 0 {
					runtime.Gosched()
				}
				if next := records[idx+1]; next["t"] == "wallet" {
					idx++
				}
				for records[idx+1]["t"] != "call" {
					idx++
				}
				idx++ // the commit
				continue
			}
			got, err := x.Call(op, v)
			rv, _ := cbor.Decode(r["reply"].([]byte))
			want := rv.(map[string]any)["ok"]
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("record %d %s: %v %v", idx, op, got, err)
			}
		}
	}
	if len(outs) != 2 {
		t.Fatalf("%d carries", len(outs))
	}
	for k, ch := range outs {
		c := <-ch
		if c.err != nil {
			t.Fatal(c.err)
		}
		h := HTTPOf(c.o)
		if c.o.Kind != "committed" || c.o.State != "finished" || c.o.Answer == nil || h.Status != 200 || h.Headers["content-type"] != "application/cbor" {
			t.Fatalf("carry %d: %+v %+v", k, c.o, h)
		}
		t.Logf("carry %d: %s %s entry %s, %d %v %d bytes", k, c.o.Kind, c.o.State, cbor.CID(c.o.Entry), h.Status, h.Headers, len(h.Body))
	}
}
