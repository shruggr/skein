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

	"github.com/shruggr/skein/gohost/store"
)

// The verified chain, held in memory while the host runs (HANDOFF-2026-11-30 item 162 step 2; plan-
// chain-module.md section 1 point 2: the running chain knows the chain without reading disk). Loaded
// from the store at start (load); every header write is written to the store first and only then
// applied here, memory held for writing throughout (memory.write), so memory never runs ahead of the
// store and no reader finds it behind a write that has landed. The module's `header`,
// `height` and `tip` reads are answered from here, each with its fact's version and value CID (a
// reliance names them); so are its `latest` reads of the by-hash and by-root header facts
// (chain/header/hash/<hash>, chain/header/root/<root>: every one the chain holds, on our best chain or
// not — only the header method writes them).

// held: one height's header fact as memory holds it.
type held struct {
	hash, root chainhash.Hash
	time, bits uint32
	header     bool   // false: the zero hash (above the tip of a heavier, shorter branch)
	version    uint64 // the version of chain/header/height/<height> in the store
	cid        []byte // that version's value: the header block's CID, or the zero hash
}

// named: the latest version of a by-hash or by-root header fact and its value's CID.
type named struct {
	version uint64
	cid     []byte
}

// memory: every height that has a header fact (0 … the highest), the heights of our best chain's
// headers by hash, every by-hash and by-root header fact, and the tip.
type memory struct {
	mu    sync.RWMutex
	hs    []held
	by    map[chainhash.Hash]uint32
	named map[string]named // chain/header/hash/… and chain/header/root/…: the latest of each
	tip   uint32
	tipH  chainhash.Hash
	tipV  uint64 // the version of chain/tip
	tipC  []byte // its record CID
	stale bool   // a header write's outcome is unknown: reloaded before the next (Service.mu)
}

// Tip: our best chain's tip.
type Tip struct {
	Height uint32
	Hash   chainhash.Hash
}

// at: the header fact at a height (ok false: none).
func (m *memory) at(height uint32) (held, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if int(height) >= len(m.hs) || m.hs[height].version == 0 {
		return held{}, false
	}
	return m.hs[height], true
}

// heightOf: the height of a header our best chain has (ok false: none).
func (m *memory) heightOf(hash chainhash.Hash) (uint32, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	h, ok := m.by[hash]
	return h, ok
}

// namedFact: the latest of a by-hash or by-root header fact (ok false: not such a name; found false:
// no such fact).
func (m *memory) namedFact(name string) (n named, ok, found bool) {
	if !strings.HasPrefix(name, HashPrefix) && !strings.HasPrefix(name, RootPrefix) {
		return named{}, false, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	n, found = m.named[name]
	return n, true, found
}

// index: the heights by hash, from hs. With mu held for writing.
func (m *memory) index() {
	m.by = make(map[chainhash.Hash]uint32, len(m.hs))
	for h, x := range m.hs {
		if x.header {
			m.by[x.hash] = uint32(h)
		}
	}
}

// tipNow: the tip, its fact's version and record CID (version 0: no chain yet).
func (m *memory) tipNow() (Tip, uint64, []byte) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Tip{Height: m.tip, Hash: m.tipH}, m.tipV, m.tipC
}

// write: a header write (commit) and its apply as one to every reader: memory is held for writing from
// before the commit until the write is applied — or, the commit failed, marked stale — so a reader
// never finds the store with the write landed and memory without it (the store reports the save
// before commit returns, and a reader told of it may ask at once: it waits). commit must not read
// memory; the store's report never blocks (it only queues), so nothing it runs waits on memory here.
func (m *memory) write(commit func() error, a *headersAnswer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := commit(); err != nil {
		m.stale = true
		return err
	}
	m.apply(a)
	return nil
}

// apply: a header write that has landed, into memory: each header fact it wrote at the version the
// write gave it (its base + 1), the headers it took, and the tip. With mu held for writing.
func (m *memory) apply(a *headersAnswer) {
	taken := map[uint32]takenHeader{}
	for _, h := range a.headers {
		taken[h.height] = h
	}
	for _, w := range a.part.writes {
		if w.name == TipName {
			m.tipV, m.tipC = w.base+1, w.cid.Bytes()
			continue
		}
		if strings.HasPrefix(w.name, HashPrefix) || strings.HasPrefix(w.name, RootPrefix) {
			if m.named == nil {
				m.named = map[string]named{}
			}
			m.named[w.name] = named{w.base + 1, w.cid.Bytes()}
			continue
		}
		height, ok := headerHeight(w.name)
		if !ok {
			continue
		}
		for uint32(len(m.hs)) <= height {
			m.hs = append(m.hs, held{})
		}
		e := held{version: w.base + 1, cid: w.cid.Bytes()}
		if h, ok := taken[height]; ok && !IsZero(w.cid) {
			e.hash, e.root, e.time, e.bits, e.header = h.hash, h.root, h.time, h.bits, true
		}
		if old := m.hs[height]; old.header && m.by[old.hash] == height {
			delete(m.by, old.hash)
		}
		if e.header {
			if m.by == nil {
				m.by = map[chainhash.Hash]uint32{}
			}
			m.by[e.hash] = height
		}
		m.hs[height] = e
	}
	m.tip = a.result.Tip
	m.tipH = m.hs[m.tip].hash
}

// headerHeight: the height a header fact's name names.
func headerHeight(name string) (uint32, bool) {
	rest, ok := strings.CutPrefix(name, HeightPrefix)
	if !ok || len(rest) != 10 {
		return 0, false
	}
	h, err := strconv.ParseUint(rest, 10, 32)
	return uint32(h), err == nil
}

