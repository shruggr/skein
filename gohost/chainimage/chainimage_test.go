package chainimage

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// The embedded image is the tree on disk (embed takes it at build time) and holds what the boot
// reads: the kernel's rows with the claim row and the rejection row; no apps.
func TestEmbedded(t *testing.T) {
	im := Image()
	for _, p := range []string{"image/etc/routes.json", "image/etc/config.json"} {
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
	if _, err := fs.ReadFile(im.FS, "image/etc/apps.json"); err == nil {
		t.Fatal("the chain instance's image installs apps: it has none")
	}
	routes, _ := fs.ReadFile(im.FS, "image/etc/routes.json")
	if !bytes.Contains(routes, []byte(`"kernel.claim"`)) {
		t.Fatal("the chain instance's image has no claim row: it would be born with no way to an owner")
	}
	if !bytes.Contains(routes, []byte(`"path": "/kernel/reject", "role": "chain.status", "handler": "kernel.reject"`)) {
		t.Fatal("the chain instance's image has no rejection row (POST /kernel/reject, role chain.status)")
	}
}
