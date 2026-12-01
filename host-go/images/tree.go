package images

// Trees as git objects (src/runtime/tree.ts hashBlob/hashTree/parseTree/readTree/readBlob,
// src/dev/scan.ts scan, boot.ts treeObjects/gitBody/MemBlocks/anyOf). The scan here keeps every object
// it makes (the loader pre-fills them); its root equals cbor.TreeHash over the same files with the same
// ignore rule (the tests check it on every tree of the corpus).

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
)

// Objects are blocks by CID (binary), from wherever a source keeps them.
type Objects interface {
	Get(cid []byte) ([]byte, bool, error)
}

// memBlocks is boot.ts MemBlocks: blocks in memory, in the order they were first put.
type memBlocks struct {
	m     map[string][]byte
	order [][]byte
}

func newMem() *memBlocks { return &memBlocks{m: map[string][]byte{}} }

func (b *memBlocks) Get(cid []byte) ([]byte, bool, error) {
	v, ok := b.m[string(cid)]
	return v, ok, nil
}

func (b *memBlocks) has(cid []byte) bool { _, ok := b.m[string(cid)]; return ok }

func (b *memBlocks) put(cid, bytes []byte) {
	if _, ok := b.m[string(cid)]; !ok {
		b.order = append(b.order, cid)
	}
	b.m[string(cid)] = bytes
}

// anyOf is boot.ts anyOf: the first source that has the block (nil sources skipped).
type anyOf []Objects

func (a anyOf) Get(cid []byte) ([]byte, bool, error) {
	for _, s := range a {
		if s == nil {
			continue
		}
		b, ok, err := s.Get(cid)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return b, true, nil
		}
	}
	return nil, false, nil
}

// ---------------------------------------------------------------- ids and objects

const (
	modeTree    = "40000"
	modeFile    = "100644"
	modeExec    = "100755"
	modeLink    = "120000"
	modeGitlink = "160000"
)

var gitPrefix = []byte{0x01, cbor.CodecGitRaw, 0x11, 20}

func isGitCID(c []byte) bool { return len(c) == 24 && bytes.Equal(c[:4], gitPrefix) }

func cidText(c []byte) string { return cbor.CID(c).String() }

// gitSha is tree.ts gitSha's check: a git object CID, or its error.
func gitSha(c []byte) error {
	if !isGitCID(c) {
		return fmt.Errorf("not a git object cid: %s", cidText(c))
	}
	return nil
}

func gitHeader(kind string, n int) []byte { return []byte(kind + " " + strconv.Itoa(n) + "\x00") }

// hashBlob is tree.ts hashBlob: the blob object and its CID.
func hashBlob(b []byte) Rec {
	obj := append(gitHeader("blob", len(b)), b...)
	return Rec{CID: cbor.OfGitRaw(obj), Bytes: obj}
}

// entry is a git tree entry.
type entry struct {
	Mode, Name string
	CID        []byte
}

var treeModes = map[string]bool{modeFile: true, modeExec: true, modeLink: true, modeTree: true, modeGitlink: true}

// hashTree is tree.ts hashTree: the tree object of entries (git's order), refusing what it refuses.
func hashTree(entries []entry) (Rec, error) {
	type keyed struct {
		e   entry
		key []byte
	}
	seen := map[string]bool{}
	ks := make([]keyed, 0, len(entries))
	for _, e := range entries {
		if !treeModes[e.Mode] {
			return Rec{}, fmt.Errorf("bad mode %s for %s", e.Mode, e.Name)
		}
		if e.Name == "" || strings.ContainsAny(e.Name, "/\x00") {
			return Rec{}, fmt.Errorf("bad entry name: %s", stringify(e.Name, ""))
		}
		if seen[e.Name] {
			return Rec{}, fmt.Errorf("duplicate entry: %s", e.Name)
		}
		seen[e.Name] = true
		if err := gitSha(e.CID); err != nil {
			return Rec{}, err
		}
		k := e.Name
		if e.Mode == modeTree {
			k += "/"
		}
		ks = append(ks, keyed{e, []byte(k)})
	}
	sort.SliceStable(ks, func(i, j int) bool { return bytes.Compare(ks[i].key, ks[j].key) < 0 })
	var body []byte
	for _, k := range ks {
		body = append(body, k.e.Mode...)
		body = append(body, ' ')
		body = append(body, k.e.Name...)
		body = append(body, 0)
		body = append(body, k.e.CID[4:]...)
	}
	obj := append(gitHeader("tree", len(body)), body...)
	return Rec{CID: cbor.OfGitRaw(obj), Bytes: obj}, nil
}

