package overlaysync

// The BUMP (BRC-74) as sync.ts uses it — @bsv/sdk 2.8.6's MerklePath (dist/esm/src/transaction/
// MerklePath.js), ported line for line for the parts sync reaches: `fromHex` (the reader, the
// constructor's offset and root checks), `computeRoot`, `extract` (with `trim`) and `toBinary`. Ported,
// not go-sdk's transaction.MerklePath, so a peer's list is judged by the same rules and a refusal
// logs the same text as on the Node host, and a cut path has the same bytes (vectors: testdata/
// overlaysync/merkle.json).

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const maxSafe = 1<<53 - 1 // Number.MAX_SAFE_INTEGER

// mpLeaf: a leaf as MerklePath keeps it. Hash "" is an absent hash (a duplicate marker); a hash the
// reader reads is never empty.
type mpLeaf struct {
	Offset uint64
	Hash   string
	Txid   bool
	Dup    bool
}

type merklePath struct {
	BlockHeight uint64
	Path        [][]mpLeaf
}

var pureHex = regexp.MustCompile(`^[0-9a-fA-F]*$`)

// bumpFromHex: MerklePath.fromHex — `toArray(hex, 'hex')` (utils.js hexToUint8Array: assertValidHex,
// an odd length padded with a leading 0), then fromBinary.
func bumpFromHex(s string) (*merklePath, error) {
	if !pureHex.MatchString(s) {
		return nil, errors.New("Invalid hex string")
	}
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, _ := hex.DecodeString(s)
	return bumpFromBinary(b)
}

// reader: ReaderUint8Array as fromReader uses it.
type reader struct {
	b   []byte
	pos int
}

var errRead = errors.New("ReaderUint8Array read exceeds available data")

func (r *reader) read(n int) ([]byte, error) {
	if r.pos+n > len(r.b) {
		return nil, errRead
	}
	out := r.b[r.pos : r.pos+n]
	r.pos += n
	return out, nil
}

func (r *reader) u8() (uint64, error) {
	b, err := r.read(1)
	if err != nil {
		return 0, err
	}
	return uint64(b[0]), nil
}

// varIntStrict: readVarIntNumStrict(reader, false) (readVarIntNumStrict.js).
func (r *reader) varIntStrict() (uint64, error) {
	first, err := r.u8()
	if err != nil {
		return 0, err
	}
	switch {
	case first < 0xfd:
		return first, nil
	case first == 0xfd:
		b, err := r.read(2)
		if err != nil {
			return 0, err
		}
		v := uint64(binary.LittleEndian.Uint16(b))
		if v < 0xfd {
			return 0, errors.New("non-canonical varInt")
		}
		return v, nil
	case first == 0xfe:
		b, err := r.read(4)
		if err != nil {
			return 0, err
		}
		v := uint64(binary.LittleEndian.Uint32(b))
		if v <= 0xffff {
			return 0, errors.New("non-canonical varInt")
		}
		return v, nil
	}
	b, err := r.read(8)
	if err != nil {
		return 0, err
	}
	v := binary.LittleEndian.Uint64(b)
	if v <= 0xffffffff {
		return 0, errors.New("non-canonical varInt")
	}
	if v > maxSafe {
		return 0, errors.New("number too large to retain precision - use readVarIntBn")
	}
	return v, nil
}

// bumpFromBinary: MerklePath.fromReader(reader, legalOffsetsOnly = true, validateRoots = true).
func bumpFromBinary(b []byte) (*merklePath, error) {
	r := &reader{b: b}
	height, err := r.varIntStrict()
	if err != nil {
		return nil, err
	}
	treeHeight, err := r.u8()
	if err != nil {
		return nil, err
	}
	path := make([][]mpLeaf, treeHeight)
	for level := 0; level < int(treeHeight); level++ {
		n, err := r.varIntStrict()
		if err != nil {
			return nil, err
		}
		for ; n > 0; n-- {
			offset, err := r.varIntStrict()
			if err != nil {
				return nil, err
			}
			flags, err := r.u8()
			if err != nil {
				return nil, err
			}
			leaf := mpLeaf{Offset: offset}
			if flags&1 == 1 {
				leaf.Dup = true
			} else {
				if flags&2 != 0 {
					leaf.Txid = true
				}
				h, err := r.read(32)
				if err != nil {
					return nil, err
				}
				leaf.Hash = displayHex(h)
			}
			path[level] = append(path[level], leaf)
		}
		sort.SliceStable(path[level], func(i, j int) bool { return path[level][i].Offset < path[level][j].Offset })
	}
	return newMerklePath(height, path)
}

