package images

// The loader against the Node host's own code: host-go/fixtures/boot-vectors.ts writes
// host-go/testdata/images/*.json (and testdata/gen/images/ for the trees that need sibling
// worktrees); every value here must equal Node's to the byte, every refusal its text.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
)

var (
	repo     = filepath.Join("..", "..")
	vecDir   = filepath.Join("..", "testdata", "images")
	genDir   = filepath.Join("..", "testdata", "gen", "images")
	wasmDir  = filepath.Join(repo, "wasm")
	defImage = filepath.Join(repo, "images", "default")
)

func readVec(t *testing.T, path string, v any) bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
	return true
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustCID(t *testing.T, s string) []byte {
	t.Helper()
	c, err := cbor.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustParse(t *testing.T, text string) any {
	t.Helper()
	v, err := parseJSON(text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return v
}

// ---------------------------------------------------------------- manifest, rows, config, trees

func TestManifestVectors(t *testing.T) {
	var cases []struct {
		Name, Text, Manifest, Error string
		Files                       []string
		Problems                    []string
		Sources                     []struct{ Role, Kind, Path, Name string }
	}
	if !readVec(t, filepath.Join(vecDir, "manifest.json"), &cases) {
		t.Fatal("no manifest.json: node --experimental-strip-types --no-warnings host-go/fixtures/boot-vectors.ts")
	}
	for _, c := range cases {
		has := func(p string) bool {
			for _, f := range c.Files {
				if f == p {
					return true
				}
			}
			return false
		}
		got, err := CheckManifest(mustParse(t, c.Text), has)
		if c.Error != "" || c.Problems != nil {
			if err == nil {
				t.Errorf("%s: no refusal; want %q", c.Name, c.Error)
				continue
			}
			if err.Error() != c.Error {
				t.Errorf("%s:\n got %q\nwant %q", c.Name, err.Error(), c.Error)
			}
			if c.Problems != nil {
				me, ok := err.(*ManifestError)
				if !ok || !reflect.DeepEqual(me.Problems, c.Problems) {
					t.Errorf("%s: problems %v, want %v", c.Name, err, c.Problems)
				}
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if s := stringify(got.Manifest, ""); s != c.Manifest {
			t.Errorf("%s: manifest\n got %s\nwant %s", c.Name, s, c.Manifest)
		}
		var srcs []struct{ Role, Kind, Path, Name string }
		for _, s := range got.Sources {
			srcs = append(srcs, struct{ Role, Kind, Path, Name string }{s.Role, s.Kind, s.Path, s.Name})
		}
		if !reflect.DeepEqual(srcs, c.Sources) {
			t.Errorf("%s: sources %v, want %v", c.Name, srcs, c.Sources)
		}
	}
	t.Logf("%d manifest vectors", len(cases))
}

func TestRowVectors(t *testing.T) {
	var cases []struct {
		Text    string
		Problem *string
		Key     *string
		App     *string
	}
	readVec(t, filepath.Join(vecDir, "rows.json"), &cases)
	if len(cases) == 0 {
		t.Fatal("no rows.json")
	}
	for _, c := range cases {
		v := mustParse(t, c.Text)
		want := ""
		if c.Problem != nil {
			want = *c.Problem
		}
		if got := RowProblem(v); got != want {
			t.Errorf("%s: problem %q, want %q", c.Text, got, want)
		}
		if c.Key != nil {
			r := plain(v).(map[string]any)
			if got := RowKey(r); got != *c.Key {
				t.Errorf("%s: key %q, want %q", c.Text, got, *c.Key)
			}
			app := ""
			if c.App != nil {
				app = *c.App
			}
			if got := RowApp(r); got != app {
				t.Errorf("%s: app %q, want %q", c.Text, got, app)
			}
		}
	}
	t.Logf("%d row vectors", len(cases))
}

func TestConfigVectors(t *testing.T) {
	var cases []struct{ Text, Config, Error string }
	readVec(t, filepath.Join(vecDir, "config.json"), &cases)
	if len(cases) == 0 {
		t.Fatal("no config.json")
	}
	for _, c := range cases {
		v := mustParse(t, c.Text)
		_, err := CheckConfig(v, true)
		switch {
		case c.Error != "" && err == nil:
			t.Errorf("%s: no refusal; want %q", c.Text, c.Error)
		case c.Error != "" && err.Error() != c.Error:
			t.Errorf("%s:\n got %q\nwant %q", c.Text, err.Error(), c.Error)
		case c.Error == "" && err != nil:
			t.Errorf("%s: %v", c.Text, err)
		case c.Error == "" && stringify(v, "") != c.Config:
			t.Errorf("%s: %s, want %s", c.Text, stringify(v, ""), c.Config)
		}
	}
	t.Logf("%d config vectors", len(cases))
}

// Every tree: the loader's scan, cbor.TreeHash and Node's scan agree (the image rule and the app rule).
func TestTreeVectors(t *testing.T) {
	var cases []struct{ Dir, Ignore, Tree string }
	readVec(t, filepath.Join(vecDir, "trees.json"), &cases)
	if len(cases) == 0 {
		t.Fatal("no trees.json")
	}
	for _, c := range cases {
		ignore := cbor.DefaultIgnore
		if c.Ignore == "app" {
			ignore = cbor.AppIgnore
		}
		dir := filepath.Join(repo, c.Dir)
		mine, err := scan(fsDir{os.DirFS(dir)}, ".", ignore, newMem())
		if err != nil {
			t.Fatal(err)
		}
		th, err := cbor.TreeHash(os.DirFS(dir), ".", ignore)
		if err != nil {
			t.Fatal(err)
		}
		if cidText(mine) != c.Tree || th.String() != c.Tree {
			t.Errorf("%s (%s): scan %s, TreeHash %s, Node %s", c.Dir, c.Ignore, cidText(mine), th, c.Tree)
		}
	}
	t.Logf("%d trees", len(cases))
}

// ---------------------------------------------------------------- plan

type memView struct{ m map[string][]byte }

func (s memView) Bytes(c []byte) ([]byte, error) {
	if b, ok := s.m[string(c)]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("not found: %s", cidText(c))
}
func (s memView) Has(c []byte) (bool, error) { _, ok := s.m[string(c)]; return ok, nil }

type memObjects map[string][]byte

func (o memObjects) Get(c []byte) ([]byte, bool, error) { b, ok := o[string(c)]; return b, ok, nil }

type planVec struct {
	Name, Op, Error, RootOp, Row string
	App                          json.RawMessage
	View                         struct {
		Blocks   []string
		Heads    []struct{ Name, Root string }
		Dispatch []string
	}
	Modules []string
	Plan    *struct {
		App, Version, Record, RecordCid string
		Records                         []string
		Heads                           []struct{ Name, Tree string }
		Rows                            []struct{ Op, Row string }
		Grants                          []string
		Upgrade                         *string
		Requires, Notes                 []string
		Requests                        []struct{ Path, Body string }
	}
	Rows     []struct{ Op, Row string }
	Grants   []string
	Requests []struct{ Path, Body string }
}

func TestPlanVectors(t *testing.T) {
	var file struct {
		Blocks map[string]string
		Steps  []json.RawMessage
	}
	if !readVec(t, filepath.Join(vecDir, "plan.json"), &file) {
		t.Fatal("no plan.json")
	}
	block := func(c string) []byte {
		h, ok := file.Blocks[c]
		if !ok {
			t.Fatalf("no block %s", c)
		}
		return mustHex(t, h)
	}
	n := 0
	for _, raw := range file.Steps {
		var c planVec
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		var appv struct {
			App *struct {
				Root     string
				Records  []string
				Manifest string
				Files    []string
				Read     map[string]string
			}
		}
		if err := json.Unmarshal(raw, &appv); err != nil {
			// "app" is a string on an uninstall step
			appv.App = nil
		}
		v := &View{Identity: "", Store: memView{map[string][]byte{}}}
		for _, cid := range c.View.Blocks {
			v.Store.(memView).m[string(mustCID(t, cid))] = block(cid)
		}
		for _, h := range c.View.Heads {
			v.Heads = append(v.Heads, Head{Name: h.Name, Root: mustCID(t, h.Root)})
		}
		for _, d := range c.View.Dispatch {
			r, err := cbor.Decode(mustHex(t, d))
			if err != nil {
				t.Fatal(err)
			}
			v.Dispatch = append(v.Dispatch, r.(map[string]any))
		}
		var got error
		switch c.Op {
		case "install":
			a := appv.App
			has := map[string]bool{}
			for _, f := range a.Files {
				has[f] = true
			}
			checked, err := CheckManifest(mustParse(t, a.Manifest), func(p string) bool { return has[p] })
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			read := map[string][]byte{}
			for p, cid := range a.Read {
				read[p] = block(cid)
			}
			tree := &AppTree{Root: mustCID(t, a.Root), Checked: checked, Read: func(p string) ([]byte, bool) { b, ok := read[p]; return b, ok }}
			for _, cid := range a.Records {
				tree.Records = append(tree.Records, Rec{CID: mustCID(t, cid), Bytes: block(cid)})
			}
			mods := memObjects{}
			for _, cid := range c.Modules {
				mods[string(mustCID(t, cid))] = block(cid)
			}
			p, err := PlanInstall(tree, v, mods)
			got = err
			if err == nil && c.Plan != nil {
				checkPlan(t, c.Name, p, c.Plan)
			}
		case "uninstall":
			var name string
			json.Unmarshal(c.App, &name)
			p, err := PlanUninstall(name, v)
			got = err
			if err == nil {
				checkRows(t, c.Name, p.Rows, c.Rows)
				checkGrants(t, c.Name, p.Grants, c.Grants)
				rs, err := UninstallRequests(p)
				if err != nil {
					t.Fatal(err)
				}
				checkRequests(t, c.Name, rs, c.Requests)
			}
		case "root":
			row := plain(mustParse(t, c.Row)).(map[string]any)
			rows, err := PlanRootRoute(v, c.RootOp, row)
			got = err
			if err == nil {
				checkRows(t, c.Name, rows, c.Rows)
			}
		default:
			t.Fatalf("%s: op %q", c.Name, c.Op)
		}
		if c.Error != "" {
			if got == nil || got.Error() != c.Error {
				t.Errorf("%s: error %v, want %q", c.Name, got, c.Error)
			}
		} else if got != nil {
			t.Errorf("%s: %v", c.Name, got)
		}
		n++
	}
	t.Logf("%d plan steps", n)
}

func checkRows(t *testing.T, name string, got []RowOp, want []struct{ Op, Row string }) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d rows, want %d", name, len(got), len(want))
		return
	}
	for i, r := range got {
		b, err := cbor.Encode(r.Row)
		if err != nil {
			t.Fatal(err)
		}
		if r.Op != want[i].Op || hex.EncodeToString(b) != want[i].Row {
			t.Errorf("%s: row %d %s %x, want %s %s", name, i, r.Op, b, want[i].Op, want[i].Row)
		}
	}
}

func checkGrants(t *testing.T, name string, got []GrantOp, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d grants, want %d", name, len(got), len(want))
		return
	}
	for i, g := range got {
		b, _ := cbor.Encode(g.Body())
		if hex.EncodeToString(b) != want[i] {
			t.Errorf("%s: grant %d %x, want %s", name, i, b, want[i])
		}
	}
}

func checkRequests(t *testing.T, name string, got []RootRequest, want []struct{ Path, Body string }) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d requests, want %d", name, len(got), len(want))
		return
	}
	for i, r := range got {
		if r.Path != want[i].Path || hex.EncodeToString(r.Body) != want[i].Body {
			t.Errorf("%s: request %d %s (%d bytes), want %s (%d bytes)", name, i, r.Path, len(r.Body), want[i].Path, len(want[i].Body)/2)
		}
	}
}

