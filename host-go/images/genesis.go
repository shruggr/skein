package images

// The genesis on the host's side (src/host/genesis.ts:1-154; kernel-zig log.zig is authoritative):
// the record a new instance's log starts with, and its entry (src/runtime/log.ts nextEntry).
//
//   entry    {kind: "log", prev: null, n: 0, time: [sec, nsec], genesis: <cid>}
//   genesis  {kind: "genesis", identity: bytes(33), handle, domain, routes: [<row>],
//             grants?: {<role>: [bytes(33)]}, calls?: {<app>: {<app>: [<name>]}},
//             services?: {<app>: [<service>]}, defaults: {<name>: text}, tree?: <git tree>,
//             heads?: {<head>: <record cid>}}

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"

	"github.com/shruggr/skein/host-go/cbor"
)

// FuelPerStep is log.ts FUEL_PER_STEP; Defaults is log.ts DEFAULTS.
const FuelPerStep = "1000000000000"

// Defaults are the defaults every genesis starts from (log.ts DEFAULTS).
func Defaults() map[string]string { return map[string]string{"fuelPerStep": FuelPerStep} }

// GenesisConfig is what the host brings to a genesis (genesis.ts:33-55): the instance's own facts,
// the host's defaults (and the explicit overrides that win over a tree's), the grants it adds (root
// for an instance born owned, chain.status for its status key: the host's choice), the network
// (written as defaults.walletNetwork at the host's fill-in level), the apps' config at birth.
type GenesisConfig struct {
	Identity, Handle, Domain string
	Grants                   map[string][]string
	Defaults, Overrides      map[string]string
	Network                  string
	AppConfig                map[string]map[string]any
	Warn                     func(string)
}

// ConfigSpec is a tree's etc/config.json: {defaults?, grants?}.
type ConfigSpec struct {
	Defaults map[string]string
	Grants   *jsObj // {<role>: [<hex key>]}, its order kept
}

// System is a system resolved for one instance: what its genesis says besides who it is.
type System struct {
	Routes   []Row
	Defaults map[string]string
	Grants   map[string][]string
	Tree     []byte
	Heads    map[string][]byte
	Calls    map[string]map[string][]string
	Services map[string][]string
}

var reKey = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)

// keyBytes is genesis.ts keyBytes (its TypeError text).
func keyBytes(h string) ([]byte, error) {
	if !reKey.MatchString(h) {
		return nil, fmt.Errorf("not an identity key: %s", h)
	}
	return hex.DecodeString(h)
}

var configGone = []struct{ k, why string }{
	{"feeds", "gone (SPEC 8): an instance declares no header source; the host's one header intake sends every instance the chain pointer event"},
	{"jobs", "gone: no schedules"},
	{"peers", "gone (SPEC 3): no address book"},
	{"names", "gone (SPEC 3): no names"},
	{"collect", "gone"},
	{"owner", "gone: root is a grant (`grants: {root: [<key>]}`) or the claim's"},
	{"libp2p", "gone (SPEC 8): gossip is the host's; an app's subscribe and beacon events say what the instance serves"},
	{"scopes", "gone (SPEC 3): an app writes only under its own name"},
	{"roles", "gone (SPEC 3): roles live on the rows"},
}

