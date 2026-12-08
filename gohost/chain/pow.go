package chain

import (
	"math/big"

	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// The three functions below are COPIED from go-chaintracks v1.4.2, chainmanager/chainwork.go
// (CompactToBig, CalculateWork, AddWork), unchanged but for their names: importing that package
// would add go-teranode-p2p-client to go.mod (chainmanager/manager.go imports it). Planner's answer
// I5 (plan-chain-slice-answers.md), recorded as "David to review". go-chaintracks is under the Open
// BSV License.

// oneLsh256 is 1 shifted left 256 bits (used for chainwork calculation).
var oneLsh256 = new(big.Int).Lsh(big.NewInt(1), 256)

// compactToBig converts a compact representation of a 256-bit number (as used in Bitcoin difficulty)
// to a big.Int. The compact format is a special floating point notation where:
// - The first byte is the exponent (number of bytes)
// - The remaining 3 bytes are the mantissa
// - The sign bit (0x00800000) indicates if the number is negative
func compactToBig(compact uint32) *big.Int {
	// Extract the mantissa, sign bit, and exponent
	mantissa := compact & 0x007fffff
	isNegative := compact&0x00800000 != 0
	exponent := uint(compact >> 24)

	// Since the base for the exponent is 256, the exponent can be treated
	// as the number of bytes to represent the full 256-bit number.
	// This is equivalent to: N = mantissa * 256^(exponent-3)
	var bn *big.Int
	if exponent <= 3 {
		mantissa >>= 8 * (3 - exponent)
		bn = big.NewInt(int64(mantissa))
	} else {
		bn = big.NewInt(int64(mantissa))
		bn.Lsh(bn, 8*(exponent-3))
	}

	// Make it negative if the sign bit is set
	if isNegative {
		bn = bn.Neg(bn)
	}

	return bn
}

// calculateWork calculates the work represented by a given difficulty target (bits).
// Work is calculated as: work = 2^256 / (target + 1)
// This gives higher work values for more difficult targets (smaller target numbers).
func calculateWork(bits uint32) *big.Int {
	// Convert compact bits to target
	target := compactToBig(bits)

	// Return zero work if target is negative or zero (invalid)
	if target.Sign() <= 0 {
		return big.NewInt(0)
	}

	// Calculate work: (2^256) / (target + 1)
	denominator := new(big.Int).Add(target, big.NewInt(1))
	work := new(big.Int).Div(oneLsh256, denominator)

	return work
}

// addWork adds work to cumulative chainwork.
func addWork(cumulativeWork *big.Int, bits uint32) *big.Int {
	work := calculateWork(bits)
	result := new(big.Int).Add(cumulativeWork, work)
	return result
}

// End of the copy. What follows is this service's own, the rule skein-sdk chain/src/header.zig
// applied (target and powOk) with bitcoin-sv's bound on the target (v1.2.3 src/pow.cpp
// CheckProofOfWork): go-chaintracks' chainmanager has no proof-of-work check.

// targetOK: the bits encode a usable target: positive, and at most the network's pow limit.
func targetOK(bits uint32, limit *big.Int) bool {
	t := compactToBig(bits)
	return t.Sign() > 0 && t.Cmp(limit) <= 0
}

// powOK: the header's hash, read as a number in display order, is at most the target its bits encode,
// a usable one (targetOK).
func powOK(hash chainhash.Hash, bits uint32, limit *big.Int) bool {
	if !targetOK(bits, limit) {
		return false
	}
	var be [32]byte
	for i := range hash {
		be[31-i] = hash[i]
	}
	return new(big.Int).SetBytes(be[:]).Cmp(compactToBig(bits)) <= 0
}

// The difficulty rule of the current era (plan-chain-headers.md stage B): bitcoin-sv v1.2.3
// src/pow.cpp GetNextCashWorkRequired, GetSuitableBlock and ComputeTarget. cashTarget is Teranode
// v0.16.1 services/blockchain/Difficulty.go computeTarget, with pow.cpp's span (the signed int64
// difference of the two times: Teranode subtracts them as uint32, so a negative span wraps to the
// easiest clamp) and without Teranode's regtest branch and zero guards (the span is at least 72×600
// after the clamp and every header's work is positive). bigToCompact is COPIED from Difficulty.go
// BigToCompact, unchanged but for its name and the safe-conversion calls dropped (a mantissa is at
// most 24 bits, an exponent at most 33). Teranode is under the Open BSV License.

// The DAA's constants (pow.cpp): the target spacing and the window of 144 blocks between the two
// suitable blocks, whose spans are clamped to [72, 288] spacings.
const (
	spacing   = 600
	daaWindow = 144
)

var twoTo256 = new(big.Int).Lsh(big.NewInt(1), 256)

// cashTarget: the target the work done between the two suitable blocks asks for (computeTarget).
func cashTarget(work *big.Int, firstTime, lastTime uint32, limit *big.Int) *big.Int {
	duration := int64(lastTime) - int64(firstTime)
	if duration > 288*spacing {
		duration = 288 * spacing
	} else if duration < 72*spacing {
		duration = 72 * spacing
	}
	projectedWork := new(big.Int).Mul(work, big.NewInt(spacing))
	pw := new(big.Int).Div(projectedWork, big.NewInt(duration))
	nt := new(big.Int).Sub(twoTo256, pw)
	newTarget := new(big.Int).Div(nt, pw)
	if newTarget.Cmp(limit) > 0 {
		newTarget.Set(limit)
	}
	return newTarget
}

// bigToCompact converts a whole number N to a compact representation using an unsigned 32-bit
// number. The compact representation only provides 23 bits of precision, so values larger than
// (2^23 - 1) only encode the most significant digits of the number.
func bigToCompact(n *big.Int) uint32 {
	// No need to do any work if it's zero.
	if n.Sign() == 0 {
		return 0
	}

	// Since the base for the exponent is 256, the exponent can be treated
	// as the number of bytes.  So, shift the number right or left
	// accordingly.  This is equivalent to:
	// mantissa = mantissa / 256^(exponent-3)
	var mantissa uint32
	exponent := uint(len(n.Bytes()))
	if exponent <= 3 {
		mantissa = uint32(n.Bits()[0])
		mantissa <<= 8 * (3 - exponent)
	} else {
		// Use a copy to avoid modifying the caller's original number.
		tn := new(big.Int).Set(n)
		shiftedBits := tn.Rsh(tn, 8*(exponent-3)).Bits()
		if len(shiftedBits) > 0 {
			mantissa = uint32(shiftedBits[0])
		}
	}

	// When the mantissa already has the sign bit set, the number is too
	// large to fit into the available 23-bits, so divide the number by 256
	// and increment the exponent accordingly.
	if mantissa&0x00800000 != 0 {
		mantissa >>= 8
		exponent++
	}

	// Pack the exponent, sign bit, and mantissa into an unsigned 32-bit
	// int and return it.
	compact := uint32(exponent<<24) | mantissa
	if n.Sign() < 0 {
		compact |= 0x00800000
	}
	return compact
}

// window: the times and bits of consecutive heights from lo, and the work up to each (cum[i]: the
// work of heights lo..lo+i-1: chainwork from lo).
type window struct {
	lo    uint32
	times []uint32
	bits  []uint32
	cum   []*big.Int
}

func newWindow(lo uint32, n int) *window {
	return &window{lo: lo, times: make([]uint32, 0, n), bits: make([]uint32, 0, n), cum: append(make([]*big.Int, 0, n+1), new(big.Int))}
}

// add: the next height's time and bits.
func (w *window) add(time, bits uint32) {
	w.times = append(w.times, time)
	w.bits = append(w.bits, bits)
	w.cum = append(w.cum, new(big.Int).Add(w.cum[len(w.cum)-1], calculateWork(bits)))
}

// suitable: of the heights i-2, i-1, i (indexes into w), the middle by time (GetSuitableBlock's
// sorting network: a swap only on a strict >, so equal times keep their order).
func (w *window) suitable(i int) int {
	b := [3]int{i - 2, i - 1, i}
	if w.times[b[0]] > w.times[b[2]] {
		b[0], b[2] = b[2], b[0]
	}
	if w.times[b[0]] > w.times[b[1]] {
		b[0], b[1] = b[1], b[0]
	}
	if w.times[b[1]] > w.times[b[2]] {
		b[1], b[2] = b[2], b[1]
	}
	return b[1]
}

// required: the bits the DAA asks of the header at height h, whose 147 parents h-147..h-1 w holds
// (GetNextCashWorkRequired without testnet's 20-minute rule, which no network enforced here has).
func (w *window) required(h uint32, limit *big.Int) uint32 {
	prev := int(h-w.lo) - 1
	last := w.suitable(prev)
	first := w.suitable(prev - daaWindow)
	work := new(big.Int).Sub(w.cum[last+1], w.cum[first+1])
	return bigToCompact(cashTarget(work, w.times[first], w.times[last], limit))
}
