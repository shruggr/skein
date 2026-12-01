package overlaysync

// The wire (sync.ts:65-78; build-http.md "sync"): an ordinary HTTP request over a direct connection,
// `POST /<app>/syncFrame`, content-type application/cbor, `X-Topics: <topic>`, unsigned, 15 s; the
// body one dag-cbor frame, a 200 answer's body one dag-cbor frame:
//
//	{kind: "locator", topic, locator: [{height, anchor: bytes(32)}]}
//	    → {kind: "locator", topic, genesisHeight?, agreedHeight?, tipHeight?}
//	{kind: "admitted", topic, fromHeight, toHeight, limit}
//	    → {kind: "admitted", topic, blocks: [{height, blockHash, txids, bump}], nextHeight}
//	{kind: "tx", topic, txid}  → {kind: "tx", txid, beef?: bytes}
//	{kind: "tail", topic}      → {kind: "tail", topic, txids: [hex]}
//	anything else → {kind: "error", message}
//
// Values read from a frame or a JSON answer are taken as JavaScript reads them (a number is a number
// whether CBOR wrote it as an integer or a float; String(x) as JavaScript prints it), so a decision and
// a log line come out as the Node host's.

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/shruggr/skein/host-go/broadcast"
	"github.com/shruggr/skein/host-go/cbor"
)

// RequestTimeout: one sync request's bound (router.ts SYNC_REQUEST_MS) — the only timeout of sync.
const RequestTimeout = 15 * time.Second

// SyncFramePath: the overlay's sync read row (router.ts syncFramePath).
func SyncFramePath(app string) string { return "/" + app + "/syncFrame" }

// SyncPath: the overlay's sync row a fetched BEEF goes to (router.ts syncPath).
func SyncPath(app string) string { return "/" + app + "/sync" }

// Fetcher: the peer fetch sync's requests go over (*p2p.Host satisfies it: I.15 `Fetch`; a path-only
// URL goes to the peer's default host name).
type Fetcher interface {
	Fetch(ctx context.Context, handle, peer string, req *http.Request) (*http.Response, error)
}

// PeerRequest: Options.Request over a Fetcher, as router.ts:403-413 asks: POST /<app>/syncFrame,
// content-type application/cbor, X-Topics the topic, the frame as the body, under RequestTimeout (the
// answer's body included); a status other than 200 → `<peer>: /<app>/syncFrame: <status> <body text,
// its first 200 UTF-16 units>`. A failure of the fetch is its error as the fetch gives it.
func PeerRequest(f Fetcher) func(ctx context.Context, handle, peer, app, topic string, frame []byte) ([]byte, error) {
	return func(ctx context.Context, handle, peer, app, topic string, frame []byte) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, SyncFramePath(app), bytes.NewReader(frame))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/cbor")
		req.Header.Set("X-Topics", topic)
		resp, err := f.Fetch(ctx, handle, peer, req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s: %s: %d %s", peer, SyncFramePath(app), resp.StatusCode, jsSlice(decodeText(body), 200))
		}
		return body, nil
	}
}

// ProofRecord: the proof Options.Proof hands to the host (router.ts:396, host.OfferProof): {kind:
// "proof", subject: txCid(txid), txid, path}.
func ProofRecord(txid string, path []byte) map[string]any {
	return map[string]any{"kind": "proof", "subject": broadcast.TxCID(txid), "txid": txid, "path": path}
}

// decodeText: TextDecoder's UTF-8 decode (an invalid sequence → U+FFFD).
func decodeText(b []byte) string { return strings.ToValidUTF8(string(b), "�") }

// jsSlice: String.prototype.slice(0, n) — n UTF-16 units; a pair cut in half leaves its high
// surrogate, which prints as U+FFFD.
func jsSlice(s string, n int) string {
	units := 0
	for i, r := range s {
		w := utf16.RuneLen(r)
		if units+w > n {
			if units < n {
				return s[:i] + "�"
			}
			return s[:i]
		}
		units += w
	}
	return s
}

