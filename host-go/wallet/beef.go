package wallet

// Whether a BEEF (createAction's inputBEEF) or an Atomic BEEF (internalizeAction's tx) passes
// @bsv/sdk 2.8.6's framing check (WalletResultBEEF.js parseWalletResultBEEF /
// parseWalletResultAtomicBEEF). The processor refuses a failing one with a fixed text whatever the
// reason, so only the verdict is carried: the same reads, merkle-path rules and closure rule.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/bits"
	"sort"
	"strconv"
)

const (
	beefV1     = 4022206465
	beefV2     = 4022206466
	atomicBeef = 0x01010101
)

type beefFail struct{}

type breader struct {
	b   []byte
	pos int
}

func (r *breader) take(n uint64) int {
	if n > uint64(len(r.b)-r.pos) {
		panic(beefFail{})
	}
	s := r.pos
	r.pos += int(n)
	return s
}
func (r *breader) read(n uint64) []byte { s := r.take(n); return r.b[s:r.pos] }
func (r *breader) readReverse(n uint64) []byte {
	b := append([]byte{}, r.read(n)...)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return b
}
func (r *breader) u8() uint64  { return uint64(r.b[r.take(1)]) }
func (r *breader) u32() uint64 { s := r.take(4); return uint64(binary.LittleEndian.Uint32(r.b[s:])) }
func (r *breader) varint() uint64 {
	p := r.u8()
	switch {
	case p < 0xfd:
		return p
	case p == 0xfd:
		s := r.take(2)
		v := uint64(binary.LittleEndian.Uint16(r.b[s:]))
		if v < 0xfd {
			panic(beefFail{})
		}
		return v
	case p == 0xfe:
		v := r.u32()
		if v <= 0xffff {
			panic(beefFail{})
		}
		return v
	}
	s := r.take(8)
	v := binary.LittleEndian.Uint64(r.b[s:])
	if v <= math.MaxUint32 || v > maxSafeInteger {
		panic(beefFail{})
	}
	return v
}

func hash256(b []byte) []byte {
	h := sha256.Sum256(b)
	h = sha256.Sum256(h[:])
	return h[:]
}

func rev(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[len(b)-1-i] = b[i]
	}
	return out
}

// hashPair(left, right): hex txids, concatenated as bytes reversed, hash256, reversed back.
func hashPair(left, right string) string {
	b, err := hex.DecodeString(left + right)
	if err != nil {
		panic(beefFail{})
	}
	return hex.EncodeToString(rev(hash256(rev(b))))
}

type leaf struct {
	offset    uint64
	hash      string
	duplicate bool
	has       bool // hash present
}

type mpath struct {
	path      [][]leaf
	source    []map[uint64]leaf
	leafCache map[string]*leaf
	nodeCache map[string]string
	maxOffset uint64
}

func nodeOffset(offset uint64, height int) uint64 {
	if height >= 64 {
		return 0
	}
	return offset >> uint(height)
}

func sibling(o uint64) uint64 {
	if o%2 == 0 {
		return o + 1
	}
	return o - 1
}

func key(h int, o uint64) string { return strconv.Itoa(h) + ":" + strconv.FormatUint(o, 10) }

func (m *mpath) find(height int, offset uint64) *leaf {
	k := key(height, offset)
	if v, ok := m.leafCache[k]; ok {
		return v
	}
	var lf *leaf
	if height < len(m.source) {
		if v, ok := m.source[height][offset]; ok {
			lf = &v
		}
	}
	if lf != nil || height == 0 {
		m.leafCache[k] = lf
		return lf
	}
	ch := height - 1
	lo := offset * 2
	left := m.find(ch, lo)
	if left == nil || !left.has || left.hash == "" {
		m.leafCache[k] = nil
		return nil
	}
	right := m.find(ch, lo+1)
	if right == nil || !right.has {
		if right != nil && right.duplicate || len(m.path) == 1 && lo == nodeOffset(m.maxOffset, ch) {
			l := &leaf{offset: offset, hash: hashPair(left.hash, left.hash), has: true}
			m.leafCache[k] = l
			return l
		}
		m.leafCache[k] = nil
		return nil
	}
	h := hashPair(right.hash, left.hash)
	if right.duplicate {
		h = hashPair(left.hash, left.hash)
	}
	l := &leaf{offset: offset, hash: h, has: true}
	m.leafCache[k] = l
	return l
}

