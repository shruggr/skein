package broadcast

// The pure parts against the Node host's (fixtures/arc-vectors.ts → testdata/broadcast/*.json).

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
)

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile("../testdata/broadcast/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestArcadeBodyVectors(t *testing.T) {
	var cases []struct {
		Name, Body string
		Result     struct {
			Txid, Bytes, Why string
			Mined            bool
		}
	}
	load(t, "bodies.json", &cases)
	for _, c := range cases {
		got := ArcadeBody(unhex(t, c.Body))
		if got.Txid != c.Result.Txid || hex.EncodeToString(got.Bytes) != c.Result.Bytes || got.Why != c.Result.Why || got.Mined != c.Result.Mined {
			t.Errorf("%s: got %+v (bytes %d), want %+v", c.Name, Body{Txid: got.Txid, Why: got.Why, Mined: got.Mined}, len(got.Bytes), c.Result)
		}
	}
	if len(cases) < 16 {
		t.Fatalf("%d cases", len(cases))
	}
}

func TestAnswerOfVectors(t *testing.T) {
	var cases []struct {
		HTTP   int
		JSON   string
		Result json.RawMessage
	}
	load(t, "answers.json", &cases)
	for _, c := range cases {
		v, err := parseJSON([]byte(c.JSON))
		if err != nil {
			t.Fatal(err)
		}
		got := AnswerOf(c.HTTP, v.(map[string]any))
		w, _ := parseJSON(c.Result)
		want := w.(map[string]any)
		if got.Class != want["class"] || got.Why != want["why"] {
			t.Errorf("%d %s: got %q %q, want %v %v", c.HTTP, c.JSON, got.Class, got.Why, want["class"], want["why"])
		}
		ws, _ := want["status"].(map[string]any)
		if (got.Status == nil) != (ws == nil) || (ws != nil && !reflect.DeepEqual(got.Status, ws)) {
			t.Errorf("%d %s: status %v, want %v", c.HTTP, c.JSON, got.Status, ws)
		}
	}
	if len(cases) < 80 {
		t.Fatalf("%d cases", len(cases))
	}
}

func encHex(t *testing.T, v any) string {
	t.Helper()
	b, err := cbor.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestStatusOfVectors(t *testing.T) {
	var cases []struct {
		JSON   string
		Result string
		Proof  *string
		Body   string
	}
	load(t, "statuses.json", &cases)
	for _, c := range cases {
		v, err := parseJSON([]byte(c.JSON))
		if err != nil {
			t.Fatal(err)
		}
		ev, why := StatusOf(v)
		if c.Body == "" {
			if why != c.Result {
				t.Errorf("%s: %q, want %q", c.JSON, why, c.Result)
			}
			continue
		}
		if why != "" {
			t.Errorf("%s: refused %q", c.JSON, why)
			continue
		}
		if got := encHex(t, ev); got != c.Result {
			t.Errorf("%s: record\n %s\nwant\n %s", c.JSON, got, c.Result)
		}
		p := ProofOf(ev)
		if (p == nil) != (c.Proof == nil) || (p != nil && encHex(t, p) != *c.Proof) {
			t.Errorf("%s: proof %v, want %v", c.JSON, p, c.Proof)
		}
		if got := encHex(t, StatusBodyOf(ev)); got != c.Body {
			t.Errorf("%s: body %s, want %s", c.JSON, got, c.Body)
		}
	}
}

func TestTxCIDAndCodes(t *testing.T) {
	var cids []struct{ Txid, CID string }
	load(t, "txcids.json", &cids)
	for _, c := range cids {
		if got := TxCID(c.Txid).String(); got != c.CID {
			t.Errorf("%s: %s, want %s", c.Txid, got, c.CID)
		}
	}
	var codes map[string]struct{ Intake, Stream, What string }
	load(t, "codes.json", &codes)
	if len(codes) != len(ARCCodes) {
		t.Fatalf("%d codes, want %d", len(ARCCodes), len(codes))
	}
	for k, c := range codes {
		var n int
		_ = json.Unmarshal([]byte(k), &n)
		if g := ARCCodes[n]; g != (Code{c.Intake, c.Stream, c.What}) {
			t.Errorf("%d: %+v, want %+v", n, g, c)
		}
	}
}
