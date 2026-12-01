package images

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"path/filepath"
	"testing"
)

// JS's text as the loader uses it: Number → String, JSON.parse → JSON.stringify (compact, indent 2), UTF-8 decoding.
func TestTextVectors(t *testing.T) {
	var v struct {
		Numbers []struct{ Bits, Text string }
		JSON    []struct{ Text, Compact, Indent string }
		UTF8    []struct{ Hex, Buffer, Decoder string }
	}
	if !readVec(t, filepath.Join(vecDir, "text.json"), &v) {
		t.Fatal("no text.json")
	}
	for _, n := range v.Numbers {
		b := mustHex(t, n.Bits)
		f := math.Float64frombits(binary.LittleEndian.Uint64(b))
		if got := jsNumber(f); got != n.Text {
			t.Errorf("%v: %q, want %q", f, got, n.Text)
		}
	}
	for _, j := range v.JSON {
		x := mustParse(t, j.Text)
		if got := stringify(x, ""); got != j.Compact {
			t.Errorf("compact %s:\n got %s\nwant %s", j.Text, got, j.Compact)
		}
		if got := stringify(x, "  "); got != j.Indent {
			t.Errorf("indent %s:\n got %s\nwant %s", j.Text, got, j.Indent)
		}
	}
	for _, u := range v.UTF8 {
		b, _ := hex.DecodeString(u.Hex)
		if got := decodeUTF8(b, false); got != u.Buffer {
			t.Errorf("buffer %s: %q, want %q", u.Hex, got, u.Buffer)
		}
		if got := decodeUTF8(b, true); got != u.Decoder {
			t.Errorf("decoder %s: %q, want %q", u.Hex, got, u.Decoder)
		}
	}
	t.Logf("%d numbers, %d JSON texts, %d byte strings", len(v.Numbers), len(v.JSON), len(v.UTF8))
}
