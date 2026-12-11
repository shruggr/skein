package boot

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
)

func files(t *testing.T, l []any) map[string][2]string {
	t.Helper()
	out := map[string][2]string{}
	for _, x := range l {
		f := x.(map[string]any)
		out[f["path"].(string)] = [2]string{f["mode"].(string), f["blob"].(interface{ String() string }).String()}
	}
	return out
}

// The walk: paths, modes, .git, empty folders, a symlinked root, refusals.
func TestWalk(t *testing.T) {
	d := t.TempDir()
	dir := filepath.Join(d, "app")
	write(t, filepath.Join(dir, "etc", "app.json"), "{}")
	write(t, filepath.Join(dir, "a", "b", "c.txt"), "deep")
	write(t, filepath.Join(dir, ".git", "HEAD"), "ref")
	write(t, filepath.Join(dir, "sub", ".git"), "gitdir: elsewhere")
	for name, mode := range map[string]os.FileMode{"x755": 0o755, "x744": 0o744, "r644": 0o644, "r654": 0o654} {
		write(t, filepath.Join(dir, "bin", name), name)
		os.Chmod(filepath.Join(dir, "bin", name), mode)
	}
	os.MkdirAll(filepath.Join(dir, "empty", "deeper"), 0o755)

	s := newSource()
	l, err := walkDir(s, dir)
	if err != nil {
		t.Fatal(err)
	}
	got := files(t, l)
	var paths []string
	for p := range got {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	want := []string{"a/b/c.txt", "bin/r644", "bin/r654", "bin/x744", "bin/x755", "etc/app.json", "sub/.git"}
	if len(paths) != len(want) {
		t.Fatalf("%v", paths)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("%v", paths)
		}
	}
	for p, m := range map[string]string{"bin/x755": "100755", "bin/x744": "100755", "bin/r644": "100644", "bin/r654": "100644"} {
		if got[p][0] != m {
			t.Errorf("%s: %s", p, got[p][0])
		}
	}
	// git hash-object of "deep" (blob 4\0deep): 2c3f7a3b... checked against sha1 of the object
	if c := gitCID(t, []byte("deep")); got["a/b/c.txt"][1] != c.String() {
		t.Errorf("blob CID %s, want %s", got["a/b/c.txt"][1], c)
	}
	// a symlinked root is followed
	link := filepath.Join(d, "link")
	os.Symlink(dir, link)
	if l2, err := walkDir(newSource(), link); err != nil || len(l2) != len(l) {
		t.Fatalf("%d %v", len(l2), err)
	}
	// a symlink inside, a fifo, a missing root, a file as root
	var fe *FolderError
	os.Symlink(filepath.Join(dir, "etc", "app.json"), filepath.Join(dir, "etc", "link"))
	if _, err := walkDir(newSource(), dir); !errors.As(err, &fe) {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "etc", "link"))
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := walkDir(newSource(), dir); !errors.As(err, &fe) || fe.Why != "not a regular file" {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "fifo"))
	if _, err := walkDir(newSource(), filepath.Join(d, "none")); !errors.As(err, &fe) {
		t.Fatal(err)
	}
	if _, err := walkDir(newSource(), filepath.Join(dir, "etc", "app.json")); !errors.As(err, &fe) || fe.Why != "not a directory" {
		t.Fatal(err)
	}
}

// The source: Get reads the file now and checks it; Has answers the list; given hands the blobs and
// the input object by CID (the source has no write: the kernel's given side is read-only).
func TestSource(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), "first")
	s := newSource()
	if _, err := walkDir(s, dir); err != nil {
		t.Fatal(err)
	}
	c := gitCID(t, []byte("first"))
	b, ok, err := s.Get(c.Bytes())
	if err != nil || !ok || string(b) != "blob 5\x00first" {
		t.Fatalf("%q %v %v", b, ok, err)
	}
	if ok, _ := s.Has(c.Bytes()); !ok {
		t.Error("has")
	}
	other := gitCID(t, []byte("other"))
	if _, ok, err := s.Get(other.Bytes()); ok || err != nil {
		t.Error("an unknown CID answered")
	}
	if ok, _ := s.Has(other.Bytes()); ok {
		t.Error("has other")
	}
	// the {image} call's given side: the walked blob by its CID, and the input object by its own
	g, in, err := s.given(map[string]any{"handle": "x"})
	if err != nil || string(g[string(c.Bytes())]) != "blob 5\x00first" || g[string(in.Bytes())] == nil || len(g) != 2 {
		t.Fatalf("given %d %v", len(g), err)
	}
	// the file changes after the walk: same size, other bytes; then longer
	write(t, filepath.Join(dir, "f"), "fir5t")
	if _, _, err := s.Get(c.Bytes()); err == nil {
		t.Error("a changed file was answered")
	}
	write(t, filepath.Join(dir, "f"), "first and more")
	if _, _, err := s.Get(c.Bytes()); err == nil {
		t.Error("a grown file was answered")
	}
	if _, _, err := s.given(map[string]any{}); err == nil {
		t.Error("a changed file was handed")
	}
}

// walkDir: the walk of the folder dir on disk (an absolute path), as Folder gives it.
func walkDir(s *source, dir string) ([]any, error) {
	im, err := Folder(dir)
	if err != nil {
		return nil, err
	}
	return s.walk(im, im.Root)
}