// gitBody is boot.ts gitBody: a git object's body if it is a `kind` object.
func gitBody(object []byte, kind string) ([]byte, bool) {
	nul := bytes.IndexByte(object, 0)
	if nul < 0 {
		return nil, false
	}
	if latin1(object[:nul]) != kind+" "+strconv.Itoa(len(object)-nul-1) {
		return nil, false
	}
	return object[nul+1:], true
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// body is tree.ts body: the object's body, or "not a git <kind>: <cid>".
func body(object []byte, kind string, c []byte) ([]byte, error) {
	b, ok := gitBody(object, kind)
	if !ok {
		return nil, fmt.Errorf("not a git %s: %s", kind, optCid(c))
	}
	return b, nil
}

func optCid(c []byte) string {
	if c == nil {
		return "undefined"
	}
	return cidText(c)
}

// parseTree is tree.ts parseTree.
func parseTree(object, c []byte) ([]entry, error) {
	b, err := body(object, "tree", c)
	if err != nil {
		return nil, err
	}
	var out []entry
	for i := 0; i < len(b); {
		sp := bytes.IndexByte(b[i:], ' ')
		z := -1
		if sp >= 0 {
			sp += i
			if zz := bytes.IndexByte(b[sp:], 0); zz >= 0 {
				z = sp + zz
			}
		}
		if z < 0 || z+21 > len(b) {
			return nil, fmt.Errorf("truncated tree: %s", optCid(c))
		}
		mode := latin1(b[i:sp])
		if !treeModes[mode] {
			return nil, fmt.Errorf("unsupported mode %s in %s", mode, optCid(c))
		}
		d := sha1Digest(b[z+1 : z+21])
		out = append(out, entry{Mode: mode, Name: decodeUTF8(b[sp+1:z], false), CID: d})
		i = z + 21
	}
	return out, nil
}

func sha1Digest(d []byte) []byte { return append(append([]byte{}, gitPrefix...), d...) }

// blockReader is what reading a tree needs (tree.ts TreeBlocks.bytes).
type blockReader interface {
	bytes(c []byte) ([]byte, error)
}

func readTree(s blockReader, c []byte) ([]entry, error) {
	if err := gitSha(c); err != nil {
		return nil, err
	}
	b, err := s.bytes(c)
	if err != nil {
		return nil, err
	}
	return parseTree(b, c)
}

func readBlob(s blockReader, c []byte) ([]byte, error) {
	if err := gitSha(c); err != nil {
		return nil, err
	}
	b, err := s.bytes(c)
	if err != nil {
		return nil, err
	}
	return body(b, "blob", c)
}

// treeObj is a git object reachable from a root, with its entries when it is a tree.
type treeObj struct {
	Rec
	entries []entry
	tree    bool
}

func need(objects Objects, c []byte, what string) ([]byte, error) {
	b, ok, err := objects.Get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("incomplete: %s (%s) is not in the source", what, cidText(c))
	}
	return b, nil
}

// TreeObjects is boot.ts treeObjects: every git object reachable from root (trees, blobs, gitlinked
// records), each checked against its id, in walk order (a tree before what it holds).
func TreeObjects(objects Objects, root []byte) ([]Rec, error) {
	all, err := treeObjects(objects, root)
	if err != nil {
		return nil, err
	}
	out := make([]Rec, len(all))
	for i, o := range all {
		out[i] = o.Rec
	}
	return out, nil
}

