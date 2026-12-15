package boot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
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

// refusalBody: a kernel refusal's JSON body {"status":"error","code","description"}: code, description.
func refusalBody(t testing.TB, err error) (string, string) {
	t.Helper()
	var b struct{ Status, Code, Description string }
	if txt := refusal(t, err); json.Unmarshal([]byte(txt), &b) != nil || b.Status != "error" {
		t.Fatalf("not a refusal body: %q", txt)
	}
	return b.Code, b.Description
}

// The chain fixture app and an overlay, made from folders: their apps and rows; the record is the
// kernel's answer; a writer open needs nothing more.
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
			if strings.Join(ts.Apps, ",") != "chain,kernel,txstatus" { // the app kernel: the kernel this host added (plan-ka-kernelcode K-N4)
				t.Fatalf("%+v", ts)
			}
			// one Writer for Made's look, one per skein_boot call (need, then made; kernel-app stage 4:
			// the first step is skein_boot's own write, no due call)
			if n := sp.count(sp.writers, tsHandle); n != 3 {
				t.Errorf("ts: %d writers of the set", n)
			}
			if n := rows(t, p, tsHandle); n != 18 { // the default image's 6, the chain app's 4 and txstatus's 8
				t.Errorf("ts: %d rows", n)
			}
			ov, err := m.Create(bg, "ov1", l.ov)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(ov.Apps, ",") != "chain,kernel,overlay" {
				t.Fatalf("%+v", ov)
			}
			if n := rows(t, p, "ov1"); n != 20 { // the default image's 6, the chain app's 4 and the overlay's 10
				t.Errorf("overlay: %d rows", n)
			}
			// made: its set's first step; nothing of the host's written
			if made, err := m.Made("ov1"); err != nil || !made {
				t.Fatal(made, err)
			}
			if err := s.ScanRecords([]byte{'i'}, func(k, _ []byte) error { return errors.New("a host record " + string(k)) }); err != nil {
				t.Error(err)
			}
			if err := p.View(bg, "ov1", func(v store.View) error {
				// its one step (the first) settled: the latest kernel/step (the first's own) ends done,
				// nothing due
				f, ok, err := store.Latest(v, store.StepFact)
				if err != nil || !ok {
					t.Fatalf("no kernel/step: %v", err)
				}
				st, err := store.ReadStep(v, f.Record)
				if err != nil {
					return err
				}
				rec := getMap(t, v, st.Kernel)
				if end, _ := rec["end"].(map[string]any); end["done"] == nil || rec["method"] != "kernel.genesis" || !st.Ended {
					t.Errorf("%v", rec)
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
	img := image(t, filepath.Join(d, "img"), "apps/chain", "apps/txstatus")
	for _, sub := range []string{"etc", "bin"} {
		copyDir(t, filepath.Join(fixture.Chain(), sub), filepath.Join(img, "apps", "chain", sub))
		copyDir(t, filepath.Join(root, "kernel-zig", "test", "call", "txstatus", sub), filepath.Join(img, "apps", "txstatus", sub))
	}
	in, err := m.Create(bg, "inside", img)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(in.Apps, ",") != "chain,kernel,txstatus" {
		t.Fatalf("%+v", in)
	}
	if n := s.count(s.writers, "inside"); n != 2 {
		t.Errorf("%d writers: want Made's and one skein_boot", n)
	}
	if n := rows(t, p, "inside"); n != 18 { // the default image's 6, the chain app's 4 and txstatus's 8
		t.Errorf("%d rows", n)
	}
}

// Refusals by the kernel leave nothing: no step, nothing put into the set: not made.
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
			if made, err := m.Made(h); err != nil || made {
				t.Errorf("%s: made %v %v", h, made, err)
			}
			if n := s.count(s.puts, h); n != 0 {
				t.Errorf("%s: %d puts", h, n)
			}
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
			// the refusal's text is the kernel's JSON body (plan-ka-stage5 D-11): its description is the rule's
			if code, txt := refusalBody(t, err); code != "ERR_IMAGE" || txt != want {
				t.Errorf("%q: %s %q, want %q", h, code, txt, want)
			}
		}
		// the store's own name rule answers first for an empty handle (M4)
		if _, err := m.Create(bg, "", l.ts); !errors.Is(err, store.ErrBadName) {
			t.Errorf("empty handle: %v", err)
		}
	})
}