func (m *mpath) root(txid string, hasTxid bool) string {
	if !hasTxid {
		for _, l := range m.path[0] {
			if l.has && l.hash != "" {
				txid, hasTxid = l.hash, true
				break
			}
		}
	}
	if !hasTxid {
		panic(beefFail{})
	}
	var index uint64
	found := false
	for _, l := range m.path[0] {
		if l.has && l.hash == txid {
			index, found = l.offset, true
			break
		}
	}
	if !found {
		panic(beefFail{})
	}
	if len(m.path) == 1 && len(m.path[0]) == 1 {
		return txid
	}
	tree := len(m.path)
	if b := bits.Len32(uint32(m.maxOffset)); b > tree {
		tree = b
	}
	work := txid
	for h := 0; h < tree; h++ {
		no := nodeOffset(index, h)
		nk := key(h, no)
		if cached, ok := m.nodeCache[nk]; ok {
			if cached != work {
				panic(beefFail{})
			}
			r, ok := m.nodeCache[key(tree, 0)]
			if !ok {
				panic(beefFail{})
			}
			return r
		}
		m.nodeCache[nk] = work
		off := sibling(no)
		lf := m.find(h, off)
		if lf == nil {
			if len(m.path) == 1 && no == nodeOffset(m.maxOffset, h) {
				work = hashPair(work, work)
				continue
			}
			panic(beefFail{})
		}
		if lf.duplicate {
			work = hashPair(work, work)
		} else if off%2 == 1 {
			work = hashPair(lf.hash, work)
		} else {
			work = hashPair(work, lf.hash)
		}
	}
	m.nodeCache[key(tree, 0)] = work
	return work
}

// readMerklePath returns the txids of level 0.
func readMerklePath(r *breader) map[string]bool {
	r.varint()
	th := int(r.u8())
	path := make([][]leaf, th)
	for h := 0; h < th; h++ {
		n := r.varint()
		for i := uint64(0); i < n; i++ {
			off := r.varint()
			flags := r.u8()
			if flags&1 == 1 {
				path[h] = append(path[h], leaf{offset: off, duplicate: true})
			} else {
				path[h] = append(path[h], leaf{offset: off, hash: hex.EncodeToString(r.readReverse(32)), has: true})
			}
		}
		lv := path[h]
		sort.SliceStable(lv, func(i, j int) bool { return lv[i].offset < lv[j].offset })
	}
	if len(path) == 0 || len(path) > 32 || len(path[0]) == 0 {
		panic(beefFail{})
	}
	for h := range path {
		seen := map[uint64]bool{}
		max := nodeOffset(math.MaxUint32, h)
		for _, l := range path[h] {
			if l.offset > max || seen[l.offset] {
				panic(beefFail{})
			}
			seen[l.offset] = true
		}
	}
	m := &mpath{path: path, leafCache: map[string]*leaf{}, nodeCache: map[string]string{}}
	for _, lv := range path {
		src := map[uint64]leaf{}
		for _, l := range lv {
			src[l.offset] = l
		}
		m.source = append(m.source, src)
	}
	for _, l := range path[0] {
		if l.offset > m.maxOffset {
			m.maxOffset = l.offset
		}
	}
	var root string
	first := true
	for _, l := range path[0] {
		c := m.root(l.hash, l.has)
		if first {
			root, first = c, false
		} else if root != c {
			panic(beefFail{})
		}
	}
	out := map[string]bool{}
	for _, l := range path[0] {
		if l.has {
			out[l.hash] = true
		}
	}
	return out
}