// CheckConfig is genesis.ts checkConfig: a tree's etc/config.json (a JSON value; absent: present false).
func CheckConfig(config any, present bool) (ConfigSpec, error) {
	if !present {
		return ConfigSpec{}, nil
	}
	if !isMap(config) {
		return ConfigSpec{}, fmt.Errorf("etc/config.json: not a map")
	}
	for _, g := range configGone {
		if _, ok := field(config, g.k); ok {
			return ConfigSpec{}, fmt.Errorf("etc/config.json: `%s` %s", g.k, g.why)
		}
	}
	var extra []string
	for _, k := range keysOf(config) {
		if k != "defaults" && k != "grants" {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		return ConfigSpec{}, fmt.Errorf("etc/config.json: %s: not a field (defaults, grants)", join(extra))
	}
	var spec ConfigSpec
	if d, ok := field(config, "defaults"); ok {
		// typeof "object": an array passes too, its indices the names (as `{...array}` spreads it).
		d = arrayAsObj(d)
		if !isMap(d) {
			return spec, fmt.Errorf("etc/config.json: defaults is {<name>: <text>}")
		}
		spec.Defaults = map[string]string{}
		for _, k := range keysOf(d) {
			v, _ := field(d, k)
			s, ok := v.(string)
			if !ok {
				return ConfigSpec{}, fmt.Errorf("etc/config.json: defaults is {<name>: <text>}")
			}
			spec.Defaults[k] = s
		}
	}
	if g, ok := field(config, "grants"); ok {
		bad := fmt.Errorf("etc/config.json: grants is {<role>: [<identity key, hex>]}")
		o, isObj := arrayAsObj(g).(*jsObj)
		if !isObj || o == nil {
			return ConfigSpec{}, bad
		}
		for _, k := range o.Keys() {
			list, ok := o.m[k].([]any)
			if !ok {
				return ConfigSpec{}, bad
			}
			for _, x := range list {
				if s, ok := x.(string); !ok || !reKey.MatchString(s) {
					return ConfigSpec{}, bad
				}
			}
		}
		spec.Grants = o
	}
	return spec, nil
}

// RowsOf is genesis.ts rowsOf: the rows a tree names (etc/routes.json), each checked as the kernel
// will (RowProblem); a key twice is refused.
func RowsOf(specs any) ([]Row, error) {
	list, ok := specs.([]any)
	if !ok {
		return nil, fmt.Errorf("etc/routes.json: not a list")
	}
	seen := map[string]bool{}
	out := make([]Row, 0, len(list))
	for i, r := range list {
		if why := RowProblem(r); why != "" {
			return nil, fmt.Errorf("etc/routes.json[%d]: %s", i, why)
		}
		row := plain(r).(map[string]any)
		k := RowKey(row)
		if seen[k] {
			return nil, fmt.Errorf("etc/routes.json[%d]: %s twice", i, k)
		}
		seen[k] = true
		out = append(out, row)
	}
	return out, nil
}

func isClaimRow(r Row) bool { return r["handler"] == "kernel.claim" }

// sortedUnique is `[...new Set(xs)].sort()`.
func sortedUnique(xs []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return lessUTF16(out[i], out[j]) })
	return out
}

