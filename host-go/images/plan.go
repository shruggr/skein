package images

// The install's plan (src/host/plan.ts:20-360): what installing, updating or uninstalling an app hands
// the instance as root — requests to the kernel's operation rows (/kernel/objects, /kernel/head,
// /kernel/route, /kernel/grant) — read from a view of the instance: its heads, its route table and its
// store by CID. An image's install at birth (Boot) plans with the same code.

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
)

// KernelPaths are the kernel's operation rows' paths (plan.ts KERNEL_PATHS).
var KernelPaths = struct{ Objects, Head, Route, Grant, Claim string }{
	"/kernel/objects", "/kernel/head", "/kernel/route", "/kernel/grant", "/kernel/claim",
}

// ViewStore is what a plan reads of the instance's store: blocks by CID (an absent block is an error
// from Bytes, false from Has).
type ViewStore interface {
	Bytes(cid []byte) ([]byte, error)
	Has(cid []byte) (bool, error)
}

// Head is a head and its root record.
type Head struct {
	Name string
	Root []byte
}

// View is plan.ts InstanceView: the instance's store (read only), identity (hex), every head and its
// root, and the route table now.
type View struct {
	Store    ViewStore
	Identity string
	Heads    []Head
	Dispatch []Row
}

// AppTree is plan.ts AppTree: an app's tree — its root, the git objects to send (none for a tree the
// instance holds: blobs and trees in any order, the root among them), its manifest checked, and its
// files as the install reads them.
type AppTree struct {
	Root    []byte
	Records []Rec
	Checked *Checked
	Read    func(rel string) ([]byte, bool)
}

// RowOp is a row change for the kernel's route operation: {op, row}.
type RowOp struct {
	Op  string // "add" | "remove"
	Row Row
}

// HeadOp is {name, tree} for the kernel's head operation.
type HeadOp struct {
	Name string
	Tree []byte
}

// CallGrant and ServiceGrant are the two kinds of call permission (plan.ts GrantOp).
type CallGrant struct{ Caller, Callee, Name string }
type ServiceGrant struct{ Caller, Service string }

// GrantOp is a grant the install hands the kernel's grant operation: exactly one of Calls, Service.
type GrantOp struct {
	Op      string // "add" | "remove"
	Calls   *CallGrant
	Service *ServiceGrant
}

func (g GrantOp) key() string {
	if g.Calls != nil {
		return "calls " + g.Calls.Caller + " " + g.Calls.Callee + " " + g.Calls.Name
	}
	return "service " + g.Service.Caller + " " + g.Service.Service
}

// Body is the grant's dag-cbor value.
func (g GrantOp) Body() map[string]any {
	if g.Calls != nil {
		return map[string]any{"op": g.Op, "calls": map[string]any{"caller": g.Calls.Caller, "callee": g.Calls.Callee, "name": g.Calls.Name}}
	}
	return map[string]any{"op": g.Op, "service": map[string]any{"caller": g.Service.Caller, "service": g.Service.Service}}
}

// Plan is what an install sends, in order (plan.ts Plan).
type Plan struct {
	App, Version string
	Record       map[string]any // the app record (dag-cbor values)
	RecordCID    []byte
	Records      []Rec // the records the store lacks: objects, modules, program records, the app record
	Heads        []HeadOp
	Rows         []RowOp
	Grants       []GrantOp
	Upgrade      *string // an install over an earlier version: its version
	Requires     []string
	Notes        []string
}

// RootRequest is one of root's requests: the operation row's path and the body (dag-cbor).
type RootRequest struct {
	Path string
	Body []byte
}

// AppHead is plan.ts appHead: `<name>/app`.
func AppHead(name string) string { return name + "/app" }

func viewGet(s ViewStore, c []byte) (any, bool) {
	b, err := s.Bytes(c)
	if err != nil {
		return nil, false
	}
	v, err := cbor.Decode(b)
	if err != nil {
		return nil, false
	}
	return v, true
}

func headRoot(heads []Head, name string) []byte {
	for _, h := range heads {
		if h.Name == name {
			return h.Root
		}
	}
	return nil
}

// appRecordIn is plan.ts appRecordIn: the app record head `<name>/app` names, if it is one.
func appRecordIn(v *View, name string) (map[string]any, []byte) {
	root := headRoot(v.Heads, AppHead(name))
	if root == nil {
		return nil, nil
	}
	r, ok := viewGet(v.Store, root)
	if m, isMap := r.(map[string]any); ok && isMap && m["kind"] == "app" {
		return m, root
	}
	return nil, nil
}

