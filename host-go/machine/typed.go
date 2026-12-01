package machine

import (
	"fmt"
	"math"
	"math/big"
	"strconv"

	"github.com/shruggr/skein/host-go/cbor"
)

// The typed calls (KernelSurface, kernel.ts:96-153). CIDs go in and come out as their bytes; the
// READY map is carried as decoded (cbor.Decode refuses non-canonical bytes, so its re-encoding is
// the bytes CHECK gave: READY untouched).

// Refusal: a kernel refusal, nothing written (kernel.ts:42; door-answer.ts doorAnswer). Code and
// Reason "" are absent.
type Refusal struct {
	Status       int
	Code, Reason string
	Principal    []byte
	Fuel         int64
}

// Answer: what a handler answered (kernel.ts:40), as door.ts `norm` reads it. Type "" is absent;
// HasHeaders: the answer carried a headers map.
type Answer struct {
	Status     int
	Type       string
	Headers    map[string]string
	Body       []byte
	HasHeaders bool
}

// Arrival: {request, base?} (Request non-nil; Base 0 is absent, as router.ts:1903 writes it) or
// {event, name}.
type Arrival struct {
	Request map[string]any
	Base    int
	Event   map[string]any
	Name    string
}

// CheckResult: exactly one of Refused, Read, Ready.
type CheckResult struct {
	Refused *Refusal
	Ready   map[string]any
	Read    *Read
}

// Read: a read row's answer (CHECK only).
type Read struct {
	Answer    Answer
	Fuel      int64
	Principal []byte
}

// CommitResult: Refused, or the entry committed (State finished | errored | waiting | kernel |
// none), its thread and the handler's answer when its thread came to rest.
type CommitResult struct {
	Refused *Refusal
	Entry   []byte
	State   string
	Thread  []byte
	Answer  *Answer
}

// Answered: the `answered` notice (a request's thread came to rest after its COMMIT returned).
type Answered struct {
	Entry, Thread []byte
	State         string
	Answer        *Answer
}

// AnsweredOf reads an `answered` notice's bytes (Hooks.Notify's v; wasm-kernel.ts:279).
func AnsweredOf(v []byte) (Answered, error) {
	d, err := cbor.Decode(v)
	if err != nil {
		return Answered{}, err
	}
	x, ok := d.(map[string]any)
	if !ok {
		return Answered{}, fmt.Errorf("machine: an answered notice that is not a map")
	}
	a := Answered{Entry: cidOf(x["entry"]), Thread: cidOf(x["thread"]), State: strOf(x["state"])}
	if x["answer"] != nil {
		n := answerOf(x["answer"])
		a.Answer = &n
	}
	return a, nil
}

// Check is CHECK (SPEC 4): reads only. t is the arrival's stamp (the host's clock).
func (m *Machine) Check(a Arrival, t Stamp) (CheckResult, error) {
	v := map[string]any{"time": []int64{t[0], t[1]}}
	if a.Request != nil {
		v["request"] = a.Request
		if a.Base != 0 {
			v["base"] = a.Base
		}
	} else {
		v["event"] = a.Event
		v["name"] = a.Name
	}
	r, err := m.Call("check", v)
	if err != nil {
		return CheckResult{}, err
	}
	c, _ := r.(map[string]any)
	if x, ok := c["refused"]; ok {
		f := refusalOf(x)
		return CheckResult{Refused: &f}, nil
	}
	if x, ok := c["read"]; ok {
		rd, _ := x.(map[string]any)
		out := &Read{Answer: answerOf(rd["answer"]), Fuel: numOf(rd["fuel"], 0)}
		if p, ok := rd["principal"].([]byte); ok {
			out.Principal = p
		}
		return CheckResult{Read: out}, nil
	}
	ready, _ := c["ready"].(map[string]any)
	return CheckResult{Ready: ready}, nil
}

// Commit is COMMIT (SPEC 4): the READY package CHECK made, on the instance's one writer.
func (m *Machine) Commit(ready map[string]any) (CommitResult, error) {
	r, err := m.Call("commit", ready)
	if err != nil {
		return CommitResult{}, err
	}
	c, _ := r.(map[string]any)
	if x, ok := c["refused"]; ok {
		f := refusalOf(x)
		return CommitResult{Refused: &f}, nil
	}
	x, _ := c["committed"].(map[string]any)
	out := CommitResult{Entry: cidOf(x["entry"]), State: strOf(x["state"]), Thread: cidOf(x["thread"])}
	if x["answer"] != nil {
		a := answerOf(x["answer"])
		out.Answer = &a
	}
	return out, nil
}

// Routes: the route table's chain tip (nil before the genesis is processed) and its rows.
func (m *Machine) Routes() (tip []byte, rows []map[string]any, err error) {
	r, err := m.Call("routes", nil)
	if err != nil {
		return nil, nil, err
	}
	x, _ := r.(map[string]any)
	if l, ok := x["rows"].([]any); ok {
		rows = make([]map[string]any, 0, len(l))
		for _, e := range l {
			row, _ := e.(map[string]any)
			rows = append(rows, row)
		}
	}
	return cidOf(x["tip"]), rows, nil
}

