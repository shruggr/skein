package chain

import (
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/block"
)

// readHeaders: the raw headers of a file, linked one to the next (each its parent's hash) and each
// meeting its own target within the pow limit.
func readHeaders(t *testing.T, path string, limit *big.Int) []*block.Header {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b)%80 != 0 {
		t.Fatalf("%s: %d bytes", path, len(b))
	}
	hs := make([]*block.Header, len(b)/80)
	for i := range hs {
		if hs[i], err = block.NewHeaderFromBytes(b[i*80 : i*80+80]); err != nil {
			t.Fatal(err)
		}
		if !powOK(hs[i].Hash(), hs[i].Bits, limit) {
			t.Fatalf("%s: header %d fails its proof of work", path, i)
		}
		if i > 0 && hs[i].PrevHash != hs[i-1].Hash() {
			t.Fatalf("%s: header %d does not link", path, i)
		}
	}
	return hs
}

// memOf: memory holding hs at heights lo on (nothing below), the tip at the last.
func memOf(lo uint32, hs []*block.Header) *memory {
	m := &memory{hs: make([]held, int(lo)+len(hs)), tip: lo + uint32(len(hs)) - 1, tipV: 1}
	for i, h := range hs {
		m.hs[int(lo)+i] = held{hash: h.Hash(), root: h.MerkleRoot, time: h.Timestamp, bits: h.Bits, version: 1}
	}
	return m
}

var mainnetFixtures = []struct {
	file      string
	lo        uint32
	first     string
	last      string
	judgments int
}{
	{"mainnet_503885_506101.bin", 503885, "000000000000000004384022a14090241319ed8999767e1371c339a4149becda",
		"000000000000000000cc59cbfe019a503dc05a785f41bd9adacb052896465fa4", 2070},
	{"mainnet_950477_952644.bin", 950477, "00000000000000000c615d8b67933db849a417059b0728f3019d72d558e93ccb",
		"00000000000000000e9fb6da708d2ca2fdcff035f3ae7f339c23fa49170c52c4", 2021},
}

// The rule asks of every real mainnet header in the fixtures (the DAA's first 2,070 judgments from
// 504,032, and 2,021 recent ones) exactly the bits it carries.
func TestRequiredMatchesMainnet(t *testing.T) {
	r := rules[Main]
	for _, f := range mainnetFixtures {
		t.Run(f.file, func(t *testing.T) {
			hs := readHeaders(t, filepath.Join("testdata", f.file), r.powLimit)
			if hs[0].Hash().String() != f.first || hs[len(hs)-1].Hash().String() != f.last {
				t.Fatalf("the fixture's pinned hashes: %s … %s", hs[0].Hash(), hs[len(hs)-1].Hash())
			}
			w := newWindow(f.lo, len(hs))
			n := 0
			for i, h := range hs {
				if height := f.lo + uint32(i); height >= r.daaFrom && i >= daaWindow+3 {
					if want := w.required(height, r.powLimit); want != h.Bits {
						t.Fatalf("height %d: carries %08x, the rule asks %08x", height, h.Bits, want)
					}
					n++
				}
				w.add(h.Timestamp, h.Bits)
			}
			if n != f.judgments {
				t.Fatalf("%d judgments", n)
			}
			// The same through the header check, the run judged from memory below it.
			at := daaWindow + 3 + 10
			if j, want, ok := r.checkTargets(memOf(f.lo, hs[:at]), f.lo+uint32(at), hs[at:]); !ok {
				t.Fatalf("checkTargets refused run index %d (asks %08x)", j, want)
			}
		})
	}
}