func displayHex(b []byte) string {
	c := make([]byte, len(b))
	for i := range b {
		c[len(b)-1-i] = b[i]
	}
	return hex.EncodeToString(c)
}

func offsetAtHeight(offset uint64, height int) uint64 {
	if height >= 64 {
		return 0
	}
	return offset >> uint(height)
}

func siblingOf(offset uint64) uint64 {
	if offset%2 == 0 {
		return offset + 1
	}
	return offset - 1
}

func sameNodeAtHeight(index, maxOffset uint64, height int) bool {
	return offsetAtHeight(index, height) == offsetAtHeight(maxOffset, height)
}

func offsetTreeHeight(offset uint64) int { return bits.Len64(offset) }

// hashPair: toHex(hash256(toArray(left + right, 'hex').reverse()).reverse()).
func hashPair(left, right string) string {
	s := left + right
	if len(s)%2 == 1 {
		s = "0" + s
	}
	b, _ := hex.DecodeString(s)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	h := sha256.Sum256(b)
	h = sha256.Sum256(h[:])
	return displayHex(h[:])
}

// orderedSet: a JS Set of numbers (insertion order kept, for the refusal text).
type orderedSet struct {
	has   map[uint64]bool
	order []uint64
}

func (s *orderedSet) add(v uint64) {
	if s.has == nil {
		s.has = map[uint64]bool{}
	}
	if !s.has[v] {
		s.has[v] = true
		s.order = append(s.order, v)
	}
}

// newMerklePath: the constructor with legalOffsetsOnly and validateRoots both true.
func newMerklePath(blockHeight uint64, path [][]mpLeaf) (*merklePath, error) {
	if len(path) == 0 || len(path) > 54 {
		return nil, errors.New("Merkle Path must contain between 1 and 54 levels")
	}
	mp := &merklePath{BlockHeight: blockHeight, Path: make([][]mpLeaf, len(path))}
	for h, level := range path {
		mp.Path[h] = append([]mpLeaf(nil), level...)
	}
	legal := make([]orderedSet, len(mp.Path))
	for height, leaves := range mp.Path {
		if len(leaves) == 0 && height == 0 {
			return nil, fmt.Errorf("Empty level at height: %d", height)
		}
		at := map[uint64]bool{}
		for _, leaf := range leaves {
			if at[leaf.Offset] {
				return nil, fmt.Errorf("Duplicate offset: %d, at height: %d", leaf.Offset, height)
			}
			at[leaf.Offset] = true
			if height == 0 {
				if !leaf.Dup {
					for h := 1; h < len(mp.Path); h++ {
						legal[h].add(siblingOf(offsetAtHeight(leaf.Offset, h)))
					}
				}
			} else if !legal[height].has[leaf.Offset] {
				l := make([]string, len(legal[height].order))
				for i, o := range legal[height].order {
					l[i] = strconv.FormatUint(o, 10)
				}
				return nil, fmt.Errorf("Invalid offset: %d, at height: %d, with legal offsets: %s", leaf.Offset, height, strings.Join(l, ", "))
			}
		}
	}
	c := mp.newCache()
	var root string
	for idx, leaf := range mp.Path[0] {
		computed, err := mp.computeRootCached(leaf.Hash, leaf.Hash != "", c)
		if err != nil {
			return nil, err
		}
		if idx == 0 {
			root = computed
		}
		if root != computed {
			return nil, errors.New("Mismatched roots")
		}
	}
	return mp, nil
}

type nodeKey struct {
	h int
	o uint64
}

type mpCache struct {
	source    []map[uint64]mpLeaf
	hashes    map[nodeKey]*mpLeaf // a key present with nil: known absent
	nodes     map[nodeKey]string
	maxOffset uint64
}

func (mp *merklePath) maxOffset() uint64 {
	var m uint64
	for _, l := range mp.Path[0] {
		if l.Offset > m {
			m = l.Offset
		}
	}
	return m
}

func (mp *merklePath) newCache() *mpCache {
	c := &mpCache{hashes: map[nodeKey]*mpLeaf{}, nodes: map[nodeKey]string{}, maxOffset: mp.maxOffset()}
	c.source = make([]map[uint64]mpLeaf, len(mp.Path))
	for h, level := range mp.Path {
		m := map[uint64]mpLeaf{}
		for _, l := range level {
			m[l.Offset] = l
		}
		c.source[h] = m
	}
	return c
}

