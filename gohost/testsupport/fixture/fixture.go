// Package fixture boots the chain slice's fixture app txstatus (kernel-zig/test/call/txstatus; its
// README says how) over the chain app (Chain) for a test: the files skein_boot reads, as git blobs in a
// source store.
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

	"github.com/shruggr/skein/gohost/store"
)

// Root: the repository root (this file is gohost/testsupport/fixture/fixture.go).
func Root() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(f), "..", "..", "..")
}

// Txstatus: the fixture app's folder. Its rows name the chain app's check chain.beef and its
// handlers call the same function from their steps: an image installs the chain app (Chain) before
// it.
func Txstatus() string { return filepath.Join(Root(), "kernel-zig", "test", "call", "txstatus") }

// Inside: the fixture app inside's folder (kernel-zig/test/call/inside): a row of the BEEF type naming
// chain.beef whose handler hands each transaction on to a route of the instance (a step's request):
// an image installs the chain app (Chain) before it.
func Inside() string { return filepath.Join(Root(), "kernel-zig", "test", "call", "inside") }

// Updated: the fixture app updated's folder in one of its two versions, "old" or "new"
// (kernel-zig/test/call/updated): an app updated in a running instance.
func Updated(version string) string {
	return filepath.Join(Root(), "kernel-zig", "test", "call", "updated", version)
}

// ChainEnv: the variable naming a skein-chain folder (etc/app.json, bin/*.wasm).
const ChainEnv = "SKEIN_CHAIN_DIR"

// Chain: the chain app's folder: SKEIN_CHAIN_DIR when set, else the kernel's committed copy
// (kernel-zig/test/boot/chain).
func Chain() string {
	if d := os.Getenv(ChainEnv); d != "" {
		return d
	}
	return filepath.Join(Root(), "kernel-zig", "test", "boot", "chain")
}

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
