package images

// The app manifest (src/host/manifest.ts:40-293): etc/app.json in an app's tree, checked for the
// install (PlanInstall; an image's apps at birth). Pure: the tree is asked only whether a path exists.

import (
	"fmt"
	"regexp"
	"strings"
)

// ManifestError is manifest.ts ManifestError: every problem found, one per line.
type ManifestError struct{ Problems []string }

func (e *ManifestError) Error() string {
	return "etc/app.json:\n  " + strings.Join(e.Problems, "\n  ")
}

// ProgramSource is where a role's program comes from: bin/<name>.wasm or bin/<name>.cid.
type ProgramSource struct{ Role, Kind, Path, Name string }

// Checked is a manifest checked (manifest.ts Checked): the manifest as installed (its key order
// kept; `routes`, `provides`, `requires` normalised) and its programs' sources in the manifest's order.
type Checked struct {
	Manifest *jsObj
	Sources  []ProgramSource
}

// Name and Version of the checked manifest.
func (c *Checked) Name() string    { s, _ := c.Manifest.m["name"].(string); return s }
func (c *Checked) Version() string { s, _ := c.Manifest.m["version"].(string); return s }

// ReservedNames are manifest.ts RESERVED_NAMES.
var ReservedNames = []string{"kernel", "grants", "main", "root", "user", "anyone", "routes", "dispatch"}

var goneFields = []struct{ k, why string }{
	{"handler", "the form before #77 is gone: name routes"},
	{"boxes", "the form before #77 is gone: name routes"},
	{"heads", "the form before #77 is gone: an app writes only heads under its own name"},
	{"dispatch", "gone: name `routes` (skein next rows: {kind, path | name, role, checks?, recheck?, handler})"},
	{"reads", "gone: a read is a row of kind read"},
	{"filters", `gone (skein next): a check is a function a row names in ` + "`checks`" + ` ("<app>.<fn>")`},
	{"start", "gone (skein next): nothing is sent into an app's box at install"},
	{"stop", "gone (skein next): nothing is sent into an app's box at uninstall"},
}

var notRowFields = []struct{ k, why string }{
	{"transport", "gone (skein next): a row has a kind (request, read, event), not a transport"},
	{"address", "gone (skein next): name `path` (request, read) or `name` (event)"},
	{"filters", `gone (skein next): name ` + "`checks`" + ` ("<app>.<fn>")`},
	{"filter", "gone: name `checks`"},
	{"program", `name the handler: "<app>.<fn>"`},
	{"fn", `name the handler: "<app>.<fn>"`},
	{"sender", "gone: a row names its `role`"},
	{"app", "the app is its handler's"},
}

