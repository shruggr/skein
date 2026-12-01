package images

// An app read from a directory (install.ts readApp: `skein install <dir>`), as opposed to one inside
// an image or a store (ReadStoredApp).

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/shruggr/skein/host-go/cbor"
)

// ReadApp is install.ts readApp: the app in the directory dir, its manifest read and checked, its
// tree scanned with the app ignore rules (cbor.AppIgnore, as an app beside an image is) and every
// object of it given as Records (in the order the scan made them: a blob or subtree before the tree
// that holds it, the root last). As in Node, the manifest's file checks and Read look at the
// directory itself (a path is a file when it stats as a regular file, symbolic links followed), not
// at the scanned tree. Refusals: "<dir>: no etc/app.json (…)", "etc/app.json: <JSON syntax error>"
// (Go's own tail, as everywhere in this package), a *ManifestError.
func ReadApp(dir string) (*AppTree, error) {
	if _, err := os.Stat(filepath.Join(dir, "etc/app.json")); err != nil {
		return nil, fmt.Errorf("%s: no etc/app.json (an app is a tree with a manifest: docs/APPS.md §2)", dir)
	}
	b, err := os.ReadFile(filepath.Join(dir, "etc/app.json"))
	if err != nil {
		return nil, err
	}
	json, err := parseJSON(decodeUTF8(b, false)) // readFileSync(p, "utf8"): a byte-order mark kept
	if err != nil {
		return nil, fmt.Errorf("etc/app.json: %s", err.Error())
	}
	isFile := func(rel string) bool {
		fi, err := os.Stat(filepath.Join(dir, rel))
		return err == nil && fi.Mode().IsRegular()
	}
	checked, err := CheckManifest(json, isFile)
	if err != nil {
		return nil, err
	}
	objects := newMem()
	root, err := scan(fsDir{os.DirFS(filepath.Clean(dir))}, ".", cbor.AppIgnore, objects)
	if err != nil {
		return nil, err
	}
	records := make([]Rec, len(objects.order))
	for i, c := range objects.order {
		records[i] = Rec{CID: c, Bytes: objects.m[string(c)]}
	}
	read := func(rel string) ([]byte, bool) {
		if !isFile(rel) {
			return nil, false
		}
		b, err := os.ReadFile(filepath.Join(dir, rel))
		return b, err == nil
	}
	return &AppTree{Root: root, Records: records, Checked: checked, Read: read}, nil
}