func checkPlan(t *testing.T, name string, p *Plan, w *struct {
	App, Version, Record, RecordCid string
	Records                         []string
	Heads                           []struct{ Name, Tree string }
	Rows                            []struct{ Op, Row string }
	Grants                          []string
	Upgrade                         *string
	Requires, Notes                 []string
	Requests                        []struct{ Path, Body string }
}) {
	t.Helper()
	rb, err := cbor.Encode(p.Record)
	if err != nil {
		t.Fatal(err)
	}
	if p.App != w.App || p.Version != w.Version || hex.EncodeToString(rb) != w.Record || cidText(p.RecordCID) != w.RecordCid {
		t.Errorf("%s: app %s %s record %x %s\nwant %s %s record %s %s", name, p.App, p.Version, rb, cidText(p.RecordCID), w.App, w.Version, w.Record, w.RecordCid)
	}
	var recs []string
	for _, r := range p.Records {
		recs = append(recs, cidText(r.CID))
	}
	if strings.Join(recs, " ") != strings.Join(w.Records, " ") {
		t.Errorf("%s: records\n got %v\nwant %v", name, recs, w.Records)
	}
	if len(p.Heads) != len(w.Heads) || p.Heads[0].Name != w.Heads[0].Name || cidText(p.Heads[0].Tree) != w.Heads[0].Tree {
		t.Errorf("%s: heads %v, want %v", name, p.Heads, w.Heads)
	}
	checkRows(t, name, p.Rows, w.Rows)
	checkGrants(t, name, p.Grants, w.Grants)
	if (p.Upgrade == nil) != (w.Upgrade == nil) || (p.Upgrade != nil && *p.Upgrade != *w.Upgrade) {
		t.Errorf("%s: upgrade %v, want %v", name, p.Upgrade, w.Upgrade)
	}
	if strings.Join(p.Requires, ",") != strings.Join(w.Requires, ",") || len(p.Notes) != len(w.Notes) {
		t.Errorf("%s: requires %v notes %v, want %v %v", name, p.Requires, p.Notes, w.Requires, w.Notes)
	}
	rs, err := InstallRequests(p)
	if err != nil {
		t.Fatal(err)
	}
	checkRequests(t, name, rs, w.Requests)
}