// load: the chain the store holds, walked down from its tip: the tip record ({height, hash}), each
// height fact's value the header block's CID (bitcoin-block, under the hash our chain links to), the
// block held and its hash computed again, linked to block 0; each fact above the tip the zero hash;
// then the latest of every by-hash and by-root header fact. nil: no chain yet.
func load(st store.Engine) (*memory, error) {
	v, err := st.ChainView()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	tr, err := latestOf(v, TipName)
	if err != nil {
		return nil, err
	}
	p := store.FactPrefix(HeightPrefix, false)
	rows, err := v.Keys(p, succ(p), 0, false)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		if len(rows) > 0 {
			return nil, fmt.Errorf("%w: the store holds header facts and no tip", ErrNoChain)
		}
		return nil, nil
	}
	th, ok1 := tr.Uint("height")
	hash, err := chainhash.NewHashFromHex(tr.Text("hash"))
	if !ok1 || err != nil {
		return nil, fmt.Errorf("%w: a bad tip record", ErrBadArea)
	}
	type latest struct {
		ver uint64
		val []byte
	}
	var facts []latest
	for _, r := range rows {
		name, ver, err := store.ParseFactKey(r.Key)
		if err != nil {
			return nil, err
		}
		h, ok := headerHeight(name)
		if !ok {
			return nil, fmt.Errorf("%w: a header fact %q", ErrBadArea, name)
		}
		for uint32(len(facts)) <= h {
			facts = append(facts, latest{})
		}
		facts[h] = latest{ver, r.Value} // versions ascend: the last is the latest
	}
	if th >= uint64(len(facts)) {
		return nil, fmt.Errorf("%w: the tip %d has no header fact", ErrBadArea, th)
	}
	m := &memory{hs: make([]held, len(facts)), tip: uint32(th), tipH: *hash, tipV: tr.Version, tipC: tr.CID.Bytes()}
	want := *hash
	for h := th; ; h-- {
		if facts[h].ver == 0 {
			return nil, fmt.Errorf("%w: no header fact at %d, below the tip", ErrBadArea, h)
		}
		r, err := readRecord(v, HeightName(uint32(h)), facts[h].ver, facts[h].val)
		if err != nil {
			return nil, err
		}
		hd, err := headerOf(v, r, uint32(h), want)
		if err != nil {
			return nil, err
		}
		m.hs[h] = held{hash: want, root: hd.MerkleRoot, time: hd.Timestamp, bits: hd.Bits, header: true, version: r.Version, cid: r.CID.Bytes()}
		if h == 0 {
			break
		}
		want = hd.PrevHash
	}
	for h := th + 1; h < uint64(len(facts)); h++ {
		if facts[h].ver == 0 {
			return nil, fmt.Errorf("%w: no header fact at %d, below the highest", ErrBadArea, h)
		}
		r, err := readRecord(v, HeightName(uint32(h)), facts[h].ver, facts[h].val)
		if err != nil {
			return nil, err
		}
		if !r.CID.Equals(ZeroBlock) {
			return nil, fmt.Errorf("%w: the header fact at %d, above the tip, is not the zero hash", ErrBadArea, h)
		}
		m.hs[h] = held{version: r.Version, cid: r.CID.Bytes()}
	}
	m.index()
	m.named = map[string]named{}
	for _, prefix := range []string{HashPrefix, RootPrefix} {
		rs, err := underOf(v, prefix)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			m.named[r.Name] = named{r.Version, r.CID.Bytes()}
		}
	}
	return m, nil
}

// headerOf: the header a height fact names, proven to be the one our chain links to (hash want): its
// value that header's block CID, the block held and hashing to it.
func headerOf(v store.View, r *Record, height uint32, want chainhash.Hash) (*block.Header, error) {
	bad := func(why string) error {
		return fmt.Errorf("%w: the header fact at %d: %s", ErrBadArea, height, why)
	}
	if !r.CID.Equals(HeaderCID(want)) {
		return nil, bad("not the header our chain links to")
	}
	raw, ok, err := v.Get(r.CID.Bytes())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, bad("its header block is not held")
	}
	hd, err := block.NewHeaderFromBytes(raw)
	if err != nil || hd.Hash() != want {
		return nil, bad("its header block is not the header named")
	}
	return hd, nil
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
	m.hs, m.by, m.named, m.tip, m.tipH, m.tipV, m.tipC, m.stale = x.hs, x.by, x.named, x.tip, x.tipH, x.tipV, x.tipC, false
	m.mu.Unlock()
	return nil
}

// equal: two memories hold the same chain (tests).
func (m *memory) equal(x *memory) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if len(m.hs) != len(x.hs) || len(m.by) != len(x.by) || len(m.named) != len(x.named) || m.tip != x.tip || m.tipH != x.tipH || m.tipV != x.tipV || !bytes.Equal(m.tipC, x.tipC) {
		return false
	}
	for k, a := range m.named {
		b, ok := x.named[k]
		if !ok || a.version != b.version || !bytes.Equal(a.cid, b.cid) {
			return false
		}
	}
	for i := range m.hs {
		a, b := m.hs[i], x.hs[i]
		if a.hash != b.hash || a.root != b.root || a.time != b.time || a.bits != b.bits || a.header != b.header || a.version != b.version || !bytes.Equal(a.cid, b.cid) {
			return false
		}
	}
	return true
}

var _ = cid.Undef
