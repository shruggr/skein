package boot

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

var bg = context.Background()

func refusal(t testing.TB, err error) string {
	t.Helper()
	var ref *kernel.Refusal
	if !errors.As(err, &ref) {
		t.Fatalf("not a kernel refusal: %v", err)
	}
	return ref.Text
}

// The chain fixture app and an overlay, made from folders: their apps and rows; the record is the
// kernel's answer; a writer open needs no Recover.
func TestTxstatusAndOverlay(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			sp := newSpy(s)
			m, p, _ := newMaker(t, e, sp)
			l := newLayout(t, "")
			ts, err := m.Create(bg, tsHandle, l.ts)
			if err != nil {
				t.Fatal(err)
			}
			if len(ts.Apps) != 1 || ts.Apps[0] != "txstatus" {
				t.Fatalf("%+v", ts)
			}
			// one Writer for clearLeftover's look, one per skein_boot call: need, then made
			if n := sp.count(sp.writers, tsHandle); n != 3 {
				t.Errorf("ts: %d writers of the set", n)
			}
			if n := rows(t, p, tsHandle); n != 12 { // the default image's 5 and txstatus's 7
				t.Errorf("ts: %d rows", n)
			}
			ov, err := m.Create(bg, "ov1", l.ov)
			if err != nil {
				t.Fatal(err)
			}
			if len(ov.Apps) != 1 || ov.Apps[0] != "overlay" {
				t.Fatalf("%+v", ov)
			}
			if n := rows(t, p, "ov1"); n != 20 {
				t.Errorf("overlay: %d rows", n)
			}
			// the record is the kernel's answer bytes as given
			v, ok, err := s.Record(store.InstanceKey("ov1"))
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			want := dagcbor.MustEncode(map[string]any{"entry": ov.Entry, "genesis": ov.Genesis, "tree": ov.Tree, "apps": []any{"overlay"}})
			if !bytes.Equal(v, want) {
				t.Errorf("record %x, want %x", v, want)
			}
			if err := p.Job(bg, "ov1", func(w *pool.Writer) error {
				r, err := w.Op("state", nil)
				if err != nil {
					return err
				}
				st, _ := dagcbor.Map(r.OK)
				if st["cursor"] != int64(1) {
					t.Errorf("%v", st)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// nothing but h's own set was written: no scratch set exists any more
			for set, n := range sp.puts {
				if set != tsHandle && set != "ov1" {
					t.Errorf("%d puts into %q", n, set)
				}
			}
		})
	})
}

// An entry inside the image is read by the kernel from the image: one call, no need.
func TestInsideEntry(t *testing.T) {
	s := newSpy(newMemStore())
	m, p, _ := newMaker(t, firstEngine(t), s)
	d := t.TempDir()
	img := image(t, filepath.Join(d, "img"), "apps/txstatus")
	for _, sub := range []string{"etc", "bin"} {
		copyDir(t, filepath.Join(root, "kernel-zig", "test", "call", "txstatus", sub), filepath.Join(img, "apps", "txstatus", sub))
	}
	in, err := m.Create(bg, "inside", img)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Apps) != 1 || in.Apps[0] != "txstatus" {
		t.Fatalf("%+v", in)
	}
	if n := s.count(s.writers, "inside"); n != 2 {
		t.Errorf("%d writers: want clearLeftover's and one skein_boot", n)
	}
	if n := rows(t, p, "inside"); n != 12 {
		t.Errorf("%d rows", n)
	}
}

// Refusals by the kernel leave nothing: no record, no pointer, nothing put into the set.
func TestRefusals(t *testing.T) {
	eachStore(t, func(t *testing.T, base store.Engine) {
		s := newSpy(base)
		m, _, _ := newMaker(t, firstEngine(t), s)
		l := newLayout(t, "")

		// an image with no etc/routes.json
		noRoutes := filepath.Join(l.dir, "noroutes")
		write(t, filepath.Join(noRoutes, "etc", "apps.json"), `{"install": ["../txstatus"]}`)
		_, err := m.Create(bg, "a", noRoutes)
		if txt := refusal(t, err); !strings.Contains(txt, "etc/routes.json") {
			t.Errorf("%q", txt)
		}
		// an app whose manifest the kernel refuses (on the second call)
		badApp := filepath.Join(l.dir, "bad")
		copyDir(t, l.overlay, badApp)
		write(t, filepath.Join(badApp, "etc", "app.json"), `{"kind": "app", "name": "overlay", "nonsense": 1}`)
		img := image(t, filepath.Join(l.dir, "badimg"), "../bad")
		_, err = m.Create(bg, "b", img)
		if txt := refusal(t, err); !strings.Contains(txt, "nonsense") {
			t.Errorf("%q", txt)
		}
		for _, h := range []string{"a", "b"} {
			if _, ok, _ := s.Record(store.InstanceKey(h)); ok {
				t.Errorf("%s: a record", h)
			}
			if hasState(t, s, h) {
				t.Errorf("%s: a log pointer", h)
			}
			if n := s.count(s.puts, h); n != 0 {
				t.Errorf("%s: %d puts", h, n)
			}
		}
		if l, err := m.List(); err != nil || len(l) != 0 {
			t.Fatal(l, err)
		}
	})
}

