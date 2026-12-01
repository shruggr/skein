package dagcbor

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

func h(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	sum, _ := mh.Sum([]byte("x"), mh.SHA2_256, -1)
	c := cid.NewCidV1(cid.Raw, sum)
	v := map[string]any{"op": "check", "v": map[string]any{"bb": int64(-1), "a": []byte{1}, "c": c, "n": nil, "t": true, "f": 1.5, "l": []any{"x", uint64(1) << 63}}}
	b, err := Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := Encode(got)
	if !bytes.Equal(again, b) {
		t.Fatal("round trip")
	}
	m := got.(map[string]any)["v"].(map[string]any)
	if !m["c"].(cid.Cid).Equals(c) || m["bb"] != int64(-1) {
		t.Fatalf("%#v", m)
	}
	// keys length-first: "v" before "op"
	if b[1] != 0x61 || b[2] != 'v' {
		t.Fatalf("key order % x", b[:4])
	}
	fs, err := Fields(b)
	if err != nil || len(fs) != 2 || string(fs["op"]) != string(MustEncode("check")) {
		t.Fatalf("%v %v", fs, err)
	}
	// Raw embeds as is
	r, _ := Encode(map[string]any{"ready": Raw(fs["v"])})
	if dv, err := Decode(r); err != nil || len(dv.(map[string]any)["ready"].(map[string]any)) != 7 {
		t.Fatal(err)
	}
	big1 := new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 64))
	if b, err := Encode(big1); err != nil || !bytes.Equal(b, h("3bffffffffffffffff")) {
		t.Fatalf("%x %v", b, err)
	}
}

func TestRefused(t *testing.T) {
	cases := map[string]string{
		"unsorted keys":        "a2616201616101",   // {"b":1,"a":1}
		"length-first order":   "a262616101616202", // {"ab":1,"b":2}: "b" must come first
		"duplicate key":        "a2616101616102",
		"non-shortest integer": "1817", // 23 in two bytes
		"16-bit float":         "f93c00",
		"32-bit float":         "fa3fc00000",
		"NaN":                  "fb7ff8000000000000",
		"indefinite array":     "9f01ff",
		"indefinite map":       "bf616101ff",
		"tag 2 (bignum)":       "c249010000000000000000",
		"tag 1":                "c11a514b67b0",
		"tag 42 without 0x00":  "d82a420155",
		"tag 42 bad CID":       "d82a4400ffffff",
		"trailing bytes":       "0101",
		"invalid UTF-8":        "6180",
		"undefined":            "f7",
		"simple value 16":      "f0",
		"byte-string map key":  "a1416101",
	}
	for name, x := range cases {
		if v, err := Decode(h(x)); err == nil {
			t.Errorf("%s: accepted as %#v", name, v)
		}
	}
	for name, v := range map[string]any{"NaN": func() float64 { z := 0.0; return z / z }(), "int key": map[int]any{1: 1}, "bad text": string([]byte{0xff}), "a func": func() {}} {
		if _, err := Encode(v); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
}
