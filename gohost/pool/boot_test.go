package pool

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The {image} arrival's given side (plan-ka-stage5 C-2), as gohost/boot builds it: the walked git
// blobs and the boot input object, by their CIDs.

// gitBlob: b as a git blob, put in given by its CID.
func gitBlob(given map[string][]byte, b []byte) cid.Cid {
	c, obj := imagetest.Blob(b)
	given[string(c.Bytes())] = obj
	return c
}

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, its blob in given.
func walk(t testing.TB, given map[string][]byte, dir string) []any {
	t.Helper()
	var paths []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	var out []any
	for _, p := range paths {
		info, _ := os.Stat(p)
		rel, _ := filepath.Rel(dir, p)
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(given, b)})
	}
	return out
}

// bootInput: the boot input object {image, apps, identity, handle}, put in given; its CID.
func bootInput(t testing.TB, given map[string][]byte, image []any, apps map[string]any, handle string) cid.Cid {
	t.Helper()
	b := dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": handle})
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	given[string(c.Bytes())] = b
	return c
}

// Boot through the pool, on the handle's queue (Pool.Image): the default image with the chain app
// (kernel-zig/test/boot/chain) and the fixture app txstatus (kernel-zig/test/call/txstatus), first
// the entries it needs (a 200 {need}), then made; a
// view and a job work on it with its first step written by the image; a second image of the handle
// is refused (409), nothing written.
func TestBoot(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			ctx := context.Background()
			at := time.Unix(1764547200, 0)
			given := map[string][]byte{}
			img := walk(t, given, filepath.Join(root, "images", "default"))
			img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(given, []byte(`{"install": ["../chain", "../txstatus"]}`))})
			img, kern := imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
			ans, err := p.Image(ctx, "node", kern, given, bootInput(t, given, img, map[string]any{}, "node"), at)
			if err != nil {
				t.Fatal(err)
			}
			if ans.Wrote || ans.Response == nil || ans.Response.Status != 200 {
				t.Fatalf("%+v %s", ans, bodyOf(ans.Response))
			}
			if need, _ := dagcbor.Map(ans.Response.Body); need["need"] == nil {
				t.Fatalf("%v", need)
			}
			chainApp := walk(t, given, filepath.Join(root, "kernel-zig", "test", "boot", "chain"))
			app := walk(t, given, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
			in := bootInput(t, given, img, map[string]any{"../chain": chainApp, "../txstatus": app}, "node")
			ans, err = p.Image(ctx, "node", kern, given, in, at)
			if err != nil || !ans.Wrote {
				t.Fatalf("%+v %s %v", ans, bodyOf(ans.Response), err)
			}
			onView(t, p, "node", func(v store.View) {
				routes, err := store.LatestUnder(v, "kernel/route/")
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, f := range routes {
					found = found || readMap(t, v, f.Record)["path"] == "/txstatus/submit"
				}
				if !found {
					t.Errorf("no /txstatus/submit row: %v", routes)
				}
			})
			if err := p.Job(ctx, "node", func(w *Writer) error {
				if got := processedOf(t, w.st); got != 1 {
					t.Errorf("processed %d", got)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			keys := dump(t, s, "node")
			again, err := p.Image(ctx, "node", kern, given, in, at)
			if err != nil || again.Wrote || again.Response == nil || again.Response.Status != 409 {
				t.Fatalf("a second image: %+v %s %v", again, bodyOf(again.Response), err)
			}
			if dump(t, s, "node") != keys {
				t.Fatal("a second image wrote")
			}
		})
	})
}
