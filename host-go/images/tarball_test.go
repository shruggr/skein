package images

import (
	"archive/tar"
	"bytes"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
)

func tarOf(t *testing.T, hs ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range hs {
		h := h
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			w.Write([]byte(h.Name))
		}
	}
	w.Close()
	return b.Bytes()
}

// tar -x into an empty directory: "./" and "/" dropped, parents made, a later member over an earlier,
// hard links copied, symlinks kept, the owner's execute bit kept; ".." refused.
func TestUntar(t *testing.T) {
	m, err := untar(tarOf(t,
		tar.Header{Name: "./app/", Typeflag: tar.TypeDir, Mode: 0o755},
		tar.Header{Name: "/app/etc/app.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len("/app/etc/app.json"))},
		tar.Header{Name: "app/bin/x.wasm", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len("app/bin/x.wasm"))},
		tar.Header{Name: "app/bin/y.wasm", Typeflag: tar.TypeLink, Linkname: "app/bin/x.wasm"},
		tar.Header{Name: "app/l", Typeflag: tar.TypeSymlink, Linkname: "bin/x.wasm"},
		tar.Header{Name: "app/zig-out/z", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len("app/zig-out/z"))},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.dirs["."]) != 1 || m.kind["app"] != 'd' || !m.exec["app/bin/x.wasm"] || !m.exec["app/bin/y.wasm"] || m.links["app/l"] != "bin/x.wasm" {
		t.Fatalf("%+v", m)
	}
	c, err := scan(m, "app", cbor.AppIgnore, newMem())
	if err != nil {
		t.Fatal(err)
	}
	// The same tree as a git object built by hand: bin/{x,y}.wasm (exec), etc/app.json, l → bin/x.wasm.
	blob := func(s string) []byte { return hashBlob([]byte(s)).CID }
	bin, _ := hashTree([]entry{{modeExec, "x.wasm", blob("app/bin/x.wasm")}, {modeExec, "y.wasm", blob("app/bin/x.wasm")}})
	etc, _ := hashTree([]entry{{modeFile, "app.json", blob("/app/etc/app.json")}})
	root, _ := hashTree([]entry{{modeTree, "bin", bin.CID}, {modeTree, "etc", etc.CID}, {modeLink, "l", blob("bin/x.wasm")}})
	if !bytes.Equal(c, root.CID) {
		t.Fatalf("tree %s, want %s", cidText(c), cidText(root.CID))
	}
	if _, err := untar(tarOf(t, tar.Header{Name: "a/../../x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 9})); err == nil {
		t.Fatal("a member naming .. was taken")
	}
	if _, err := untar([]byte("not a tarball at all, not one bit of it, no............................................")); err == nil {
		t.Fatal("not a tarball was taken")
	}
}