// Handles: the kernel's rule refuses them, with its text; no rule in Go.
func TestHandlesRefusedByTheKernel(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		m, _, _ := newMaker(t, firstEngine(t), s)
		l := newLayout(t, "")
		// WP-K11: one or more of ASCII letters, digits, -, _ and . (w&x+y%=#: the escaping handle)
		for _, h := range []string{"a b", "a\tb", "x/y", "boot/abc", "host/chain", "w&x+y%=#"} {
			_, err := m.Create(bg, h, l.ts)
			want := `handle "` + strings.ReplaceAll(h, "\t", `\t`) + `": one or more of ASCII letters, digits, -, _ and .`
			if txt := refusal(t, err); txt != want {
				t.Errorf("%q: %q, want %q", h, txt, want)
			}
		}
		// the store's own name rule answers first for an empty handle (M4)
		if _, err := m.Create(bg, "", l.ts); !errors.Is(err, store.ErrBadName) {
			t.Errorf("empty handle: %v", err)
		}
	})
}

// A handle that is an instance is refused by the host; nothing changes.
func TestExists(t *testing.T) {
	s := newMemStore()
	m, _, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	in, err := m.Create(bg, "ov1", l.ov)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(bg, "ov1", l.ov); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	got, ok, err := m.Get("ov1")
	if err != nil || !ok || !got.Genesis.Equals(in.Genesis) {
		t.Fatal(got, ok, err)
	}
}

// Concurrent creates: one handle → one made, the others ErrCreating / ErrExists; different
// handles → all made.
func TestConcurrent(t *testing.T) {
	s := newPebble(t)
	m, _, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	var wg sync.WaitGroup
	var mu sync.Mutex
	made, refused := 0, 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Create(bg, "same", l.ov)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				made++
			case errors.Is(err, ErrCreating), errors.Is(err, ErrExists):
				refused++
			default:
				t.Error(err)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := m.Create(bg, "ov"+string(rune('a'+i)), l.ov); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if made != 1 || refused != 15 {
		t.Fatalf("made %d refused %d", made, refused)
	}
	if list, err := m.List(); err != nil || len(list) != 9 {
		t.Fatal(len(list), err)
	}
}

// A set a boot left with no record (a crash before the record) is deleted and booted again.
func TestLeftover(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Engine) {
		m, p, _ := newMaker(t, firstEngine(t), s)
		l := newLayout(t, "")
		// boot ov1 by hand, as a Create that died before its record
		src := newSource()
		img, err := walkDir(src, l.ov)
		if err != nil {
			t.Fatal(err)
		}
		app, err := walkDir(src, l.overlay)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := m.identity(bg, "ov1")
		args := dagcbor.MustEncode(map[string]any{"image": img, "apps": map[string]any{"../overlay": app}, "identity": id, "handle": "ov1", "time": []any{int64(1), int64(0)}})
		ans, err := p.Boot(bg, "ov1", src, args)
		if err != nil {
			t.Fatal(err)
		}
		old, _ := decode("ov1", ans)
		if !hasState(t, s, "ov1") {
			t.Fatal("no leftover")
		}
		if l, _ := m.List(); len(l) != 0 {
			t.Fatal("a leftover is listed")
		}
		in, err := m.Create(bg, "ov1", l.ov)
		if err != nil {
			t.Fatal(err)
		}
		if in.Entry.Equals(old.Entry) { // the leftover's entry 0 is at time [1, 0]
			t.Error("the leftover was kept")
		}
	})
}

// A boot whose write fails (format 14: a boot is one write): the kernel's text as given; the set is
// cleared; no record.
func TestFailedBoot(t *testing.T) {
	eachStore(t, func(t *testing.T, base store.Engine) {
		for _, n := range []int{1} {
			s := newSpy(base)
			h := "f" + string(rune('0'+n))
			s.failCommit[h] = n
			m, _, _ := newMaker(t, firstEngine(t), s)
			l := newLayout(t, "")
			_, err := m.Create(bg, h, l.ov)
			if txt := refusal(t, err); !strings.HasPrefix(txt, "boot: ") {
				t.Errorf("save %d: %q", n, txt)
			}
			if hasState(t, s, h) {
				t.Errorf("save %d: the set kept a log pointer", n)
			}
			if _, ok, _ := s.Record(store.InstanceKey(h)); ok {
				t.Errorf("save %d: a record", n)
			}
		}
	})
}