func treeObjects(objects Objects, root []byte) ([]treeObj, error) {
	var out []treeObj
	seen := map[string]bool{}
	var visit func(c []byte, what string, tree bool) error
	visit = func(c []byte, what string, tree bool) error {
		if seen[string(c)] {
			return nil
		}
		seen[string(c)] = true
		if len(c) < 2 || c[1] != cbor.CodecGitRaw {
			return fmt.Errorf("%s: %s is not a git object", what, cidText(c))
		}
		b, err := need(objects, c, what)
		if err != nil {
			return err
		}
		d := sha1.Sum(b)
		if !isGitCID(c) || !bytes.Equal(d[:], c[4:]) {
			return fmt.Errorf("hash mismatch: %s (%s)", what, cidText(c))
		}
		if !tree {
			out = append(out, treeObj{Rec: Rec{CID: c, Bytes: b}})
			return nil
		}
		es, err := parseTree(b, c)
		if err != nil {
			return err
		}
		out = append(out, treeObj{Rec: Rec{CID: c, Bytes: b}, entries: es, tree: true})
		for _, e := range es {
			if err := visit(e.CID, what+"/"+e.Name, e.Mode == modeTree); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(root, "", true); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------- scanning a directory

// dirFS is what a scan reads: a directory's entries, a file's bytes, a link's target.
type dirFS interface {
	readDir(dir string) ([]dirEntry, error)
	readFile(p string) ([]byte, error)
	readLink(p string) (string, error)
}

type dirEntry struct {
	name string
	kind byte // 'd' directory, 'f' regular file, 'l' symbolic link, 0 anything else
	exec bool // the owner's execute bit
}

// fsDir reads an fs.FS (os.DirFS, embed.FS, …).
type fsDir struct{ fs fs.FS }

func (f fsDir) readDir(dir string) ([]dirEntry, error) {
	ds, err := fs.ReadDir(f.fs, dir)
	if err != nil {
		return nil, err
	}
	out := make([]dirEntry, 0, len(ds))
	for _, d := range ds {
		e := dirEntry{name: d.Name()}
		t := d.Type()
		switch {
		case t.IsDir():
			e.kind = 'd'
		case t&fs.ModeSymlink != 0:
			e.kind = 'l'
		case t.IsRegular():
			e.kind = 'f'
			info, err := d.Info()
			if err != nil {
				return nil, err
			}
			e.exec = info.Mode().Perm()&0o100 != 0
		}
		out = append(out, e)
	}
	return out, nil
}

func (f fsDir) readFile(p string) ([]byte, error) { return fs.ReadFile(f.fs, p) }
func (f fsDir) readLink(p string) (string, error) { return fs.ReadLink(f.fs, p) }

// scan is scan.ts scan: the directory root of d as git objects into `into` (blobs and trees; empty
// directories vanish, the root's tree is written even when empty), ignoring what `ignore` names
// (a "/"-separated path from the root). The root tree's CID.
func scan(d dirFS, root string, ignore func(string) bool, into *memBlocks) ([]byte, error) {
	var tree func(dir, rel string) ([]byte, bool, error)
	tree = func(dir, rel string) ([]byte, bool, error) {
		ds, err := d.readDir(dir)
		if err != nil {
			return nil, false, err
		}
		var es []entry
		for _, x := range ds {
			r := x.name
			if rel != "" {
				r = rel + "/" + x.name
			}
			if ignore(r) {
				continue
			}
			p := path.Join(dir, x.name)
			switch x.kind {
			case 'd':
				c, ok, err := tree(p, r)
				if err != nil {
					return nil, false, err
				}
				if ok {
					es = append(es, entry{Mode: modeTree, Name: x.name, CID: c})
				}
			case 'l':
				t, err := d.readLink(p)
				if err != nil {
					return nil, false, err
				}
				b := hashBlob([]byte(t))
				into.put(b.CID, b.Bytes)
				es = append(es, entry{Mode: modeLink, Name: x.name, CID: b.CID})
			case 'f':
				data, err := d.readFile(p)
				if err != nil {
					return nil, false, err
				}
				b := hashBlob(data)
				into.put(b.CID, b.Bytes)
				m := modeFile
				if x.exec {
					m = modeExec
				}
				es = append(es, entry{Mode: m, Name: x.name, CID: b.CID})
			}
		}
		if len(es) == 0 && rel != "" {
			return nil, false, nil
		}
		t, err := hashTree(es)
		if err != nil {
			return nil, false, err
		}
		into.put(t.CID, t.Bytes)
		return t.CID, true, nil
	}
	c, _, err := tree(root, "")
	return c, err
}
