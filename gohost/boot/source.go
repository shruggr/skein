package boot

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/store"
)

// FolderError: the walk could not take a folder (a symlink or another non-regular entry inside it,
// a root that is missing or not a directory, an unreadable entry, a file that changed while it was
// read, an image path that is not absolute). Nothing was booted.
type FolderError struct{ Path, Why string }

func (e *FolderError) Error() string { return e.Path + ": " + e.Why }

// ErrReadOnly: a write to the folder source (skein_boot only reads its source).
var ErrReadOnly = errors.New("boot: the folder source is read-only")

// Image: an image to boot from — the folder Root (a slash path, fs.ValidPath) of FS. An install entry
// the kernel asks for is the folder the entry's text names, relative to Root (an absolute text: from
// FS's own root). Folder gives one on disk; the stock host's own (gohost/hostimage) is an embed.FS.
type Image struct {
	FS   fs.FS
	Root string
	disk bool // FS is the disk from "/" (Folder): a path is shown with its leading "/"
}

// Folder: the image folder at dir, an absolute path on disk.
func Folder(dir string) (Image, error) {
	if !filepath.IsAbs(dir) {
		return Image{}, &FolderError{dir, "the image folder must be an absolute path"}
	}
	return Image{FS: os.DirFS("/"), Root: rel(filepath.ToSlash(filepath.Clean(dir))), disk: true}, nil
}

// rel: an absolute slash path as a path inside the FS rooted at "/".
func rel(p string) string {
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return "."
	}
	return p
}

// entry: the folder an install entry's text names — a path act only.
func (im Image) entry(e string) string {
	if path.IsAbs(e) {
		return rel(path.Clean(e))
	}
	return path.Join(im.Root, e)
}

// show: p as an error names it.
func (im Image) show(p string) string {
	if im.disk {
		return "/" + p
	}
	return p
}

// file: one walked file — where it is in its FS, its size when it was hashed, its git blob CID; or a
// file the host wrote itself (data: its bytes, no FS).
type file struct {
	fsys fs.FS
	path string
	show string
	size int64
	blob cid.Cid
	data []byte
}

// source is the store.Store handed to skein_boot as `src`: the walked folders' files as git blob
// objects, read from their FS when the kernel asks for them. Nothing of it is ever written to the
// database; the kernel copies into the new instance only the blobs it keeps.
type source struct {
	mu    sync.Mutex
	files map[string]file // by the CID's bytes
}

func newSource() *source { return &source{files: map[string]file{}} }

