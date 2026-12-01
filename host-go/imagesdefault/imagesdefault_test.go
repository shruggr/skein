package imagesdefault

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/images"
)

// The embedded default image is the repo's images/default: the same git tree, and the loader reads
// the same image from it as from the directory.
func TestEmbeddedIsTheRepoDefault(t *testing.T) {
	repo := filepath.Join("..", "..", "images", "default")
	want, err := cbor.TreeHash(os.DirFS(repo), ".")
	if err != nil {
		t.Fatal(err)
	}
	got, err := cbor.TreeHash(FS(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Fatalf("embedded default image %s, the repo's images/default %s: run host-go/scripts/build.sh", got, want)
	}
	img, err := images.Load(Source())
	if err != nil {
		t.Fatal(err)
	}
	if cbor.CID(img.Root).String() != want.String() {
		t.Fatalf("loaded %s, want %s", cbor.CID(img.Root), want)
	}
	named, err := images.Named(Source(), "")("default")
	if err != nil || cbor.CID(named.Root).String() != want.String() {
		t.Fatalf("Named default: %v %v", named.Root, err)
	}
	t.Logf("embedded default image: tree %s", got)
}
