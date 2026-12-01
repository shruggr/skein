package images

// Image sources (boot.ts:79-84, :366-382, :436-502): a tree in an fs.FS — a directory (os.DirFS and
// its real path, so the apps etc/apps.json names beside it are read from there) or embedded files —
// hashed into git objects in memory, with the apps it names beside it, optionally a set of raw
// modules by CID (the repo's wasm/: boot.ts wasmDirObjects).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
)

// The paths of a system tree (boot.ts:46-53).
const (
	BinDir     = "bin"
	ConfigPath = "etc/config.json"
	RoutesPath = "etc/routes.json"
	AppsPath   = "etc/apps.json"
)

// GonePaths are the forms gone, refused (boot.ts GONE).
var GonePaths = []string{"etc/dispatch.json", "etc/subscriptions.json", "etc/reads.json"}

// Source is an image's tree: FS (its root is the image), Dir its real path on disk ("" for embedded
// files: an etc/apps.json entry outside the image is then refused at boot, as boot.ts:274 refuses a
// non-directory), Modules optional raw modules by CID (a directory of .wasm/.zip files: wasmDirObjects).
type Source struct {
	FS      fs.FS
	Dir     string
	Modules fs.FS
}

// Image is a loaded image: its tree, its objects, and the apps it names by a directory outside it
// (appKey → tree CID) — boot.ts BootSource {kind: "tree"}.
type Image struct {
	Root    []byte
	Objects Objects
	Apps    map[string][]byte
}

// Resolver gives an image by the name a create names (router.ts:1251-1265): "" or "default" the
// default image; any other a complete or an overlay image.
type Resolver func(name string) (Image, error)

// appKey is boot.ts appKey for a directory entry: posix.normalize(path) without a trailing "/".
func appKey(a string) string {
	if a == "" {
		return "."
	}
	return strings.TrimSuffix(path.Clean(a), "/")
}

func outside(key string) bool {
	return strings.HasPrefix(key, "/") || key == ".." || strings.HasPrefix(key, "../")
}

// Load is boot.ts imageSource/imageDir: the image's tree scanned (DefaultIgnore), and each app its
// etc/apps.json names by a directory outside it scanned from there as `skein install <dir>` reads one
// (AppIgnore) — only for a directory source.
func Load(s Source) (Image, error) {
	objects := newMem()
	root, err := scan(fsDir{s.FS}, ".", cbor.DefaultIgnore, objects)
	if err != nil {
		return Image{}, err
	}
	apps := map[string][]byte{}
	b, err := fs.ReadFile(s.FS, AppsPath)
	if err == nil {
		v, perr := parseJSON(decodeUTF8(b, false))
		if perr != nil {
			return Image{}, fmt.Errorf("%s: %s", AppsPath, perr.Error())
		}
		list, err := checkImageApps(v, true)
		if err != nil {
			return Image{}, err
		}
		for _, a := range list.install {
			if a.url != "" || !outside(a.key()) || s.Dir == "" {
				continue
			}
			dir := a.path
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(s.Dir, dir)
			}
			c, err := scan(fsDir{os.DirFS(filepath.Clean(dir))}, ".", cbor.AppIgnore, objects)
			if err != nil {
				return Image{}, err
			}
			apps[a.key()] = c
		}
	} else if !isNotExist(err) {
		return Image{}, err
	}
	var obj Objects = objects
	if s.Modules != nil {
		obj = anyOf{objects, modulesOf(s.Modules)}
	}
	return Image{Root: root, Objects: obj, Apps: apps}, nil
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// IsOverlay is boot.ts isOverlayImage: a tree with no etc/routes.json is an overlay (merged over the
// default image before boot); one with it is a complete image.
func IsOverlay(s Source) bool {
	_, err := fs.Stat(s.FS, RoutesPath)
	return err != nil
}

