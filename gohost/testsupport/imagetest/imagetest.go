// Package imagetest makes test instances the one way an instance is made (plan-ka-stage5 C-2): the
// {image} arrival. A Spec — a system tree's rows, its apps, grants, defaults, identity and handle —
// becomes the call's given read side (every file's git blob and the boot input object, by CID bytes)
// and the input object's CID, for pool.Pool.Image or kernel.Kernel.Enter({image}). The kernel's
// install rules decide everything (kernel-zig/src/boot_rules.zig, boot_manifest.zig): this package
// only writes the files a folder would hold — etc/routes.json, etc/config.json, etc/apps.json and,
// per app, etc/app.json and bin/<name>.wasm, and etc/kernel.wasm (the kernel the instance starts with,
// plan-ka-kernelcode: the shipped kernel unless the Spec names another or none) — and hands every app
// up front in the input's `apps` (no `need` round trip).
//
// It imports nothing of the host's but dagcbor and kernelwasm, so the kernel's own tests can use it.
package imagetest

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernelwasm"
)

// Program: one program of an app — the role it is reached by ("<app>.<role>.<fn>"), the file name
// bin/<Name>.wasm (Name: Role when empty; the program record's name), its module.
type Program struct {
	Role string
	Name string
	Wasm []byte
}

// App: one app, installed from outside the image (entry "/apps/<Name>"), as its etc/app.json says.
type App struct {
	Name     string
	Version  string // "0.1.0" when empty
	Programs []Program
	Routes   []any             // the manifest's routes (rows under /<Name>)
	Services []string          // e.g. "signer", "chain"
	Requires []string          // interfaces, "<name>/<major>"
	Provides []any             // the manifest's provides
	Calls    map[string]any    // the manifest's calls
	Roles    map[string]string // the app's declared roles
	Files    map[string][]byte // other files of the app's tree, by path
}

// Spec: a test instance.
type Spec struct {
	Rows     []any               // the system tree's etc/routes.json (root's rows; any path)
	Apps     []App               // installed in this order (etc/apps.json install)
	Grants   map[string][]string // etc/config.json grants: {role: [identity key hex]}
	Defaults map[string]string   // etc/config.json defaults
	Identity []byte              // the instance key, 33 bytes compressed
	Handle   string
	Files    map[string][]byte // other files of the image, by path
	// Kernel: the image's etc/kernel.wasm (the app `kernel`, `kernel/code`); nil: the shipped kernel
	// (kernelwasm), as the stock host adds it to an image that carries none.
	Kernel []byte
	// NoKernel: no etc/kernel.wasm at all (the instance names no kernel: plan-ka-kernelcode test 7).
	NoKernel bool
}

// Built: a Spec as the {image} call takes it.
type Built struct {
	Given map[string][]byte // every block the call may read: the files' git blobs and the input object, by CID bytes
	Input cid.Cid           // the boot input object's CID
	// Kernel: the image's etc/kernel.wasm, the code that runs the {image} call (pool.Pool.Image's
	// kernel); nil with Spec.NoKernel.
	Kernel []byte
}

// Arrival: the {image} arrival of b.
func (b Built) Arrival() map[string]any { return map[string]any{"image": b.Input} }

// Entry: the install entry of the app named name.
func Entry(name string) string { return "/apps/" + name }