// indexOf: the first level-0 leaf whose hash is txid.
func (mp *merklePath) indexOf(txid string) (uint64, error) {
	for _, l := range mp.Path[0] {
		if l.Hash != "" && l.Hash == txid {
			return l.Offset, nil
		}
	}
	return 0, fmt.Errorf("Transaction ID %s not found in the Merkle Path", txid)
}

func (mp *merklePath) firstHash() (string, bool) {
	for _, l := range mp.Path[0] {
		if l.Hash != "" {
			return l.Hash, true
		}
	}
	return "", false
}

func (mp *merklePath) computeRootCached(txid string, given bool, c *mpCache) (string, error) {
	if !given {
		h, ok := mp.firstHash()
		if !ok {
			return "", errors.New("Transaction ID is undefined")
		}
		txid = h
	}
	index, err := mp.indexOf(txid)
	if err != nil {
		return "", err
	}
	if len(mp.Path) == 1 && len(mp.Path[0]) == 1 {
		return txid, nil
	}
	treeHeight := max(len(mp.Path), offsetTreeHeight(c.maxOffset))
	working := txid
	for height := 0; height < treeHeight; height++ {
		k := nodeKey{height, offsetAtHeight(index, height)}
		if cached, ok := c.nodes[k]; ok {
			if cached != working {
				return "", errors.New("Mismatched roots")
			}
			root, ok := c.nodes[nodeKey{treeHeight, 0}]
			if !ok {
				return "", errors.New("Mismatched roots")
			}
			return root, nil
		}
		c.nodes[k] = working
		offset := siblingOf(offsetAtHeight(index, height))
		leaf := mp.cachedFindLeaf(height, offset, c)
		working, err = nextCachedHash(working, leaf, offset, index, height, len(mp.Path) == 1 && sameNodeAtHeight(index, c.maxOffset, height))
		if err != nil {
			return "", err
		}
	}
	c.nodes[nodeKey{treeHeight, 0}] = working
	return working, nil
}

func nextCachedHash(working string, leaf *mpLeaf, offset, index uint64, height int, lastOdd bool) (string, error) {
	if leaf == nil {
		if lastOdd {
			return hashPair(working, working), nil
		}
		return "", fmt.Errorf("Missing hash for index %d at height %d", index, height)
	}
	if leaf.Dup {
		return hashPair(working, working), nil
	}
	if offset%2 == 1 {
		return hashPair(leaf.Hash, working), nil
	}
	return hashPair(working, leaf.Hash), nil
}

func (mp *merklePath) cachedFindLeaf(height int, offset uint64, c *mpCache) *mpLeaf {
	k := nodeKey{height, offset}
	if l, ok := c.hashes[k]; ok {
		return l
	}
	if height < len(c.source) {
		if l, ok := c.source[height][offset]; ok {
			c.hashes[k] = &l
			return &l
		}
	}
	if height == 0 {
		c.hashes[k] = nil
		return nil
	}
	h := height - 1
	if offset > maxSafe/2 {
		return nil
	}
	l := offset * 2
	leaf0 := mp.cachedFindLeaf(h, l, c)
	if leaf0 == nil || leaf0.Hash == "" {
		c.hashes[k] = nil
		return nil
	}
	leaf1 := mp.cachedFindLeaf(h, l+1, c)
	if leaf1 == nil || leaf1.Hash == "" {
		if (leaf1 != nil && leaf1.Dup) || (len(mp.Path) == 1 && l == offsetAtHeight(c.maxOffset, h)) {
			out := &mpLeaf{Offset: offset, Hash: hashPair(leaf0.Hash, leaf0.Hash)}
			c.hashes[k] = out
			return out
		}
		c.hashes[k] = nil
		return nil
	}
	var w string
	if leaf1.Dup {
		w = hashPair(leaf0.Hash, leaf0.Hash)
	} else {
		w = hashPair(leaf1.Hash, leaf0.Hash)
	}
	out := &mpLeaf{Offset: offset, Hash: w}
	c.hashes[k] = out
	return out
}

// computeRoot: MerklePath.computeRoot(txid); given false: computeRoot() (an unspecified branch).
func (mp *merklePath) computeRoot(txid string, given bool) (string, error) {
	if !given {
		h, ok := mp.firstHash()
		if !ok {
			return "", errors.New("No valid leaf found in the Merkle Path")
		}
		txid = h
	}
	index, err := mp.indexOf(txid)
	if err != nil {
		return "", err
	}
	working := txid
	if len(mp.Path) == 1 && len(mp.Path[0]) == 1 {
		return working, nil
	}
	maxOffset := mp.maxOffset()
	treeHeight := max(len(mp.Path), offsetTreeHeight(maxOffset))
	for height := 0; height < treeHeight; height++ {
		offset := siblingOf(offsetAtHeight(index, height))
		working, err = nextCachedHash(working, mp.findOrComputeLeaf(height, offset), offset, index, height, len(mp.Path) == 1 && sameNodeAtHeight(index, maxOffset, height))
		if err != nil {
			return "", err
		}
	}
	return working, nil
}