// MergeConfig is plan.ts mergeConfig: over's keys merged into base, per key one level deep.
func MergeConfig(base map[string]any, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for _, k := range keysOf(over) {
		x := over[k]
		b := out[k]
		if isMap(x) && isMap(b) {
			m := map[string]any{}
			for _, kk := range keysOf(b) {
				m[kk], _ = field(b, kk)
			}
			for _, kk := range keysOf(x) {
				m[kk], _ = field(x, kk)
			}
			out[k] = m
		} else {
			out[k] = x
		}
	}
	return out
}

// mergeConfigObj is mergeConfig on a manifest's (ordered) config.
func mergeConfigObj(base any, over map[string]any) *jsObj {
	out := newObj()
	for _, k := range keysOf(base) {
		v, _ := field(base, k)
		out.set(k, v)
	}
	for _, k := range keysOf(over) {
		x := over[k]
		b, _ := out.get(k)
		if isMap(x) && isMap(b) {
			m := newObj()
			for _, kk := range keysOf(b) {
				v, _ := field(b, kk)
				m.set(kk, v)
			}
			for _, kk := range keysOf(x) {
				v, _ := field(x, kk)
				m.set(kk, v)
			}
			out.set(k, m)
		} else {
			out.set(k, x)
		}
	}
	return out
}

// grantsOf is plan.ts grantsOf: the grants a manifest asks for (its calls and services), as adds.
func grantsOf(caller string, manifest *jsObj) []GrantOp {
	var out []GrantOp
	if calls, ok := manifest.get("calls"); ok && isMap(calls) {
		for _, callee := range keysOf(calls) {
			names, _ := field(calls, callee)
			if names == "*" {
				out = append(out, GrantOp{Op: "add", Calls: &CallGrant{caller, callee, "*"}})
				continue
			}
			list, _ := names.([]any)
			for _, n := range list {
				out = append(out, GrantOp{Op: "add", Calls: &CallGrant{caller, callee, jsString(n, true)}})
			}
		}
	}
	if sv, ok := manifest.get("services"); ok {
		list, _ := sv.([]any)
		for _, s := range list {
			out = append(out, GrantOp{Op: "add", Service: &ServiceGrant{caller, jsString(s, true)}})
		}
	}
	return out
}

// grantsHeld is plan.ts grantsHeld: what the grants head holds for caller, as adds.
func grantsHeld(v *View, caller string) []GrantOp {
	var out []GrantOp
	root := headRoot(v.Heads, "grants")
	if root == nil {
		return nil
	}
	g, ok := viewGet(v.Store, root)
	if !ok {
		return nil
	}
	if calls, ok := field(g, "calls"); ok {
		by, _ := field(calls, caller)
		for _, callee := range keysOf(by) {
			names, _ := field(by, callee)
			list, _ := names.([]any)
			for _, n := range list {
				out = append(out, GrantOp{Op: "add", Calls: &CallGrant{caller, callee, jsString(n, true)}})
			}
		}
	}
	if sv, ok := field(g, "services"); ok {
		mine, _ := field(sv, caller)
		list, _ := mine.([]any)
		for _, s := range list {
			out = append(out, GrantOp{Op: "add", Service: &ServiceGrant{caller, jsString(s, true)}})
		}
	}
	return out
}

// objectProto: what `name in obj` finds on any object (Object.prototype's properties).
var objectProto = map[string]bool{"constructor": true, "__defineGetter__": true, "__defineSetter__": true, "hasOwnProperty": true,
	"__lookupGetter__": true, "__lookupSetter__": true, "isPrototypeOf": true, "propertyIsEnumerable": true, "toString": true,
	"valueOf": true, "__proto__": true, "toLocaleString": true}

func hasProgram(programs any, role string) bool {
	_, ok := field(programs, role)
	return ok || objectProto[role]
}

// fnProblem is plan.ts fnProblem: whether ref names a program of the app being installed or of an installed app.
func fnProblem(ref string, selfName string, selfPrograms map[string]any, v *View) string {
	parts := strings.Split(ref, ".")
	app := parts[0]
	var programs any
	if app == selfName {
		programs = selfPrograms
	} else if rec, _ := appRecordIn(v, app); rec != nil {
		if p, ok := rec["programs"]; ok && truthy(p) {
			programs = p
		}
	}
	if programs == nil {
		return fmt.Sprintf("%s: no app %s is installed", ref, app)
	}
	if len(parts) == 3 {
		if !hasProgram(programs, parts[1]) {
			return fmt.Sprintf("%s: app %s has no program %s", ref, app, parts[1])
		}
	} else if len(keysOf(programs)) != 1 {
		return fmt.Sprintf("%s: app %s has several programs: name <app>.<role>.<fn>", ref, app)
	}
	return ""
}

