package main

import (
	"flag"
	"io"
	"testing"
)

// H2: -host-name name=handle, repeatable.
func TestHostNameFlag(t *testing.T) {
	parse := func(args ...string) (hostNamesFlag, error) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		m := hostNamesFlag{}
		fl.Var(m, "host-name", "")
		return m, fl.Parse(args)
	}
	m, err := parse("-host-name", "id.1sat.app=accounts", "-host-name", "c.d=e=f")
	if err != nil || len(m) != 2 || m["id.1sat.app"] != "accounts" || m["c.d"] != "e=f" {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"x", "=b", "a=", "a=b,-host-name=a=c"} {
		args := []string{"-host-name", bad}
		if bad == "a=b,-host-name=a=c" {
			args = []string{"-host-name", "a=b", "-host-name", "a=c"}
		}
		if _, err := parse(args...); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