var (
	reRole      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	reFn        = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reSemver    = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
	reInterface = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*/\d+$`)
	reParty     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	reProgram   = regexp.MustCompile(`^bin/([A-Za-z0-9._-]+)\.(wasm|cid)$`)
	reFuncName  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	reScheme    = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)
	reEncoded   = regexp.MustCompile(`(?i)%(2e|2f|5c|00)`)
	reLeadSlash = regexp.MustCompile(`^/+`)
	reSlashes   = regexp.MustCompile(`/{2,}`)
)

var shapeTypes = []string{"string", "int", "ms", "bytes", "cid", "bool", "map", "any"}

// Services are the kernel services a manifest may ask for; MaxCallName the longest call name (bytes).
var Services = []string{"signer"}

const MaxCallName = 256

func isCallName(v any) bool {
	s, ok := v.(string)
	return ok && s != "" && len(s) <= MaxCallName && !strings.Contains(s, "\x00")
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// shapeProblem is manifest.ts shapeProblem.
func shapeProblem(shape any, at string) string {
	switch x := shape.(type) {
	case string:
		if contains(shapeTypes, x) {
			return ""
		}
		return fmt.Sprintf("%s: unknown type %s (%s, [shape], {key: shape})", at, stringify(x, ""), strings.Join(shapeTypes, ", "))
	case []any:
		if len(x) == 1 {
			return shapeProblem(x[0], at+"[]")
		}
		return at + ": an array shape names one element shape"
	}
	if isMap(shape) {
		for _, k := range keysOf(shape) {
			v, _ := field(shape, k)
			if p := shapeProblem(v, at+"."+k); p != "" {
				return p
			}
		}
		return ""
	}
	return at + ": a shape is a type name, [shape] or {key: shape}"
}

// appPath is manifest.ts appPath: a row's path as served, relative to /<app>/.
func appPath(app string, p any) (string, error) {
	s, ok := p.(string)
	if !ok {
		return "", fmt.Errorf("not text")
	}
	if reScheme.MatchString(s) {
		return "", fmt.Errorf("%s is a URL or a scheme, not a path under /%s/", stringify(s, ""), app)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r == '\\' || r == 0 || r == '?' || r == '#' || jsSpace(r) }) || reEncoded.MatchString(s) {
		return "", fmt.Errorf("%s: a backslash, NUL, space, query, fragment or an encoded dot or slash", stringify(s, ""))
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." || seg == "." {
			return "", fmt.Errorf(`%s: a "." or ".." segment`, stringify(s, ""))
		}
	}
	rest := reSlashes.ReplaceAllString(reLeadSlash.ReplaceAllString(s, ""), "/")
	return "/" + app + "/" + rest, nil
}

// appName is manifest.ts appName: an event row's name as served, relative to the app.
func appName(app string, n any) (string, error) {
	s, ok := n.(string)
	if !ok {
		return "", fmt.Errorf("not text")
	}
	if s == "" || s == app {
		return app, nil
	}
	if strings.ContainsFunc(s, func(r rune) bool { return jsSpace(r) || r <= 0x1f || r == 0x7f }) {
		return "", fmt.Errorf("name %s: whitespace or a control character", stringify(s, ""))
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf(`name %s: an empty, "." or ".." segment (no name outside %s/)`, stringify(s, ""), app)
		}
	}
	return app + "/" + s, nil
}

// ownRefProblem: whether ref names a program of this app (its roles), when it is this app's.
func ownRefProblem(app, ref string, roles []string) string {
	parts := strings.Split(ref, ".")
	if parts[0] != app {
		return ""
	}
	if len(parts) == 3 {
		if !contains(roles, parts[1]) {
			return fmt.Sprintf("%s: not a function of this app's programs (no role %s)", ref, parts[1])
		}
	} else if len(roles) != 1 {
		return fmt.Sprintf("%s: not a function of this app's programs (an app with several programs names <app>.<role>.<fn>)", ref)
	}
	return ""
}

// routeProblem is manifest.ts routeProblem.
func routeProblem(app string, r any, roles, declared []string) string {
	if !isMap(r) {
		return "not a map"
	}
	get := func(k string) (any, bool) { return field(r, k) }
	for _, g := range notRowFields {
		if _, ok := get(g.k); ok {
			return g.k + ": " + g.why
		}
	}
	kind, _ := get("kind")
	if kind != "request" && kind != "read" && kind != "event" {
		k, ok := get("kind")
		return "kind " + jsonText(k, ok) + ": want request, read or event"
	}
	if kind == "event" {
		nv, ok := get("name")
		n, isStr := nv.(string)
		if !isStr || (n != app && !strings.HasPrefix(n, app+"/")) {
			return fmt.Sprintf("name %s: an app's event row takes a name under its own (%s or %s/…)", jsonText(nv, ok), app, app)
		}
		rel := ""
		if n != app {
			rel = n[len(app)+1:]
		}
		if _, err := appName(app, rel); err != nil {
			return err.Error()
		}
	} else {
		pv, ok := get("path")
		p, isStr := pv.(string)
		if !isStr || (p != "/"+app && !strings.HasPrefix(p, "/"+app+"/")) {
			return fmt.Sprintf("path %s: an app's row takes a path under its own (/%s or /%s/…)", jsonText(pv, ok), app, app)
		}
		rel := p[len(app)+1:]
		if rel == "" {
			rel = "/"
		}
		served, err := appPath(app, rel)
		if err != nil {
			return err.Error()
		}
		want := p
		if p == "/"+app {
			want = "/" + app + "/"
		}
		if served != want {
			return fmt.Sprintf("path %s: not in its plain form (no doubled /)", stringify(p, ""))
		}
		if role, ok := get("role"); ok {
			if rs, isStr := role.(string); isStr && strings.HasPrefix(rs, app+".") && !contains(declared, rs[len(app)+1:]) {
				d := strings.Join(declared, ", ")
				if d == "" {
					d = "none"
				}
				return fmt.Sprintf("role %s: not one of this app's declared roles (%s)", rs, d)
			}
		}
	}
	hv, ok := get("handler")
	h, isStr := hv.(string)
	if !isStr || strings.Split(h, ".")[0] != app || strings.HasPrefix(h, "kernel.") {
		return fmt.Sprintf(`handler %s: one of this app's functions ("%s.<fn>" or "%s.<role>.<fn>")`, jsonText(hv, ok), app, app)
	}
	if why := RowProblem(r); why != "" {
		return why
	}
	refs := []string{h}
	if c, ok := get("checks"); ok {
		for _, x := range c.([]any) {
			refs = append(refs, x.(string))
		}
	}
	if rc, ok := get("recheck"); ok && truthy(rc) {
		refs = append(refs, rc.(string))
	}
	for _, ref := range refs {
		if p := ownRefProblem(app, ref, roles); p != "" {
			return p
		}
	}
	return ""
}