// ResolveSystem is genesis.ts resolveSystem: the tree's rows and config, the host's defaults and grants.
func ResolveSystem(c GenesisConfig, config ConfigSpec, routes []Row, tree []byte) System {
	grants := map[string][]string{}
	if config.Grants != nil {
		for _, role := range config.Grants.Keys() {
			var keys []string
			for _, k := range config.Grants.m[role].([]any) {
				keys = append(keys, k.(string))
			}
			grants[role] = sortedUnique(append(append([]string{}, grants[role]...), keys...))
		}
	}
	for _, role := range sortedKeys(c.Grants) {
		grants[role] = sortedUnique(append(append([]string{}, grants[role]...), c.Grants[role]...))
	}
	s := System{Routes: append([]Row{}, routes...), Defaults: mergeDefaults(c, config.Defaults), Grants: grants}
	if tree != nil {
		s.Tree = tree
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// mergeDefaults: DEFAULTS < the host's fill-ins (its network) < its defaults < the tree's config <
// explicit overrides (warned when they replace a tree value; in key order).
func mergeDefaults(c GenesisConfig, tree map[string]string) map[string]string {
	for _, k := range sortedKeys(c.Overrides) {
		v := c.Overrides[k]
		if t, ok := tree[k]; ok && t != v && c.Warn != nil {
			c.Warn(fmt.Sprintf("host override: %s = %s replaces the system tree's %s = %s", k, v, k, t))
		}
	}
	out := Defaults()
	if c.Network != "" {
		out["walletNetwork"] = c.Network
	}
	for _, m := range []map[string]string{c.Defaults, tree, c.Overrides} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// GenesisRecord is genesis.ts genesisRecord: who the instance is, and its system.
func GenesisRecord(identity, handle, domain string, s System) (map[string]any, error) {
	id, err := keyBytes(identity)
	if err != nil {
		return nil, err
	}
	routes := make([]any, len(s.Routes))
	for i, r := range s.Routes {
		routes[i] = r
	}
	defaults := map[string]any{}
	for k, v := range s.Defaults {
		defaults[k] = v
	}
	g := map[string]any{"kind": "genesis", "identity": id, "handle": handle, "domain": domain, "routes": routes, "defaults": defaults}
	grants := map[string]any{}
	for _, role := range sortedKeys(s.Grants) {
		ks := s.Grants[role]
		if len(ks) == 0 {
			continue
		}
		list := make([]any, len(ks))
		for i, k := range ks {
			b, err := keyBytes(k)
			if err != nil {
				return nil, err
			}
			list[i] = b
		}
		grants[role] = list
	}
	if len(grants) > 0 {
		g["grants"] = grants
	}
	if len(s.Calls) > 0 {
		calls := map[string]any{}
		for caller, by := range s.Calls {
			m := map[string]any{}
			for callee, names := range by {
				m[callee] = strList(names)
			}
			calls[caller] = m
		}
		g["calls"] = calls
	}
	if len(s.Services) > 0 {
		sv := map[string]any{}
		for caller, list := range s.Services {
			sv[caller] = strList(list)
		}
		g["services"] = sv
	}
	if s.Tree != nil {
		g["tree"] = cbor.CID(s.Tree)
	}
	if len(s.Heads) > 0 {
		h := map[string]any{}
		for k, v := range s.Heads {
			h[k] = cbor.CID(v)
		}
		g["heads"] = h
	}
	return g, nil
}

func strList(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// genesisEntry is log.ts nextEntry over an empty log: {kind: "log", prev: null, n: 0, time, genesis}.
func genesisEntry(genesis []byte, time [2]int64) map[string]any {
	return map[string]any{"kind": "log", "prev": nil, "n": int64(0), "time": []any{time[0], time[1]}, "genesis": cbor.CID(genesis)}
}

// withGrants is boot.ts withGrants: grants (adds) folded into a genesis's calls and services.
func withGrants(s System, grants []GrantOp) (map[string]map[string][]string, map[string][]string) {
	calls := map[string]map[string][]string{}
	for caller, by := range s.Calls {
		calls[caller] = map[string][]string{}
		for callee, names := range by {
			calls[caller][callee] = append([]string{}, names...)
		}
	}
	services := map[string][]string{}
	for caller, list := range s.Services {
		services[caller] = append([]string{}, list...)
	}
	for _, g := range grants {
		if g.Calls != nil {
			by := calls[g.Calls.Caller]
			if by == nil {
				by = map[string][]string{}
				calls[g.Calls.Caller] = by
			}
			by[g.Calls.Callee] = sortedUnique(append(by[g.Calls.Callee], g.Calls.Name))
		} else if g.Service != nil {
			services[g.Service.Caller] = sortedUnique(append(services[g.Service.Caller], g.Service.Service))
		}
	}
	return calls, services
}

func join(xs []string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += ", "
		}
		out += x
	}
	return out
}

// arrayAsObj: a JSON array as the object JS sees through Object.entries (its indices the keys).
func arrayAsObj(v any) any {
	a, ok := v.([]any)
	if !ok {
		return v
	}
	o := newObj()
	for i, x := range a {
		o.set(fmt.Sprint(i), x)
	}
	return o
}