// wiring is plan.ts wiring: the rows an app record asks for; each check must name an installed app's program.
func wiring(name string, programs map[string]any, routes []any, v *View) ([]RowOp, error) {
	var out []RowOp
	for _, r := range routes {
		row, _ := plain(r).(map[string]any)
		refs := []string{}
		h, _ := row["handler"]
		refs = append(refs, jsString(h, true))
		if c, ok := row["checks"].([]any); ok {
			for _, x := range c {
				refs = append(refs, jsString(x, true))
			}
		}
		if rc, ok := row["recheck"]; ok && truthy(rc) {
			refs = append(refs, jsString(rc, true))
		}
		for _, ref := range refs {
			if why := fnProblem(ref, name, programs, v); why != "" {
				return nil, fmt.Errorf("row %s: %s", RowKey(row), why)
			}
		}
		out = append(out, RowOp{Op: "add", Row: row})
	}
	return out, nil
}

func sameRow(a, b Row) bool {
	x, err1 := cbor.Encode(a)
	y, err2 := cbor.Encode(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// programsOf is plan.ts programsOf: the program records of the tree's programs, the modules to send,
// and role → record.
func programsOf(t *AppTree, v *View, extra Objects) (map[string]any, []Rec, error) {
	programs := map[string]any{}
	var records []Rec
	file := func(p string) ([]byte, error) {
		b, ok := t.Read(p)
		if !ok {
			return nil, fmt.Errorf("%s: not in the tree", p)
		}
		return b, nil
	}
	app := t.Checked.Name()
	for _, src := range t.Checked.Sources {
		var module []byte
		if src.Kind == "wasm" {
			b, err := file(src.Path)
			if err != nil {
				return nil, nil, err
			}
			if wasmKind(b) == "" {
				return nil, nil, fmt.Errorf("%s: not a wasm module or component", src.Path)
			}
			module = cbor.OfRaw(b)
			records = append(records, Rec{CID: module, Bytes: b})
		} else {
			b, err := file(src.Path)
			if err != nil {
				return nil, nil, err
			}
			text := jsTrim(decodeUTF8(b, true))
			c, perr := parseCID(text)
			if perr != nil {
				return nil, nil, fmt.Errorf("%s: not a CID: %s", src.Path, stringify(text, ""))
			}
			module = c
			if len(c) < 2 || c[1] != cbor.CodecRaw {
				return nil, nil, fmt.Errorf("%s: %s is not a raw module CID", src.Path, cidText(c))
			}
			has, err := v.Store.Has(c)
			if err != nil {
				return nil, nil, err
			}
			if !has {
				mb, ok, err := extra.Get(c)
				if err != nil {
					return nil, nil, err
				}
				if !ok {
					return nil, nil, fmt.Errorf("%s: names %s, which neither the instance nor this host holds", src.Path, cidText(c))
				}
				records = append(records, Rec{CID: c, Bytes: mb})
			}
		}
		var meta any = newObj()
		if mf, ok := t.Read("bin/" + src.Name + ".json"); ok {
			m, err := parseJSON(decodeUTF8(mf, true))
			if err != nil {
				return nil, nil, err
			}
			if m == nil {
				return nil, nil, fmt.Errorf("Cannot read properties of null (reading 'inputs')")
			}
			meta = m
		}
		rec, err := encodeRec(programRecord(src.Name, module, meta, app))
		if err != nil {
			return nil, nil, err
		}
		programs[src.Role] = cbor.CID(rec.CID)
		records = append(records, rec)
	}
	return programs, records, nil
}

// parseCID is cid.ts parse (multiformats CID.parse): base32 `b…`, base58btc `z…` and `Qm…` (v0), base36 `k…`.
func parseCID(s string) ([]byte, error) {
	if s == "" || !strings.ContainsRune("bzkQ", rune(s[0])) {
		return nil, fmt.Errorf("To parse non base32, base36 or base58btc encoded CID multibase decoder must be provided")
	}
	c, err := cbor.Parse(s)
	if err != nil {
		return nil, err
	}
	if c[0] == 0x12 && s[0] != 'Q' { // v0 binary form begins with the sha2-256 multihash code
		return nil, fmt.Errorf("Version 0 CID string must not include multibase prefix")
	}
	return c, nil
}

// PlanInstall is plan.ts planInstall: every check, then what installing t into the instance v reads sends.
// modules: where a bin/<x>.cid program's module may come from when the instance lacks it.
func PlanInstall(t *AppTree, v *View, modules Objects) (*Plan, error) {
	m := t.Checked.Manifest
	name := t.Checked.Name()
	var installed []any
	for _, h := range v.Heads {
		if !strings.HasSuffix(h.Name, "/app") || h.Name == AppHead(name) {
			continue
		}
		r, ok := viewGet(v.Store, h.Root)
		if ok {
			if kind, _ := field(r, "kind"); kind == "app" {
				p, _ := field(r, "provides")
				installed = append(installed, p)
			}
		}
	}
	var requires []string
	if rq, ok := m.get("requires"); ok {
		for _, x := range rq.([]any) {
			requires = append(requires, x.(string))
		}
	}
	if missing := missingInterfaces(requires, installed); len(missing) > 0 {
		them := "it"
		if len(missing) > 1 {
			them = "them"
		}
		return nil, fmt.Errorf("requires %s: no installed app provides %s", strings.Join(missing, ", "), them)
	}
	before, _ := appRecordIn(v, name)
	if before == nil && headRoot(v.Heads, AppHead(name)) != nil {
		return nil, fmt.Errorf("head %s exists and its root is not an app record: another use of the name", AppHead(name))
	}
	programs, progRecords, err := programsOf(t, v, modules)
	if err != nil {
		return nil, err
	}
	rest := m.clone()
	rest.del("programs")
	rest.set("programs", newObj())
	rest.set("tree", nil)
	recObj := roundTrip(rest).(*jsObj)
	record := plain(recObj).(map[string]any)
	record["programs"] = programs
	record["tree"] = cbor.CID(t.Root)
	if before != nil {
		if st, ok := before["state"]; ok && truthy(st) {
			record["state"] = st
		}
	}
	app, err := encodeRec(record)
	if err != nil {
		return nil, err
	}

	routes, _ := recObj.m["routes"].([]any)
	want, err := wiring(name, programs, routes, v)
	if err != nil {
		return nil, err
	}
	for _, r := range want {
		if why := RowProblem(r.Row); why != "" {
			return nil, fmt.Errorf("row %s: %s", RowKey(r.Row), why)
		}
	}
	// No row may take a key a kernel row, root's own or another app's has.
	taken := map[string]string{}
	for _, r := range v.Dispatch {
		if owner := RowApp(r); owner != name {
			if owner != "" {
				taken[RowKey(r)] = "app " + owner
			} else {
				taken[RowKey(r)] = "the kernel or root's own"
			}
		}
	}
	for _, r := range want {
		if who, ok := taken[RowKey(r.Row)]; ok {
			return nil, fmt.Errorf("row %s: %s has it", RowKey(r.Row), who)
		}
	}
	// An earlier version: the rows ITS manifest declared that this one does not ask for are removed;
	// any other row naming the app (an image's root row, a row root added) is left.
	rows := append([]RowOp{}, want...)
	if before != nil {
		keep := map[string]bool{}
		for _, r := range want {
			keep[RowKey(r.Row)] = true
		}
		declared := map[string]bool{}
		if br, ok := before["routes"].([]any); ok {
			for _, r := range br {
				if rm, ok := r.(map[string]any); ok {
					declared[RowKey(rm)] = true
				} else {
					declared[RowKey(Row{})] = true
				}
			}
		}
		for _, r := range v.Dispatch {
			if RowApp(r) == name && declared[RowKey(r)] && !keep[RowKey(r)] {
				rows = append(rows, RowOp{Op: "remove", Row: r})
			}
		}
	}
	// Only what changes: a row the instance has as asked is not sent again.
	have := map[string]Row{}
	for _, r := range v.Dispatch {
		have[RowKey(r)] = r
	}
	var sendRows []RowOp
	for _, r := range rows {
		cur, ok := have[RowKey(r.Row)]
		if r.Op == "remove" {
			if ok {
				sendRows = append(sendRows, r)
			}
			continue
		}
		if !ok || !sameRow(cur, r.Row) {
			sendRows = append(sendRows, r)
		}
	}
	// Records the store has are not sent again: blobs, then trees (the root last), modules and program records, the app record.
	isTree := func(r Rec) bool { return len(r.Bytes) >= 5 && decodeUTF8(r.Bytes[:5], false) == "tree " }
	var ordered []Rec
	for _, r := range t.Records {
		if !isTree(r) {
			ordered = append(ordered, r)
		}
	}
	for _, r := range t.Records {
		if isTree(r) && !bytes.Equal(r.CID, t.Root) {
			ordered = append(ordered, r)
		}
	}
	for _, r := range t.Records {
		if bytes.Equal(r.CID, t.Root) {
			ordered = append(ordered, r)
		}
	}
	ordered = append(append(ordered, progRecords...), app)
	var all []Rec
	seen := map[string]bool{}
	for _, r := range ordered {
		if seen[string(r.CID)] {
			continue
		}
		seen[string(r.CID)] = true
		has, err := v.Store.Has(r.CID)
		if err != nil {
			return nil, err
		}
		if !has {
			all = append(all, r)
		}
	}
	asked := grantsOf(name, m)
	askedKeys := map[string]bool{}
	for _, g := range asked {
		askedKeys[g.key()] = true
	}
	grants := append([]GrantOp{}, asked...)
	if before != nil {
		for _, g := range grantsHeld(v, name) {
			if !askedKeys[g.key()] {
				g.Op = "remove"
				grants = append(grants, g)
			}
		}
	}
	p := &Plan{
		App: name, Version: t.Checked.Version(), Record: record, RecordCID: app.CID, Records: all,
		Heads: []HeadOp{{Name: AppHead(name), Tree: app.CID}}, Rows: sendRows, Grants: grants,
		Requires: requires, Notes: []string{},
	}
	if p.Requires == nil {
		p.Requires = []string{}
	}
	if before != nil {
		u := jsString(before["version"], true)
		if _, ok := before["version"]; !ok {
			u = "undefined"
		}
		p.Upgrade = &u
	}
	return p, nil
}

// InstallRequests is plan.ts installRequests: a plan as root's requests, in order — the objects
// bundles, the head, the rows (removes first), the grants.
func InstallRequests(p *Plan) ([]RootRequest, error) {
	var out []RootRequest
	bundles, err := chunk(p.Records, BundleLimit)
	if err != nil {
		return nil, err
	}
	for _, b := range bundles {
		out = append(out, RootRequest{Path: KernelPaths.Objects, Body: b})
	}
	for _, h := range p.Heads {
		b, err := cbor.Encode(map[string]any{"name": h.Name, "tree": cbor.CID(h.Tree)})
		if err != nil {
			return nil, err
		}
		out = append(out, RootRequest{Path: KernelPaths.Head, Body: b})
	}
	rows := append([]RowOp{}, p.Rows...)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Op != rows[j].Op && rows[i].Op == "remove" })
	for _, r := range rows {
		b, err := cbor.Encode(map[string]any{"op": r.Op, "row": r.Row})
		if err != nil {
			return nil, err
		}
		out = append(out, RootRequest{Path: KernelPaths.Route, Body: b})
	}
	for _, g := range p.Grants {
		b, err := cbor.Encode(g.Body())
		if err != nil {
			return nil, err
		}
		out = append(out, RootRequest{Path: KernelPaths.Grant, Body: b})
	}
	return out, nil
}

