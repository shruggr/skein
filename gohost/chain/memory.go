package chain

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-sdk/block"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// The verified chain, held in memory while the service runs (HANDOFF-2026-11-30 item 162 step 2: "the
// chain state as it exists has to be kept in the current process"; plan-chain-headers.md stage A).
// Loaded from the store at start (load); every header write is written to the store first and only
// then applied here (Service.headerWrite), so memory never runs ahead of the store. Inside the service
// no header fact or the tip is read from the store after the load.

// held: one height's header as memory holds it.
type held struct {
	hash, root chainhash.Hash
	time, bits uint32
	version    uint64 // the version of chain/header/<height> in the store
}

// memory: every height that has a header fact (0 … the highest), and the tip. A height above the tip
// (a heavier branch can be shorter) holds only the version of its fact, which says our best chain has
// no header there (noHeaderFields).
type memory struct {
	mu    sync.RWMutex
	hs    []held
	tip   uint32
	tipV  uint64 // the version of chain/tip
	stale bool   // a header write's outcome is unknown: reloaded before the next (Service.mu)
}

// at: our best chain's header at a height, if it has one.
func (m *memory) at(height uint32) (held, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.hs) == 0 || height > m.tip {
		return held{}, false
	}
	return m.hs[height], true
}

// version: the version of chain/header/<height> (0: no fact), whatever it says.
func (m *memory) version(height uint32) uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if int(height) >= len(m.hs) {
		return 0
	}
	return m.hs[height].version
}

// tipNow: our best chain's tip, and the version of its fact (0: a new chain, no tip yet).
func (m *memory) tipNow() (Tip, uint64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.hs) == 0 {
		return Tip{}, 0
	}
	return Tip{Height: m.tip, Hash: m.hs[m.tip].hash}, m.tipV
}

// headerFields: the fields of chain/header/<height> for a header.
func headerFields(height uint32, hash, root chainhash.Hash) map[string]any {
	return map[string]any{"height": uint64(height), "hash": hash.String(), "header": HeaderCID(hash), "root": root.String()}
}

// noHeaderFields: the fields of chain/header/<height> when our best chain has no header there (the
// height is above the tip of a heavier, shorter branch we took): the height alone. A reliance on the
// fact refuses a decision made from the header it replaced.
func noHeaderFields(height uint32) map[string]any { return map[string]any{"height": uint64(height)} }

func tipFields(tp Tip) map[string]any {
	return map[string]any{"height": uint64(tp.Height), "hash": tp.Hash.String()}
}

// seed: the txn's state of a fact taken from memory instead of a read of the store: its latest
// version (0: none) and that version's fields.
func (t *txn) seed(name string, version uint64, fields map[string]any) error {
	f := &factState{}
	if version > 0 {
		c, b := record(name, fields)
		m, err := dagcbor.Map(b)
		if err != nil {
			return err
		}
		f.base, f.baseCID = version, dagcbor.MustEncode(c)
		f.latest = &Record{Name: name, Version: version, CID: c, Fields: m}
	}
	t.facts[name] = f
	return nil
}

// headerHeight: the height a header fact's name names.
func headerHeight(name string) (uint32, bool) {
	rest, ok := strings.CutPrefix(name, App+"/header/")
	if !ok || len(rest) != 10 {
		return 0, false
	}
	h, err := strconv.ParseUint(rest, 10, 32)
	return uint32(h), err == nil
}

// seedHeader: chain/header/<height> as memory holds it (a txn reads it once: the first read is kept).
func (t *txn) seedHeader(height uint32) error {
	name := HeaderName(height)
	if h, ok := t.mem.at(height); ok {
		return t.seed(name, h.version, headerFields(height, h.hash, h.root))
	}
	if v := t.mem.version(height); v > 0 {
		return t.seed(name, v, noHeaderFields(height))
	}
	return t.seed(name, 0, nil)
}

// seedTip: chain/tip as memory holds it.
func (t *txn) seedTip() error {
	tp, v := t.mem.tipNow()
	return t.seed(TipName, v, tipFields(tp))
}

// taken: what a header write states: headers from height start on (none: no header), "no header"
// for every height after them up to upto (a shorter branch than ours), and the tip.
type taken struct {
	start, upto uint32
	hs          []*block.Header
}