// truthy is JS truthiness for JSON values.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0 && x == x
	case int64:
		return x != 0
	}
	return true
}

// CheckManifest is manifest.ts checkManifest: a manifest checked and normalised — a JSON value from
// ParseJSON (its key order is the order problems are found in), or a map (read in DAG-CBOR key order).
// has: whether the tree has a file at the path. A refusal is a *ManifestError.
func CheckManifest(json any, has func(string) bool) (*Checked, error) {
	var bad []string
	if mm, isMap := json.(map[string]any); isMap && mm != nil {
		json = toObj(mm)
	}
	m, ok := json.(*jsObj)
	if !ok || m == nil {
		return nil, &ManifestError{Problems: []string{"not a JSON object"}}
	}
	get := func(k string) (any, bool) { return m.get(k) }
	if k, _ := get("kind"); k != "app" {
		bad = append(bad, `kind: want "app"`)
	}
	nv, nok := get("name")
	name, _ := nv.(string)
	if !reName.MatchString(name) {
		bad = append(bad, fmt.Sprintf("name: %s is not a name ([a-z0-9][a-z0-9_-]*)", jsonText(nv, nok)))
	} else if contains(ReservedNames, name) {
		bad = append(bad, fmt.Sprintf("name: %s is the kernel's", name))
	}
	app := name
	if app == "" {
		app = "app"
	}
	if v, ok := get("version"); func() bool { s, isStr := v.(string); return !isStr || !reSemver.MatchString(s) }() {
		bad = append(bad, fmt.Sprintf("version: %s is not semver", jsonText(v, ok)))
	}
	if d, ok := get("description"); ok {
		if _, isStr := d.(string); !isStr {
			bad = append(bad, "description: not text")
		}
	}
	if c, ok := get("config"); ok && !isMap(c) {
		bad = append(bad, "config: not a map")
	}
	for _, g := range goneFields {
		if _, ok := get(g.k); ok {
			bad = append(bad, g.k+": "+g.why)
		}
	}

	// programs
	var sources []ProgramSource
	progs, _ := get("programs")
	if !isMap(progs) {
		bad = append(bad, `programs: want {role: "bin/<x>.wasm" | "bin/<x>.cid"}`)
	} else {
		for _, role := range keysOf(progs) {
			p, _ := field(progs, role)
			if !reRole.MatchString(role) {
				bad = append(bad, fmt.Sprintf("programs: %s is not a role name ([a-z0-9][a-z0-9_-]*)", stringify(role, "")))
				continue
			}
			ps, isStr := p.(string)
			var file []string
			if isStr {
				file = reProgram.FindStringSubmatch(ps)
			}
			if file == nil {
				bad = append(bad, fmt.Sprintf("programs.%s: %s is not bin/<x>.wasm or bin/<x>.cid (skein next: no shell programs, no genesis programs)", role, stringify(p, "")))
				continue
			}
			if !has(ps) {
				bad = append(bad, fmt.Sprintf("programs.%s: %s is not in the tree", role, ps))
			}
			sources = setSource(sources, ProgramSource{Role: role, Kind: file[2], Path: ps, Name: file[1]})
		}
	}
	roleNames := make([]string, len(sources))
	for i, s := range sources {
		roleNames[i] = s.Role
	}

	// roles: the names the app declares
	var declared []string
	roles, hasRoles := get("roles")
	if hasRoles && !isMap(roles) {
		bad = append(bad, `roles: want {<role>: "<what it may do>"} (skein next: the app declares its role names; its rows name who may send)`)
	}
	if isMap(roles) {
		for _, r := range keysOf(roles) {
			d, _ := field(roles, r)
			if !reRole.MatchString(r) || r == "root" || r == "user" || r == "anyone" {
				bad = append(bad, fmt.Sprintf("roles: %s is not a role name of the app's ([a-z0-9][a-z0-9_-]*; not root, user or anyone)", stringify(r, "")))
			} else if _, isStr := d.(string); !isStr {
				bad = append(bad, fmt.Sprintf("roles.%s: want text (what the role may do; skein next: the rows name who may send, not the functions a role gates)", r))
			} else {
				declared = append(declared, r)
			}
		}
	}

	// routes
	routes := []any{}
	keys := map[string]bool{}
	rv, hasRoutes := get("routes")
	rlist, isList := rv.([]any)
	if hasRoutes && !isList {
		bad = append(bad, "routes: not a list")
	}
	for i, r := range rlist {
		if why := routeProblem(app, r, roleNames, declared); why != "" {
			bad = append(bad, fmt.Sprintf("routes[%d]: %s", i, why))
			continue
		}
		k := RowKey(plain(r).(map[string]any))
		if keys[k] {
			bad = append(bad, fmt.Sprintf("routes[%d]: %s twice", i, k))
			continue
		}
		keys[k] = true
		routes = append(routes, r)
	}

	// provides, requires
	provides := []any{}
	pv, hasProvides := get("provides")
	plist, isList := pv.([]any)
	if hasProvides && !isList {
		bad = append(bad, "provides: not a list")
	}
	for i, p := range plist {
		iface, _ := field(p, "interface")
		is, isStr := iface.(string)
		if !isMap(p) || !isStr || !reInterface.MatchString(is) {
			bad = append(bad, fmt.Sprintf("provides[%d]: interface is not <name>/<major>", i))
			continue
		}
		fns, _ := field(p, "functions")
		if !isMap(fns) || len(keysOf(fns)) == 0 {
			bad = append(bad, fmt.Sprintf("provides[%d] (%s): functions is a non-empty map", i, is))
			continue
		}
		for _, f := range keysOf(fns) {
			d, _ := field(fns, f)
			at := fmt.Sprintf("provides[%d].%s.%s", i, is, f)
			if !reFuncName.MatchString(f) {
				bad = append(bad, at+": not a function name")
			}
			w, _ := field(d, "writes")
			if _, isBool := w.(bool); !isMap(d) || !isBool {
				bad = append(bad, at+": writes (true | false) is required")
				continue
			}
			for _, k := range []string{"args", "answer"} {
				if x, ok := field(d, k); ok {
					if why := shapeProblem(x, at+"."+k); why != "" {
						bad = append(bad, why)
					}
				}
			}
		}
		provides = append(provides, p)
	}
	requires := []any{}
	qv, hasRequires := get("requires")
	qlist, isList := qv.([]any)
	if hasRequires && !isList {
		bad = append(bad, "requires: not a list")
	}
	for _, r := range qlist {
		if s, isStr := r.(string); !isStr || !reInterface.MatchString(s) {
			bad = append(bad, fmt.Sprintf("requires: %s is not <name>/<major>", stringify(r, "")))
		} else {
			requires = append(requires, s)
		}
	}

	// calls, services (call permissions)
	if calls, ok := get("calls"); ok {
		if !isMap(calls) {
			bad = append(bad, `calls: want {<callee>: [<name> …] | "*"}`)
		} else {
			for _, callee := range keysOf(calls) {
				names, _ := field(calls, callee)
				if !reParty.MatchString(callee) {
					bad = append(bad, fmt.Sprintf("calls: %s is not an app's name", stringify(callee, "")))
				}
				if names == "*" {
					continue
				}
				list, isList := names.([]any)
				okNames := isList && len(list) > 0
				for _, n := range list {
					okNames = okNames && isCallName(n)
				}
				if !okNames {
					bad = append(bad, fmt.Sprintf(`calls.%s: want "*" or a list of names (1 to %d bytes, no NUL)`, callee, MaxCallName))
				}
			}
		}
	}
	if sv, ok := get("services"); ok {
		list, isList := sv.([]any)
		okList := isList
		for _, x := range list {
			s, isStr := x.(string)
			okList = okList && isStr && contains(Services, s)
		}
		if !okList {
			bad = append(bad, "services: a list of kernel services ("+strings.Join(Services, ", ")+")")
		}
	}

	if len(bad) > 0 {
		return nil, &ManifestError{Problems: bad}
	}
	out := m.clone()
	out.del("routes")
	out.set("routes", routes)
	out.set("provides", provides)
	out.set("requires", requires)
	return &Checked{Manifest: out, Sources: sources}, nil
}

// setSource is `sources[role] = …` on an object keyed by role (a role given twice keeps its place).
func setSource(xs []ProgramSource, s ProgramSource) []ProgramSource {
	for i, x := range xs {
		if x.Role == s.Role {
			xs[i] = s
			return xs
		}
	}
	return append(xs, s)
}

// missingInterfaces is manifest.ts missingInterfaces.
func missingInterfaces(requires []string, installed []any) []string {
	have := map[string]bool{}
	for _, provides := range installed {
		list, _ := provides.([]any)
		for _, p := range list {
			if s, ok := field(p, "interface"); ok {
				if t, isStr := s.(string); isStr {
					have[t] = true
				}
			}
		}
	}
	var out []string
	for _, r := range requires {
		if !have[r] {
			out = append(out, r)
		}
	}
	return out
}

// toObj: a map as a JSON object, its keys in DAG-CBOR order (nested maps likewise).
func toObj(v any) any {
	switch x := v.(type) {
	case map[string]any:
		o := newObj()
		for _, k := range keysOf(x) {
			o.set(k, toObj(x[k]))
		}
		return o
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = toObj(e)
		}
		return a
	case int64:
		return float64(x)
	}
	return v
}