// ---------------------------------------------------------------- boot

type bootVec struct {
	Name string
	Src  struct {
		Image    string
		Overlays []string
	}
	Config struct {
		Identity, Handle, Domain, Network string
		Grants                            map[string][]string
		Defaults, Overrides               map[string]string
		AppConfig                         map[string]map[string]any
	}
	Time   [2]int64
	Booted *struct {
		Entry, Tree string
		Objects     int
		Apps        []struct {
			Name, Version string
			Notes         []string
		}
	}
	Bundle, Error string
	Warn          []string
}

// fakeKernel is golden.ts's stand-in: blocks by CID, the log's tip; Put and Append as the kernel's
// `put`/`append` store them (dag-cbor).
type fakeKernel struct {
	blocks map[string][]byte
	tip    []byte
}

func (k *fakeKernel) Tip() ([]byte, error)            { return k.tip, nil }
func (k *fakeKernel) HasBlock(c []byte) (bool, error) { _, ok := k.blocks[string(c)]; return ok, nil }
func (k *fakeKernel) PutBlock(c, b []byte) error      { k.blocks[string(c)] = b; return nil }
func (k *fakeKernel) Put(v any) ([]byte, error) {
	r, err := encodeRec(v)
	k.blocks[string(r.CID)] = r.Bytes
	return r.CID, err
}
func (k *fakeKernel) Append(e map[string]any) ([]byte, error) {
	c, err := k.Put(e)
	k.tip = c
	return c, err
}

