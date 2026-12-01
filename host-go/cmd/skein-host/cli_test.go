package main

// The commands against the Node host's (plan-go-host-g3-g5.md D "GH10"): fixtures/cli-vectors.ts ran src/host/cli.ts
// `main` step by step over a fresh home with a fixed master key (testdata/cli/vectors.json); the same steps run here
// through `cli` over a fresh home with the same key — every exit code and every line equal, with the differences
// below named (each is the Go host's on purpose, and the test says which line it allows).

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type cliStep struct {
	Argv   []string           `json:"argv"`
	Vars   map[string]*string `json:"vars"`
	Ledger [][]any            `json:"ledger"`
	Code   int                `json:"code"`
	Out    []string           `json:"out"`
	Err    []string           `json:"err"`
	Rows   [][]*string        `json:"rows"`
}

var reGenesis = regexp.MustCompile(`genesis baf[a-z2-7]+`)

func TestCommandsAgainstNode(t *testing.T) {
	b, err := os.ReadFile("../../testdata/cli/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Master string    `json:"master"`
		Steps  []cliStep `json:"steps"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "master.key"), []byte(v.Master+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := func(s string) string { return strings.ReplaceAll(s, "<home>", home) }
	norm := func(s string) string {
		return reGenesis.ReplaceAllString(strings.ReplaceAll(s, home, "<home>"), "genesis <genesis>")
	}
	usageLines := strings.Split(usage, "\n")
	for i, st := range v.Steps {
		if st.Ledger != nil {
			db, err := sql.Open("sqlite3", filepath.Join(home, "host.db"))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range st.Ledger {
				if _, err := db.Exec("INSERT INTO fuel_ledger (instance, caller, op, calls, fuel, updated_at) VALUES (?, ?, ?, ?, ?, ?)", r...); err != nil {
					t.Fatal(err)
				}
			}
			db.Close()
		}
		vars := map[string]string{"SKEIN_HOME": home, "HOME": home}
		for k, x := range st.Vars {
			if x == nil {
				delete(vars, k)
			} else {
				vars[k] = sub(*x)
			}
		}
		argv := make([]string, len(st.Argv))
		for j, a := range st.Argv {
			argv[j] = sub(a)
		}
		var out, errs []string
		code := cli(argv, env{vars: vars,
			out: func(l string) { out = append(out, strings.Split(norm(l), "\n")...) },
			err: func(l string) { errs = append(errs, strings.Split(norm(l), "\n")...) }})
		name := strings.Join(st.Argv, " ")
		if code != st.Code {
			t.Errorf("step %d %q: exit %d, Node %d (out %q err %q)", i, name, code, st.Code, out, errs)
		}
		if !equalLines(out, st.Out) {
			t.Errorf("step %d %q: stdout\n go   %q\n node %q", i, name, out, st.Out)
		}
		wantErr := st.Err
		if len(st.Err) > 3 { // Node's usage: the Go host's own (its commands)
			wantErr = usageLines
		}
		if !equalLines(errs, wantErr) {
			t.Errorf("step %d %q: stderr\n go   %q\n node %q", i, name, errs, wantErr)
		}
		if got := rowsOf(t, filepath.Join(home, "host.db"), norm); !reflect.DeepEqual(got, st.Rows) {
			t.Errorf("step %d %q: host.db rows\n go   %s\n node %s", i, name, show(got), show(st.Rows))
		}
	}
}

// rowsOf: host.db's instances as the fixture reads them (created_at and announced aside).
func rowsOf(t *testing.T, file string, norm func(string) string) [][]*string {
	db, err := sql.Open("sqlite3", "file:"+file+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	q, err := db.Query("SELECT handle, domain, identity, store, tree, status, libp2p, topics, knows FROM instances ORDER BY handle")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	out := [][]*string{}
	for q.Next() {
		v := make([]sql.NullString, 9)
		p := make([]any, 9)
		for i := range v {
			p[i] = &v[i]
		}
		if err := q.Scan(p...); err != nil {
			t.Fatal(err)
		}
		r := make([]*string, 9)
		for i, x := range v {
			if x.Valid {
				s := norm(x.String)
				r[i] = &s
			}
		}
		out = append(out, r)
	}
	return out
}

func show(rows [][]*string) string {
	b, _ := json.Marshal(rows)
	return string(b)
}

func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