// Genesis: the genesis record.
func (m *Machine) Genesis() (map[string]any, error) {
	r, err := m.Call("genesis", nil)
	if err != nil {
		return nil, err
	}
	g, _ := r.(map[string]any)
	return g, nil
}

// Tip: the log's tip (nil: empty).
func (m *Machine) Tip() ([]byte, error) {
	r, err := m.Call("tip", nil)
	if err != nil {
		return nil, err
	}
	return cidOf(r), nil
}

// Head: a head's tree (op "head", router.ts:1269; nil: none).
func (m *Machine) Head(name string) ([]byte, error) {
	r, err := m.Call("head", name)
	if err != nil {
		return nil, err
	}
	return cidOf(r), nil
}

// Get: a dag-cbor value by CID (false: not found).
func (m *Machine) Get(cid []byte) (any, bool, error) {
	r, err := m.Call("get", cbor.CID(cid))
	if err != nil {
		return nil, false, err
	}
	if r == nil {
		return nil, false, nil
	}
	return r, true, nil
}

// Put: a value stored as dag-cbor; its CID.
func (m *Machine) Put(v any) ([]byte, error) {
	r, err := m.Call("put", v)
	if err != nil {
		return nil, err
	}
	return cidOf(r), nil
}

// HasBlock: any block, whatever its codec.
func (m *Machine) HasBlock(cid []byte) (bool, error) {
	r, err := m.Call("has", cbor.CID(cid))
	if err != nil {
		return false, err
	}
	b, _ := r.(bool)
	return b, nil
}

// PutBlock: a block minted elsewhere, hash-checked by the kernel.
func (m *Machine) PutBlock(cid, b []byte) error {
	if b == nil {
		b = []byte{}
	}
	_, err := m.Call("putblock", map[string]any{"cid": cbor.CID(cid), "bytes": b})
	return err
}

// Append: an entry appended to the log; its CID.
func (m *Machine) Append(entry map[string]any) ([]byte, error) {
	r, err := m.Call("append", entry)
	if err != nil {
		return nil, err
	}
	return cidOf(r), nil
}

// Restore: a checkpoint's state record adopted as this empty store's state.
func (m *Machine) Restore(state []byte) error {
	_, err := m.Call("restore", cbor.CID(state))
	return err
}

// Start: the frame "start" (the runner drains after it).
func (m *Machine) Start() error { _, err := m.Call("start", nil); return err }

// Idle: the frame "idle".
func (m *Machine) Idle() error { _, err := m.Call("idle", nil); return err }

// ------------------------------------------------------------ the readings (door.ts norm, door-answer.ts doorAnswer)

func refusalOf(v any) Refusal {
	x, _ := v.(map[string]any)
	r := Refusal{Status: int(numOf(x["status"], 500)), Fuel: numOf(x["fuel"], 0)}
	if s, ok := x["code"].(string); ok {
		r.Code = s
	}
	if s, ok := x["reason"].(string); ok {
		r.Reason = s
	}
	if p, ok := x["principal"].([]byte); ok {
		r.Principal = p
	}
	return r
}

// answerOf: door.ts norm (:116-124).
func answerOf(v any) Answer {
	x, _ := v.(map[string]any)
	a := Answer{Status: int(numOf(x["status"], 500)), Body: []byte{}}
	switch b := x["body"].(type) {
	case []byte:
		a.Body = b
	case string:
		a.Body = []byte(b)
	}
	if s, ok := x["type"].(string); ok {
		a.Type = s
	}
	if h, ok := x["headers"].(map[string]any); ok {
		a.HasHeaders = true
		a.Headers = map[string]string{}
		for k, hv := range h {
			if s, ok := headerText(hv); ok {
				a.Headers[k] = s
			}
		}
	}
	return a
}

// headerText: a header value as the HTTP answer writes it (a text; a number or a boolean as its
// text). Other values are left out.
func headerText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case int64:
		return strconv.FormatInt(x, 10), true
	case uint64:
		return strconv.FormatUint(x, 10), true
	case bool:
		return strconv.FormatBool(x), true
	}
	return "", false
}

// numOf: Number(v ?? def) for the numbers a reply holds.
func numOf(v any, def int64) int64 {
	switch x := v.(type) {
	case nil:
		return def
	case int64:
		return x
	case uint64:
		if x > math.MaxInt64 {
			return math.MaxInt64
		}
		return int64(x)
	case *big.Int:
		if x.Sign() < 0 {
			return math.MinInt64
		}
		return math.MaxInt64
	case float64:
		return int64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	}
	return def
}

func cidOf(v any) []byte {
	if c, ok := v.(cbor.CID); ok {
		return []byte(c)
	}
	return nil
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}
