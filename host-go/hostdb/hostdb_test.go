package hostdb

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// host.db against the Node host's HostDb (fixtures/hostdb-vectors.ts → testdata/hostdb): the same
// script through every method gives the same results; the Go reads of the TS-written file equal the
// TS reads of it; the TS reads (and dump: DDL as stored, every row as quote() gives it) of the
// Go-written file equal those of the TS-written one. The times Node stamps with new Date() excepted.

type step struct {
	Op   string
	Args []json.RawMessage
}

const T = "<t>"

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../testdata/hostdb", name))
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings host-go/fixtures/hostdb-vectors.ts)", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func rowV(r Row, ok bool) any {
	if !ok {
		return nil
	}
	return map[string]any{
		"handle": r.Handle, "domain": r.Domain, "identity": r.Identity, "store": r.Store, "tree": r.Tree, "source": r.Source,
		"knows": r.Knows, "status": r.Status, "created_at": T, "topics": r.Topics, "libp2p": r.Libp2p, "announced": r.Announced,
	}
}

func str(t *testing.T, m json.RawMessage) string {
	var s string
	if err := json.Unmarshal(m, &s); err != nil {
		t.Fatalf("%s: %v", m, err)
	}
	return s
}

func optStr(t *testing.T, m json.RawMessage) *string {
	if string(m) == "null" {
		return nil
	}
	s := str(t, m)
	return &s
}

func num(t *testing.T, m json.RawMessage) int64 {
	var f float64
	if err := json.Unmarshal(m, &f); err != nil {
		t.Fatal(err)
	}
	return int64(f)
}

