package overlaysync

// build-syncfix item 1 (b): the cut path's root is the block's for every leaf of blocks of 1..17
// transactions, from a level-0-only BUMP (every leaf at level 0, as the tests build blocks) and from
// the multi-level one-leaf paths ARC and skein-sdk's chain module write (every level's missing right
// sibling a duplicate). The merkle tree is computed here, not by the port.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

func sha256d(b []byte) []byte { h := sha256.Sum256(b); h = sha256.Sum256(h[:]); return h[:] }

func internal(display string) []byte {
	b, _ := hex.DecodeString(display) // 64 hex digits, built here
	for i, j := 0, 31; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return b
}

// cutTree: the block's levels (internal byte order), Bitcoin's rule for an odd level.
func cutTree(ts []string) [][][]byte {
	lv := [][][]byte{{}}
	for _, t := range ts {
		lv[0] = append(lv[0], internal(t))
	}
	for len(lv[len(lv)-1]) > 1 {
		p := lv[len(lv)-1]
		var n [][]byte
		for j := 0; j < len(p); j += 2 {
			r := p[j]
			if j+1 < len(p) {
				r = p[j+1]
			}
			n = append(n, sha256d(append(append([]byte{}, p[j]...), r...)))
		}
		lv = append(lv, n)
	}
	return lv
}

func oneLeafPath(t *testing.T, height uint64, ts []string, i int) *merklePath {
	lv := cutTree(ts)
	if len(ts) == 1 {
		mp, err := newMerklePath(height, [][]mpLeaf{{{Offset: 0, Hash: ts[0], Txid: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return mp
	}
	var path [][]mpLeaf
	for k := 0; k < len(lv)-1; k++ {
		so := uint64(i>>k) ^ 1
		var level []mpLeaf
		sib := mpLeaf{Offset: so, Dup: true}
		if so < uint64(len(lv[k])) {
			sib = mpLeaf{Offset: so, Hash: displayHex(lv[k][so])}
		}
		if k == 0 {
			me := mpLeaf{Offset: uint64(i), Hash: ts[i], Txid: true}
			if so < uint64(i) {
				level = []mpLeaf{sib, me}
			} else {
				level = []mpLeaf{me, sib}
			}
		} else {
			level = []mpLeaf{sib}
		}
		path = append(path, level)
	}
	mp, err := newMerklePath(height, path)
	if err != nil {
		t.Fatal(err)
	}
	return mp
}

func TestCutEveryLeafOfBlocks1To17(t *testing.T) {
	cuts, mended := 0, 0
	for n := 1; n <= 17; n++ {
		ts := make([]string, n)
		for i := range ts {
			ts[i] = displayHex(sha256d([]byte(fmt.Sprintf("b%d.%d", n, i))))
		}
		lv := cutTree(ts)
		root := displayHex(lv[len(lv)-1][0])
		height := uint64(900 + n)
		var leaves []mpLeaf
		for i, x := range ts {
			leaves = append(leaves, mpLeaf{Offset: uint64(i), Hash: x, Txid: true})
		}
		flat, err := newMerklePath(height, [][]mpLeaf{leaves})
		if err != nil {
			t.Fatal(err)
		}
		sources := []*merklePath{flat}
		for i := range ts {
			sources = append(sources, oneLeafPath(t, height, ts, i))
		}
		for si, src := range sources {
			mp, err := bumpFromBinary(src.toBinary()) // as sync reads a peer's list
			if err != nil {
				t.Fatalf("n %d source %d: %v", n, si, err)
			}
			for _, l := range mp.Path[0] {
				if l.Hash == "" || !l.Txid {
					continue
				}
				c, err := mp.cut(l.Hash)
				if err != nil {
					t.Fatalf("n %d source %d leaf %d: %v", n, si, l.Offset, err)
				}
				back, err := bumpFromBinary(c.toBinary())
				if err != nil {
					t.Fatalf("n %d leaf %d: the cut path does not parse: %v", n, l.Offset, err)
				}
				got, err := back.computeRoot(l.Hash, true)
				if err != nil || got != root || back.BlockHeight != height {
					t.Fatalf("n %d source %d leaf %d: root %s %v, the block's %s", n, si, l.Offset, got, err, root)
				}
				cuts++
				if _, err := mp.extract([]string{l.Hash}); err != nil {
					mended++
					if si != 0 || n%2 == 0 || l.Offset != uint64(n-1) || n == 1 {
						t.Fatalf("extract refused n %d source %d leaf %d: %v", n, si, l.Offset, err)
					}
				}
			}
		}
	}
	if mended != 8 {
		t.Fatalf("mended %d, want 8 (the last leaf of blocks of 3, 5 … 17 from the level-0-only BUMP)", mended)
	}
	t.Logf("%d cuts, each root the block's; %d of them extract alone refuses", cuts, mended)
}
