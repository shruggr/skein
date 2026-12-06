package pool

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// The files skein_boot reads, as H1's TestBoot puts them (kernel/helpers_test.go).

func gitBlob(t testing.TB, src store.Store, b []byte) cid.Cid {
	t.Helper()
	obj := append([]byte(fmt.Sprintf("blob %d\x00", len(b))), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	c := cid.NewCidV1(cid.GitRaw, h)
	if err := src.Put(c.Bytes(), obj); err != nil {
		t.Fatal(err)
	}
	return c
}

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, put into src.
func walk(t testing.TB, src store.Store, dir string) []any {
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
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(t, src, b)})
	}
	return out
}

func bootArgs(image []any, apps map[string]any, handle string) []byte {
	return dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": handle, "domain": "localhost", "network": "regtest", "time": []any{1764547200, 0}})
}

// Boot through the pool, on the handle's queue: the default image with the fixture app txstatus
// (kernel-zig/test/call/txstatus), first the entry it needs, then made; a view and a job work on it
// with no Recover; a second boot of the handle is refused.
func TestBoot(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			src, _ := s.Writer("boot/1")
			img := walk(t, src, filepath.Join(root, "images", "default"))
			img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(t, src, []byte(`{"install": ["../txstatus"]}`))})
			ans, err := p.Boot(context.Background(), "node", src, bootArgs(img, map[string]any{}, "node"))
			if err != nil {
				t.Fatal(err)
			}
			if need, _ := dagcbor.Map(ans); need["need"] == nil {
				t.Fatalf("%v", need)
			}
			app := walk(t, src, filepath.Join(root, "kernel-zig", "test", "call", "txstatus"))
			args := bootArgs(img, map[string]any{"../txstatus": app}, "node")
			ans, err = p.Boot(context.Background(), "node", src, args)
			if err != nil {
				t.Fatal(err)
			}
			made, _ := dagcbor.Map(ans)
			if _, ok := made["entry"]; !ok {
				t.Fatalf("%v", made)
			}
			if err := p.View(context.Background(), "node", func(c *Call) error {
				found := false
				for _, r := range asMap(t, ok(t)(c.Op("routes", nil)))["rows"].([]any) {
					found = found || asMap(t, r)["path"] == "/txstatus/submit"
				}
				if !found {
					t.Error("no /txstatus/submit row")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := p.Job(context.Background(), "node", func(w *Writer) error {
				if st := asMap(t, ok(t)(w.Op("state", nil))); st["cursor"] != int64(1) {
					t.Errorf("%v", st)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var ref *kernel.Refusal
			if _, err := p.Boot(context.Background(), "node", src, args); !errors.As(err, &ref) || ref.Text != "dst not empty: it has a log" {
				t.Fatal(err)
			}
		})
	})
}
