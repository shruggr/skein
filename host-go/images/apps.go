package images

// A system tree read (boot.ts readSystemTree, checkImageApps) and the apps an image installs at
// birth (boot.ts installAtBirth): each app's tree — in the image, beside it, or a release tarball —
// its objects put, planned as an install by messages would be (ReadStoredApp, PlanInstall) against
// the instance as its genesis will stand, and root's own rows (PlanRootRoute).

import (
	"fmt"
	"regexp"
	"strings"
)

// imageApp is one etc/apps.json `install` entry: a directory (path) or a release tarball {url, hash}.
type imageApp struct {
	path      string
	url, hash string
}

func (a imageApp) key() string {
	if a.url != "" || a.hash != "" {
		return a.hash
	}
	return appKey(a.path)
}

func (a imageApp) isDir() bool { return a.url == "" && a.hash == "" }

type imageApps struct {
	install []imageApp
	routes  []any
}

var reHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

const appsWant = `: want {install: [<directory, relative to the image> | {url: <tarball>, hash: <its tree's git id, 40 hex>}], routes?: [<root's own route>]}`

// checkImageApps is boot.ts checkImageApps: etc/apps.json's shape, refused with what it wants.
func checkImageApps(v any, present bool) (*imageApps, error) {
	if !present {
		return nil, nil
	}
	want := fmt.Errorf("%s%s", AppsPath, appsWant)
	if !truthy(v) {
		return nil, want
	}
	inst, _ := field(v, "install")
	list, ok := inst.([]any)
	if !ok {
		return nil, want
	}
	out := &imageApps{}
	for _, a := range list {
		switch x := a.(type) {
		case string:
			if x == "" {
				return nil, want
			}
			out.install = append(out.install, imageApp{path: x})
		case *jsObj:
			u, _ := x.get("url")
			h, _ := x.get("hash")
			us, uok := u.(string)
			hs, hok := h.(string)
			if !uok || !hok || !reHash.MatchString(hs) || len(x.Keys()) != 2 {
				return nil, want
			}
			out.install = append(out.install, imageApp{url: us, hash: hs})
		default:
			return nil, want
		}
	}
	if r, ok := field(v, "routes"); ok {
		rl, isList := r.([]any)
		if !isList {
			return nil, want
		}
		out.routes = rl
	}
	if _, ok := field(v, "reads"); ok {
		return nil, fmt.Errorf("%s: reads: gone — root's own read is a row in `routes` (kind read)", AppsPath)
	}
	keys := make([]string, len(out.install))
	for i, a := range out.install {
		keys[i] = a.key()
	}
	var twice []string
	for i, k := range keys {
		for j := 0; j < i; j++ {
			if keys[j] == k {
				twice = append(twice, k)
				break
			}
		}
	}
	if len(twice) > 0 {
		return nil, fmt.Errorf("%s: %s listed twice", AppsPath, strings.Join(twice, ", "))
	}
	return out, nil
}

// systemTree is boot.ts SystemTree.
type systemTree struct {
	root     []byte
	objects  []treeObj
	config   ConfigSpec
	routes   []Row
	apps     *imageApps
	appTrees map[string][]byte
}

// readSystemTree is boot.ts readSystemTree: a system tree's objects, rows, config and apps.
func readSystemTree(objects Objects, root []byte) (*systemTree, error) {
	all, err := treeObjects(objects, root)
	if err != nil {
		return nil, err
	}
	byCid := map[string]treeObj{}
	for _, o := range all {
		byCid[string(o.CID)] = o
	}
	at := func(p string) (entry, bool) {
		dir := root
		var found entry
		for _, seg := range strings.Split(p, "/") {
			o, ok := byCid[string(dir)]
			if dir == nil || !ok {
				return entry{}, false
			}
			hit := false
			for _, e := range o.entries {
				if e.Name == seg {
					found, hit = e, true
					break
				}
			}
			if !hit {
				return entry{}, false
			}
			if found.Mode == modeTree {
				dir = found.CID
			} else {
				dir = nil
			}
		}
		return found, true
	}
	text := func(e entry, p string) (string, error) {
		b, ok := gitBody(byCid[string(e.CID)].Bytes, "blob")
		if !ok {
			return "", fmt.Errorf("%s: not a file", p)
		}
		return decodeUTF8(b, false), nil
	}
	json := func(p string) (any, bool, error) {
		e, ok := at(p)
		if !ok {
			return nil, false, nil
		}
		t, err := text(e, p)
		if err == nil {
			var v any
			v, err = parseJSON(t)
			if err == nil {
				return v, true, nil
			}
		}
		return nil, false, fmt.Errorf("%s: %s", p, err.Error())
	}

	if _, ok := at(BinDir); ok {
		return nil, fmt.Errorf("%s/: gone (skein next): an image's programs come in its apps (%s)", BinDir, AppsPath)
	}
	for _, g := range GonePaths {
		if _, ok := at(g); ok {
			return nil, fmt.Errorf("%s: the old form is gone (skein next) — name the rows in %s ({kind, path | name, role, checks?, recheck?, handler})", g, RoutesPath)
		}
	}
	routes, ok, err := json(RoutesPath)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: missing (a system tree names its rows)", RoutesPath)
	}
	cv, cok, err := json(ConfigPath)
	if err != nil {
		return nil, err
	}
	config, err := CheckConfig(cv, cok)
	if err != nil {
		return nil, err
	}
	av, aok, err := json(AppsPath)
	if err != nil {
		return nil, err
	}
	apps, err := checkImageApps(av, aok)
	if err != nil {
		return nil, err
	}
	t := &systemTree{root: root, objects: all, config: config, apps: apps}
	if apps != nil {
		t.appTrees = map[string][]byte{}
		for _, a := range apps.install {
			if !a.isDir() {
				continue
			}
			if e, ok := at(a.key()); ok && e.Mode == modeTree {
				t.appTrees[a.key()] = e.CID
			}
		}
	}
	if t.routes, err = RowsOf(routes); err != nil {
		return nil, err
	}
	return t, nil
}

