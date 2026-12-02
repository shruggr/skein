package front

import "testing"

// H1: InstanceOf is the front's own rule, as a function of (host, path).
func TestInstanceOf(t *testing.T) {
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
	} {
		h, base, ok := InstanceOf(c.host, c.path)
		if h != c.handle || base != c.base || ok != c.ok {
			t.Errorf("%q %q: %q %d %v, want %q %d %v", c.host, c.path, h, base, ok, c.handle, c.base, c.ok)
		}
	}
}