// Build: s as the {image} call's given side and input.
func Build(s Spec) (Built, error) {
	given := map[string][]byte{}
	file := func(path string, b []byte, mode string) map[string]any {
		c, obj := Blob(b)
		given[string(c.Bytes())] = obj
		return map[string]any{"path": path, "mode": mode, "blob": c}
	}
	jsonFile := func(path string, v any) (map[string]any, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("imagetest: %s: %w", path, err)
		}
		return file(path, b, "100644"), nil
	}
	var image []any
	rows := s.Rows
	if rows == nil {
		rows = []any{}
	}
	f, err := jsonFile("etc/routes.json", rows)
	if err != nil {
		return Built{}, err
	}
	image = append(image, f)
	if len(s.Grants) > 0 || len(s.Defaults) > 0 {
		conf := map[string]any{}
		if len(s.Grants) > 0 {
			conf["grants"] = s.Grants
		}
		if len(s.Defaults) > 0 {
			conf["defaults"] = s.Defaults
		}
		f, err := jsonFile("etc/config.json", conf)
		if err != nil {
			return Built{}, err
		}
		image = append(image, f)
	}
	apps := map[string]any{}
	if len(s.Apps) > 0 {
		install := make([]string, len(s.Apps))
		for i, a := range s.Apps {
			install[i] = Entry(a.Name)
			files, err := appFiles(a, file, jsonFile)
			if err != nil {
				return Built{}, err
			}
			apps[Entry(a.Name)] = files
		}
		f, err := jsonFile("etc/apps.json", map[string]any{"install": install})
		if err != nil {
			return Built{}, err
		}
		image = append(image, f)
	}
	files := map[string][]byte{}
	for p, b := range s.Files {
		files[p] = b
	}
	if _, ok := files["etc/kernel.wasm"]; !ok && !s.NoKernel {
		k := s.Kernel
		if k == nil {
			k = kernelwasm.Bytes()
		}
		files["etc/kernel.wasm"] = k
	}
	kern := files["etc/kernel.wasm"]
	for _, p := range sortedKeys(files) {
		image = append(image, file(p, files[p], "100644"))
	}
	in := map[string]any{"image": image, "apps": apps, "identity": s.Identity, "handle": s.Handle}
	b, err := dagcbor.Encode(in)
	if err != nil {
		return Built{}, err
	}
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		return Built{}, err
	}
	given[string(c.Bytes())] = b
	return Built{Given: given, Input: c, Kernel: kern}, nil
}

// WithKernel: an image's walked file list (each {path, mode, blob}) with the shipped kernel as
// etc/kernel.wasm, its git blob put in given — as the stock host's boot adds it to an image that
// carries none (plan-ka-kernelcode A1, A6) — and the kernel's bytes, for pool.Pool.Image.
func WithKernel(given map[string][]byte, files []any) ([]any, []byte) {
	c, obj := Blob(kernelwasm.Bytes())
	given[string(c.Bytes())] = obj
	return append(files, map[string]any{"path": "etc/kernel.wasm", "mode": "100644", "blob": c}), kernelwasm.Bytes()
}

// MustBuild: Build, or the test fails.
func MustBuild(t testing.TB, s Spec) Built {
	t.Helper()
	b, err := Build(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func appFiles(a App, file func(string, []byte, string) map[string]any, jsonFile func(string, any) (map[string]any, error)) ([]any, error) {
	version := a.Version
	if version == "" {
		version = "0.1.0"
	}
	programs := map[string]any{}
	var files []any
	for _, p := range a.Programs {
		name := p.Name
		if name == "" {
			name = p.Role
		}
		path := "bin/" + name + ".wasm"
		programs[p.Role] = path
		files = append(files, file(path, p.Wasm, "100644"))
	}
	m := map[string]any{"kind": "app", "name": a.Name, "version": version, "programs": programs}
	if a.Routes != nil {
		m["routes"] = a.Routes
	}
	if a.Services != nil {
		m["services"] = a.Services
	}
	if a.Requires != nil {
		m["requires"] = a.Requires
	}
	if a.Provides != nil {
		m["provides"] = a.Provides
	}
	if a.Calls != nil {
		m["calls"] = a.Calls
	}
	if a.Roles != nil {
		m["roles"] = a.Roles
	}
	f, err := jsonFile("etc/app.json", m)
	if err != nil {
		return nil, err
	}
	files = append(files, f)
	for _, p := range sortedKeys(a.Files) {
		files = append(files, file(p, a.Files[p], "100644"))
	}
	return files, nil
}

func sortedKeys(m map[string][]byte) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// Blob: b as a git blob — its CID (git-raw, sha1) and its object ("blob <n>\0" ‖ b).
func Blob(b []byte) (cid.Cid, []byte) {
	obj := append([]byte("blob "+strconv.Itoa(len(b))+"\x00"), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		panic(err)
	}
	return cid.NewCidV1(cid.GitRaw, h), obj
}

// Next: the test app "next" (kernel-zig/test/call/next.wasm, its one program role "main", named
// "next"): rows reach it as "next.main.<fn>".
func Next(wasm []byte) App {
	return App{Name: "next", Programs: []Program{{Role: "main", Name: "next", Wasm: wasm}}}
}

// Probe: the test app "probe" (kernel-zig/test/call/probe.wasm, its one program role "probe").
func Probe(wasm []byte) App {
	return App{Name: "probe", Programs: []Program{{Role: "probe", Wasm: wasm}}}
}