// A missing entry folder, a symlink in a folder: refused by the host, nothing written.
func TestFolderRefusals(t *testing.T) {
	s := newSpy(newMemStore())
	m, _, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	img := image(t, filepath.Join(l.dir, "missing"), "../nothing")
	var fe *FolderError
	if _, err := m.Create(bg, "a", img); !errors.As(err, &fe) {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(l.txstatus, "etc", "app.json"), filepath.Join(l.ts, "etc", "link.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(bg, "b", l.ts); !errors.As(err, &fe) || !strings.Contains(fe.Why, "symbolic link") {
		t.Fatal(err)
	}
	if _, err := m.Create(bg, "c", "relative/image"); !errors.As(err, &fe) {
		t.Fatal(err)
	}
	for _, h := range []string{"a", "b"} {
		if n := s.count(s.puts, h); n != 0 || hasState(t, s, h) {
			t.Errorf("%s: %d puts", h, n)
		}
	}
}

// What the kernel ignores is never stored; what it keeps is in the instance's set.
func TestIgnoredNotStored(t *testing.T) {
	s := newMemStore()
	m, _, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	write(t, filepath.Join(l.ov, "node_modules", "x", "big.js"), "ignored by the kernel")
	write(t, filepath.Join(l.ov, ".git", "HEAD"), "skipped by the walk")
	write(t, filepath.Join(l.ov, "README"), "kept")
	if _, err := m.Create(bg, "ov1", l.ov); err != nil {
		t.Fatal(err)
	}
	w, _ := s.Writer("ov1")
	for text, want := range map[string]bool{"ignored by the kernel": false, "kept": true} {
		if ok, _ := w.Has(gitCID(t, []byte(text)).Bytes()); ok != want {
			t.Errorf("%q held: %v", text, ok)
		}
	}
}

// The identity in the genesis is the instance key's public key (keys); two handles differ.
func TestIdentity(t *testing.T) {
	s := newMemStore()
	m, p, k := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	var ids [][]byte
	for _, h := range []string{"ov1", "ov2"} {
		in, err := m.Create(bg, h, l.ov)
		if err != nil {
			t.Fatal(err)
		}
		var g map[string]any
		if err := p.View(bg, h, func(c *pool.Call) error {
			r, err := c.Op("get", in.Genesis)
			if err != nil {
				return err
			}
			g, err = dagcbor.Map(r.OK)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		w, _ := k.Wallet(h)
		pk, _ := w.GetPublicKey(bg, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		id, _ := g["identity"].([]byte)
		if len(id) != 33 || !bytes.Equal(id, pk.PublicKey.Compressed()) {
			t.Errorf("%s: genesis identity %x, key %x", h, id, pk.PublicKey.Compressed())
		}
		ids = append(ids, id)
	}
	if bytes.Equal(ids[0], ids[1]) {
		t.Error("two handles, one identity")
	}
}

// List: every instance, in handle byte order, as made.
func TestList(t *testing.T) {
	s := newPebble(t)
	m, _, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	made := map[string]Instance{}
	for _, c := range []struct{ h, img string }{{"ov2", l.ov}, {tsHandle, l.ts}, {"ov1", l.ov}} {
		in, err := m.Create(bg, c.h, c.img)
		if err != nil {
			t.Fatal(err)
		}
		made[c.h] = in
	}
	list, err := m.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, in := range list {
		names = append(names, in.Handle)
		w := made[in.Handle]
		if !in.Entry.Equals(w.Entry) || !in.Genesis.Equals(w.Genesis) || !in.Tree.Equals(w.Tree) || strings.Join(in.Apps, ",") != strings.Join(w.Apps, ",") {
			t.Errorf("%+v, made %+v", in, w)
		}
	}
	if strings.Join(names, " ") != "ov1 ov2 ts" {
		t.Errorf("%v", names)
	}
}

// The real overlay folder (a clean copy: etc/ and bin/), named by SKEIN_OVERLAY_DIR.
func TestRealFolders(t *testing.T) {
	apptest.SkipNotPorted(t)
	overlayDir := realDir(t, "SKEIN_OVERLAY_DIR")
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := newPebble(t)
		m, p, _ := newMaker(t, e, s)
		l := newLayout(t, overlayDir)
		ov, err := m.Create(bg, "ov1", l.ov)
		if err != nil {
			t.Fatal(err)
		}
		if n := rows(t, p, "ov1"); n != 23 {
			t.Fatalf("overlay %d rows %v", n, ov.Apps)
		}
	})
}

// realDir: the folder an environment variable names; unset → skip; set but unusable → fail.
func realDir(t *testing.T, name string) string {
	d := os.Getenv(name)
	if d == "" {
		t.Skipf("%s is not set: the real-folder test needs %s (a clean app folder: etc/ and bin/)", name, name)
	}
	for _, sub := range []string{"etc/app.json", "bin"} {
		if _, err := os.Stat(filepath.Join(d, sub)); err != nil {
			t.Fatalf("%s=%s: %v", name, d, err)
		}
	}
	return d
}
