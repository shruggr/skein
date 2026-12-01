package cbor

// A directory as git objects (src/runtime/tree.ts hashBlob/hashTree, walked as src/dev/scan.ts
// scan does): files and directories are git objects byte for byte ("blob <len>\0…",
// "tree <len>\0…"), addressed CIDv1(git-raw, sha1 of the whole object).

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

// DefaultIgnore is scan.ts defaultIgnore: `.git` and `node_modules`, anywhere. rel is the
// "/"-separated path from the scanned root. An image directory is hashed with it (boot.ts dirSource).
func DefaultIgnore(rel string) bool {
	base := rel[strings.LastIndexByte(rel, '/')+1:]
	return base == ".git" || base == "node_modules"
}

// AppIgnore is install.ts appIgnore: DefaultIgnore and the Zig build directories `zig-out`,
// `.zig-cache`, `zig-pkg`. An app directory is hashed with it (`skein install <dir>`, an image's
// apps beside it: boot.ts imageDir, appTarball).
func AppIgnore(rel string) bool {
	base := rel[strings.LastIndexByte(rel, '/')+1:]
	return DefaultIgnore(rel) || base == "zig-out" || base == ".zig-cache" || base == "zig-pkg"
}

// TreeHash is the git tree id of the directory root in fsys, as scan.ts computes it: regular files
// as blobs (mode 100755 when the owner's execute bit is set, else 100644), symbolic links as blobs
// of their target (120000; fsys must implement fs.ReadLinkFS), directories as trees (40000), empty
// directories left out (as git does; the root's tree is written even when empty), other kinds of
// entry skipped. ignore, when given, replaces DefaultIgnore (scan.ts ScanOptions.ignore).
func TreeHash(fsys fs.FS, root string, ignore ...func(rel string) bool) (CID, error) {
	skip := DefaultIgnore
	if len(ignore) > 0 && ignore[0] != nil {
		skip = ignore[0]
	}
	c, _, err := hashDir(fsys, root, "", skip)
	return c, err
}

// treeEntry is one entry of a git tree: its mode ("100644", "100755", "120000", "40000",
// "160000"), name, and the object's CID (git-raw).
type treeEntry struct {
	Mode string
	Name string
	CID  CID
}

// blobObject is the git blob object of b ("blob <len>\0" ‖ b).
func blobObject(b []byte) []byte {
	h := "blob " + strconv.Itoa(len(b)) + "\x00"
	return append([]byte(h), b...)
}

// treeObject is the git tree object of entries, in git's order (a directory's name compared as if it
// ended in "/"), refusing what tree.ts hashTree refuses.
func treeObject(entries []treeEntry) ([]byte, error) {
	type keyed struct {
		e   treeEntry
		key []byte
	}
	seen := map[string]bool{}
	ks := make([]keyed, 0, len(entries))
	for _, e := range entries {
		switch e.Mode {
		case "100644", "100755", "120000", "40000", "160000":
		default:
			return nil, fmt.Errorf("bad mode %s for %s", e.Mode, e.Name)
		}
		if e.Name == "" || strings.ContainsAny(e.Name, "/\x00") {
			return nil, fmt.Errorf("bad entry name: %q", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("duplicate entry: %s", e.Name)
		}
		seen[e.Name] = true
		if len(e.CID) != 24 || !bytes.Equal(e.CID[:4], []byte{0x01, CodecGitRaw, hashSHA1, 20}) {
			return nil, fmt.Errorf("not a git object cid: %s", e.CID)
		}
		k := e.Name
		if e.Mode == "40000" {
			k += "/"
		}
		ks = append(ks, keyed{e, []byte(k)})
	}
	sort.Slice(ks, func(i, j int) bool { return bytes.Compare(ks[i].key, ks[j].key) < 0 })
	var body []byte
	for _, k := range ks {
		body = append(body, k.e.Mode...)
		body = append(body, ' ')
		body = append(body, k.e.Name...)
		body = append(body, 0)
		body = append(body, k.e.CID[4:]...)
	}
	h := "tree " + strconv.Itoa(len(body)) + "\x00"
	return append([]byte(h), body...), nil
}

// hashDir: the tree of dir (fsys path), rel its path from the scanned root; ok false when it is
// empty and not the root (it vanishes, as in git).
func hashDir(fsys fs.FS, dir, rel string, skip func(string) bool) (CID, bool, error) {
	ds, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, false, err
	}
	var entries []treeEntry
	for _, d := range ds {
		name := d.Name()
		r := name
		if rel != "" {
			r = rel + "/" + name
		}
		if skip(r) {
			continue
		}
		p := path.Join(dir, name)
		t := d.Type()
		switch {
		case t.IsDir():
			c, ok, err := hashDir(fsys, p, r, skip)
			if err != nil {
				return nil, false, err
			}
			if ok {
				entries = append(entries, treeEntry{Mode: "40000", Name: name, CID: c})
			}
		case t&fs.ModeSymlink != 0:
			target, err := fs.ReadLink(fsys, p)
			if err != nil {
				return nil, false, err
			}
			entries = append(entries, treeEntry{Mode: "120000", Name: name, CID: OfGitRaw(blobObject([]byte(target)))})
		case t.IsRegular():
			info, err := d.Info()
			if err != nil {
				return nil, false, err
			}
			mode := "100644"
			if info.Mode().Perm()&0o100 != 0 {
				mode = "100755"
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil {
				return nil, false, err
			}
			entries = append(entries, treeEntry{Mode: mode, Name: name, CID: blobCID(b)})
		default:
			// fifos, sockets, devices: git skips them too
		}
	}
	if len(entries) == 0 && rel != "" {
		return nil, false, nil
	}
	obj, err := treeObject(entries)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", path.Join("/", rel), err)
	}
	return OfGitRaw(obj), true, nil
}

// blobCID hashes "blob <len>\0" ‖ b without copying b.
func blobCID(b []byte) CID {
	h := sha1.New()
	h.Write([]byte("blob " + strconv.Itoa(len(b)) + "\x00"))
	h.Write(b)
	return v1(CodecGitRaw, hashSHA1, h.Sum(nil))
}