// readBundleBlocks reads the bundle form (store.WriteBundle): [u32 len][cid][u32 len][bytes]…, 0, pointers.
func readBundleBlocks(t *testing.T, b []byte) (map[string][]byte, map[string][]byte) {
	t.Helper()
	blocks, ptrs := map[string][]byte{}, map[string][]byte{}
	i := 0
	u32 := func() int { v := binary.LittleEndian.Uint32(b[i:]); i += 4; return int(v) }
	for {
		n := u32()
		if n == 0 {
			break
		}
		c := b[i : i+n]
		i += n
		m := u32()
		blocks[string(c)] = b[i : i+m]
		i += m
	}
	for i < len(b) {
		n := u32()
		name := string(b[i : i+n])
		i += n
		m := u32()
		ptrs[name] = b[i : i+m]
		i += m
	}
	return blocks, ptrs
}

// serveTarballs points every request for the vectors' tarball host at a local server of next.tgz.
func serveTarballs(t *testing.T, host string) {
	tgz, err := os.ReadFile(filepath.Join(vecDir, "next.tgz"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next.tgz" {
			w.Header().Set("content-type", "application/gzip")
			w.Write(tgz)
			return
		}
		w.WriteHeader(404)
	}))
	addr := srv.Listener.Addr().String()
	old := http.DefaultTransport
	http.DefaultTransport = &http.Transport{DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
		if strings.HasPrefix(a, host+":") {
			a = addr
		}
		return (&net.Dialer{}).DialContext(ctx, network, a)
	}}
	t.Cleanup(func() { http.DefaultTransport = old; srv.Close() })
}

func realDir(t *testing.T, rel string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(filepath.Join(repo, rel))
	if err != nil {
		t.Fatal(err)
	}
	d, _ = filepath.Abs(d)
	return d
}

func dirSource(d string) Source {
	return Source{FS: os.DirFS(d), Dir: d, Modules: os.DirFS(wasmDir)}
}

// imageOf builds the vector's image: a complete image, or overlays merged over images/default in turn.
func imageOf(t *testing.T, c bootVec) (Image, error) {
	if c.Src.Image != "" {
		return Load(dirSource(realDir(t, c.Src.Image)))
	}
	img, err := Load(dirSource(realDir(t, "images/default")))
	if err != nil {
		return Image{}, err
	}
	for _, o := range c.Src.Overlays {
		if img, err = Overlay(img, Source{FS: os.DirFS(realDir(t, o)), Dir: realDir(t, o)}); err != nil {
			return Image{}, err
		}
	}
	return img, nil
}

