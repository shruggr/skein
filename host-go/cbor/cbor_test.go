package cbor

import (
	"bytes"
	"encoding/hex"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

// Go's own types encode as the generic values do.
func TestEncodeGoTypes(t *testing.T) {
	c := OfDagCbor([]byte{0xa0})
	cases := []struct {
		name string
		in   any
		want any // the same value in Decode's form
	}{
		{"typed map of lists", map[string][]string{"root": {"02aa", "03bb"}, "a": nil}, map[string]any{"root": []any{"02aa", "03bb"}, "a": []any{}}},
		{"int kinds", []any{int8(-3), int16(300), int32(-70000), uint8(7), uint16(65535), uint32(1 << 31), uint(5), int(-1)}, []any{int64(-3), int64(300), int64(-70000), int64(7), int64(65535), int64(1 << 31), int64(5), int64(-1)}},
		{"uint64 max", uint64(math.MaxUint64), uint64(math.MaxUint64)},
		{"float32 written 64-bit", float32(1.5), float64(1.5)},
		{"nil bytes are empty", []byte(nil), []byte{}},
		{"byte array", [3]byte{1, 2, 3}, []byte{1, 2, 3}},
		{"pointer", func() *string { s := "p"; return &s }(), "p"},
		{"nil pointer", (*int)(nil), nil},
		{"cid in a list", []CID{c}, []any{c}},
		{"big", big.NewInt(-5), int64(-5)},
		{"big below int64", new(big.Int).Sub(big.NewInt(math.MinInt64), big.NewInt(1)), new(big.Int).Sub(big.NewInt(math.MinInt64), big.NewInt(1))},
	}
	for _, x := range cases {
		got, err := Encode(x.in)
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		want, err := Encode(x.want)
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: %x, want %x", x.name, got, want)
		}
		back, err := Decode(got)
		if err != nil {
			t.Fatalf("%s: Decode: %v", x.name, err)
		}
		if !same(back, x.want) {
			t.Errorf("%s: Decode %#v, want %#v", x.name, back, x.want)
		}
	}
}

func TestEncodeRefuses(t *testing.T) {
	for name, v := range map[string]any{
		"NaN":              math.NaN(),
		"infinity":         math.Inf(-1),
		"int map key":      map[int]string{1: "a"},
		"bad utf-8":        "\xc3\x28",
		"bad utf-8 key":    map[string]int{"\xff": 1},
		"struct":           struct{ A int }{1},
		"a cid that isn't": CID{1, 2, 3},
		"big beyond":       new(big.Int).Lsh(big.NewInt(1), 64),
		"func":             func() {},
	} {
		if b, err := Encode(v); err == nil {
			t.Errorf("%s: encoded as %x, want an error", name, b)
		}
	}
}

func TestKnownBytes(t *testing.T) {
	for _, x := range []struct {
		v    any
		want string
	}{
		{map[string]any{"b": 1, "a": 2, "aa": 3}, "a3616102616201626161" + "03"},
		{int64(-1), "20"},
		{uint64(1 << 32), "1b0000000100000000"},
		{1.0, "fb3ff0000000000000"},
		{[]any{}, "80"},
		{nil, "f6"},
	} {
		got, err := Encode(x.v)
		if err != nil || hex.EncodeToString(got) != x.want {
			t.Errorf("Encode(%#v) = %x, %v; want %s", x.v, got, err, x.want)
		}
	}
}

func TestDecodeCID(t *testing.T) {
	c := OfRaw([]byte("x"))
	b, err := Encode(map[string]any{"l": c})
	if err != nil {
		t.Fatal(err)
	}
	v, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := v.(map[string]any)["l"].(CID)
	if !ok || !bytes.Equal(got, c) {
		t.Fatalf("Decode: %#v", v)
	}
	if got.String() != c.String() || c.String()[0] != 'b' {
		t.Fatalf("String: %s", got)
	}
	if s := (CID{1, 2}).String(); s != "<not a cid: 0102>" {
		t.Fatalf("String of no CID: %s", s)
	}
	if _, err := Parse("not a cid"); err == nil {
		t.Fatal("Parse accepted junk")
	}
}

// A tree from an fs.FS without symlinks or execute bits (embed.FS's kind): the same id as the same
// files on disk with mode 644 (the golden images/default vector).
func TestTreeHashMapFS(t *testing.T) {
	m := fstest.MapFS{}
	root := "../../images/default"
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		m["img/"+filepath.ToSlash(rel)] = &fstest.MapFile{Data: b, Mode: 0o444}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fromMap, err := TreeHash(m, "img")
	if err != nil {
		t.Fatal(err)
	}
	fromDisk, err := TreeHash(os.DirFS(root), ".")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(fromMap, fromDisk) {
		t.Fatalf("MapFS %s, disk %s", fromMap, fromDisk)
	}
	empty, err := TreeHash(fstest.MapFS{"e": &fstest.MapFile{Mode: 0o755 | os.ModeDir}}, "e")
	if err != nil {
		t.Fatal(err)
	}
	// git's empty tree: 4b825dc642cb6eb9a060e54bf8d69288fbee4904.
	if hex.EncodeToString(empty[4:]) != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Fatalf("empty tree %x", []byte(empty))
	}
	if _, err := TreeHash(m, "nope"); err == nil {
		t.Fatal("no error for a missing root")
	}
}
