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
// applied (target and powOk): go-chaintracks' chainmanager has no proof-of-work check.

// targetOK: the bits encode a usable target (positive, within 256 bits).
func targetOK(bits uint32) bool {
	t := compactToBig(bits)
	return t.Sign() > 0 && t.BitLen() <= 256
}

// powOK: the header's hash, read as a number in display order, is at most the target its bits encode.
func powOK(hash chainhash.Hash, bits uint32) bool {
	if !targetOK(bits) {
		return false
	}
	var be [32]byte
	for i := range hash {
		be[31-i] = hash[i]
	}
	return new(big.Int).SetBytes(be[:]).Cmp(compactToBig(bits)) <= 0
}