type btx struct {
	txid       string
	hasTx      bool
	inputs     []string // source txids in order
	inputTxids []string // unique, in first-seen order
	txidOnly   bool
	bump       *uint64
}

func parseRawTx(r *breader) btx {
	start := r.pos
	r.u32()
	n := r.varint()
	var t btx
	seen := map[string]bool{}
	for i := uint64(0); i < n; i++ {
		src := hex.EncodeToString(r.readReverse(32))
		if !seen[src] {
			seen[src] = true
			t.inputTxids = append(t.inputTxids, src)
		}
		t.inputs = append(t.inputs, src)
		r.u32()
		r.read(r.varint())
		r.u32()
	}
	no := r.varint()
	for i := uint64(0); i < no; i++ {
		r.take(8)
		r.read(r.varint())
	}
	r.u32()
	t.txid = hex.EncodeToString(rev(hash256(r.b[start:r.pos])))
	t.hasTx = true
	return t
}

func parseBeefTx(r *breader, version uint64) btx {
	if version == beefV2 {
		format := r.u8()
		if format == 2 {
			return btx{txid: hex.EncodeToString(r.readReverse(32)), txidOnly: true}
		}
		var bump *uint64
		if format == 1 {
			v := r.varint()
			bump = &v
		}
		t := parseRawTx(r)
		t.bump = bump
		return t
	}
	t := parseRawTx(r)
	if r.u8() != 0 {
		v := r.varint()
		t.bump = &v
	}
	return t
}

func parseBeefEntries(b []byte) (atomic string, isAtomic bool, bumps []map[string]bool, entries []btx) {
	r := &breader{b: b}
	version := r.u32()
	if version == atomicBeef {
		atomic, isAtomic = hex.EncodeToString(r.readReverse(32)), true
		version = r.u32()
	}
	if version != beefV1 && version != beefV2 {
		panic(beefFail{})
	}
	nb := r.varint()
	for i := uint64(0); i < nb; i++ {
		bumps = append(bumps, readMerklePath(r))
	}
	nt := r.varint()
	for i := uint64(0); i < nt; i++ {
		entries = append(entries, parseBeefTx(r, version))
	}
	if r.pos != len(r.b) {
		panic(beefFail{})
	}
	return
}

func verdict(f func()) (passed bool) {
	defer func() {
		if v := recover(); v != nil {
			if _, isFail := v.(beefFail); !isFail {
				panic(v)
			}
			passed = false
		}
	}()
	f()
	return true
}

// beefParses: parseWalletResultBEEF does not throw.
func beefParses(b []byte) bool {
	return verdict(func() {
		_, _, _, entries := parseBeefEntries(b)
		seen := map[string]bool{}
		for _, e := range entries {
			if seen[e.txid] {
				panic(beefFail{})
			}
			seen[e.txid] = true
		}
	})
}

// atomicBeefParses: parseWalletResultAtomicBEEF does not throw.
func atomicBeefParses(b []byte) bool {
	return verdict(func() {
		subject, isAtomic, bumps, entries := parseBeefEntries(b)
		if !isAtomic {
			panic(beefFail{})
		}
		by := map[string]int{}
		for i, e := range entries {
			by[e.txid] = i // the last one wins, as new Map(entries) keeps it
		}
		if len(by) != len(entries) {
			panic(beefFail{})
		}
		si, ok := by[subject]
		if !ok || !entries[si].hasTx {
			panic(beefFail{})
		}
		included := map[int]bool{}
		pending := []int{si}
		for len(pending) > 0 {
			i := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if included[i] {
				continue
			}
			included[i] = true
			e := entries[i]
			match := false
			if e.bump != nil && *e.bump < uint64(len(bumps)) {
				match = bumps[*e.bump][e.txid]
			}
			if match || e.txidOnly {
				continue
			}
			for _, in := range e.inputTxids {
				j, ok := by[in]
				if !ok {
					panic(beefFail{})
				}
				pending = append(pending, j)
			}
		}
		if len(included) != len(entries) {
			panic(beefFail{})
		}
	})
}
