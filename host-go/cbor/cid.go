package cbor

// CIDs as the Node host makes them (src/runtime/cid.ts, src/runtime/tree.ts, src/host/boot.ts rawCid):
// CIDv1 in binary form; dag-cbor and raw blocks hashed sha2-256, git objects sha1 (the digest is
// git's object id). Strings: base32 lower-case (`b…`) for v1, base58btc (`Qm…`) for v0, as
// multiformats' CID.toString.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	gocid "github.com/ipfs/go-cid"
)

// Multicodec codes the host uses.
const (
	CodecRaw       = 0x55
	CodecDagCbor   = 0x71
	CodecGitRaw    = 0x78
	CodecBitcoinTx = 0xb1

	hashSHA1    = 0x11
	hashSHA2256 = 0x12
)

// CID is a CID in its binary form (version, codec, multihash), as tag 42 carries it after the 0x00
// prefix. In Encode and Decode it is the tag-42 link; a plain []byte is a byte string.
type CID []byte

// Parse reads a CID from any multibase string the CID parser knows (and a v0 `Qm…`).
func Parse(s string) (CID, error) {
	c, err := gocid.Decode(s)
	if err != nil {
		return nil, err
	}
	return CID(c.Bytes()), nil
}

// fromBytes checks binary CID bytes (no trailing bytes) and returns them as a CID.
func fromBytes(b []byte) (CID, error) {
	c, err := gocid.Cast(b)
	if err != nil {
		return nil, err
	}
	return CID(c.Bytes()), nil
}

// String is the CID's canonical text: base32 for v1, base58btc for v0. Bytes that are no CID print
// as "<not a cid: hex>".
func (c CID) String() string {
	x, err := gocid.Cast(c)
	if err != nil {
		return "<not a cid: " + hex.EncodeToString(c) + ">"
	}
	return x.String()
}

// OfDagCbor is the CID of a dag-cbor block: v1, dag-cbor, sha2-256 (cid.ts encode).
func OfDagCbor(block []byte) CID {
	d := sha256.Sum256(block)
	return v1(CodecDagCbor, hashSHA2256, d[:])
}

// OfRaw is the CID of raw bytes (a wasm module): v1, raw, sha2-256 (boot.ts rawCid).
func OfRaw(b []byte) CID {
	d := sha256.Sum256(b)
	return v1(CodecRaw, hashSHA2256, d[:])
}

// OfGitRaw is the CID of a whole git object ("blob <len>\0…", "tree <len>\0…"): v1, git-raw, sha1
// (tree.ts sha1Cid).
func OfGitRaw(object []byte) CID {
	d := sha1.Sum(object)
	return v1(CodecGitRaw, hashSHA1, d[:])
}

func v1(codec, hash uint64, digest []byte) CID {
	b := make([]byte, 0, 4+len(digest)+4)
	b = binary.AppendUvarint(b, 1)
	b = binary.AppendUvarint(b, codec)
	b = binary.AppendUvarint(b, hash)
	b = binary.AppendUvarint(b, uint64(len(digest)))
	return CID(append(b, digest...))
}
