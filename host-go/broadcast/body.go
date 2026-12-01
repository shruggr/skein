package broadcast

// The records and the bytes (pure, vector-tested against the Node host: fixtures/arc-vectors.ts):
// TxCID and StatusOf (feeds.ts:20-42), ArcadeBody (arc.ts:179-194), ProofOf (:252-258), StatusBodyOf
// (:261-267).

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
)

// DefaultBox: the box the chain app's event rows take — the pointer event and the broadcaster's proofs
// (feeds.ts DEFAULT_BOX).
const DefaultBox = "chain"

// TxCID: a transaction's CID — bitcoin-tx (0xb1), dbl-sha2-256 (0x56) over the txid in internal byte
// order (feeds.ts:20-22).
func TxCID(txid string) cbor.CID {
	d, _ := hex.DecodeString(txid)
	for i, j := 0, len(d)-1; i < j; i, j = i+1, j-1 {
		d[i], d[j] = d[j], d[i]
	}
	b := binary.AppendUvarint(nil, 1)
	b = binary.AppendUvarint(b, cbor.CodecBitcoinTx)
	b = binary.AppendUvarint(b, 0x56)
	b = binary.AppendUvarint(b, uint64(len(d)))
	return cbor.CID(append(b, d...))
}

var (
	txidRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	hexRe  = regexp.MustCompile(`^(?:[0-9a-fA-F]{2})+$`)
)

// StatusOf: Arcade's (and ARC's) status JSON — an SSE event's data, a webhook's body — as a `status`
// record {kind: "status", subject: <tx CID>, txid, txStatus, merklePath?: bytes, blockHeight?, blockHash?,
// extraInfo?, code?}, or why not (feeds.ts:25-42). v is a value as parseJSON gives it.
func StatusOf(v any) (map[string]any, string) {
	var o map[string]any
	switch x := v.(type) {
	case map[string]any:
		o = x
	case []any:
		o = map[string]any{} // an array is an object with no txid
	default:
		return nil, "not a JSON object"
	}
	txid, ok := o["txid"].(string)
	if !ok || !txidRe.MatchString(txid) {
		return nil, "no txid"
	}
	st, ok := o["txStatus"].(string)
	if !ok || st == "" {
		return nil, "no txStatus"
	}
	txid = strings.ToLower(txid)
	ev := map[string]any{"kind": "status", "subject": TxCID(txid), "txid": txid, "txStatus": st}
	if mp, ok := o["merklePath"].(string); ok && mp != "" {
		if !hexRe.MatchString(mp) {
			return nil, "merklePath is not hex"
		}
		b, _ := hex.DecodeString(mp)
		ev["merklePath"] = b
	}
	if isNumber(o["blockHeight"]) {
		ev["blockHeight"] = o["blockHeight"]
	}
	if s, ok := o["blockHash"].(string); ok && s != "" {
		ev["blockHash"] = s
	}
	if s, ok := o["extraInfo"].(string); ok && s != "" {
		ev["extraInfo"] = s
	}
	// Arcade's ARC code on a status (its numeric `status`, 460-499: ARCCodes).
	if f, ok := num(o["status"]); ok && f >= 460 && f < 500 {
		ev["code"] = o["status"]
	}
	return ev, ""
}

// ProofOf: a status with a merkle path as the proof event an instance records (#65); nil: none.
func ProofOf(ev map[string]any) map[string]any {
	path, ok := ev["merklePath"].([]byte)
	if !ok {
		return nil
	}
	p := map[string]any{"kind": "proof", "subject": ev["subject"], "txid": ev["txid"], "path": path}
	if s, ok := ev["blockHash"].(string); ok {
		p["blockHash"] = s
	}
	if isNumber(ev["blockHeight"]) {
		p["blockHeight"] = ev["blockHeight"]
	}
	return p
}

// StatusBodyOf: a status without a path as the status service's request body (#65).
func StatusBodyOf(ev map[string]any) map[string]any {
	b := map[string]any{"kind": "status", "txid": ev["txid"], "txStatus": ev["txStatus"]}
	if s, ok := ev["blockHash"].(string); ok {
		b["blockHash"] = s
	}
	if isNumber(ev["blockHeight"]) {
		b["blockHeight"] = ev["blockHeight"]
	}
	if s, ok := ev["extraInfo"].(string); ok && s != "" {
		b["extraInfo"] = s
	}
	return b
}