// UninstallPlan is plan.ts UninstallPlan.
type UninstallPlan struct {
	App    string
	Record map[string]any
	Rows   []RowOp
	Grants []GrantOp
}

// PlanUninstall is plan.ts planUninstall: every row whose handler is the app's, removed; its grants
// taken back; its heads left.
func PlanUninstall(name string, v *View) (*UninstallPlan, error) {
	rec, _ := appRecordIn(v, name)
	if rec == nil {
		return nil, fmt.Errorf("%s: no app installed under that head", name)
	}
	p := &UninstallPlan{App: name, Record: rec}
	for _, r := range v.Dispatch {
		if RowApp(r) == name {
			p.Rows = append(p.Rows, RowOp{Op: "remove", Row: r})
		}
	}
	for _, g := range grantsHeld(v, name) {
		g.Op = "remove"
		p.Grants = append(p.Grants, g)
	}
	return p, nil
}

// UninstallRequests is plan.ts uninstallRequests.
func UninstallRequests(p *UninstallPlan) ([]RootRequest, error) {
	var out []RootRequest
	for _, r := range p.Rows {
		b, err := cbor.Encode(map[string]any{"op": r.Op, "row": r.Row})
		if err != nil {
			return nil, err
		}
		out = append(out, RootRequest{Path: KernelPaths.Route, Body: b})
	}
	for _, g := range p.Grants {
		b, err := cbor.Encode(g.Body())
		if err != nil {
			return nil, err
		}
		out = append(out, RootRequest{Path: KernelPaths.Grant, Body: b})
	}
	return out, nil
}

