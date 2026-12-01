package overlaysync

// The flows against the Node host (testdata/overlaysync/flows.json, host-go/fixtures/sync-vectors.ts):
// each scenario's script run on a Go Sync whose options REPLAY the answers Node's fakes gave; every call
// the Go Sync makes (its arguments) and every line it logs compared with Node's, in order. The one
// place where order is not Node's to give: the ranges of a pull run at once (Promise.all on Node,
// goroutines here) — a run of consecutive events of the parallel pulls (`admitted` requests and the
// range failure lines) is compared range by range (stably sorted by the range's last height), both
// sides alike.
//
// The script's steps and the Sync's own goroutines: on Node a run of steps that do not wait (admit,
// beat, reconnect, keep, stop, release) is one synchronous stretch — every one of them reaches the
// Sync before any answer of a fake comes back — and the trace was recorded so. Here the Sync's work
// runs on goroutines the moment a step starts it, so a busy machine could let a fetch finish between
// two admits Node delivered back to back (an admit arriving after the transaction was taken: one more
// `holds` read, correct, but not the scenario recorded). So the replay HOLDS every call and line of
// the Sync's goroutines while such a run of steps is being given, and lets them go at the next step
// that waits (idle, await, settle) or at the end: the order Node's event loop guarantees, imposed;
// everything after it compared strictly as before.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
)

type scenario struct {
	Name    string `json:"name"`
	Range   int    `json:"range"`
	Handles map[string]struct {
		Self    string
		Overlay bool
	} `json:"handles"`
	Steps []map[string]any `json:"steps"`
	Trace []map[string]any `json:"trace"`
}