// bitcoin-sv v1.2.3 src/test/pow_tests.cpp cash_difficulty_test, ported: mainnet's pow limit, a chain
// of blocks at chosen intervals, the bits asked of the next block after each.
func TestCashDifficultyReference(t *testing.T) {
	limit := rules[Main].powLimit
	powLimitBits := bigToCompact(limit)
	initialBits := bigToCompact(new(big.Int).Rsh(limit, 4))
	w := newWindow(0, 2500)
	time := uint32(1269211443)
	w.add(time, initialBits) // genesis
	next := func() uint32 { return w.required(w.lo+uint32(len(w.times)), limit) }
	block := func(interval int64, bits uint32) {
		time = uint32(int64(time) + interval)
		w.add(time, bits)
	}
	for i := 1; i < 2050; i++ {
		block(600, initialBits)
	}
	nBits := next()
	target := func(b uint32) *big.Int { return compactToBig(b) }
	same := func(what string) {
		t.Helper()
		if got := next(); got != nBits {
			t.Fatalf("%s: %08x, want %08x", what, got, nBits)
		}
	}
	for j := 0; j < 10; j++ {
		block(600, nBits)
		same("a block every 10 minutes")
	}
	block(6000, nBits)
	same("a block far in the future")
	block(2*600-6000, nBits) // a negative interval: the signed span
	same("then a block at the expected time")
	for j := 0; j < 20; j++ {
		block(600, nBits)
		same("unaffected by the bogus timestamp")
	}
	block(550, nBits)
	same("the first faster block has no impact")
	step := func(n int, interval int64, harder bool, shift uint) {
		t.Helper()
		for j := 0; j < n; j++ {
			block(interval, nBits)
			nextBits := next()
			cur, nxt := target(nBits), target(nextBits)
			diff := new(big.Int)
			if harder {
				if nxt.Cmp(cur) >= 0 {
					t.Fatalf("interval %d step %d: the target did not fall", interval, j)
				}
				diff.Sub(cur, nxt)
			} else {
				if nxt.Cmp(cur) <= 0 || nxt.Cmp(limit) > 0 {
					t.Fatalf("interval %d step %d: the target did not rise within the limit", interval, j)
				}
				diff.Sub(nxt, cur)
			}
			if diff.Cmp(new(big.Int).Rsh(cur, shift)) >= 0 {
				t.Fatalf("interval %d step %d: changed by too much", interval, j)
			}
			nBits = nextBits
		}
	}
	want := func(v uint32) {
		t.Helper()
		if nBits != v {
			t.Fatalf("bits %08x, want %08x", nBits, v)
		}
	}
	step(10, 550, true, 10)
	want(0x1c0fe7b1)
	step(20, 10, true, 4)
	want(0x1c0db19f)
	block(6000, nBits)
	nBits = next()
	want(0x1c0d9222)
	step(93, 6000, false, 3)
	want(0x1c2f13b9)
	block(6000, nBits)
	nBits = next()
	want(0x1c2ee9bf)
	step(192, 6000, false, 3)
	want(0x1d00ffff)
	for j := 0; j < 5; j++ {
		block(6000, nBits)
		if nBits = next(); nBits != powLimitBits {
			t.Fatalf("below the pow limit: %08x", nBits)
		}
	}
}