// PlanRootRoute is plan.ts planRootRoute: root's own row (an image's etc/apps.json `routes`, `skein
// routes`): one route add or remove; refused at a key an app's row has (by the caller), each check and
// the handler naming an installed app's program.
func PlanRootRoute(v *View, op string, row Row) ([]RowOp, error) {
	if why := RowProblem(row); why != "" {
		return nil, fmt.Errorf("row %s: %s", RowKey(row), why)
	}
	k := RowKey(row)
	var held Row
	for _, r := range v.Dispatch {
		if RowKey(r) == k {
			held = r
			break
		}
	}
	if op == "add" {
		var fs []string
		if c, ok := row["checks"].([]any); ok {
			for _, x := range c {
				fs = append(fs, x.(string))
			}
		}
		if rc, ok := row["recheck"]; ok && truthy(rc) {
			fs = append(fs, rc.(string))
		}
		if h := row["handler"].(string); !strings.HasPrefix(h, "kernel.") {
			fs = append(fs, h)
		}
		for _, f := range fs {
			parts := strings.Split(f, ".")
			app := parts[0]
			rec, _ := appRecordIn(v, app)
			if rec == nil {
				return nil, fmt.Errorf("row %s: %s: no app %s is installed", k, f, app)
			}
			programs := rec["programs"]
			if len(parts) == 3 {
				if !hasProgram(programs, parts[1]) {
					return nil, fmt.Errorf("row %s: %s: app %s has no such program", k, f, app)
				}
			} else if len(keysOf(programs)) != 1 {
				return nil, fmt.Errorf("row %s: %s: app %s has no such program", k, f, app)
			}
		}
	} else if held == nil {
		return nil, fmt.Errorf("row %s: no row there", k)
	}
	if op == "remove" {
		return []RowOp{{Op: op, Row: held}}, nil
	}
	return []RowOp{{Op: op, Row: row}}, nil
}