func testdata(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", "overlaysync", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// resultKeys: the fields of an event that are the fake's answer, not the call.
var resultKeys = map[string]bool{"json": true, "answer": true, "error": true, "result": true, "verdict": true, "reason": true, "code": true, "gate": true}

// canon: an event's call (its arguments) as canonical JSON.
func canon(ev map[string]any) string {
	m := map[string]any{}
	for k, v := range ev {
		if !resultKeys[k] {
			m[k] = v
		}
	}
	b, _ := json.Marshal(m)
	var back any
	_ = json.Unmarshal(b, &back) // numbers as JSON gives them, both sides
	b, _ = json.Marshal(back)
	return string(b)
}

var rangeLine = regexp.MustCompile(`^sync: [^:]+: \d+\.\.(\d+) from `)

// lane: the range an event of a parallel pull belongs to (its last height), or -1.
func lane(ev map[string]any) float64 {
	switch ev["call"] {
	case "request":
		b, _ := hex.DecodeString(fmt.Sprint(ev["frame"]))
		v, err := cbor.Decode(b)
		if err == nil && prop(v, "kind") == "admitted" {
			if f, ok := jsNumber(prop(v, "toHeight")); ok {
				return f
			}
		}
	case "log":
		if m := rangeLine.FindStringSubmatch(fmt.Sprint(ev["line"])); m != nil {
			f, _ := strconv.ParseFloat(m[1], 64)
			return f
		}
	}
	return -1
}

// normalized: the calls in order, each run of parallel-pull events sorted stably by range.
func normalized(evs []map[string]any) []string {
	out := make([]string, len(evs))
	lanes := make([]float64, len(evs))
	for i, e := range evs {
		out[i], lanes[i] = canon(e), lane(e)
	}
	for i := 0; i < len(evs); {
		if lanes[i] < 0 {
			i++
			continue
		}
		j := i
		for j < len(evs) && lanes[j] >= 0 {
			j++
		}
		idx := make([]int, j-i)
		for k := range idx {
			idx[k] = i + k
		}
		sort.SliceStable(idx, func(a, b int) bool { return lanes[idx[a]] < lanes[idx[b]] })
		run := make([]string, len(idx))
		for k, x := range idx {
			run[k] = out[x]
		}
		copy(out[i:j], run)
		i = j
	}
	return out
}

type gate struct {
	pending, release chan struct{}
	once             sync.Once
}

// replay: the options' answers from Node's trace.
type replay struct {
	t       *testing.T
	mu      sync.Mutex
	expect  []map[string]any
	used    []bool
	actual  []map[string]any
	gates   map[string]*gate
	blocked int
	missing []string
	held    bool       // the script is giving a run of steps: the Sync's goroutines wait (see the top)
	cond    *sync.Cond // on mu: held lifted
}

// hold: hold, or let go, the Sync's goroutines' calls and lines.
func (r *replay) hold(h bool) {
	r.mu.Lock()
	r.held = h
	if !h {
		r.cond.Broadcast()
	}
	r.mu.Unlock()
}

// wait: under mu, until the script lets the Sync go on.
func (r *replay) wait() {
	for r.held {
		r.cond.Wait()
	}
}

func (r *replay) gate(name string) *gate {
	g := r.gates[name]
	if g == nil {
		g = &gate{pending: make(chan struct{}), release: make(chan struct{})}
		r.gates[name] = g
	}
	return g
}

// call: the recorded answer to ev (the first unused event with the same call), nil when Node made no
// such call.
func (r *replay) call(ev map[string]any) map[string]any {
	key := canon(ev)
	r.mu.Lock()
	r.wait()
	r.actual = append(r.actual, ev)
	for i, e := range r.expect {
		if r.used[i] || canon(e) != key {
			continue
		}
		r.used[i] = true
		g, _ := e["gate"].(string)
		var gt *gate
		if g != "" {
			gt = r.gate(g)
			r.blocked++
			gt.once.Do(func() { close(gt.pending) })
		}
		r.mu.Unlock()
		if gt != nil {
			<-gt.release
			r.mu.Lock()
			r.blocked--
			r.mu.Unlock()
		}
		return e
	}
	r.missing = append(r.missing, key)
	r.mu.Unlock()
	return nil
}

func (r *replay) errOf(e map[string]any) error {
	if e == nil {
		return fmt.Errorf("no recorded answer")
	}
	if m, ok := e["error"].(string); ok {
		return fmt.Errorf("%s", m)
	}
	return nil
}

func hexBytes(v any) []byte {
	b, _ := hex.DecodeString(fmt.Sprint(v))
	return b
}

func jsonArg(v any) any {
	switch x := v.(type) {
	case undef:
		return map[string]any{"undefined": true}
	case int64:
		return float64(x)
	}
	return v
}

func runScenario(t *testing.T, sc scenario) {
	r := &replay{t: t, expect: sc.Trace, used: make([]bool, len(sc.Trace)), gates: map[string]*gate{}}
	r.cond = sync.NewCond(&r.mu)
	t.Cleanup(func() { r.hold(false) }) // a step that fails while held leaves no goroutine waiting
	self := map[string]string{}
	for h, x := range sc.Handles {
		self[h] = x.Self
	}
	var s *Sync
	s = New(Options{
		OverlayOf: func(handle, liveTopic string) (string, bool) {
			if liveTopic == "tm_t-live" && sc.Handles[handle].Overlay {
				return "overlay", true
			}
			return "", false
		},
		Local: func(ctx context.Context, handle, app, fn string, q url.Values) ([]byte, error) {
			query := map[string]any{}
			for k := range q {
				query[k] = q.Get(k)
			}
			e := r.call(map[string]any{"call": "local", "handle": handle, "app": app, "fn": fn, "query": query})
			if err := r.errOf(e); err != nil {
				return nil, err
			}
			return []byte(fmt.Sprint(e["json"])), nil
		},
		OwnBeat: func(handle, liveTopic string) ([]byte, bool) {
			e := r.call(map[string]any{"call": "ownBeat", "handle": handle, "topic": liveTopic})
			if e == nil || e["result"] == nil {
				return nil, false
			}
			return hexBytes(e["result"]), true
		},
		Submit: func(handle, app string, beef []byte) (string, string, string) {
			e := r.call(map[string]any{"call": "submit", "handle": handle, "app": app, "beef": hex.EncodeToString(beef)})
			if e == nil {
				return "reject", "no recorded answer", ""
			}
			return fmt.Sprint(e["verdict"]), fmt.Sprint(e["reason"]), fmt.Sprint(e["code"])
		},
		Proof: func(handle, txid string, path []byte) error {
			return r.errOf(r.call(map[string]any{"call": "proof", "handle": handle, "txid": txid, "path": hex.EncodeToString(path)}))
		},
		Request: func(ctx context.Context, handle, peer, app, topic string, frame []byte) ([]byte, error) {
			e := r.call(map[string]any{"call": "request", "handle": handle, "peer": peer, "app": app, "topic": topic, "frame": hex.EncodeToString(frame)})
			if err := r.errOf(e); err != nil {
				return nil, err
			}
			return hexBytes(e["answer"]), nil
		},
		Beats: func(handle, liveTopic string) []Beat {
			e := r.call(map[string]any{"call": "beats", "handle": handle, "topic": liveTopic})
			var out []Beat
			if e != nil {
				l, _ := e["result"].([]any)
				for _, x := range l {
					m := x.(map[string]any)
					out = append(out, Beat{From: fmt.Sprint(m["from"]), Body: hexBytes(m["body"])})
				}
			}
			return out
		},
		Self:         func(handle string) string { return self[handle] },
		RangeHeights: sc.Range,
		Log: func(source, line string) {
			r.mu.Lock()
			r.wait()
			r.actual = append(r.actual, map[string]any{"call": "log", "source": source, "line": line})
			r.mu.Unlock()
		},
	})
	s.header = func(handle string, height any) (*Header, error) {
		e := r.call(map[string]any{"call": "header", "handle": handle, "height": jsonArg(height)})
		if err := r.errOf(e); err != nil {
			return nil, err
		}
		m, ok := e["result"].(map[string]any)
		if !ok {
			return nil, nil
		}
		return &Header{Hash: fmt.Sprint(m["hash"]), Root: fmt.Sprint(m["root"])}, nil
	}
	s.holdsTx = func(handle string, txid any) (bool, error) {
		e := r.call(map[string]any{"call": "holdsTx", "handle": handle, "txid": jsonArg(txid)})
		if err := r.errOf(e); err != nil {
			return false, err
		}
		return e["result"] == true, nil
	}
	wait := func(what string, cond func() bool) {
		end := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(end) {
				t.Fatalf("%s: timed out waiting for %s", sc.Name, what)
			}
			time.Sleep(time.Millisecond)
		}
	}
	for _, st := range sc.Steps {
		str := func(k string) string { return fmt.Sprint(st[k]) }
		switch st["op"] {
		case "idle", "await", "settle":
			r.hold(false)
		default:
			r.hold(true)
		}
		switch st["op"] {
		case "beat":
			s.Beat(str("handle"), str("topic"), Beat{From: str("from"), Body: hexBytes(st["body"])})
		case "keep":
		case "admit":
			s.Admit(str("handle"), str("app"), str("topic"), str("txid"), str("from"))
		case "reconnect":
			s.Reconnect(str("handle"), str("app"), str("topic"), str("peer"))
		case "stop":
			s.Stop()
		case "idle":
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := s.Idle(ctx); err != nil {
				cancel()
				t.Fatalf("%s: idle: %v", sc.Name, err)
			}
			cancel()
		case "settle":
			wait("quiet", func() bool {
				s.mu.Lock()
				n := s.n
				s.mu.Unlock()
				r.mu.Lock()
				defer r.mu.Unlock()
				return n == r.blocked
			})
		case "await":
			r.mu.Lock()
			g := r.gate(str("gate"))
			r.mu.Unlock()
			select {
			case <-g.pending:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: gate %s never reached", sc.Name, str("gate"))
			}
		case "release":
			r.mu.Lock()
			g := r.gate(str("gate"))
			r.mu.Unlock()
			close(g.release)
		default:
			t.Fatalf("%s: unknown step %v", sc.Name, st["op"])
		}
	}
	r.hold(false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Idle(ctx); err != nil {
		t.Fatalf("%s: idle at the end: %v", sc.Name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.missing) > 0 {
		t.Errorf("%s: calls Node did not make: %v", sc.Name, r.missing)
	}
	want, got := normalized(sc.Trace), normalized(r.actual)
	for i := 0; i < len(want) || i < len(got); i++ {
		var w, g string
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			t.Fatalf("%s: call %d differs (Node %d calls, Go %d)\n  node: %s\n  go:   %s", sc.Name, i, len(want), len(got), w, g)
		}
	}
}

func TestFlowsEqualNode(t *testing.T) {
	var scs []scenario
	if err := json.Unmarshal(testdata(t, "flows.json"), &scs); err != nil {
		t.Fatal(err)
	}
	if len(scs) < 25 {
		t.Fatalf("%d scenarios", len(scs))
	}
	calls := 0
	for _, sc := range scs {
		calls += len(sc.Trace)
		t.Run(sc.Name, func(t *testing.T) {
			for i := 0; i < 5; i++ { // goroutines interleave differently each run
				runScenario(t, sc)
			}
		})
	}
	if !t.Failed() {
		t.Logf("%d scenarios, %d calls each run five times: equal", len(scs), calls)
	}
}
