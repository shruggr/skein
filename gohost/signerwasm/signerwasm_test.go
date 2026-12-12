package signerwasm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A FRESH build in kernel-zig/zig-out (the release build, `zig build signer --release`, as update.sh makes it; a debug
// build there differs and fails this) (newer than every kernel source file) must equal the committed
// copy: else the module changed and this copy was not refreshed (run ./update.sh). A build older than
// the sources is stale and proves nothing; no build: nothing to compare.
func TestCopyMatchesAFreshBuild(t *testing.T) {
	kz := filepath.Join("..", "..", "kernel-zig")
	built := filepath.Join(kz, "zig-out", "signer", "skein-signer.wasm")
	st, err := os.Stat(built)
	if err != nil {
		t.Skipf("no module build at %s (cd kernel-zig && zig build signer --release): nothing to compare", built)
	}
	newest := time.Time{}
	var newestPath string
	for _, p := range []string{filepath.Join(kz, "src"), filepath.Join(kz, "build.zig"), filepath.Join(kz, "build.zig.zon")} {
		filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if i, err := d.Info(); err == nil && i.ModTime().After(newest) {
				newest, newestPath = i.ModTime(), path
			}
			return nil
		})
	}
	if st.ModTime().Before(newest) {
		t.Skipf("the build at %s is older than %s: stale, not compared", built, newestPath)
	}
	b, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, Bytes()) {
		s, c := sha256.Sum256(b), sha256.Sum256(Bytes())
		t.Fatalf("the module build (%d B, sha256 %s) differs from the committed copy (%d B, sha256 %s): run gohost/signerwasm/update.sh and commit the copy with the module change", len(b), hex.EncodeToString(s[:]), len(Bytes()), hex.EncodeToString(c[:]))
	}
}
