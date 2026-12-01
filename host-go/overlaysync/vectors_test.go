package overlaysync

// The pure parts against the Node host (host-go/fixtures/sync-vectors.ts): @bsv/sdk's MerklePath as
// sync uses it (merkle.json), chainHeader/chainHolds over the kept homes (chain.json), the proof record,
// String() and Number#toString, the frames, the 200-unit slice (misc.json).

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/store"
)

type mpVector struct {
	Hex         string                               `json:"hex"`
	Error       *string                              `json:"error"`
	BlockHeight uint64                               `json:"blockHeight"`
	Binary      string                               `json:"binary"`
	Roots       []struct{ Txid, Root, Error string } `json:"roots"`
	Root        string                               `json:"root"`
	RootError   string                               `json:"rootError"`
	Extracts    []struct{ Txid, Hex, Error string }  `json:"extracts"`
	Cuts        []struct{ Txid, Hex, Error string }  `json:"cuts"` // sync.ts cutPath (build-syncfix)
}

func TestMerklePathEqualsNode(t *testing.T) {
	var vs []mpVector
	if err := json.Unmarshal(testdata(t, "merkle.json"), &vs); err != nil {
		t.Fatal(err)
	}
	refused, extracts, cuts := 0, 0, 0
	for i, v := range vs {
		mp, err := bumpFromHex(v.Hex)
		if v.Error != nil {
			refused++
			if err == nil || err.Error() != *v.Error {
				t.Fatalf("case %d %s: refusal %v, Node %q", i, v.Hex, err, *v.Error)
			}
			continue
		}
		if err != nil {
			t.Fatalf("case %d %s: %v, Node took it", i, v.Hex, err)
		}
		if mp.BlockHeight != v.BlockHeight || hex.EncodeToString(mp.toBinary()) != v.Binary {
			t.Fatalf("case %d: height %d binary %x, Node %d %s", i, mp.BlockHeight, mp.toBinary(), v.BlockHeight, v.Binary)
		}
		for _, r := range v.Roots {
			root, err := mp.computeRoot(r.Txid, true)
			if got := errText(err); got != r.Error || root != r.Root {
				t.Fatalf("case %d root of %s: %q %q, Node %q %q", i, r.Txid, root, got, r.Root, r.Error)
			}
		}
		root, err := mp.computeRoot("", false)
		if root != v.Root || errText(err) != v.RootError {
			t.Fatalf("case %d computeRoot(): %q %v, Node %q %q", i, root, err, v.Root, v.RootError)
		}
		for _, x := range v.Extracts {
			extracts++
			cut, err := mp.extract([]string{x.Txid})
			got := ""
			if err == nil {
				got = hex.EncodeToString(cut.toBinary())
			}
			if got != x.Hex || errText(err) != x.Error {
				t.Fatalf("case %d extract %s: %q %v, Node %q %q", i, x.Txid, got, err, x.Hex, x.Error)
			}
		}
		if len(v.Cuts) != len(v.Extracts) {
			t.Fatalf("case %d: %d cuts, %d extracts", i, len(v.Cuts), len(v.Extracts))
		}
		for _, x := range v.Cuts {
			cuts++
			cut, err := mp.cut(x.Txid)
			got := ""
			if err == nil {
				got = hex.EncodeToString(cut.toBinary())
			}
			if got != x.Hex || errText(err) != x.Error {
				t.Fatalf("case %d cut %s: %q %v, Node %q %q", i, x.Txid, got, err, x.Hex, x.Error)
			}
		}
	}
	t.Logf("%d BUMPs (%d refused), %d extracts, %d cuts: equal", len(vs), refused, extracts, cuts)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type chainVector struct {
	Home, Set string
	Headers   []struct {
		Height uint32
		Result *Header
	}
	Holds []struct {
		Txid   string
		Result bool
	}
}

func TestChainReadsEqualNode(t *testing.T) {
	var vs []chainVector
	if err := json.Unmarshal(testdata(t, "chain.json"), &vs); err != nil {
		t.Fatal(err)
	}
	if len(vs) == 0 {
		t.Fatal("no chain vectors")
	}
	found := 0
	for _, v := range vs {
		eng, err := store.Open("sqlite:" + unpackStore(t, filepath.Join("..", "testdata", "store", v.Home)))
		if err != nil {
			t.Fatal(err)
		}
		set, err := eng.Set(v.Set, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range v.Headers {
			got, ok, err := ChainHeader(set, h.Height)
			if err != nil {
				t.Fatal(err)
			}
			if (h.Result == nil) == ok || (ok && got != *h.Result) {
				t.Fatalf("%s/%s header %d: %v %v, Node %v", v.Home, v.Set, h.Height, got, ok, h.Result)
			}
			if ok {
				found++
			}
		}
		for _, x := range v.Holds {
			got, err := ChainHolds(set, x.Txid)
			if err != nil || got != x.Result {
				t.Fatalf("%s/%s holds %s: %v %v, Node %v", v.Home, v.Set, x.Txid, got, err, x.Result)
			}
		}
		eng.Close()
	}
	if found == 0 {
		t.Fatal("no header found in any home")
	}
}

// unpackStore: the home's store.sqlite (or store.sqlite.gz unpacked) copied into a temporary directory.
func unpackStore(t *testing.T, dir string) string {
	dst := filepath.Join(t.TempDir(), "store.sqlite")
	var r io.Reader
	f, err := os.Open(filepath.Join(dir, "store.sqlite"))
	if err != nil {
		if f, err = os.Open(filepath.Join(dir, "store.sqlite.gz")); err != nil {
			t.Fatal(err)
		}
		if r, err = gzip.NewReader(f); err != nil {
			t.Fatal(err)
		}
	} else {
		r = f
	}
	defer f.Close()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, r); err != nil {
		t.Fatal(err)
	}
	out.Close()
	return dst
}

func TestMiscEqualsNode(t *testing.T) {
	var m struct {
		Proofs     []struct{ Txid, Path, Record string }
		NumStrings []struct{ N, S string }
		Strings    []struct{ Cbor, S string }
		Frames     []struct{ Frame string }
		Slices     []struct{ Text, Slice string }
		U32        []struct{ V, Out, Error string }
	}
	if err := json.Unmarshal(testdata(t, "misc.json"), &m); err != nil {
		t.Fatal(err)
	}
	for _, p := range m.Proofs {
		path, _ := hex.DecodeString(p.Path)
		b, err := cbor.Encode(ProofRecord(p.Txid, path))
		if err != nil || hex.EncodeToString(b) != p.Record {
			t.Fatalf("proof record %s: %x %v, Node %s", p.Txid, b, err, p.Record)
		}
	}
	for _, n := range m.NumStrings {
		b, _ := hex.DecodeString(n.N)
		v, err := cbor.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsString(v); got != n.S {
			t.Fatalf("String(%s): %q, Node %q", n.N, got, n.S)
		}
	}
	for _, s := range m.Strings {
		b, _ := hex.DecodeString(s.Cbor)
		v, err := cbor.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		if got := jsString(v); got != s.S {
			t.Fatalf("String(%s): %q, Node %q", s.Cbor, got, s.S)
		}
	}
	for _, f := range m.Frames {
		want, _ := hex.DecodeString(f.Frame)
		got := rebuild(t, want)
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %x, Node %x", got, want)
		}
	}
	for _, u := range m.U32 {
		b, _ := hex.DecodeString(u.V)
		v, err := cbor.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		n, err := uint32Of(v)
		out := ""
		if err == nil {
			out = fmt.Sprintf("%08x", n)
		}
		if out != u.Out || errText(err) != u.Error {
			t.Fatalf("writeUInt32BE(%s): %q %v, Node %q %q", u.V, out, err, u.Out, u.Error)
		}
	}
	for _, s := range m.Slices {
		if got := jsSlice(s.Text, 200); got != s.Slice {
			t.Fatalf("slice of %q: %q, Node %q", s.Text, got, s.Slice)
		}
	}
}

