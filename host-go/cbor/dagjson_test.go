package cbor

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// EncodeDagJSON against @ipld/dag-json over Node-decoded DAG-CBOR (fixtures/dagjson-vectors.ts).
func TestDagJSON(t *testing.T) {
	b, err := os.ReadFile("../testdata/cbor/dagjson.json")
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings host-go/fixtures/dagjson-vectors.ts)", err)
	}
	var cases []struct{ Name, Cbor, JSON, Decoded string }
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		raw, _ := hex.DecodeString(c.Cbor)
		want, _ := hex.DecodeString(c.JSON)
		v, err := Decode(raw)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		got, err := EncodeDagJSON(v)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v\n Go   %s\n Node %s", c.Name, err, got, want)
		}
	}
	t.Logf("%d DAG-JSON texts byte-equal", len(cases))
	for f, s := range map[float64]string{1e21: "1e+21", 1e-7: "1e-7", 123e-20: "1.23e-18", 0.000001: "0.000001", 1.5: "1.5", 100: "100", 1e20: "100000000000000000000"} {
		if got := JSNumber(f); got != s {
			t.Errorf("JSNumber(%v) = %s, want %s", f, got, s)
		}
	}
}
