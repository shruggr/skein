package images

// The route table's rows as the host reads them (src/runtime/dispatch.ts:45-156; kernel-zig
// dispatch.zig is authoritative): a row's key, the app its handler names, why a value is not a row,
// whether a table takes an event.

import (
	"regexp"
	"strings"
)

// Row is a route row as the kernel takes it: {kind, path | name, prefix?, role?, checks?, recheck?,
// handler, …settings}, with dag-cbor values (a JSON number that is a safe integer an int64).
type Row = map[string]any

// KernelOps are the kernel's operations a request row's handler may name (`kernel.<op>`).
var KernelOps = []string{"objects", "head", "route", "grant", "claim"}

var (
	reName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	rePart = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// RowKey is dispatch.ts rowKey: `path <path>[ prefix]` for request and read rows, `event <name>` for event rows.
func RowKey(r Row) string {
	if k, _ := r["kind"].(string); k == "event" {
		n, ok := r["name"]
		return "event " + jsString(n, ok)
	}
	p, ok := r["path"]
	s := "path " + jsString(p, ok)
	if pre, _ := r["prefix"].(bool); pre {
		s += " prefix"
	}
	return s
}

// RowApp is dispatch.ts rowApp: the app whose function the row's handler names ("<app>.<fn>"); "" for a kernel row or none.
func RowApp(r Row) string {
	h, ok := r["handler"].(string)
	if !ok {
		return ""
	}
	dot := strings.IndexByte(h, '.')
	if dot <= 0 || h[:dot] == "kernel" {
		return ""
	}
	return h[:dot]
}

func isBox(v any) bool {
	s, ok := v.(string)
	return ok && s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r == 0 || jsSpace(r) })
}

// isFnRef is dispatch.ts isFnRef: "<app>.<fn>" or "<app>.<role>.<fn>".
func isFnRef(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 || !reName.MatchString(parts[0]) {
		return false
	}
	for _, p := range parts[1:] {
		if !rePart.MatchString(p) {
			return false
		}
	}
	return true
}

// isRowRole is dispatch.ts isRowRole: anyone, user, root, or <app>.<role>.
func isRowRole(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	if s == "anyone" || s == "user" || s == "root" {
		return true
	}
	dot := strings.IndexByte(s, '.')
	return dot > 0 && reName.MatchString(s[:dot]) && reName.MatchString(s[dot+1:])
}

var rowGone = []string{"transport", "address", "filters", "filter", "program", "fn", "sender", "app"}

// RowProblem is dispatch.ts rowProblem: why r is not a row (the kernel's rules), or "".
func RowProblem(r any) string {
	if !isMap(r) {
		return "a row is a map {kind, path | name, role, checks?, recheck?, handler, …}"
	}
	get := func(k string) (any, bool) { return field(r, k) }
	has := func(k string) bool { _, ok := get(k); return ok }
	kind, _ := get("kind")
	if kind != "request" && kind != "read" && kind != "event" {
		return "kind: want request, event or read"
	}
	for _, k := range rowGone {
		if has(k) {
			return k + `: a row has none (skein next: rows by kind, a handler "<app>.<fn>", checks)`
		}
	}
	role, hasRole := get("role")
	if kind == "event" {
		if n, _ := get("name"); !isBox(n) {
			return "name: an event row names the event it takes"
		}
		if has("path") || has("prefix") {
			return "path, prefix: an event row is matched by its name"
		}
		if hasRole {
			return "role: an event row names none (an event has no principal)"
		}
	} else {
		if p, _ := get("path"); !isBox(p) {
			return "path: a request or read row names the path it takes"
		}
		if has("name") {
			return "name: a request or read row is matched by its path"
		}
		if pre, ok := get("prefix"); ok {
			if _, b := pre.(bool); !b {
				return "prefix: true or absent"
			}
		}
		if !hasRole {
			return "role: every request and read row names its role (anyone, user, root or <app>.<role>): nothing is open by omission"
		}
		if !isRowRole(role) {
			return "role " + jsonText(role, true) + ": anyone, user, root or <app>.<role>"
		}
	}
	checks, hasChecks := get("checks")
	if hasChecks {
		list, ok := checks.([]any)
		if !ok {
			return `checks: a list of "<app>.<fn>"`
		}
		for _, c := range list {
			if !isFnRef(c) {
				return `checks: a list of "<app>.<fn>"`
			}
		}
	}
	recheck, hasRecheck := get("recheck")
	if hasRecheck && !isFnRef(recheck) {
		return `recheck: "<app>.<fn>"`
	}
	hv, _ := get("handler")
	h, ok := hv.(string)
	if !ok {
		return `handler: "<app>.<fn>" or "kernel.<op>"`
	}
	if op, isKernel := strings.CutPrefix(h, "kernel."); isKernel {
		known := false
		for _, k := range KernelOps {
			known = known || k == op
		}
		if !known {
			return "handler " + h + ": the kernel's operations are " + strings.Join(KernelOps, ", ")
		}
		if kind != "request" {
			return "handler " + h + ": a kernel operation is a request row's"
		}
		if hasChecks || hasRecheck {
			return "handler " + h + ": a kernel row has no checks"
		}
		want := "root"
		if op == "claim" {
			want = "user"
		}
		if role != want {
			return "handler " + h + ": role " + want
		}
	} else if !isFnRef(h) {
		return "handler " + jsonText(h, true) + `: "<app>.<fn>" or "kernel.<op>"`
	}
	if kind == "read" && (hasChecks || hasRecheck) {
		return "a read row has no checks or recheck"
	}
	if kind == "request" && role == "anyone" {
		if list, ok := checks.([]any); !ok || len(list) == 0 {
			return "a request row naming role anyone names at least one check (a content-proven row)"
		}
	}
	return ""
}

// TakesEvent is dispatch.ts takesEvent: whether the table has an event row taking `name`.
func TakesEvent(rows []Row, name string) bool {
	for _, r := range rows {
		if r["kind"] == "event" && r["name"] == name {
			return true
		}
	}
	return false
}
