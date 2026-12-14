package boot

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// plan-ka-stage5 7.2-8 (C-2, worked case 2.4): the boot writes only what the image builder's plan
// names. The image (a temp folder through Maker.Make) holds a file under node_modules/ — the walk
// hands its blob to the kernel with the others, the install rules drop it — and installs ../chain
// and ../txstatus, entries outside the image. So:
//   - the first {image} answers 200 {need: ["../chain", "../txstatus"]} and writes nothing (the call
//     made here as the Maker makes it, before the Make); the Maker walks the entries and calls again; that call
//     writes the instance: exactly ONE write for the whole Make (a batch commit of the set), three
//     writers of it in the Make (Made's and the two {image} jobs);
//   - after it the ignored file's blob is not in the store, every blob the kept files name is, and
//     the boot input object is not (it is never put);
//   - a third {image}, with the made call's given side and input exactly, answers 409 ERR_MADE and
//     writes nothing (no batch commit, no put, no save, the set's keys unchanged).
func TestBootWritesOnlyThePlan(t *testing.T) {
	const ignoredPath, ignoredText = "node_modules/x/big.js", "handed to the kernel, dropped by its install rules"
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, base store.Engine) {
			s := newSpy(base)
			m, p, k := newMaker(t, e, s)
			l := newLayout(t, "")
			write(t, filepath.Join(l.ts, filepath.FromSlash(ignoredPath)), ignoredText)
			write(t, filepath.Join(l.ts, "README"), "kept")
			im, err := Folder(l.ts)
			if err != nil {
				t.Fatal(err)
			}
			// The Maker's calls' given sides and inputs, built as it builds them (boot): the first
			// with no apps, the made call with the entry the need names.
			src := newSource()
			files, err := src.walk(im, im.Root)
			if err != nil {
				t.Fatal(err)
			}
			files, kern, err := m.withKernel(src, files)
			if err != nil {
				t.Fatal(err)
			}
			id, err := k.Identity(tsHandle)
			if err != nil {
				t.Fatal(err)
			}
			input := map[string]any{"image": files, "apps": map[string]any{}, "identity": id, "handle": tsHandle}
			first, firstIn, err := src.given(input)
			if err != nil {
				t.Fatal(err)
			}
			app, err := src.walk(im, im.entry("../txstatus"))
			if err != nil {
				t.Fatal(err)
			}
			chainApp, err := src.walk(im, im.entry("../chain"))
			if err != nil {
				t.Fatal(err)
			}
			input["apps"] = map[string]any{"../chain": chainApp, "../txstatus": app}
			given, made, err := src.given(input)
			if err != nil {
				t.Fatal(err)
			}

			// The first call, as the Maker makes it: 200 {need}, nothing written.
			low := s.Low()
			out, err := p.Image(bg, tsHandle, kern, first, firstIn, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if need, err := needOf(out.Response); out.Wrote || err != nil || len(need) != 2 || need[0] != "../chain" || need[1] != "../txstatus" {
				t.Fatalf("the first {image}: %+v (response %+v): need %v %v", out, out.Response, need, err)
			}
			if s.count(s.commits, tsHandle) != 0 || s.count(s.puts, tsHandle) != 0 || s.Low() != low {
				t.Fatal("the need call wrote")
			}
			writers := s.count(s.writers, tsHandle)

			in, err := m.Make(bg, tsHandle, im, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(in.Apps, ",") != "chain,kernel,txstatus" {
				t.Fatalf("%+v", in)
			}
			if n := s.count(s.commits, tsHandle); n != 1 {
				t.Fatalf("%d writes for the Make, want 1 (its need call writes nothing)", n)
			}
			if n := s.count(s.writers, tsHandle) - writers; n != 3 {
				t.Fatalf("%d writers in the Make, want Made's and two {image} jobs (the need, then the made call)", n)
			}

			v, err := s.View(tsHandle)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			held := func(c cid.Cid) bool {
				b, ok, err := v.Get(c.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				if ok && string(b) != string(given[string(c.Bytes())]) {
					t.Fatalf("%s: the store holds other bytes than the walked blob", c)
				}
				return ok
			}
			sawIgnored := false
			for _, l := range [][]any{files, app} {
				for _, f := range l {
					fm := f.(map[string]any)
					c := fm["blob"].(cid.Cid)
					if fm["path"] == ignoredPath {
						sawIgnored = true
						if held(c) {
							t.Fatalf("the ignored %s's blob %s is in the store", ignoredPath, c)
						}
						continue
					}
					if !held(c) {
						t.Fatalf("the kept %s's blob %s is not in the store", fm["path"], c)
					}
				}
			}
			if !sawIgnored {
				t.Fatalf("the walk did not hand %s", ignoredPath)
			}
			if held(made) || held(firstIn) {
				t.Fatal("the boot input object is in the store")
			}

			// A third {image}: 409 ERR_MADE, nothing written.
			commits, puts, keys := s.count(s.commits, tsHandle), s.count(s.puts, tsHandle), dumpSet(t, s, tsHandle)
			low = s.Low()
			out, err = p.Image(bg, tsHandle, kern, given, made, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var body struct{ Status, Code string }
			if out.Wrote || out.Response == nil || out.Response.Status != 409 || json.Unmarshal(out.Response.Body, &body) != nil || body.Code != "ERR_MADE" {
				t.Fatalf("{image} on a made instance: %+v (response %+v), want 409 ERR_MADE", out, out.Response)
			}
			if s.count(s.commits, tsHandle) != commits || s.count(s.puts, tsHandle) != puts || s.Low() != low || dumpSet(t, s, tsHandle) != keys {
				t.Fatal("{image} on a made instance wrote")
			}
		})
	})
}

// dumpSet: every key of set h with its value, as text (a dump to compare).
func dumpSet(t testing.TB, s store.Engine, h string) string {
	t.Helper()
	v, err := s.View(h)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	rows, err := v.Keys(nil, nil, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatalf("%s: an empty set", h)
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%x=%x\n", r.Key, r.Value)
	}
	return b.String()
}