// Overlay is boot.ts overlayImage: an overlay image merged over base (mergeImages); the apps each
// names beside it kept, by appKey.
func Overlay(base Image, s Source) (Image, error) {
	own, err := Load(s)
	if err != nil {
		return Image{}, err
	}
	merged := newMem()
	objects := anyOf{merged, base.Objects, own.Objects}
	root, err := mergeImages(objects, base.Root, own.Root, merged)
	if err != nil {
		return Image{}, err
	}
	apps := map[string][]byte{}
	for k, v := range base.Apps {
		apps[k] = v
	}
	for k, v := range own.Apps {
		apps[k] = v
	}
	return Image{Root: root, Objects: objects, Apps: apps}, nil
}

// modulesOf is boot.ts wasmDirObjects: the .wasm and .zip files of a directory, by their raw CIDs.
func modulesOf(dir fs.FS) Objects {
	return &moduleDir{fs: dir}
}

type moduleDir struct {
	fs   fs.FS
	byID map[string]string
}

func (m *moduleDir) Get(c []byte) ([]byte, bool, error) {
	if len(c) < 2 || c[1] != cbor.CodecRaw {
		return nil, false, nil
	}
	if m.byID == nil {
		m.byID = map[string]string{}
		ds, err := fs.ReadDir(m.fs, ".")
		if err != nil {
			return nil, false, err
		}
		for _, d := range ds {
			if n := d.Name(); strings.HasSuffix(n, ".wasm") || strings.HasSuffix(n, ".zip") {
				b, err := fs.ReadFile(m.fs, n)
				if err != nil {
					return nil, false, err
				}
				m.byID[string(cbor.OfRaw(b))] = n
			}
		}
	}
	n, ok := m.byID[string(c)]
	if !ok {
		return nil, false, nil
	}
	b, err := fs.ReadFile(m.fs, n)
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

// mergeImages is boot.ts mergeImages: every path of `over` added to `base`; a directory in both
// merged; a file in both must be the same blob, except etc/apps.json, whose `install` and `routes`
// are joined (an app in both refused; a root route of `over` at a route of `base`'s replaces it).
func mergeImages(objects Objects, base, over []byte, out *memBlocks) ([]byte, error) {
	tree := func(c []byte) ([]entry, error) {
		b, err := need(objects, c, "an image tree")
		if err != nil {
			return nil, err
		}
		return parseTree(b, c)
	}
	blob := func(c []byte, p string) (string, error) {
		b, err := need(objects, c, p)
		if err != nil {
			return "", err
		}
		body, ok := gitBody(b, "blob")
		if !ok {
			return "", fmt.Errorf("%s: not a file", p)
		}
		return decodeUTF8(body, false), nil
	}
	var merge func(a, b []byte, at string) ([]byte, error)
	merge = func(a, b []byte, at string) ([]byte, error) {
		ta, err := tree(a)
		if err != nil {
			return nil, err
		}
		var order []string
		entries := map[string]entry{}
		for _, e := range ta {
			if _, ok := entries[e.Name]; !ok {
				order = append(order, e.Name)
			}
			entries[e.Name] = e
		}
		tb, err := tree(b)
		if err != nil {
			return nil, err
		}
		for _, e := range tb {
			p := e.Name
			if at != "" {
				p = at + "/" + e.Name
			}
			had, ok := entries[e.Name]
			if !ok || string(had.CID) == string(e.CID) {
				if !ok {
					order = append(order, e.Name)
				}
				entries[e.Name] = e
				continue
			}
			if had.Mode == modeTree && e.Mode == modeTree {
				c, err := merge(had.CID, e.CID, p)
				if err != nil {
					return nil, err
				}
				entries[e.Name] = entry{Mode: e.Mode, Name: e.Name, CID: c}
				continue
			}
			if p == AppsPath && had.Mode != modeTree && e.Mode != modeTree {
				c, err := mergeApps(blob, had.CID, e.CID, p, out)
				if err != nil {
					return nil, err
				}
				entries[e.Name] = entry{Mode: e.Mode, Name: e.Name, CID: c}
				continue
			}
			return nil, fmt.Errorf("images: %s is in both images (a merge adds paths; it does not replace one)", p)
		}
		es := make([]entry, 0, len(order))
		for _, n := range order {
			es = append(es, entries[n])
		}
		t, err := hashTree(es)
		if err != nil {
			return nil, err
		}
		out.put(t.CID, t.Bytes)
		return t.CID, nil
	}
	return merge(base, over, "")
}

// mergeApps: two etc/apps.json joined (boot.ts:413-425), written as JSON.stringify(…, null, 2) + "\n".
func mergeApps(blob func([]byte, string) (string, error), a, b []byte, p string, out *memBlocks) ([]byte, error) {
	ta, err := blob(a, p)
	if err != nil {
		return nil, err
	}
	x, err := parseJSON(ta)
	if err != nil {
		return nil, err
	}
	tb, err := blob(b, p)
	if err != nil {
		return nil, err
	}
	y, err := parseJSON(tb)
	if err != nil {
		return nil, err
	}
	list := func(v any, k string) []any {
		l, _ := field(v, k)
		a, _ := l.([]any)
		return a
	}
	key := func(v any) string {
		if s, ok := v.(string); ok {
			return appKey(s)
		}
		h, _ := field(v, "hash")
		return jsString(h, true)
	}
	theirs := map[string]bool{}
	for _, a := range list(y, "install") {
		theirs[key(a)] = true
	}
	var both []string
	for _, a := range list(x, "install") {
		if theirs[key(a)] {
			both = append(both, key(a))
		}
	}
	if len(both) > 0 {
		return nil, fmt.Errorf("%s: %s installed by both images", AppsPath, strings.Join(both, ", "))
	}
	rowKeyOf := func(r any) string {
		m, _ := plain(r).(map[string]any)
		if m == nil {
			m = Row{}
		}
		return RowKey(m)
	}
	mine := map[string]bool{}
	for _, r := range list(y, "routes") {
		mine[rowKeyOf(r)] = true
	}
	var routes []any
	for _, r := range list(x, "routes") {
		if !mine[rowKeyOf(r)] {
			routes = append(routes, r)
		}
	}
	routes = append(routes, list(y, "routes")...)
	o := newObj()
	o.set("install", append(append([]any{}, list(x, "install")...), list(y, "install")...))
	if len(routes) > 0 {
		o.set("routes", routes)
	}
	h := hashBlob([]byte(stringify(o, "  ") + "\n"))
	out.put(h.CID, h.Bytes)
	return h.CID, nil
}

// ---------------------------------------------------------------- named images

var reImageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Named is the Resolver of a host with the default image and a directory of images (router.ts
// namedImage/imageDir, :1251-1275): "" or "default" → def; `<name>` → the directory
// `<imagesDir>/<name>` (its real path), an overlay (no etc/routes.json) merged over def, else a
// complete image. Each call reads the directory again.
func Named(def Source, imagesDir string) Resolver {
	return func(name string) (Image, error) {
		if name == "" || name == "default" {
			return Load(def)
		}
		dir := imageDirOf(imagesDir, name)
		if dir == "" {
			more := ""
			if imagesDir != "" {
				more = " and the images in " + imagesDir
			}
			return Image{}, fmt.Errorf("image %s: this host has the default image%s", stringify(name, ""), more)
		}
		s := Source{FS: os.DirFS(dir), Dir: dir}
		if IsOverlay(s) {
			base, err := Load(def)
			if err != nil {
				return Image{}, err
			}
			return Overlay(base, s)
		}
		return Load(s)
	}
}

func imageDirOf(imagesDir, name string) string {
	if imagesDir == "" || !reImageName.MatchString(name) {
		return ""
	}
	d, err := filepath.EvalSymlinks(filepath.Join(imagesDir, name))
	if err != nil {
		return ""
	}
	if abs, err := filepath.Abs(d); err == nil {
		d = abs
	}
	st, err := os.Stat(d)
	if err != nil || !st.IsDir() {
		return ""
	}
	return d
}