// walk: every regular file under the folder root of im's FS as {path, mode, blob}, each hashed as a
// stream and added to the source. A directory named .git (below the root) is skipped; a .git FILE is
// taken (the kernel drops it). A symlink or any other non-regular entry inside the tree refuses the
// folder. The root itself is a location: a root that is a symlink to a directory is followed.
func (s *source) walk(im Image, root string) ([]any, error) {
	st, err := fs.Stat(im.FS, root)
	if err != nil {
		return nil, &FolderError{im.show(root), err.Error()}
	}
	if !st.IsDir() {
		return nil, &FolderError{im.show(root), "not a directory"}
	}
	var out []any
	err = fs.WalkDir(im.FS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return &FolderError{im.show(p), err.Error()}
		}
		if d.IsDir() {
			if p != root && d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return &FolderError{im.show(p), "a symbolic link (skein_boot takes regular files only)"}
		}
		if !d.Type().IsRegular() {
			return &FolderError{im.show(p), "not a regular file"}
		}
		info, err := d.Info()
		if err != nil {
			return &FolderError{im.show(p), err.Error()}
		}
		c, err := s.add(im, p, info.Size())
		if err != nil {
			return err
		}
		r := p
		if root != "." {
			r = strings.TrimPrefix(p, root+"/")
		}
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		out = append(out, map[string]any{"path": r, "mode": mode, "blob": c})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// add: hash the file at p of im's FS (size bytes when listed) as a git blob, streaming, and keep
// where it is.
func (s *source) add(im Image, p string, size int64) (cid.Cid, error) {
	f, err := im.FS.Open(p)
	if err != nil {
		return cid.Undef, &FolderError{im.show(p), err.Error()}
	}
	defer f.Close()
	h := sha1.New()
	h.Write(prefix(size))
	n, err := io.Copy(h, f)
	if err != nil {
		return cid.Undef, &FolderError{im.show(p), err.Error()}
	}
	if n != size {
		return cid.Undef, &FolderError{im.show(p), "changed while it was read"}
	}
	c, err := blobCID(h)
	if err != nil {
		return cid.Undef, err
	}
	s.mu.Lock()
	if _, ok := s.files[string(c.Bytes())]; !ok {
		s.files[string(c.Bytes())] = file{fsys: im.FS, path: p, show: im.show(p), size: size, blob: c}
	}
	s.mu.Unlock()
	return c, nil
}

// addBytes: a file the host made (not in an FS) as a git blob; its CID.
func (s *source) addBytes(b []byte) (cid.Cid, error) {
	h := sha1.New()
	h.Write(prefix(int64(len(b))))
	h.Write(b)
	c, err := blobCID(h)
	if err != nil {
		return cid.Undef, err
	}
	s.mu.Lock()
	if _, ok := s.files[string(c.Bytes())]; !ok {
		s.files[string(c.Bytes())] = file{size: int64(len(b)), blob: c, data: append([]byte(nil), b...)}
	}
	s.mu.Unlock()
	return c, nil
}

func prefix(size int64) []byte { return []byte("blob " + strconv.FormatInt(size, 10) + "\x00") }

// blobCID: CIDv1, codec git-raw, multihash sha1 of the git object hashed into h.
func blobCID(h hash.Hash) (cid.Cid, error) {
	m, err := mh.Encode(h.Sum(nil), mh.SHA1)
	if err != nil {
		return cid.Undef, err
	}
	return cid.NewCidV1(cid.GitRaw, m), nil
}

// Get: the git blob object of a walked file, read now and checked against the CID asked; a file
// whose bytes no longer hash to it is an error (it changed after the walk).
func (s *source) Get(c []byte) ([]byte, bool, error) {
	s.mu.Lock()
	f, ok := s.files[string(c)]
	s.mu.Unlock()
	if !ok {
		return nil, false, nil
	}
	pre := prefix(f.size)
	obj := make([]byte, len(pre)+int(f.size))
	copy(obj, pre)
	if f.data != nil {
		copy(obj[len(pre):], f.data)
		return obj, true, nil
	}
	r, err := f.fsys.Open(f.path)
	if err != nil {
		return nil, false, fmt.Errorf("boot: %s: %w", f.show, err)
	}
	defer r.Close()
	if _, err := io.ReadFull(r, obj[len(pre):]); err != nil {
		return nil, false, fmt.Errorf("boot: %s changed after the walk: %w", f.show, err)
	}
	if n, _ := r.Read(make([]byte, 1)); n != 0 {
		return nil, false, fmt.Errorf("boot: %s changed after the walk: it grew", f.show)
	}
	h := sha1.New()
	h.Write(obj)
	got, err := blobCID(h)
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(got.Bytes(), f.blob.Bytes()) {
		return nil, false, fmt.Errorf("boot: %s changed after the walk: it no longer hashes to %s", f.show, f.blob)
	}
	return obj, true, nil
}

// Has: whether a walked file has this CID.
func (s *source) Has(c []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.files[string(c)]
	return ok, nil
}

// Pointer: the source has none.
func (s *source) Pointer(string) ([]byte, bool, error) { return nil, false, nil }

func (s *source) Put([]byte, []byte) error                { return ErrReadOnly }
func (s *source) Begin() error                            { return ErrReadOnly }
func (s *source) Rollback() error                         { return ErrReadOnly }
func (s *source) SetPointer(string, []byte, []byte) error { return ErrReadOnly }
func (s *source) Commit() error                           { return ErrReadOnly }

// The source holds no index keys (the boot reads only its blocks).
func (s *source) Key([]byte) ([]byte, bool, error)                   { return nil, false, nil }
func (s *source) Keys([]byte, []byte, int, bool) ([]store.KV, error) { return nil, nil }
func (s *source) PutKey([]byte, []byte) error                        { return ErrReadOnly }
func (s *source) DeleteKey([]byte) error                             { return ErrReadOnly }
func (s *source) ClearKeys() error                                   { return ErrReadOnly }
func (s *source) Replay() error                                      { return ErrReadOnly }