// ---------------------------------------------------------------- the frames

func locatorFrame(topic string, locator []any) ([]byte, error) {
	return cbor.Encode(map[string]any{"kind": "locator", "topic": topic, "locator": locator})
}

func admittedFrame(topic string, from, to float64) ([]byte, error) {
	return cbor.Encode(map[string]any{"kind": "admitted", "topic": topic, "fromHeight": jsNum(from), "toHeight": jsNum(to), "limit": 1000})
}

func txFrame(topic, txid string) ([]byte, error) {
	return cbor.Encode(map[string]any{"kind": "tx", "topic": topic, "txid": txid})
}

func tailFrame(topic string) ([]byte, error) {
	return cbor.Encode(map[string]any{"kind": "tail", "topic": topic})
}

// jsNum: a JavaScript number as @ipld/dag-cbor writes it — an integer (a safe one) as an integer,
// anything else a 64-bit float.
func jsNum(f float64) any {
	if f == math.Trunc(f) && math.Abs(f) <= maxSafe {
		return int64(f)
	}
	return f
}

// ---------------------------------------------------------------- JavaScript's view of a decoded value

// undef: JavaScript's undefined (a key absent).
type undef struct{}

// prop: v[key] — undefined when v is no object (a map) or has no such key.
func prop(v any, key string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return undef{}
	}
	x, ok := m[key]
	if !ok {
		return undef{}
	}
	return x
}

// jsNumber: typeof v === "number". dag-cbor gives an integer beyond the safe range as a BigInt (not a
// number); JSON gives every number as one.
func jsNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		if x > maxSafe || x < -maxSafe {
			return 0, false
		}
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// jsBytes: v instanceof Uint8Array (a CBOR byte string; a CID is not one).
func jsBytes(v any) ([]byte, bool) {
	b, ok := v.([]byte)
	return b, ok
}

// truthy: JavaScript's truthiness of a decoded value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil, undef:
		return false
	case bool:
		return x
	case int64:
		return x != 0
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true
}

// jsString: String(v).
func jsString(v any) string {
	switch x := v.(type) {
	case undef:
		return "undefined"
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return jsNumString(x)
	case fmt.Stringer: // *big.Int, cbor.CID
		return x.String()
	case []byte:
		s := make([]string, len(x))
		for i, b := range x {
			s[i] = strconv.Itoa(int(b))
		}
		return strings.Join(s, ",")
	case []any:
		s := make([]string, len(x))
		for i, e := range x {
			if e == nil {
				continue
			}
			if _, ok := e.(undef); ok {
				continue
			}
			s[i] = jsString(e)
		}
		return strings.Join(s, ",")
	case map[string]any:
		return "[object Object]"
	}
	return fmt.Sprint(v)
}

// jsNumString: Number.prototype.toString() (radix 10).
func jsNumString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		if exp[0] == '+' {
			exp = exp[1:]
			return mant + "e+" + strings.TrimLeft(exp, "0")
		}
		return mant + "e-" + strings.TrimLeft(exp[1:], "0")
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// typeErrorRead: V8's text for reading a property of undefined or null.
func typeErrorRead(of any, key string) error {
	return fmt.Errorf("Cannot read properties of %s (reading '%s')", jsString(of), key)
}

// bufferFromHex: Buffer.from(s, "hex") — pairs decoded up to the first that is not hex; a last odd
// character dropped.
func bufferFromHex(s string) []byte {
	var out []byte
	for i := 0; i+1 < len(s); i += 2 {
		b, err := hex.DecodeString(s[i : i+2])
		if err != nil {
			break
		}
		out = append(out, b[0])
	}
	if out == nil {
		out = []byte{}
	}
	return out
}

func isHex64(s string) bool {
	if len(s) != 64 || !utf8.ValidString(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
