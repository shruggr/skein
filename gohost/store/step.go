package store

// THE STEP THE STORE SETTLES AT ITS COMMIT (kernel-app-agreed-2026-12-10 section 3; plan-ka-stage3 B.1-B.4). The
// kernel hands a set writer's open batch ONE step (Writer.Step), naming no tick and no parent:
//
//	{thread: link, at: int, fuel: int, arrival: {<kind>: …}, facts: [{name, id: link}], ended: bool,
//	 client?: link, kernel: link}
//
// THE STEP IS THE CONTRACT WITH THE HOST: what the host handed in (`at`, the call's time in ms;
// `arrival`, the step's own arrival: {request | firing | answer | image: <a link to the block it
// arrived as>}, {due: null}, or {continuation: [<links to the ending steps of the threads it waited
// for>]}), what it counted (`fuel`, the step's programs' fuel by the instance's `kernel/fuel`
// method; 0 for a kernel step), and what it settles (thread, facts, ended, the client's answer,
// tick, parent). `kernel` links the kernel's own part, a block of the kernel's shaping.
//
// At its commit, the writer SETTLES it, under the set's commit lock, after its compares: the
// newest committed `kernel/step` gives the tick (its tick + 1; 1 for the first) and the parent (its
// record), and the SETTLED STEP — {parent?, tick, thread, at, fuel, arrival, facts, ended, client?,
// kernel}, a block
// named by its CID — is stated under `kernel/step` and `kernel/thread/<thread>` at (tick, 0), each of
// its facts at (tick, its place: index + 1). The fact keys are the writer's own puts (the save
// index sees them). No step reads the newest `kernel/step`: a step race refuses nothing; the later
// commit takes the next tick.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// StepFact: the name every settled step is stated under (kernel-zig/src/log.zig STEP_FACT).
const StepFact = "kernel/step"

// ThreadFacts: the names of a thread's steps (place 0) and markers (a place > 0),
// `kernel/thread/<thread, base32>` (kernel-zig/src/log.zig THREAD_FACTS).
const ThreadFacts = "kernel/thread/"

// StepFactOf: one statement of a step, its name and the content's ID.
type StepFactOf struct {
	Name string
	ID   cid.Cid
}

// Step: the step a batch carries, as the kernel handed it.
type Step struct {
	Thread  cid.Cid
	At      int64
	Fuel    int64
	Arrival map[string]any // one kind
	Facts   []StepFactOf
	Ended  bool
	Client cid.Cid // cid.Undef: none
	Kernel cid.Cid
}

// Names: the facts the step's settling writes: `kernel/step`, `kernel/thread/<thread>`, then its
// facts' names, in order.
func (s Step) Names() []string {
	out := []string{StepFact, ThreadFacts + s.Thread.String()}
	for _, f := range s.Facts {
		out = append(out, f.Name)
	}
	return out
}