func strs(t *testing.T, m json.RawMessage) []string {
	var l []string
	if err := json.Unmarshal(m, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func unhex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func run(t *testing.T, d *DB, s step) (out any) {
	a := s.Args
	res := func(v any, err error) any {
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		return v
	}
	null := func(err error) any { return res(nil, err) }
	opt := func(v string, ok bool, err error) any {
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		if !ok {
			return nil
		}
		return v
	}
	rows := func(l []Row, err error) any {
		out := []any{}
		for _, r := range l {
			out = append(out, rowV(r, true))
		}
		return res(out, err)
	}
	switch s.Op {
	case "add":
		var f struct{ Domain, Identity, Store, Tree, Source, Knows, Status, Topics, Libp2p *string }
		if err := json.Unmarshal(a[1], &f); err != nil {
			t.Fatal(err)
		}
		r, err := d.Add(str(t, a[0]), Fields(f))
		return res(rowV(r, true), err)
	case "get":
		r, ok, err := d.Get(str(t, a[0]))
		return res(rowV(r, ok), err)
	case "identityOf":
		return opt(d.IdentityOf(str(t, a[0]), str(t, a[1])))
	case "list":
		st := ""
		if p := optStr(t, a[0]); p != nil {
			st = *p
		}
		return rows(d.List(st))
	case "setKnows":
		return res(d.SetKnows(str(t, a[0]), strs(t, a[1])))
	case "setTopics":
		return res(d.SetTopics(str(t, a[0]), strs(t, a[1])))
	case "setAnnounced":
		return res(d.SetAnnounced(str(t, a[0]), str(t, a[1])))
	case "setStatus":
		return res(d.SetStatus(str(t, a[0]), str(t, a[1])))
	case "remove":
		return res(d.Remove(str(t, a[0])))
	case "putBeat":
		var b struct {
			Sender string
			At     int64
			From   string
			Frame  string
		}
		_ = json.Unmarshal(a[2], &b)
		return null(d.PutBeat(str(t, a[0]), str(t, a[1]), Beat{Sender: b.Sender, At: b.At, From: b.From, Frame: unhex(t, b.Frame)}))
	case "beatsOf":
		l, err := d.BeatsOf(str(t, a[0]), optStr(t, a[1]))
		out := []any{}
		for _, b := range l {
			out = append(out, map[string]any{"topic": b.Topic, "sender": b.Sender, "at": b.At, "from": b.From, "frame": hex.EncodeToString(b.Frame)})
		}
		return res(out, err)
	case "dropBeats":
		return null(d.DropBeats(str(t, a[0]), optStr(t, a[1]), optStr(t, a[2])))
	case "pruneBeats":
		return res(d.PruneBeats(num(t, a[0])))
	case "seenPeer":
		return null(d.SeenPeer(str(t, a[0]), str(t, a[1]), str(t, a[2]), strs(t, a[3]), num(t, a[4])))
	case "topicPeers":
		l, err := d.TopicPeers(str(t, a[0]), str(t, a[1]))
		out := []any{}
		for _, p := range l {
			out = append(out, map[string]any{"peer": p.Peer, "addrs": p.Addrs, "lastSeen": p.LastSeen})
		}
		return res(out, err)
	case "prunePeers":
		return res(d.PrunePeers(num(t, a[0])))
	case "charge":
		var l []Charge
		if err := json.Unmarshal(a[0], &l); err != nil {
			t.Fatal(err)
		}
		return null(d.Charge(l))
	case "ledger":
		inst := ""
		if p := optStr(t, a[0]); p != nil {
			inst = *p
		}
		l, err := d.Ledger(inst)
		out := []any{}
		for _, x := range l {
			out = append(out, map[string]any{"instance": x.Instance, "caller": x.Caller, "op": x.Op, "calls": x.Calls, "fuel": x.Fuel, "updated_at": T})
		}
		return res(out, err)
	case "cursor":
		return opt(d.Cursor(str(t, a[0])))
	case "setCursor":
		return null(d.SetCursor(str(t, a[0]), str(t, a[1])))
	case "markStatus":
		return res(d.MarkStatus(str(t, a[0]), str(t, a[1])))
	case "hasStatus":
		return res(d.HasStatus(str(t, a[0]), str(t, a[1])))
	case "statusesOf":
		return res(d.StatusesOf(str(t, a[0])))
	case "queueBroadcast":
		return null(d.QueueBroadcast(str(t, a[0]), unhex(t, str(t, a[1])), str(t, a[2]), num(t, a[3])))
	case "dueBroadcasts":
		l, err := d.DueBroadcasts(num(t, a[0]))
		out := []any{}
		for _, q := range l {
			out = append(out, map[string]any{"txid": q.Txid, "body": hex.EncodeToString(q.Body), "instances": q.Instances, "attempts": q.Attempts, "since": q.Since})
		}
		return res(out, err)
	case "nextBroadcastAt":
		n, ok, err := d.NextBroadcastAt()
		if !ok {
			return res(nil, err)
		}
		return res(n, err)
	case "retryBroadcast":
		return null(d.RetryBroadcast(str(t, a[0]), num(t, a[1]), str(t, a[2])))
	case "unqueueBroadcast":
		return null(d.UnqueueBroadcast(str(t, a[0])))
	case "broadcasts":
		l, err := d.Broadcasts()
		out := []any{}
		for _, b := range l {
			var e any
			if b.Error != "" {
				e = b.Error
			}
			out = append(out, map[string]any{"txid": b.Txid, "attempts": b.Attempts, "next": b.Next, "error": e})
		}
		return res(out, err)
	case "byIdentity":
		r, ok, err := d.ByIdentity(str(t, a[0]))
		return res(rowV(r, ok), err)
	case "setting":
		return opt(d.Setting(str(t, a[0])))
	case "setSetting":
		return null(d.SetSetting(str(t, a[0]), str(t, a[1])))
	case "hostSkein":
		r, ok, err := d.HostSkein()
		return res(rowV(r, ok), err)
	}
	t.Fatalf("no step %s", s.Op)
	return nil
}

// norm: a value as JSON reads it back (numbers float64, rows maps).
func norm(t *testing.T, v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

type recorded struct {
	Op     string
	Args   []json.RawMessage
	Result any
}

func compare(t *testing.T, what string, got []any, want []recorded) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d results, node %d", what, len(got), len(want))
	}
	for i := range want {
		if g := norm(t, got[i]); !reflect.DeepEqual(g, want[i].Result) {
			gb, _ := json.Marshal(g)
			wb, _ := json.Marshal(want[i].Result)
			t.Errorf("%s step %d %s %s:\n  go   %s\n  node %s", what, i, want[i].Op, want[i].Args, gb, wb)
		}
	}
}

func copyFile(t *testing.T, from, to string) {
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

func TestVectors(t *testing.T) {
	var script struct{ Steps, Reads []step }
	var results []recorded
	var dump struct {
		Master any
		Tables any
		Reads  []recorded
	}
	load(t, "script.json", &script)
	load(t, "results.json", &results)
	load(t, "dump.json", &dump)
	dir := t.TempDir()

	// 1. The script on a new Go host.db: every step's result as the TS HostDb's.
	goPath := filepath.Join(dir, "go.db")
	d, err := Open(goPath, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	for _, s := range script.Steps {
		got = append(got, run(t, d, s))
	}
	compare(t, "script", got, results)
	readAll := func(d *DB) []any {
		var out []any
		for _, s := range script.Reads {
			out = append(out, run(t, d, s))
		}
		return out
	}
	// 2. Go's reads of its own file as the TS reads of the TS file.
	compare(t, "go reads go.db", readAll(d), dump.Reads)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// 3. Go reads the TS-written file (read-only, and opened read-write: the DDL changes nothing).
	tsPath := filepath.Join(dir, "ts.db")
	copyFile(t, "../testdata/hostdb/ts.db", tsPath)
	for _, ro := range []bool{true, false} {
		d, err := Open(tsPath, ro)
		if err != nil {
			t.Fatal(err)
		}
		compare(t, fmt.Sprintf("go reads ts.db (readOnly %v)", ro), readAll(d), dump.Reads)
		d.Close()
	}

	// 4. The TS HostDb reads the Go-written file: its dump (DDL as stored, every row) and reads as of
	// the TS-written one.
	cmd := exec.Command("node", "--experimental-strip-types", "--no-warnings", "host-go/fixtures/hostdb-vectors.ts", "read", goPath)
	cmd.Dir = "../.."
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node read: %v %s", err, stderr.String())
	}
	var tsOfGo struct {
		Master any
		Tables any
		Reads  []recorded
	}
	if err := json.Unmarshal(out, &tsOfGo); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tsOfGo.Master, dump.Master) {
		t.Errorf("sqlite_master of go.db differs:\n  go.db %v\n  ts.db %v", tsOfGo.Master, dump.Master)
	}
	if !reflect.DeepEqual(tsOfGo.Tables, dump.Tables) {
		gb, _ := json.MarshalIndent(tsOfGo.Tables, "", " ")
		wb, _ := json.MarshalIndent(dump.Tables, "", " ")
		t.Errorf("the rows of go.db differ:\n  go.db %s\n  ts.db %s", gb, wb)
	}
	var tsReads []any
	for _, r := range tsOfGo.Reads {
		tsReads = append(tsReads, r.Result)
	}
	compare(t, "ts reads go.db", tsReads, dump.Reads)
	t.Logf("%d steps, %d reads: equal both ways", len(script.Steps), len(script.Reads))
}

func TestHandles(t *testing.T) {
	for h, want := range map[string][2]bool{
		"a": {true, false}, "a-b": {true, false}, "-a": {false, false}, "a-": {false, false}, "A": {false, false}, "": {false, false},
		string(bytes.Repeat([]byte("a"), 63)): {true, false}, string(bytes.Repeat([]byte("a"), 64)): {false, false},
		string(bytes.Repeat([]byte("ab"), 32)) + "_0": {true, true}, string(bytes.Repeat([]byte("ab"), 32)) + "_": {false, false},
		"a\n": {false, false},
	} {
		if ValidHandle(h) != want[0] || PathOnly(h) != want[1] {
			t.Errorf("%q: valid %v pathOnly %v", h, ValidHandle(h), PathOnly(h))
		}
	}
	s := `["x","y"]`
	if got := TopicsOf(Row{Topics: &s}); !reflect.DeepEqual(got, []string{"x", "y"}) {
		t.Fatal(got)
	}
	if got := TopicsOf(Row{}); len(got) != 0 || got == nil {
		t.Fatal(got)
	}
}
