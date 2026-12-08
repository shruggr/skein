package chainimage

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The embedded image is the app tree on disk (embed takes it at build time) and holds what the boot
// reads: the kernel's rows with the claim row, the install of ../app, the app's manifest and module.
func TestEmbedded(t *testing.T) {
	im := Image()
	for _, p := range []string{"image/etc/routes.json", "image/etc/config.json", "image/etc/apps.json", "app/etc/app.json", "app/bin/feedback.wasm"} {
		b, err := fs.ReadFile(im.FS, p)
		if err != nil {
			t.Fatal(err)
		}
		disk, err := os.ReadFile(filepath.FromSlash(p))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, disk) {
			t.Fatalf("%s: the embedded copy is not the file", p)
		}
	}
	routes, _ := fs.ReadFile(im.FS, "image/etc/routes.json")
	if !bytes.Contains(routes, []byte(`"kernel.claim"`)) {
		t.Fatal("the chain instance's image has no claim row: it would be born with no way to an owner")
	}
}

// A FRESH build of the app (`zig build` in app/: zig-out/bin/feedback.wasm, newer than every source file)
// equals the committed module: else the app changed and `zig build bin` was not run. No build, or one
// older than the sources: nothing to compare.
func TestModuleMatchesAFreshBuild(t *testing.T) {
	built := filepath.Join("app", "zig-out", "bin", "feedback.wasm")
	st, err := os.Stat(built)
	if err != nil {
		t.Skipf("no build at %s (zig build in app/): nothing to compare", built)
	}
	newest := time.Time{}
	for _, p := range []string{filepath.Join("app", "src"), filepath.Join("app", "build.zig"), filepath.Join("app", "build.zig.zon")} {
		filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if i, err := d.Info(); err == nil && i.ModTime().After(newest) {
				newest = i.ModTime()
			}
			return nil
		})
	}
	if st.ModTime().Before(newest) {
		t.Skipf("the build at %s is older than the sources: stale, not compared", built)
	}
	b, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile(filepath.Join("app", "bin", "feedback.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, committed) {
		t.Fatal("the fresh build differs from app/bin/feedback.wasm: run zig build bin in app/ and commit it")
	}
}