// rebuild: a request frame decoded, then made again by this package's encoders.
func rebuild(t *testing.T, frame []byte) []byte {
	t.Helper()
	v, err := cbor.Decode(frame)
	if err != nil {
		t.Fatal(err)
	}
	topic, _ := prop(v, "topic").(string)
	var out []byte
	switch prop(v, "kind") {
	case "locator":
		l, _ := prop(v, "locator").([]any)
		out, err = locatorFrame(topic, l)
	case "admitted":
		from, _ := jsNumber(prop(v, "fromHeight"))
		to, _ := jsNumber(prop(v, "toHeight"))
		out, err = admittedFrame(topic, from, to)
	case "tx":
		out, err = txFrame(topic, prop(v, "txid").(string))
	case "tail":
		out, err = tailFrame(topic)
	default:
		t.Fatalf("frame kind %v", prop(v, "kind"))
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The router's `header`/`holdsTx` through Options.Read (router.ts:390-402): no set → nothing; a set →
// ChainHeader / ChainHolds; a height as writeUInt32BE takes it.
func TestChainReadsThroughRead(t *testing.T) {
	var vs []chainVector
	if err := json.Unmarshal(testdata(t, "chain.json"), &vs); err != nil {
		t.Fatal(err)
	}
	v := vs[0]
	eng, err := store.Open("sqlite:" + unpackStore(t, filepath.Join("..", "testdata", "store", v.Home)))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	none := New(Options{})
	if h, err := none.header("x", int64(1)); h != nil || err != nil {
		t.Fatal(h, err)
	}
	absent := New(Options{Read: func(string) (Getter, error) { return nil, nil }})
	if ok, err := absent.holdsTx("x", "00"); ok || err != nil {
		t.Fatal(ok, err)
	}
	s := New(Options{Read: func(h string) (Getter, error) { return eng.Set(h, true) }})
	for _, h := range v.Headers {
		got, err := s.header(v.Set, float64(h.Height))
		if err != nil || (got == nil) != (h.Result == nil) || (got != nil && *got != *h.Result) {
			t.Fatalf("header %d: %v %v, Node %v", h.Height, got, err, h.Result)
		}
	}
	for _, x := range v.Holds {
		if got, err := s.holdsTx(v.Set, x.Txid); err != nil || got != x.Result {
			t.Fatalf("holds %s: %v %v", x.Txid, got, err)
		}
	}
	if _, err := s.header(v.Set, float64(-1)); err == nil {
		t.Fatal("a negative height taken")
	}
	if _, err := s.holdsTx(v.Set, int64(5)); err == nil || !strings.Contains(err.Error(), "Received type number (5)") {
		t.Fatal(err)
	}
}