func configOf(c bootVec, warn *[]string) GenesisConfig {
	return GenesisConfig{
		Identity: c.Config.Identity, Handle: c.Config.Handle, Domain: c.Config.Domain, Network: c.Config.Network,
		Grants: c.Config.Grants, Defaults: c.Config.Defaults, Overrides: c.Config.Overrides, AppConfig: c.Config.AppConfig,
		Warn: func(l string) { *warn = append(*warn, l) },
	}
}

func loadBootVecs(t *testing.T, dir string) ([]bootVec, string) {
	var file struct {
		Tarball struct{ Host string }
		Cases   []bootVec
	}
	if !readVec(t, filepath.Join(dir, "boot.json"), &file) {
		return nil, ""
	}
	return file.Cases, file.Tarball.Host
}

func checkBooted(t *testing.T, c bootVec, b Booted, warn []string) {
	t.Helper()
	w := c.Booted
	if cidText(b.Entry) != w.Entry || cidText(b.Tree) != w.Tree || b.Objects != w.Objects {
		t.Errorf("%s: booted entry %s tree %s objects %d\n            want %s %s %d", c.Name, cidText(b.Entry), cidText(b.Tree), b.Objects, w.Entry, w.Tree, w.Objects)
	}
	if (b.Apps == nil) != (w.Apps == nil) || len(b.Apps) != len(w.Apps) {
		t.Errorf("%s: apps %v, want %v", c.Name, b.Apps, w.Apps)
	} else {
		for i := range b.Apps {
			if b.Apps[i].Name != w.Apps[i].Name || b.Apps[i].Version != w.Apps[i].Version || len(b.Apps[i].Notes) != len(w.Apps[i].Notes) {
				t.Errorf("%s: app %d %v, want %v", c.Name, i, b.Apps[i], w.Apps[i])
			}
		}
	}
	if strings.Join(warn, "\n") != strings.Join(c.Warn, "\n") {
		t.Errorf("%s: warn %q, want %q", c.Name, warn, c.Warn)
	}
}

// Before the machine (GK): boot over golden.ts's stand-in kernel — every block it puts is in Node's
// set with the same bytes, and the set holds nothing else but what the kernel's own `append` adds.
func TestBootFake(t *testing.T) {
	for _, dir := range []string{vecDir, genDir} {
		cases, host := loadBootVecs(t, dir)
		if cases == nil {
			t.Logf("%s: absent (sibling worktrees: run boot-vectors.ts with them present)", dir)
			continue
		}
		if host != "" {
			serveTarballs(t, host)
		}
		for _, c := range cases {
			var warn []string
			k := &fakeKernel{blocks: map[string][]byte{}}
			img, err := imageOf(t, c)
			var b Booted
			if err == nil {
				b, err = boot(k, img, configOf(c, &warn), c.Time)
			}
			if err == nil && c.Name == "r-haslog" {
				_, err = boot(k, img, configOf(c, &warn), c.Time)
			}
			if c.Error != "" {
				if err == nil || err.Error() != c.Error {
					t.Errorf("%s: error %v\n want %q", c.Name, err, c.Error)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", c.Name, err)
				continue
			}
			checkBooted(t, c, b, warn)
			bundle, err := os.ReadFile(filepath.Join(dir, "bundles", c.Bundle))
			if err != nil {
				t.Fatal(err)
			}
			node, _ := readBundleBlocks(t, bundle)
			for k2, v := range k.blocks {
				if nb, ok := node[k2]; !ok || !bytes.Equal(nb, v) {
					t.Errorf("%s: block %s not in Node's set as put", c.Name, cidText([]byte(k2)))
				}
			}
			// What the kernel's own `append` adds: the state record (its `log` the entry) and its log index.
			var extra []string
			state := false
			for k2, v := range node {
				if _, ok := k.blocks[k2]; ok {
					continue
				}
				extra = append(extra, cidText([]byte(k2)))
				if d, err := cbor.Decode(v); err == nil {
					if m, ok := d.(map[string]any); ok && m["kind"] == "skein-state" && bytes.Equal(m["log"].(cbor.CID), b.Entry) {
						state = true
					}
				}
			}
			if len(extra) != 2 || !state {
				t.Errorf("%s: Node's set has blocks the loader did not put beyond the kernel's state record and log index: %v", c.Name, extra)
			}
		}
		t.Logf("%s: %d boot cases", dir, len(cases))
	}
}
