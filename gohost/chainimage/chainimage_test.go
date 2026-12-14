package chainimage

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// The embedded image is the tree on disk (embed takes it at build time) and holds what the boot
// reads: the kernel's rows with the claim row; the chain app and the signer app installed (copies of
// their folders: update.sh) with the intake row POST /chain/reject, role chain.status, handler
// chain.reject.
func TestEmbedded(t *testing.T) {
	im := Image()
	for _, p := range []string{"image/etc/routes.json", "image/etc/config.json", "image/etc/apps.json",
		"image/apps/chain/etc/app.json", "image/apps/chain/bin/chain.wasm", "image/apps/chain/bin/beef.wasm",
		"image/apps/chain/bin/bump.wasm", "image/apps/chain/bin/header.wasm",
		"image/apps/signer/etc/app.json", "image/apps/signer/bin/signer.wasm"} {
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
	if bytes.Contains(routes, []byte(`"kernel.reject"`)) {
		t.Fatal("the chain instance's image names kernel.reject: the kernel has no such operation")
	}
	var apps struct {
		Install []string
		Routes  []map[string]any
	}
	b, _ := fs.ReadFile(im.FS, "image/etc/apps.json")
	if err := json.Unmarshal(b, &apps); err != nil {
		t.Fatal(err)
	}
	if len(apps.Install) != 2 || apps.Install[0] != "apps/chain" || apps.Install[1] != "apps/signer" {
		t.Fatalf("the chain instance's image installs %v, not the chain and signer apps", apps.Install)
	}
	if len(apps.Routes) != 1 || apps.Routes[0]["path"] != "/chain/reject" || apps.Routes[0]["role"] != "chain.status" || apps.Routes[0]["handler"] != "chain.reject" {
		t.Fatalf("the chain instance's intake row: %v", apps.Routes)
	}
}
