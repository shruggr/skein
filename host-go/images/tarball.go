package images

// An app by release tarball (boot.ts appTarball, :510-528): `hash` its tree's git id — the tree the
// image's objects hold already, else fetched from `url` (gzip or plain tar), unpacked in this process
// (archive/tar, compress/gzip: no `tar` program), a tarball holding one directory taken as that
// directory (as a tag's archive is), scanned as `skein install <dir>` reads one (AppIgnore), and
// refused unless its tree is `hash`.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
)

func appTarball(a imageApp, have Objects, into *memBlocks) ([]byte, error) {
	d, _ := hex.DecodeString(a.hash)
	want := sha1Digest(d)
	if _, ok, err := have.Get(want); err != nil {
		return nil, err
	} else if ok {
		return want, nil
	}
	r, err := http.Get(a.url)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode > 299 {
		return nil, fmt.Errorf("%s: %s: %d %s", AppsPath, a.url, r.StatusCode, strings.TrimPrefix(r.Status, strconv.Itoa(r.StatusCode)+" "))
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b {
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		if b, err = io.ReadAll(z); err != nil {
			return nil, err
		}
	}
	fs, err := untar(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %s: not a tarball (%s)", AppsPath, a.url, err.Error())
	}
	root := "."
	if top := fs.dirs["."]; len(top) == 1 {
		for name := range top {
			if fs.kind[name] == 'd' {
				root = name
			}
		}
	}
	got, err := scan(fs, root, cbor.AppIgnore, into)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("%s: %s: its tree is %s, not %s", AppsPath, a.url, hex.EncodeToString(got[4:]), a.hash)
	}
	return got, nil
}

// memTree is an unpacked tarball: paths ("a/b", root ".") by kind, files' bytes and exec bits, links' targets.
type memTree struct {
	dirs  map[string]map[string]bool // dir → its names
	kind  map[string]byte            // path → 'd' | 'f' | 'l'
	data  map[string][]byte
	exec  map[string]bool
	links map[string]string
}

func (m *memTree) readDir(dir string) ([]dirEntry, error) {
	names := make([]string, 0, len(m.dirs[dir]))
	for n := range m.dirs[dir] {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]dirEntry, 0, len(names))
	for _, n := range names {
		p := n
		if dir != "." {
			p = dir + "/" + n
		}
		out = append(out, dirEntry{name: n, kind: m.kind[p], exec: m.exec[p]})
	}
	return out, nil
}

func (m *memTree) readFile(p string) ([]byte, error) { return m.data[clean(p)], nil }
func (m *memTree) readLink(p string) (string, error) { return m.links[clean(p)], nil }

func clean(p string) string { return strings.TrimPrefix(path.Clean(p), "./") }

// untar unpacks a tar archive as tar -x does into an empty directory: leading "/" and "./" dropped,
// parent directories made as needed, a later member over an earlier one, hard links as copies of the
// file they name; a member naming ".." refused.
func untar(b []byte) (*memTree, error) {
	m := &memTree{dirs: map[string]map[string]bool{".": {}}, kind: map[string]byte{".": 'd'}, data: map[string][]byte{}, exec: map[string]bool{}, links: map[string]string{}}
	var mkdir func(p string)
	add := func(p string, k byte) {
		dir, name := path.Split(p)
		dir = strings.TrimSuffix(dir, "/")
		if dir == "" {
			dir = "."
		}
		mkdir(dir)
		m.dirs[dir][name] = true
		if old := m.kind[p]; old == 'd' && k != 'd' {
			delete(m.dirs, p)
		}
		m.kind[p] = k
		if k == 'd' && m.dirs[p] == nil {
			m.dirs[p] = map[string]bool{}
		}
	}
	mkdir = func(p string) {
		if p == "." || m.kind[p] == 'd' {
			return
		}
		add(p, 'd')
	}
	tr := tar.NewReader(bytes.NewReader(b))
	read := false
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		read = true
		name := strings.TrimLeft(h.Name, "/")
		for _, seg := range strings.Split(name, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("%s: member name contains '..'", h.Name)
			}
		}
		p := path.Clean(name)
		if p == "." || p == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			mkdir(p)
		case tar.TypeReg, tar.TypeRegA:
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			add(p, 'f')
			m.data[p] = data
			m.exec[p] = h.Mode&0o100 != 0
		case tar.TypeSymlink:
			add(p, 'l')
			m.links[p] = h.Linkname
		case tar.TypeLink:
			src := path.Clean(strings.TrimLeft(h.Linkname, "/"))
			if m.kind[src] != 'f' {
				return nil, fmt.Errorf("%s: cannot hard link to %s", h.Name, h.Linkname)
			}
			add(p, 'f')
			m.data[p] = m.data[src]
			m.exec[p] = m.exec[src]
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			// headers, not members
		default:
			// fifos, devices: git skips them too
		}
	}
	if !read {
		return nil, errors.New("this does not look like a tar archive")
	}
	return m, nil
}