// The arithmetic the rule rests on: compact round trips, the span's clamps both ways, a negative span
// (pow.cpp's signed difference: the hardest clamp), the median of three keeping equal times in order,
// and the cap at the pow limit.
func TestRequiredReferenceArithmetic(t *testing.T) {
	for _, c := range []uint32{0x1d00ffff, 0x1c0fe7b1, 0x18034ac2, 0x207fffff, 0x03123456, 0x01120000, 0x02008000} {
		if got := bigToCompact(compactToBig(c)); got != c {
			t.Fatalf("%08x round trips to %08x", c, got)
		}
	}
	limit := rules[Main].powLimit
	work := calculateWork(0x1c0fe7b1)
	work.Mul(work, big.NewInt(daaWindow))
	at := func(span int64) *big.Int { return cashTarget(work, 1_000_000_000, uint32(1_000_000_000+span), limit) }
	if at(72*spacing-1).Cmp(at(72*spacing)) != 0 || at(-5000).Cmp(at(72*spacing)) != 0 {
		t.Fatal("a span below 72 blocks (a negative one too) is clamped to 72")
	}
	if at(288*spacing+1).Cmp(at(288*spacing)) != 0 {
		t.Fatal("a span above 288 blocks is clamped to 288")
	}
	if at(72*spacing).Cmp(at(144*spacing)) >= 0 || at(144*spacing).Cmp(at(288*spacing)) >= 0 {
		t.Fatal("a longer span asks an easier target")
	}
	easy := new(big.Int).Mul(calculateWork(0x1d00ffff), big.NewInt(daaWindow)) // at the limit, slower than 10 minutes
	if cashTarget(easy, 0, 288*spacing, limit).Cmp(limit) != 0 {
		t.Fatal("the target is capped at the pow limit")
	}
	w := newWindow(0, 3)
	for _, tm := range []uint32{100, 50, 100} { // the middle by time, equal times in position order
		w.add(tm, 0x1d00ffff)
	}
	if got := w.suitable(2); got != 0 {
		t.Fatalf("median of (100, 50, 100): index %d, want 0", got)
	}
	w = newWindow(0, 3)
	for _, tm := range []uint32{300, 100, 200} {
		w.add(tm, 0x1d00ffff)
	}
	if got := w.suitable(2); got != 2 {
		t.Fatalf("median of (300, 100, 200): index %d, want 2", got)
	}
}

// Every header's target is bounded by its network's pow limit (bitcoin-sv CheckProofOfWork): one
// above it is refused even when its hash meets it.
func TestTargetAbovePowLimitRefused(t *testing.T) {
	if targetOK(0x1d010000, rules[Main].powLimit) || !targetOK(0x1d00ffff, rules[Main].powLimit) {
		t.Fatal("mainnet's pow limit is 0x1d00ffff")
	}
	if targetOK(0x2100ffff, rules[Regtest].powLimit) || !targetOK(0x207fffff, rules[Regtest].powLimit) {
		t.Fatal("regtest's pow limit is 0x207fffff")
	}
	eachEngine(t, func(t *testing.T, e *env) {
		e.headers(1, e.c.Empty())
		if _, err := e.s.TakeHeaders(e.ctx, 2, [][]byte{e.c.Harder(0x2100ffff)}); !errors.Is(err, ErrHeader) {
			t.Fatalf("a header above regtest's pow limit: %v", err)
		}
		memEqualsStore(t, e)
	})
}

// enforce: the DAA enforced on this regtest chain from height from (regtest's own rule does not
// enforce it; a test chain's headers, all at the pow limit 600 s apart, carry what it asks).
func (e *env) enforce(from uint32) { e.s.rule.daaFrom = from }

// A header whose bits are not the ones the rule asks is refused — one mantissa step off, or harder
// (more work) — and nothing is written; then the right header is taken. On mainnet's rule an easy
// header on the real tip is refused.
func TestTakeHeadersRefusesWrongTarget(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		e.enforce(150)
		var raws [][]byte
		for range 160 {
			raws = append(raws, e.c.Empty())
		}
		if r := e.headers(1, raws...); r.Added != 160 {
			t.Fatalf("%+v", r)
		}
		for _, bits := range []uint32{0x207ffffe, 0x1f7fffff} {
			e.c.Fork(160)
			if _, err := e.s.TakeHeaders(e.ctx, 161, [][]byte{e.c.Harder(bits)}); !errors.Is(err, ErrHeader) {
				t.Fatalf("bits %08x: %v", bits, err)
			}
			memEqualsStore(t, e)
		}
		e.c.Fork(160)
		if r := e.headers(161, e.c.Empty()); r.Added != 1 || r.Tip != 161 {
			t.Fatalf("%+v", r)
		}
	})
	r := rules[Main]
	f := mainnetFixtures[1]
	hs := readHeaders(t, filepath.Join("testdata", f.file), r.powLimit)
	easy := *hs[len(hs)-1]
	easy.Bits = 0x1d00ffff
	if _, want, ok := r.checkTargets(memOf(f.lo, hs[:len(hs)-1]), f.lo+uint32(len(hs)-1), []*block.Header{&easy}); ok || want != hs[len(hs)-1].Bits {
		t.Fatalf("an easy header on mainnet's tip: refused %v, asks %08x", !ok, want)
	}
}