func (mp *merklePath) findOrComputeLeaf(height int, offset uint64) *mpLeaf {
	if height < len(mp.Path) {
		for i := range mp.Path[height] {
			if mp.Path[height][i].Offset == offset {
				l := mp.Path[height][i]
				return &l
			}
		}
	}
	if height == 0 {
		return nil
	}
	h := height - 1
	if offset > maxSafe/2 {
		return nil
	}
	l := offset * 2
	leaf0 := mp.findOrComputeLeaf(h, l)
	if leaf0 == nil || leaf0.Hash == "" {
		return nil
	}
	leaf1 := mp.findOrComputeLeaf(h, l+1)
	if leaf1 == nil || leaf1.Hash == "" {
		if leaf1 != nil && leaf1.Dup {
			return &mpLeaf{Offset: offset, Hash: hashPair(leaf0.Hash, leaf0.Hash)}
		}
		if len(mp.Path) == 1 && l == offsetAtHeight(mp.maxOffset(), h) {
			return &mpLeaf{Offset: offset, Hash: hashPair(leaf0.Hash, leaf0.Hash)}
		}
		return nil
	}
	if leaf1.Dup {
		return &mpLeaf{Offset: offset, Hash: hashPair(leaf0.Hash, leaf0.Hash)}
	}
	return &mpLeaf{Offset: offset, Hash: hashPair(leaf1.Hash, leaf0.Hash)}
}

// orderedLeaves: a JS Map offset → leaf (insertion order; sorted by offset when built).
type orderedLeaves struct {
	at    map[uint64]int
	items []mpLeaf
}

func (m *orderedLeaves) has(o uint64) bool { _, ok := m.at[o]; return ok }
func (m *orderedLeaves) set(l mpLeaf) {
	if m.at == nil {
		m.at = map[uint64]int{}
	}
	if i, ok := m.at[l.Offset]; ok {
		m.items[i] = l
		return
	}
	m.at[l.Offset] = len(m.items)
	m.items = append(m.items, l)
}

// extract: MerklePath.extract(txids).
func (mp *merklePath) extract(txids []string) (*merklePath, error) {
	if len(txids) == 0 {
		return nil, errors.New("At least one txid must be provided to extract")
	}
	originalRoot, err := mp.computeRoot("", false)
	if err != nil {
		return nil, err
	}
	c := mp.newCache()
	treeHeight := max(len(mp.Path), offsetTreeHeight(c.maxOffset))
	txidToOffset := map[string]uint64{}
	for _, l := range mp.Path[0] {
		if l.Hash != "" {
			txidToOffset[l.Hash] = l.Offset
		}
	}
	needed := make([]orderedLeaves, treeHeight)
	for _, txid := range txids {
		txOffset, ok := txidToOffset[txid]
		if !ok {
			return nil, fmt.Errorf("Transaction ID %s not found in the Merkle Path", txid)
		}
		needed[0].set(mpLeaf{Offset: txOffset, Txid: true, Hash: txid})
		sib0 := siblingOf(txOffset)
		if !needed[0].has(sib0) {
			if s := mp.cachedFindLeaf(0, sib0, c); s != nil {
				needed[0].set(*s)
			}
		}
		for h := 1; h < treeHeight; h++ {
			so := siblingOf(offsetAtHeight(txOffset, h))
			if needed[h].has(so) {
				continue
			}
			if s := mp.cachedFindLeaf(h, so, c); s != nil {
				needed[h].set(*s)
			} else if sameNodeAtHeight(txOffset, c.maxOffset, h) {
				needed[h].set(mpLeaf{Offset: so, Dup: true})
			}
		}
	}
	path := make([][]mpLeaf, treeHeight)
	for h := range needed {
		level := append([]mpLeaf{}, needed[h].items...)
		sort.SliceStable(level, func(i, j int) bool { return level[i].Offset < level[j].Offset })
		path[h] = level
	}
	compound, err := newMerklePath(mp.BlockHeight, path)
	if err != nil {
		return nil, err
	}
	if err := compound.trim(); err != nil {
		return nil, err
	}
	extractedRoot, err := compound.computeRoot("", false)
	if err != nil {
		return nil, err
	}
	if extractedRoot != originalRoot {
		return nil, fmt.Errorf("Extracted path root %s does not match original root %s", extractedRoot, originalRoot)
	}
	return compound, nil
}

