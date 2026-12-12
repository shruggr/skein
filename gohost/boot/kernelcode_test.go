package boot

import (
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
)

// folderSums: every regular file under dir, by path relative to dir, as its sha256.
func folderSums(t testing.TB, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = sha256.Sum256(b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// plan-ka-kernelcode 6.3 2: an image with no kernel gets the host's. A folder with no etc/kernel.wasm
// made through the Maker (Config.Kernel: the shipped kernel): the Maker adds the shipped kernel as
// etc/kernel.wasm; the instance's first step (tick 1) states kernel/head/kernel/app — its record's
// programs.kernel → a program whose code.wasm is RawCID(shipped) — and then kernel/code → {code:
// RawCID(shipped)}; the block is in the set; the app list names `kernel`; the folder on disk is not
// written (every file's bytes as before, no etc/kernel.wasm).
func TestImageWithNoKernelGetsTheHosts(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			m, p, _ := newMaker(t, e, s)
			dir := image(t, filepath.Join(t.TempDir(), "img"))
			before := folderSums(t, dir)
			if _, has := before[filepath.Join("etc", "kernel.wasm")]; has {
				t.Fatal("the folder carries a kernel")
			}
			in, err := m.Create(bg, "k", dir)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(in.Apps, ",") != "kernel" {
				t.Fatalf("apps: %v", in.Apps)
			}
			k := kernelwasm.Bytes()
			h, _ := mh.Sum(k, mh.SHA2_256, -1)
			code := cid.NewCidV1(cid.Raw, h)
			if err := p.View(bg, "k", func(v store.View) error {
				head, found, err := store.Latest(v, "kernel/head/kernel/app")
				if err != nil || !found {
					t.Fatalf("kernel/head/kernel/app: %v %v", found, err)
				}
				cf, found, err := store.Latest(v, "kernel/code")
				if err != nil || !found {
					t.Fatalf("kernel/code: %v %v", found, err)
				}
				if head.Tick != 1 || cf.Tick != 1 || cf.I != head.I+1 {
					t.Fatalf("not the first step's: head %+v, code %+v", head, cf)
				}
				if c, _ := getMap(t, v, cf.Record)["code"].(cid.Cid); !c.Equals(code) {
					t.Fatalf("kernel/code names %s, want %s", c, code)
				}
				pc, _ := getMap(t, v, head.Record)["programs"].(map[string]any)["kernel"].(cid.Cid)
				w, _ := getMap(t, v, pc)["code"].(map[string]any)["wasm"].(cid.Cid)
				if !w.Equals(code) {
					t.Fatalf("the kernel app's program names %s, want %s", w, code)
				}
				b, ok, err := v.Get(code.Bytes())
				if err != nil || !ok || string(b) != string(k) {
					t.Fatalf("the kernel's block: %v %v", ok, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			after := folderSums(t, dir)
			if len(after) != len(before) {
				t.Fatalf("the folder's files: %d, before %d", len(after), len(before))
			}
			for p, s := range before {
				if after[p] != s {
					t.Fatalf("%s was written", p)
				}
			}
		})
	})
}