// apply: a header write that has landed, into memory: each header it stated, at the version the
// write gave its fact (emit writes no version when the latest says the same), and the tip.
func (m *memory) apply(t *txn, w taken, tip uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for j, h := range w.hs {
		height := w.start + uint32(j)
		f := t.facts[HeaderName(height)]
		e := held{hash: h.Hash(), root: h.MerkleRoot, time: h.Timestamp, bits: h.Bits, version: f.base + f.wrote}
		if int(height) < len(m.hs) {
			m.hs[height] = e
		} else {
			m.hs = append(m.hs, e)
		}
	}
	for height := w.start + uint32(len(w.hs)); height <= w.upto; height++ {
		f := t.facts[HeaderName(height)]
		m.hs[height] = held{version: f.base + f.wrote}
	}
	f := t.facts[TipName]
	m.tip, m.tipV = tip, f.base+f.wrote
}

// load: the chain the store holds, walked down from its tip: each header block by its hash, its hash
// computed again, each fact chain/header/<height> proven to be that header (its record rebuilt and
// compared), linked to block 0; each fact above the tip proven to say "no header" (noHeaderFields).
// nil: no chain yet.
func load(st store.Engine) (*memory, error) {
	t, err := newTxn(st, nil)
	if err != nil {
		return nil, err
	}
	defer t.close()
	p := factPrefix(App+"/header/", false)
	rows, err := t.v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	tr, err := t.latest(TipName)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		if len(rows) > 0 {
			return nil, fmt.Errorf("%w: the store holds header facts and no tip", ErrNoChain)
		}
		return nil, nil
	}
	th, ok1 := tr.uint("height")
	hash, ok2 := tr.hash("hash")
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("chain: a bad tip record")
	}
	type fact struct {
		ver uint64
		val []byte
	}
	var facts []fact
	for _, r := range rows {
		name, ver, err := parseFactKey(r.Key)
		if err != nil {
			return nil, err
		}
		h, err := strconv.ParseUint(strings.TrimPrefix(name, App+"/header/"), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("chain: a header fact %q", name)
		}
		for uint64(len(facts)) <= h {
			facts = append(facts, fact{})
		}
		facts[h] = fact{ver, r.Value} // versions ascend: the last is the latest
	}
	if th >= uint64(len(facts)) {
		return nil, fmt.Errorf("chain: the tip %d has no header fact", th)
	}
	m := &memory{hs: make([]held, len(facts)), tip: uint32(th), tipV: tr.Version}
	header := func(c cid.Cid, height uint64) (*block.Header, error) {
		raw, ok, err := t.v.Get(c.Bytes())
		if err != nil || !ok {
			return nil, fmt.Errorf("chain: the header block at %d is not held: %v", height, err)
		}
		return block.NewHeaderFromBytes(raw)
	}
	for h := th; ; h-- {
		hd, err := header(HeaderCID(hash), h)
		if err != nil {
			return nil, err
		}
		if hd.Hash() != hash {
			return nil, fmt.Errorf("chain: the header block at %d is not %s", h, hash)
		}
		c, _ := record(HeaderName(uint32(h)), headerFields(uint32(h), hash, hd.MerkleRoot))
		if facts[h].ver == 0 || !bytes.Equal(dagcbor.MustEncode(c), facts[h].val) {
			return nil, fmt.Errorf("chain: the header fact at %d is not the header our chain links to", h)
		}
		m.hs[h] = held{hash: hash, root: hd.MerkleRoot, time: hd.Timestamp, bits: hd.Bits, version: facts[h].ver}
		if h == 0 {
			break
		}
		hash = hd.PrevHash
	}
	for h := th + 1; h < uint64(len(facts)); h++ {
		if facts[h].ver == 0 {
			return nil, fmt.Errorf("chain: no header fact at %d, below the highest", h)
		}
		c, _ := record(HeaderName(uint32(h)), noHeaderFields(uint32(h)))
		if !bytes.Equal(dagcbor.MustEncode(c), facts[h].val) {
			return nil, fmt.Errorf("chain: the header fact at %d, above the tip, does not say our chain has no header there", h)
		}
		m.hs[h] = held{version: facts[h].ver}
	}
	return m, nil
}

// reload: memory as the store holds it again (after a header write whose outcome is unknown).
func (m *memory) reload(st store.Engine) error {
	x, err := load(st)
	if err != nil {
		return err
	}
	if x == nil {
		return fmt.Errorf("%w: the store holds no chain", ErrNoChain)
	}
	m.mu.Lock()
	m.hs, m.tip, m.tipV, m.stale = x.hs, x.tip, x.tipV, false
	m.mu.Unlock()
	return nil
}