// cut: sync.ts cutPath — t's own path cut from a block's BUMP: extract([t]), save for the one shape
// @bsv/sdk 2.8.6's extract cannot cut — a level-0-only BUMP and t the last leaf of an odd level 0
// (a block of 3, 5, 7 … transactions), whose sibling is BRC-74's duplicate of itself, which a
// level-0-only BUMP may leave out and extract does not write in ("Missing hash for index N at height
// 0"). There the duplicate marker is written into level 0 first; every other shape is extract's own.
func (mp *merklePath) cut(t any) (*merklePath, error) {
	txid, ok := t.(string)
	if !ok {
		// extract([t]) for a t that is no string: the original root, then no leaf's hash is t.
		if _, err := mp.computeRoot("", false); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("Transaction ID %s not found in the Merkle Path", jsString(t))
	}
	level0 := mp.Path[0]
	last := mp.maxOffset()
	var leaf *mpLeaf
	for i := range level0 {
		if level0[i].Hash != "" && level0[i].Hash == txid {
			leaf = &level0[i]
			break
		}
	}
	if len(mp.Path) == 1 && len(level0) > 1 && leaf != nil && leaf.Offset == last && last%2 == 0 {
		withDup := append(append([]mpLeaf{}, level0...), mpLeaf{Offset: last + 1, Dup: true})
		p, err := newMerklePath(mp.BlockHeight, [][]mpLeaf{withDup})
		if err != nil {
			return nil, err
		}
		return p.extract([]string{txid})
	}
	return mp.extract([]string{txid})
}

// trim: MerklePath.trim.
func (mp *merklePath) trim() error {
	pushIfNew := func(v uint64, a []uint64) []uint64 {
		if len(a) == 0 || a[len(a)-1] != v {
			return append(a, v)
		}
		return a
	}
	drop := func(offsets []uint64, level int) {
		for i := len(offsets) - 1; i >= 0; i-- {
			for j := range mp.Path[level] {
				if mp.Path[level][j].Offset == offsets[i] {
					mp.Path[level] = append(mp.Path[level][:j:j], mp.Path[level][j+1:]...)
					break
				}
			}
		}
	}
	for _, level := range mp.Path {
		sort.SliceStable(level, func(i, j int) bool { return level[i].Offset < level[j].Offset })
	}
	var computed, dropOffsets []uint64
	for l := range mp.Path[0] {
		n := mp.Path[0][l]
		if n.Txid {
			computed = pushIfNew(offsetAtHeight(n.Offset, 1), computed)
			continue
		}
		p := l + 1
		if n.Offset%2 == 1 {
			p = l - 1
		}
		if p < 0 || p >= len(mp.Path[0]) {
			return errors.New("Cannot read properties of undefined (reading 'txid')")
		}
		if !mp.Path[0][p].Txid {
			dropOffsets = pushIfNew(mp.Path[0][p].Offset, dropOffsets)
		}
	}
	drop(dropOffsets, 0)
	for h := 1; h < len(mp.Path); h++ {
		dropOffsets = computed
		var next []uint64
		for _, o := range computed {
			next = pushIfNew(offsetAtHeight(o, 1), next)
		}
		computed = next
		drop(dropOffsets, h)
	}
	return nil
}

func appendVarInt(b []byte, n uint64) []byte {
	switch {
	case n < 253:
		return append(b, byte(n))
	case n < 0x10000:
		return append(b, 0xfd, byte(n), byte(n>>8))
	case n < 0x100000000:
		return append(b, 0xfe, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	}
	return binary.LittleEndian.AppendUint64(append(b, 0xff), n)
}

// toBinary: MerklePath.toBinary.
func (mp *merklePath) toBinary() []byte {
	b := appendVarInt(nil, mp.BlockHeight)
	b = append(b, byte(len(mp.Path)))
	for _, level := range mp.Path {
		b = appendVarInt(b, uint64(len(level)))
		for _, leaf := range level {
			b = appendVarInt(b, leaf.Offset)
			var flags byte
			if leaf.Dup {
				flags |= 1
			}
			if leaf.Txid {
				flags |= 2
			}
			b = append(b, flags)
			if flags&1 == 0 {
				h, _ := hex.DecodeString(leaf.Hash)
				for i, j := 0, len(h)-1; i < j; i, j = i+1, j-1 {
					h[i], h[j] = h[j], h[i]
				}
				b = append(b, h...)
			}
		}
	}
	return b
}