// A competing branch is judged on its own ancestry: the branch below each header, then our chain below
// the fork. A heavier branch with a wrong target is refused; a heavier valid one is taken by work.
func TestCompetingBranchJudgedOnItsOwnAncestry(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *env) {
		e.enforce(150)
		var raws [][]byte
		for range 170 {
			raws = append(raws, e.c.Empty())
		}
		e.headers(1, raws...)
		e.c.Fork(160)
		if _, err := e.s.TakeHeaders(e.ctx, 161, [][]byte{e.c.Empty(), e.c.Harder(0x1f7fffff)}); !errors.Is(err, ErrHeader) {
			t.Fatalf("a heavier branch with a wrong target: %v", err)
		}
		memEqualsStore(t, e)
		e.c.Fork(160)
		raws = nil
		for range 11 {
			raws = append(raws, e.c.Empty())
		}
		if r := e.headers(161, raws...); r.Replaced != 10 || r.Tip != 171 {
			t.Fatalf("a heavier valid branch %+v", r)
		}
		memEqualsStore(t, e)
	})
	// Real mainnet headers as a branch over a chain of ours whose headers above the fork differ (other
	// times and bits): each is judged on the branch's own headers, which the rule accepts; judged on
	// ours above the fork they would not be.
	r := rules[Main]
	f := mainnetFixtures[1]
	hs := readHeaders(t, filepath.Join("testdata", f.file), r.powLimit)
	fork := daaWindow + 3 + 100 // our chain and the branch share hs[:fork]
	m := memOf(f.lo, hs)
	for i := fork; i < len(hs); i++ { // ours above the fork: other times and bits
		m.hs[int(f.lo)+i].time += 7200
		m.hs[int(f.lo)+i].bits = 0x1c00ffff
	}
	if j, want, ok := r.checkTargets(m, f.lo+uint32(fork), hs[fork:]); !ok {
		t.Fatalf("the real branch refused at %d (asks %08x)", j, want)
	}
	at := fork + daaWindow + 10 // the same real header judged on ours above the fork instead
	if _, _, ok := r.checkTargets(m, f.lo+uint32(at), hs[at:at+1]); ok {
		t.Fatal("a real header judged on our other headers was accepted: the alteration does not matter")
	}
}

// The whole mainnet chain, from a file of raw headers from block 0 (CHAIN_HEADERS_MAINNET; see
// testdata/README.md): every header links, meets its target within the pow limit, and from 504,032 on
// carries the bits the rule asks (checkTargets over memory below 504,032 and the rest as one run).
func TestMainnetHeadersFile(t *testing.T) {
	path := os.Getenv("CHAIN_HEADERS_MAINNET")
	if path == "" {
		t.Skip("CHAIN_HEADERS_MAINNET is not set: no mainnet header file to check")
	}
	r := rules[Main]
	hs := readHeaders(t, path, r.powLimit)
	g, _ := Main.genesis()
	if hs[0].Hash() != g.Hash() {
		t.Fatal("the file does not start at mainnet's block 0")
	}
	if len(hs) <= int(r.daaFrom) {
		t.Fatalf("%d headers: none from %d", len(hs), r.daaFrom)
	}
	if j, want, ok := r.checkTargets(memOf(0, hs[:r.daaFrom]), r.daaFrom, hs[r.daaFrom:]); !ok {
		t.Fatalf("height %d carries %08x, the rule asks %08x", r.daaFrom+uint32(j), hs[int(r.daaFrom)+j].Bits, want)
	}
	t.Logf("%d headers (0 … %d): every one taken; %d judged by the DAA", len(hs), len(hs)-1, len(hs)-int(r.daaFrom))
}
