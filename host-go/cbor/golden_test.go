package cbor

// The golden vectors host-go/fixtures/golden.ts writes from the Node host's own code (testdata/cbor):
// every encoding byte-equal, every CID equal, every tree id equal, every non-strict input refused.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const goldenDir = "../testdata/cbor"

func readGolden(t *testing.T, file string, into any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(goldenDir, file))
	if err != nil {
		t.Fatalf("%s: %v (run: node --experimental-strip-types --no-warnings host-go/fixtures/golden.ts)", file, err)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(into); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}

// fromTyped reads golden.ts's typed JSON form back into Decode's values.
func fromTyped(x any) (any, error) {
	switch v := x.(type) {
	case nil, bool, string:
		return v, nil
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			y, err := fromTyped(e)
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	case map[string]any:
		if len(v) != 1 {
			return nil, fmt.Errorf("not a typed value: %v", v)
		}
		for k, e := range v {
			switch k {
			case "int":
				b, ok := new(big.Int).SetString(e.(string), 10)
				if !ok {
					return nil, fmt.Errorf("bad int %v", e)
				}
				return bigInt(b)
			case "float":
				return e.(json.Number).Float64()
			case "bytes":
				return hex.DecodeString(e.(string))
			case "cid":
				return Parse(e.(string))
			case "map":
				out := map[string]any{}
				for mk, me := range e.(map[string]any) {
					y, err := fromTyped(me)
					if err != nil {
						return nil, err
					}
					out[mk] = y
				}
				return out, nil
			}
			return nil, fmt.Errorf("not a typed value: %v", v)
		}
	}
	return nil, fmt.Errorf("not a typed value: %T", x)
}

// same: Decode's values compared (CID and []byte apart, integers by value).
func same(a, b any) bool {
	switch x := a.(type) {
	case CID:
		y, ok := b.(CID)
		return ok && bytes.Equal(x, y)
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case *big.Int:
		y, ok := b.(*big.Int)
		return ok && x.Cmp(y) == 0
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !same(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !same(v, w) {
				return false
			}
		}
		return true
	}
	return a == b
}

type encVector struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
	Cbor  string `json:"cbor"`
	CID   string `json:"cid"`
}

func checkEncVectors(t *testing.T, file string) {
	var vs []encVector
	readGolden(t, file, &vs)
	if len(vs) == 0 {
		t.Fatalf("%s: no vectors", file)
	}
	for _, v := range vs {
		t.Run(v.Name, func(t *testing.T) {
			want, _ := hex.DecodeString(v.Cbor)
			val, err := fromTyped(v.Value)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Encode(val)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("Encode differs from the Node host's bytes\n got %x\nwant %x", head(got), head(want))
			}
			if c := OfDagCbor(want).String(); c != v.CID {
				t.Fatalf("OfDagCbor: %s, want %s", c, v.CID)
			}
			back, err := Decode(want)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if !same(back, val) {
				t.Fatalf("Decode: %#v, want %#v", back, val)
			}
			again, err := Encode(back)
			if err != nil || !bytes.Equal(again, want) {
				t.Fatalf("Encode(Decode(b)) differs: %v", err)
			}
		})
	}
}

func head(b []byte) []byte {
	if len(b) > 256 {
		return b[:256]
	}
	return b
}

func TestGoldenValues(t *testing.T)  { checkEncVectors(t, "values.json") }
func TestGoldenRecords(t *testing.T) { checkEncVectors(t, "records.json") }

func TestGoldenCIDs(t *testing.T) {
	var v struct {
		Of []struct {
			Codec string `json:"codec"`
			Input string `json:"input"`
			CID   string `json:"cid"`
		} `json:"of"`
		Parse []struct {
			Input  string `json:"input"`
			Bytes  string `json:"bytes"`
			String string `json:"string"`
		} `json:"parse"`
	}
	readGolden(t, "cids.json", &v)
	for _, x := range v.Of {
		in, _ := hex.DecodeString(x.Input)
		var c CID
		switch x.Codec {
		case "dag-cbor":
			c = OfDagCbor(in)
		case "raw":
			c = OfRaw(in)
		case "git-raw":
			c = OfGitRaw(in)
		default:
			t.Fatalf("codec %s", x.Codec)
		}
		if c.String() != x.CID {
			t.Errorf("Of %s(%s): %s, want %s", x.Codec, x.Input, c, x.CID)
		}
	}
	for _, x := range v.Parse {
		c, err := Parse(x.Input)
		if err != nil {
			t.Errorf("Parse(%s): %v", x.Input, err)
			continue
		}
		if hex.EncodeToString(c) != x.Bytes {
			t.Errorf("Parse(%s): %x, want %s", x.Input, []byte(c), x.Bytes)
		}
		if c.String() != x.String {
			t.Errorf("String(%s): %s, want %s", x.Input, c, x.String)
		}
	}
	if len(v.Of) == 0 || len(v.Parse) == 0 {
		t.Fatal("no vectors")
	}
}

type treeFile struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Data   string `json:"data"`
	Repeat int    `json:"repeat"`
	Target string `json:"target"`
}

func TestGoldenTrees(t *testing.T) {
	var vs []struct {
		Name   string     `json:"name"`
		Dir    string     `json:"dir"`
		Files  []treeFile `json:"files"`
		Ignore string     `json:"ignore"`
		CID    string     `json:"cid"`
		Commit string     `json:"commit"`
	}
	readGolden(t, "trees.json", &vs)
	for _, v := range vs {
		t.Run(v.Name, func(t *testing.T) {
			ignore := DefaultIgnore
			if v.Ignore == "app" {
				ignore = AppIgnore
			}
			var dir string
			if v.Files != nil {
				dir = t.TempDir()
				build(t, dir, v.Files)
			} else {
				dir = filepath.Join("../..", v.Dir)
				if _, err := os.Stat(dir); err != nil {
					t.Skipf("%s: absent (a worktree beside this one)", v.Dir)
				}
			}
			c, err := TreeHash(os.DirFS(dir), ".", ignore)
			if err != nil {
				t.Fatal(err)
			}
			if c.String() != v.CID {
				msg := ""
				if v.Commit != "" {
					msg = fmt.Sprintf(" (the vector was written at %s's commit %s: regenerate with golden.ts if it moved)", v.Dir, v.Commit[:8])
				}
				t.Fatalf("TreeHash: %s, want %s%s", c, v.CID, msg)
			}
		})
	}
}

func build(t *testing.T, root string, files []treeFile) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f.Path))
		if f.Kind == "dir" {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if f.Kind == "link" {
			if err := os.Symlink(f.Target, p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		data, _ := hex.DecodeString(f.Data)
		if f.Repeat > 1 {
			data = bytes.Repeat(data, f.Repeat)
		}
		mode := os.FileMode(0o644)
		if f.Kind == "exec" {
			mode = 0o755
		}
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoldenReject(t *testing.T) {
	var vs []struct {
		Name string `json:"name"`
		Cbor string `json:"cbor"`
		JS   string `json:"js"`
	}
	readGolden(t, "reject.json", &vs)
	var jsAccepts []string
	for _, v := range vs {
		b, _ := hex.DecodeString(v.Cbor)
		if x, err := Decode(b); err == nil {
			t.Errorf("%s: Decode(%x) = %#v, want an error", v.Name, b, x)
		}
		if strings.HasPrefix(v.JS, "accepts") {
			jsAccepts = append(jsAccepts, v.Name)
		}
	}
	sort.Strings(jsAccepts)
	t.Logf("refused here, accepted by @ipld/dag-cbor's decode: %s", strings.Join(jsAccepts, "; "))
}
