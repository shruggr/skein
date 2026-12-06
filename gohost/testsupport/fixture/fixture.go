// Package fixture boots the chain slice's fixture app txstatus (kernel-zig/test/call/txstatus; its
// README says how) for a test: the files skein_boot reads, as git blobs in a source store.
package fixture

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Root: the repository root (this file is gohost/testsupport/fixture/fixture.go).
func Root() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(f), "..", "..", "..")
}

// Txstatus: the fixture app's folder.
func Txstatus() string { return filepath.Join(Root(), "kernel-zig", "test", "call", "txstatus") }

// Identity: the secp256k1 generator, compressed (a valid identity key).
var Identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

// blob: b as a git blob object put into src; its CID.
func blob(t testing.TB, src store.Store, b []byte) cid.Cid {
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

// Files: every regular file under dir (`.git` skipped) as {path, mode, blob}, put into src.
func Files(t testing.TB, src store.Store, dir string) []any {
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
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": blob(t, src, b)})
	}
	return out
}

// TxstatusArgs: skein_boot's arguments for instance handle: images/default with txstatus installed
// (`../txstatus`), regtest.
func TxstatusArgs(t testing.TB, src store.Store, handle string) []byte {
	t.Helper()
	img := Files(t, src, filepath.Join(Root(), "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": blob(t, src, []byte(`{"install": ["../txstatus"]}`))})
	apps := map[string]any{"../txstatus": Files(t, src, Txstatus())}
	return dagcbor.MustEncode(map[string]any{"image": img, "apps": apps, "identity": Identity, "handle": handle, "domain": "localhost", "network": "regtest", "time": []any{1764547200, 0}})
}
