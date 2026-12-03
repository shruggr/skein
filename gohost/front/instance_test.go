package front

import "testing"

// H1, H2: InstanceOf is the front's own rule — the `/@<handle>` path, then the host-name table, then
// the host name's first label.
func TestInstanceOf(t *testing.T) {
	f := New(Options{Log: quietLog(), HostNames: map[string]string{"id.localhost": "accounts", "Weird.Name.": "x"}})
	for _, c := range []struct {
		host, path, handle string
		base               int
		ok                 bool
	}{
		{"anything.example.com", "/@a/x", "a", 3, true},
		{"127.0.0.1", "/@a", "a", 3, true},
		{"", "/@ap%70/x", "app", 7, true},
		{"ov.localhost:1", "/x", "ov", 0, true},
		{"OV.localhost", "/", "ov", 0, true},
		{"127.0.0.1", "/x", "", 0, false},
		{"ov", "/x", "", 0, false},
		{"ov.localhost", "", "", 0, false},
		{"ov.localhost", "*", "", 0, false},
		// the table (H2)
		{"id.localhost:8080", "/x", "accounts", 0, true},
		{"ID.LOCALHOST.", "/.well-known/auth", "accounts", 0, true},
		{"id.localhost", "/@other/x", "other", 7, true}, // the path first
		{"accounts.localhost", "/x", "accounts", 0, true},
		{"weird.name", "/", "x", 0, true},
		{"id.localhost", "*", "", 0, false}, // no path: names nothing, as before
	} {
		h, base, ok := f.InstanceOf(c.host, c.path)
		if h != c.handle || base != c.base || ok != c.ok {
			t.Errorf("%q %q: %q %d %v, want %q %d %v", c.host, c.path, h, base, ok, c.handle, c.base, c.ok)
		}
	}
	// No table: the rule as before.
	if h, _, ok := newTestFront().InstanceOf("id.localhost", "/x"); !ok || h != "id" {
		t.Fatalf("no table: %q %v", h, ok)
	}
}

// H2: the form a host name is compared in.
func TestHostKey(t *testing.T) {
	for in, want := range map[string]string{
		"ID.1sat.app.:443": "id.1sat.app", "id.1sat.app": "id.1sat.app", "[::1]:80": "::1", "[::1]": "::1",
		"Id.Localhost:8080": "id.localhost", "": "", "a.": "a",
	} {
		if got := HostKey(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