// ParseStep: a batch's step from its dag-cbor, or why it is not one.
func ParseStep(b []byte) (Step, error) {
	m, err := dagcbor.Map(b)
	if err != nil {
		return Step{}, fmt.Errorf("store: the step is not a dag-cbor map: %w", err)
	}
	bad := func(what string) (Step, error) { return Step{}, fmt.Errorf("store: the step's %s", what) }
	var s Step
	var ok bool
	if s.Thread, ok = m["thread"].(cid.Cid); !ok {
		return bad("thread is no link")
	}
	if s.Kernel, ok = m["kernel"].(cid.Cid); !ok {
		return bad("kernel is no link")
	}
	if s.Ended, ok = m["ended"].(bool); !ok {
		return bad("ended is no bool")
	}
	if s.At, ok = asInt64(m["at"]); !ok {
		return bad("at is no integer")
	}
	if s.Fuel, ok = asInt64(m["fuel"]); !ok || s.Fuel < 0 {
		return bad("fuel is no count")
	}
	if s.Arrival, ok = m["arrival"].(map[string]any); !ok || len(s.Arrival) != 1 {
		return bad("arrival is no {<kind>: …}")
	}
	if c, there := m["client"]; there {
		if s.Client, ok = c.(cid.Cid); !ok {
			return bad("client is no link")
		}
	}
	fs, ok := m["facts"].([]any)
	if !ok {
		return bad("facts is no list")
	}
	for _, x := range fs {
		f, ok := x.(map[string]any)
		if !ok || len(f) != 2 {
			return bad("fact is no {name, id}")
		}
		name, nok := f["name"].(string)
		id, iok := f["id"].(cid.Cid)
		if !nok || !iok || name == "" || bytes.IndexByte([]byte(name), 0) >= 0 {
			return bad("fact is no {name, id}")
		}
		s.Facts = append(s.Facts, StepFactOf{Name: name, ID: id})
	}
	if len(m) != 7+boolInt(s.Client.Defined()) {
		return bad("fields are not {thread, at, fuel, arrival, facts, ended, client?, kernel}")
	}
	return s, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// InstanceVersion: an instance fact's version, 16 bytes: tick ‖ i, each 8 bytes big-endian with the
// sign bit flipped (kernel-zig/src/index.zig versionKey), so versions order as (tick, i).
func InstanceVersion(tick, i int64) []byte {
	b := binary.BigEndian.AppendUint64(nil, uint64(tick)^(1<<63))
	return binary.BigEndian.AppendUint64(b, uint64(i)^(1<<63))
}

// InstanceFactKey: the key of an instance fact's version (tick, i): `v ‖ name ‖ 0 ‖ tick ‖ i`.
func InstanceFactKey(name string, tick, i int64) []byte {
	return append(FactPrefix(name, true), InstanceVersion(tick, i)...)
}

// ParseInstanceVersion: the (tick, i) of a 16-byte instance version.
func ParseInstanceVersion(v []byte) (tick, i int64, err error) {
	if len(v) != 16 {
		return 0, 0, fmt.Errorf("store: an instance version is 16 bytes, not %d", len(v))
	}
	return int64(binary.BigEndian.Uint64(v[:8]) ^ (1 << 63)), int64(binary.BigEndian.Uint64(v[8:]) ^ (1 << 63)), nil
}

// NewestStepRange: the read of the newest committed `kernel/step` key: Keys(lo, hi, 1, reverse).
func NewestStepRange() (lo, hi []byte) {
	return FactPrefix(StepFact, true), append(FactPrefix(StepFact, false), 1)
}

// Settled: a settled step: its CID and block, and the fact keys that state it (`kernel/step` and
// `kernel/thread/<thread>` at (tick, 0), each fact at (tick, place)), in that order.
type Settled struct {
	CID   cid.Cid
	Block []byte
	Tick  int64
	Puts  []KV
}

// Settle: s settled after newest, the newest committed `kernel/step` key and its value (nil: there
// is none, s is the first step).
func Settle(newest *KV, s Step) (Settled, error) {
	tick := int64(1)
	rec := map[string]any{"thread": s.Thread, "at": s.At, "fuel": s.Fuel, "arrival": s.Arrival, "ended": s.Ended, "kernel": s.Kernel}
	if newest != nil {
		name, ok := FactName(newest.Key)
		if !ok || name != StepFact {
			return Settled{}, fmt.Errorf("store: the newest step key is not a %s key: %x", StepFact, newest.Key)
		}
		t, _, err := ParseInstanceVersion(newest.Key[1+len(name)+1:])
		if err != nil {
			return Settled{}, err
		}
		parent, err := dagcbor.Decode(newest.Value)
		if err != nil {
			return Settled{}, err
		}
		pc, ok := parent.(cid.Cid)
		if !ok {
			return Settled{}, fmt.Errorf("store: the newest step key links no record")
		}
		tick = t + 1
		rec["parent"] = pc
	}
	rec["tick"] = tick
	facts := make([]any, len(s.Facts))
	for i, f := range s.Facts {
		facts[i] = map[string]any{"name": f.Name, "id": f.ID}
	}
	rec["facts"] = facts
	if s.Client.Defined() {
		rec["client"] = s.Client
	}
	block, err := dagcbor.Encode(rec)
	if err != nil {
		return Settled{}, err
	}
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(block)
	if err != nil {
		return Settled{}, err
	}
	link := func(x cid.Cid) []byte { return dagcbor.MustEncode(x) }
	out := Settled{CID: c, Block: block, Tick: tick}
	out.Puts = append(out.Puts,
		KV{Key: InstanceFactKey(StepFact, tick, 0), Value: link(c)},
		KV{Key: InstanceFactKey(ThreadFacts+s.Thread.String(), tick, 0), Value: link(c)})
	for i, f := range s.Facts {
		out.Puts = append(out.Puts, KV{Key: InstanceFactKey(f.Name, tick, int64(i+1)), Value: link(f.ID)})
	}
	return out, nil
}

// HOST READS BY NAME (plan-ka-stage5 commit 1): what the host reads of an instance's settled steps
// and facts, straight from its store (a view or a writer's committed keys), no kernel call.

// FactAt: one fact version of an instance as read: its name, its version (tick, i) and the record
// it links.
type FactAt struct {
	Name   string
	Tick   int64
	I      int64
	Record cid.Cid
}

// SettledStep: a settled step as read (the package comment's SETTLED STEP).
type SettledStep struct {
	CID    cid.Cid
	Parent cid.Cid // cid.Undef: the first step
	Tick    int64
	Thread  cid.Cid
	At      int64 // the time of the call that made it, ms
	Fuel    int64 // the fuel its programs used
	Arrival map[string]any
	Ended   bool
	Client  cid.Cid // cid.Undef: none
	Kernel  cid.Cid
	Facts   []string // the names of the facts it states, in order
}

// factAt: an instance fact key and its value read as a FactAt.
func factAt(kv KV) (FactAt, error) {
	name, ok := FactName(kv.Key)
	if !ok {
		return FactAt{}, fmt.Errorf("store: not a fact key: %x", kv.Key)
	}
	tick, i, err := ParseInstanceVersion(kv.Key[1+len(name)+1:])
	if err != nil {
		return FactAt{}, err
	}
	v, err := dagcbor.Decode(kv.Value)
	if err != nil {
		return FactAt{}, err
	}
	c, ok := v.(cid.Cid)
	if !ok {
		return FactAt{}, fmt.Errorf("store: the fact %s links no record", name)
	}
	return FactAt{Name: name, Tick: tick, I: i, Record: c}, nil
}

// FactCID: the CID a save's fact version names (its value): f.Record when the save was reported,
// else read from its fact key in the set's (or the chain area's) view.
func FactCID(e Engine, f Fact) (cid.Cid, error) {
	if f.Record.Defined() {
		return f.Record, nil
	}
	var (
		v   View
		err error
	)
	if f.Chain {
		v, err = e.ChainView()
	} else {
		v, err = e.View(f.Source)
	}
	if err != nil {
		return cid.Undef, err
	}
	defer v.Close()
	val, ok, err := v.Key(append(FactPrefix(f.Name, true), f.Version...))
	if err != nil {
		return cid.Undef, err
	}
	if !ok {
		return cid.Undef, fmt.Errorf("store: the fact %s of %s: the version is not held", f.Name, f.Source)
	}
	x, err := dagcbor.Decode(val)
	if err != nil {
		return cid.Undef, err
	}
	c, ok := x.(cid.Cid)
	if !ok {
		return cid.Undef, fmt.Errorf("store: the fact %s of %s links no record", f.Name, f.Source)
	}
	return c, nil
}

// Latest: the newest version of the fact name; false: none.
func Latest(s Store, name string) (FactAt, bool, error) {
	kvs, err := s.Keys(FactPrefix(name, true), append(FactPrefix(name, false), 1), 1, true)
	if err != nil || len(kvs) == 0 {
		return FactAt{}, false, err
	}
	f, err := factAt(kvs[0])
	return f, err == nil, err
}

// First: the oldest version of the fact name; false: none.
func First(s Store, name string) (FactAt, bool, error) {
	kvs, err := s.Keys(FactPrefix(name, true), append(FactPrefix(name, false), 1), 1, false)
	if err != nil || len(kvs) == 0 {
		return FactAt{}, false, err
	}
	f, err := factAt(kvs[0])
	return f, err == nil, err
}

// FirstStep: the instance's first settled step; false: none (not made).
func FirstStep(s Store) (SettledStep, bool, error) {
	f, ok, err := First(s, StepFact)
	if err != nil || !ok {
		return SettledStep{}, false, err
	}
	st, err := ReadStep(s, f.Record)
	return st, err == nil, err
}

// Under: every version of every fact whose name starts with prefix, in key order (name, then
// version).
func Under(s Store, prefix string) ([]FactAt, error) {
	lo := FactPrefix(prefix, false)
	kvs, err := s.Keys(lo, prefixEnd(lo), 0, false)
	if err != nil {
		return nil, err
	}
	out := make([]FactAt, 0, len(kvs))
	for _, kv := range kvs {
		f, err := factAt(kv)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// LatestUnder: the newest version of every fact whose name starts with prefix, in name order.
func LatestUnder(s Store, prefix string) ([]FactAt, error) {
	all, err := Under(s, prefix)
	if err != nil {
		return nil, err
	}
	var out []FactAt
	for _, f := range all {
		if n := len(out); n > 0 && out[n-1].Name == f.Name {
			out[n-1] = f
		} else {
			out = append(out, f)
		}
	}
	return out, nil
}

// FactsQuery: a read of the facts under a name, or under every name a prefix starts: the kernel's
// `facts` query (kernel-zig/src/program.zig eventsQueryOf).
type FactsQuery struct {
	Name      string
	Prefix    bool // Name is a prefix
	HasAfter  bool // only the versions strictly after (AfterTick, AfterI)
	AfterTick int64
	AfterI    int64
	Limit     int  // the first Limit rows; 0: all
	Latest    bool // only each name's newest version
}

// Facts: q's rows in version order across names, newest last — the kernel's own read
// (kernel-zig/src/index.zig eventsRead), row for row. Two names stated at one version (a step's
// `kernel/step` and `kernel/thread/<T>`) come in name order, and an `after` naming that version
// passes both, as in the kernel. One name reads only the keys it answers (the newest, or a page); a
// prefix is read whole.
func Facts(s Store, q FactsQuery) ([]FactAt, error) {
	lo := FactPrefix(q.Name, !q.Prefix)
	hi := prefixEnd(lo)
	limit, reverse := 0, false
	if !q.Prefix {
		if q.HasAfter { // the least key past that version's
			lo = append(InstanceFactKey(q.Name, q.AfterTick, q.AfterI), 0)
		}
		if q.Latest {
			limit, reverse = 1, true
		} else {
			limit = q.Limit
		}
	}
	kvs, err := s.Keys(lo, hi, limit, reverse)
	if err != nil {
		return nil, err
	}
	out := make([]FactAt, 0, len(kvs))
	for _, kv := range kvs {
		f, err := factAt(kv)
		if err != nil {
			return nil, err
		}
		if q.HasAfter && (f.Tick < q.AfterTick || f.Tick == q.AfterTick && f.I <= q.AfterI) {
			continue
		}
		// The keys come by name, then version: the last of a name replaces the one before.
		if n := len(out); q.Latest && n > 0 && out[n-1].Name == f.Name {
			out[n-1] = f
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Tick < b.Tick || a.Tick == b.Tick && a.I < b.I
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// ThreadStep: the thread's newest step — its newest `kernel/thread/<thread>` row at place 0 (a row
// at a place > 0 is a marker) — read; false: the thread has none.
func ThreadStep(s Store, thread cid.Cid) (SettledStep, bool, error) {
	name := ThreadFacts + thread.String()
	kvs, err := s.Keys(FactPrefix(name, true), append(FactPrefix(name, false), 1), 0, true)
	if err != nil {
		return SettledStep{}, false, err
	}
	for _, kv := range kvs {
		f, err := factAt(kv)
		if err != nil {
			return SettledStep{}, false, err
		}
		if f.I != 0 {
			continue
		}
		st, err := ReadStep(s, f.Record)
		return st, err == nil, err
	}
	return SettledStep{}, false, nil
}

// ReadStep: the settled step c, read from s.
func ReadStep(s Store, c cid.Cid) (SettledStep, error) {
	b, ok, err := s.Get(c.Bytes())
	if err != nil {
		return SettledStep{}, err
	}
	if !ok {
		return SettledStep{}, fmt.Errorf("store: the settled step %s is not in the store", c)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		return SettledStep{}, fmt.Errorf("store: the settled step %s: %w", c, err)
	}
	st := SettledStep{CID: c}
	var tok, thok, eok, kok, aok, fok, rok bool
	st.Tick, tok = asInt64(m["tick"])
	st.Thread, thok = m["thread"].(cid.Cid)
	st.At, aok = asInt64(m["at"])
	st.Fuel, fok = asInt64(m["fuel"])
	st.Arrival, rok = m["arrival"].(map[string]any)
	st.Ended, eok = m["ended"].(bool)
	st.Kernel, kok = m["kernel"].(cid.Cid)
	if !tok || !thok || !aok || !fok || !rok || !eok || !kok {
		return SettledStep{}, fmt.Errorf("store: %s is not a settled step", c)
	}
	if p, there := m["parent"]; there {
		if st.Parent, ok = p.(cid.Cid); !ok {
			return SettledStep{}, fmt.Errorf("store: the settled step %s: parent is no link", c)
		}
	}
	if x, there := m["client"]; there {
		if st.Client, ok = x.(cid.Cid); !ok {
			return SettledStep{}, fmt.Errorf("store: the settled step %s: client is no link", c)
		}
	}
	fs, _ := m["facts"].([]any)
	for _, f := range fs {
		fm, _ := f.(map[string]any)
		name, ok := fm["name"].(string)
		if !ok {
			return SettledStep{}, fmt.Errorf("store: the settled step %s: a fact with no name", c)
		}
		st.Facts = append(st.Facts, name)
	}
	return st, nil
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case uint64:
		return int64(n), n < 1<<63
	}
	return 0, false
}

// prefixEnd: the first key after every key that starts with p (nil: none).
func prefixEnd(p []byte) []byte {
	e := append([]byte(nil), p...)
	for i := len(e) - 1; i >= 0; i-- {
		if e[i] < 0xff {
			e[i]++
			return e[:i+1]
		}
	}
	return nil
}