// A handle that is an instance (Made) is refused by the host; nothing changes.
func TestExists(t *testing.T) {
	s := newMemStore()
	m, p, _ := newMaker(t, firstEngine(t), s)
	l := newLayout(t, "")
	if made, err := m.Made("ov1"); err != nil || made {
		t.Fatal(made, err)
	}
	in, err := m.Create(bg, "ov1", l.ov)
	if err != nil {
		t.Fatal(err)
	}
	if made, err := m.Made("ov1"); err != nil || !made {
		t.Fatal(made, err)
	}
	if _, err := m.Create(bg, "ov1", l.ov); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	// Its self: the first step states the handle (kernel/handle), read where the genesis was.
	if err := p.View(bg, "ov1", func(v store.View) error {
		f, ok, err := store.Latest(v, "kernel/handle")
		if err != nil || !ok {
			t.Fatalf("no kernel/handle: %v", err)
		}
		if g := getMap(t, v, f.Record); g["handle"] != "ov1" {
			t.Fatal(g)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, p, "ov1"); n != 20 || in.Handle != "ov1" {
		t.Errorf("%d rows", n)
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
	for _, h := range []string{"same", "ova", "ovb", "ovc", "ovd", "ove", "ovf", "ovg", "ovh"} {
		if made, err := m.Made(h); err != nil || !made {
			t.Fatal(h, made, err)
		}
	}
}

// A boot whose write fails (format 14: a boot is one write; plan-ka-stage5: the host writes the
// kernel's answer): the store's failure as pool.ErrNotAppended; nothing written: not made.
func TestFailedBoot(t *testing.T) {
	eachStore(t, func(t *testing.T, base store.Engine) {
		for _, n := range []int{1} {
			s := newSpy(base)
			h := "f" + string(rune('0'+n))
			s.failCommit[h] = n
			m, _, _ := newMaker(t, firstEngine(t), s)
			l := newLayout(t, "")
			_, err := m.Create(bg, h, l.ov)
			if !errors.Is(err, pool.ErrNotAppended) {
				t.Errorf("save %d: %v", n, err)
			}
			if hasState(t, s, h) {
				t.Errorf("save %d: the set kept a step", n)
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
		var id []byte
		if err := p.View(bg, h, func(v store.View) error {
			// the instance's identity: its first step states it (kernel/identity, {key})
			f, ok, err := store.Latest(v, "kernel/identity")
			if err != nil || !ok {
				t.Fatalf("no kernel/identity: %v", err)
			}
			id, _ = getMap(t, v, f.Record)["key"].([]byte)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		pk, _ := k.Identity(h)
		if in.Handle != h || len(id) != 33 || !bytes.Equal(id, pk) {
			t.Errorf("%s: identity %x, key %x", h, id, pk)
		}
		ids = append(ids, id)
	}
	if bytes.Equal(ids[0], ids[1]) {
		t.Error("two handles, one identity")
	}
}

// The real overlay folder (a clean copy: etc/ and bin/), named by SKEIN_OVERLAY_DIR, after the chain
// app: the default image's 6 rows, the chain app's 4 and the overlay's 10.
func TestRealFolders(t *testing.T) {
	overlayDir := realDir(t, "SKEIN_OVERLAY_DIR")
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		s := newPebble(t)
		m, p, _ := newMaker(t, e, s)
		l := newLayout(t, overlayDir)
		ov, err := m.Create(bg, "ov1", l.ov)
		if err != nil {
			t.Fatal(err)
		}
		if n := rows(t, p, "ov1"); n != 20 {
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
