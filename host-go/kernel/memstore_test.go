package kernel

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/shruggr/skein/host-go/store"
)

// The sets the cases run over are GH2's (store.Open: mem:, sqlite:, pebble:); GH1's own in-memory
// test store was replaced by them at G0-INT (plan D). These are the comparison helpers.

// ------------------------------------------------------------ bundles (kernel.js readBundle / I.2)

// parseBundle: a bundle's blocks and pointers (kernel.js readBundle).
func parseBundle(b []byte) (blocks, ptrs map[string][]byte, err error) {
	blocks, ptrs = map[string][]byte{}, map[string][]byte{}
	i := 0
	u32 := func() (int, error) {
		if i+4 > len(b) {
			return 0, fmt.Errorf("bundle: short at %d", i)
		}
		v := int(binary.LittleEndian.Uint32(b[i:]))
		i += 4
		return v, nil
	}
	for {
		cn, err := u32()
		if err != nil {
			return nil, nil, err
		}
		if cn == 0 {
			break
		}
		cid := string(b[i : i+cn])
		i += cn
		bn, err := u32()
		if err != nil {
			return nil, nil, err
		}
		blocks[cid] = b[i : i+bn]
		i += bn
	}
	for i < len(b) {
		nn, err := u32()
		if err != nil {
			return nil, nil, err
		}
		name := string(b[i : i+nn])
		i += nn
		cn, err := u32()
		if err != nil {
			return nil, nil, err
		}
		ptrs[name] = b[i : i+cn]
		i += cn
	}
	return blocks, ptrs, nil
}

// bundleContent: what a bundle holds (its blocks, a set's and the chain set's together, and the
// set's pointers), one line each, sorted — compared with a set's own bundle (store.WriteBundle).
func bundleContent(b []byte) (string, error) {
	blocks, ptrs, err := parseBundle(b)
	if err != nil {
		return "", err
	}
	return contentLines(blocks, ptrs), nil
}

// firstDiff: where two contents part (a line of each).
func firstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for k := 0; k < len(al) || k < len(bl); k++ {
		var x, y string
		if k < len(al) {
			x = al[k]
		}
		if k < len(bl) {
			y = bl[k]
		}
		if x != y {
			return fmt.Sprintf("line %d: go %.160s | node %.160s", k, x, y)
		}
	}
	return "equal"
}

// codecOf: a binary CID's codec (kernel.js codecOf).
func codecOf(cid []byte) uint64 {
	i := 0
	varint := func() uint64 {
		var x uint64
		var sh uint
		for i < len(cid) {
			c := cid[i]
			i++
			x |= uint64(c&0x7f) << sh
			if c&0x80 == 0 {
				return x
			}
			sh += 7
		}
		return x
	}
	varint()
	return varint()
}

func hx(b []byte) string {
	if b == nil {
		return "null"
	}
	s := hex.EncodeToString(b)
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

func contentLines(blocks, ptrs map[string][]byte) string {
	keys := make([]string, 0, len(blocks))
	for k := range blocks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&sb, "%x:%x\n", k, blocks[k])
	}
	sb.WriteString("--\n")
	names := make([]string, 0, len(ptrs))
	for n := range ptrs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(&sb, "%s=%x\n", n, ptrs[n])
	}
	return sb.String()
}

// engineSets: one case's sets in one engine (store.Open), each set opened once, writable.
type engineSets struct {
	e    store.Engine
	open map[string]store.Set
}

func (x *engineSets) set(name string) (store.Set, error) {
	if s := x.open[name]; s != nil {
		return s, nil
	}
	s, err := x.e.Set(name, false)
	if err != nil {
		return nil, err
	}
	x.open[name] = s
	return s, nil
}

// content: the set's bundle as store.WriteBundle writes it (its blocks and the chain set's, its
// pointers), as lines.
func (x *engineSets) content(name string) (string, error) {
	b, err := store.WriteBundle(x.e, name)
	if err != nil {
		return "", err
	}
	return bundleContent(b)
}