// BootedApp is one app an image installed at birth.
type BootedApp = struct {
	Name, Version string
	Notes         []string
}

// birthStore is the view's store at birth: the records planned so far (local), then the source's
// objects; Has also asks the kernel.
type birthStore struct {
	k       Kernel
	local   *memBlocks
	objects Objects
}

func (s *birthStore) bytes(c []byte) ([]byte, error) {
	if b, ok := s.local.m[string(c)]; ok {
		return b, nil
	}
	b, ok, err := s.objects.Get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("not found: %s", cidText(c))
	}
	return b, nil
}

func (s *birthStore) Bytes(c []byte) ([]byte, error) { return s.bytes(c) }

func (s *birthStore) Has(c []byte) (bool, error) {
	if s.local.has(c) {
		return true, nil
	}
	return s.k.HasBlock(c)
}

type born struct {
	rows   []Row
	heads  map[string][]byte
	grants []GrantOp
	put    int
	apps   []BootedApp
}

// installAtBirth is boot.ts installAtBirth.
func installAtBirth(k Kernel, imageObjects Objects, t *systemTree, s System, c GenesisConfig, resolved map[string][]byte) (*born, error) {
	fetched := newMem()
	objects := anyOf{imageObjects, fetched}
	store := &birthStore{k: k, local: newMem(), objects: objects}
	view := &View{Store: store, Identity: c.Identity, Dispatch: append([]Row{}, s.Routes...)}
	out := &born{heads: map[string][]byte{}, apps: []BootedApp{}}
	put1 := func(r Rec) error {
		has, err := k.HasBlock(r.CID)
		if err != nil {
			return err
		}
		if !has {
			if err := k.PutBlock(r.CID, r.Bytes); err != nil {
				return err
			}
			out.put++
		}
		return nil
	}
	for _, e := range t.apps.install {
		key := e.key()
		tree := t.appTrees[key]
		if tree == nil {
			tree = resolved[key]
		}
		if tree == nil && e.isDir() {
			return nil, fmt.Errorf("%s: %s is not a directory of the image (a directory beside it is read when the image is booted from its directory)", AppsPath, e.path)
		}
		if tree == nil {
			var err error
			if tree, err = appTarball(e, imageObjects, fetched); err != nil {
				return nil, err
			}
		}
		if t.appTrees[key] == nil {
			objs, err := treeObjects(objects, tree)
			if err != nil {
				return nil, err
			}
			for _, o := range objs {
				if err := put1(o.Rec); err != nil {
					return nil, err
				}
			}
		}
		app, err := readStoredApp(store, tree)
		if err != nil {
			return nil, err
		}
		if cfg, ok := c.AppConfig[app.Checked.Name()]; ok && cfg != nil {
			base, _ := app.Checked.Manifest.get("config")
			app.Checked.Manifest.set("config", mergeConfigObj(base, cfg))
		}
		p, err := PlanInstall(app, view, objects)
		if err != nil {
			return nil, err
		}
		for _, r := range p.Records {
			store.local.put(r.CID, r.Bytes)
			if err := put1(r); err != nil {
				return nil, err
			}
		}
		for _, h := range p.Heads {
			out.heads[h.Name] = h.Tree
			heads := []Head{}
			for _, x := range view.Heads {
				if x.Name != h.Name {
					heads = append(heads, x)
				}
			}
			view.Heads = append(heads, Head{Name: h.Name, Root: h.Tree})
		}
		for _, r := range p.Rows {
			out.rows = append(out.rows, r.Row)
			view.Dispatch = append(view.Dispatch, r.Row)
		}
		for _, g := range p.Grants {
			if g.Op == "add" {
				out.grants = append(out.grants, g)
			}
		}
		out.apps = append(out.apps, BootedApp{Name: p.App, Version: p.Version, Notes: p.Notes})
	}
	// Root's own rows (etc/apps.json `routes`), as the kernel takes them.
	own, err := RowsOf(orEmpty(t.apps.routes))
	if err != nil {
		return nil, err
	}
	for _, r := range own {
		for _, x := range view.Dispatch {
			if RowKey(x) == RowKey(r) {
				return nil, fmt.Errorf("%s: routes: %s: another row has it", AppsPath, RowKey(r))
			}
		}
		rows, err := PlanRootRoute(view, "add", r)
		if err != nil {
			return nil, err
		}
		for _, x := range rows {
			out.rows = append(out.rows, x.Row)
			view.Dispatch = append(view.Dispatch, x.Row)
		}
	}
	return out, nil
}

func orEmpty(a []any) []any {
	if a == nil {
		return []any{}
	}
	return a
}