// ReadStoredApp is plan.ts readStoredApp: the app whose tree the store holds, read and checked; only
// the files the install reads are fetched (the manifest, and what its programs name).
func ReadStoredApp(s ViewStore, tree []byte) (*AppTree, error) {
	return readStoredApp(viewReader{s}, tree)
}

type viewReader struct{ s ViewStore }

func (r viewReader) bytes(c []byte) ([]byte, error) { return r.s.Bytes(c) }

func readStoredApp(s blockReader, tree []byte) (*AppTree, error) {
	files := map[string][]byte{}
	var walk func(t []byte, at string) error
	walk = func(t []byte, at string) error {
		es, err := readTree(s, t)
		if err != nil {
			return err
		}
		for _, e := range es {
			p := e.Name
			if at != "" {
				p = at + "/" + e.Name
			}
			switch e.Mode {
			case modeTree:
				if err := walk(e.CID, p); err != nil {
					return err
				}
			case modeFile, modeExec:
				files[p] = e.CID
			}
		}
		return nil
	}
	if err := walk(tree, ""); err != nil {
		return nil, err
	}
	mc, ok := files["etc/app.json"]
	if !ok {
		return nil, fmt.Errorf("%s: no etc/app.json (an app is a tree with a manifest: docs/APPS.md §2)", cidText(tree))
	}
	mb, err := readBlob(s, mc)
	if err != nil {
		return nil, err
	}
	json, err := parseJSON(decodeUTF8(mb, true))
	if err != nil {
		return nil, fmt.Errorf("etc/app.json: %s", err.Error())
	}
	checked, err := CheckManifest(json, func(rel string) bool { _, ok := files[rel]; return ok })
	if err != nil {
		return nil, err
	}
	read := map[string][]byte{}
	for _, src := range checked.Sources {
		for _, p := range []string{src.Path, "bin/" + src.Name + ".json"} {
			if c, ok := files[p]; ok {
				if _, done := read[p]; done {
					continue
				}
				b, err := readBlob(s, c)
				if err != nil {
					return nil, err
				}
				read[p] = b
			}
		}
	}
	return &AppTree{Root: tree, Checked: checked, Read: func(rel string) ([]byte, bool) { b, ok := read[rel]; return b, ok }}, nil
}