// Body is ArcadeBody's answer: Bytes (Extended Format) and Txid; or Why there are none (Txid "" when the
// body did not parse), Mined when the bundle proves its subject.
type Body struct {
	Txid  string
	Bytes []byte
	Why   string
	Mined bool
}

// ArcadeBody: the Extended Format bytes to post to Arcade for a broadcast event's BEEF (Atomic BEEF, or
// BEEF: its last transaction), or why there are none: not a BEEF; the bundle proves its subject (it is
// mined, not broadcastable: a chain-app defect); an input's source is not in it. Never anything else: no
// raw transaction is posted (arc.ts:179-194). EF bytes from go-sdk's EF().
func ArcadeBody(body []byte) Body {
	tx := subjectOf(body)
	if tx == nil {
		return Body{Why: "the body is not a BEEF or an Atomic BEEF"}
	}
	txid := tx.TxID().String()
	if tx.MerklePath != nil {
		return Body{Txid: txid, Mined: true, Why: fmt.Sprintf("the bundle proves this transaction (a merkle path at %d): it is mined, not broadcastable", tx.MerklePath.BlockHeight)}
	}
	for i, in := range tx.Inputs {
		if in.SourceTransaction == nil {
			src := "?"
			if in.SourceTXID != nil {
				src = in.SourceTXID.String()
			}
			return Body{Txid: txid, Why: fmt.Sprintf("input %d (%s.%d) has no source transaction in the bundle", i, src, in.SourceTxOutIndex)}
		}
	}
	ef, err := tx.EF()
	if err != nil {
		return Body{Txid: txid, Why: "no Extended Format: " + err.Error()}
	}
	return Body{Txid: txid, Bytes: ef}
}

// subjectOf: Transaction.fromAtomicBEEF, else Transaction.fromBEEF (@bsv/sdk) — the Atomic BEEF's
// subject, or a BEEF's last transaction, linked to its inputs' sources and proofs in the bundle.
func subjectOf(b []byte) *transaction.Transaction {
	defer func() { _ = recover() }() // a malformed bundle the parser does not refuse cleanly: none
	if len(b) >= 4 && binary.LittleEndian.Uint32(b) == transaction.ATOMIC_BEEF {
		if len(b) < 40 || binary.LittleEndian.Uint32(b[36:]) == transaction.ATOMIC_BEEF {
			return nil
		}
		id, err := chainhash.NewHash(b[4:36])
		if err != nil {
			return nil
		}
		beef, err := transaction.NewBeefFromBytes(b[36:])
		if err != nil {
			return nil
		}
		return beef.FindAtomicTransactionByHash(id)
	}
	beef, err := transaction.NewBeefFromBytes(b)
	if err != nil || beef.NewestTxID == nil {
		return nil
	}
	return beef.FindAtomicTransactionByHash(beef.NewestTxID)
}

// txidOf: the id of a raw transaction (Transaction.fromBinary: no trailing bytes), if it parses.
func txidOf(raw []byte) (string, bool) {
	ok := false
	var id string
	func() {
		defer func() { _ = recover() }()
		tx, err := transaction.NewTransactionFromBytes(raw)
		if err == nil {
			id, ok = tx.TxID().String(), true
		}
	}()
	return id, ok
}

// ---------------------------------------------------------------- JavaScript values

// parseJSON is JSON.parse over TextDecoder's text: a number is a JavaScript number (an int64 when it is
// an integer a double holds exactly, |n| ≤ 2^53-1; else a float64); a leading BOM is dropped.
func parseJSON(b []byte) (any, error) {
	b = bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF"))
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data")
	}
	return jsNumbers(v), nil
}

func jsNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		f, _ := strconv.ParseFloat(string(x), 64)
		if f == math.Trunc(f) && math.Abs(f) <= 1<<53-1 {
			return int64(f)
		}
		return f
	case map[string]any:
		for k, y := range x {
			x[k] = jsNumbers(y)
		}
	case []any:
		for i, y := range x {
			x[i] = jsNumbers(y)
		}
	}
	return v
}

func isNumber(v any) bool { _, ok := num(v); return ok }

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// jsString is JavaScript's String(v) for a JSON value.
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		switch {
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		return string(door.Stringify(x))
	case []any:
		parts := make([]string, len(x))
		for i, y := range x {
			if y != nil {
				parts[i] = jsString(y)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// jsTrim is String.prototype.trim.
func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
			return true
		}
		return r >= 0x2000 && r <= 0x200A
	})
}

// jsSlice is s.slice(0, n) in UTF-16 code units (a log line's excerpt).
func jsSlice(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}
