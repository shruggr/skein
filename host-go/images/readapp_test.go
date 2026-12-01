package images

// ReadApp against install.ts readApp: host-go/fixtures/readapp-vectors.ts writes
// host-go/testdata/images/readapp.json (next-app and made folders) and testdata/gen/images/readapp.json
// (the sibling app worktrees; ignored, skipped when absent). Every root, record, manifest, source,
// read and install plan equal to Node's to the byte; every refusal its text (a JSON syntax error's
// tail excepted: V8's text, see build-GH4.md).

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
)

type readAppSpec struct {
	Base   string
	Remove []string
	Files  []struct {
		Path, Text, Hex string
		Exec            bool
	}
	Links []struct{ Path, Target string }
	Dirs  []string
}

// makeFolder is readapp-vectors.ts make: the spec's folder in dir.
func makeFolder(t *testing.T, dir string, s *readAppSpec) {
	t.Helper()
	if s.Base != "" {
		src := filepath.Join(repo, s.Base)
		err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, p)
			to := filepath.Join(dir, rel)
			switch {
			case d.IsDir():
				return os.MkdirAll(to, 0o755)
			case d.Type()&fs.ModeSymlink != 0:
				l, err := os.Readlink(p)
				if err != nil {
					return err
				}
				return os.Symlink(l, to)
			case d.Type().IsRegular():
				info, err := d.Info()
				if err != nil {
					return err
				}
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				if err := os.WriteFile(to, b, 0o644); err != nil {
					return err
				}
				return os.Chmod(to, info.Mode().Perm())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Remove {
		if err := os.RemoveAll(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range s.Dirs {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range s.Files {
		p := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		b := []byte(f.Text)
		if f.Hex != "" {
			b = mustHex(t, f.Hex)
		}
		mode := os.FileMode(0o644)
		if f.Exec {
			mode = 0o755
		}
		if err := os.WriteFile(p, b, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range s.Links {
		p := filepath.Join(dir, l.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(l.Target, p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadAppVectors(t *testing.T) {
	ran := false
	for _, file := range []string{filepath.Join(vecDir, "readapp.json"), filepath.Join(genDir, "readapp.json")} {
		if readAppFile(t, file) {
			ran = true
		} else {
			t.Logf("%s absent: skipped (node --experimental-strip-types --no-warnings host-go/fixtures/readapp-vectors.ts)", file)
		}
	}
	if !ran {
		t.Fatal("no readapp.json")
	}
}

func readAppFile(t *testing.T, file string) bool {
	var vec struct {
		Blocks map[string]string
		Cases  []struct {
			Name, Dir, Error, Root, Manifest string
			Spec                             *readAppSpec
			Problems                         []string
			Syntax                           bool
			Records                          []string
			Sources                          []struct{ Role, Kind, Path, Name string }
			Read                             map[string]*string
			Step                             json.RawMessage
		}
	}
	if !readVec(t, file, &vec) {
		return false
	}
	block := func(c string) []byte {
		h, ok := vec.Blocks[c]
		if !ok {
			t.Fatalf("no block %s", c)
		}
		return mustHex(t, h)
	}
	work := t.TempDir()
	reads, refusals, syntax, plans := 0, 0, 0, 0
	for i, c := range vec.Cases {
		dir, shown := filepath.Join(repo, c.Dir), ""
		if c.Spec != nil {
			dir = filepath.Join(work, "m"+string(rune('a'+i)))
			makeFolder(t, dir, c.Spec)
			shown = "<dir>"
		}
		tree, err := ReadApp(dir)
		if c.Error != "" {
			if err == nil {
				t.Errorf("%s: read; want %q", c.Name, c.Error)
				continue
			}
			got := err.Error()
			if shown != "" {
				got = strings.ReplaceAll(got, dir, shown)
			}
			if c.Syntax && strings.HasPrefix(c.Error, "etc/app.json: ") && c.Problems == nil {
				// A JSON syntax error: the prefix is Node's, the tail V8's own text (GH4's call 2).
				if !strings.HasPrefix(got, "etc/app.json: ") || strings.HasPrefix(got, "etc/app.json:\n") {
					t.Errorf("%s: %q, want a JSON syntax error (%q)", c.Name, got, c.Error)
				}
				syntax++
				continue
			}
			if got != c.Error {
				t.Errorf("%s:\n got %q\nwant %q", c.Name, got, c.Error)
			}
			if c.Problems != nil {
				me, ok := err.(*ManifestError)
				if !ok || !reflect.DeepEqual(me.Problems, c.Problems) {
					t.Errorf("%s: problems %v, want %v", c.Name, err, c.Problems)
				}
			}
			refusals++
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		reads++
		if s := cidText(tree.Root); s != c.Root {
			t.Errorf("%s: root %s, want %s", c.Name, s, c.Root)
		}
		if th, err := cbor.TreeHash(os.DirFS(dir), ".", cbor.AppIgnore); err != nil || !reflect.DeepEqual([]byte(th), tree.Root) {
			t.Errorf("%s: cbor.TreeHash %v %v, ReadApp's root %s", c.Name, th, err, cidText(tree.Root))
		}
		// The records: the same set (Node's order is a concurrent scan's; the vector's is CID text order).
		recs := append([]Rec(nil), tree.Records...)
		sort.Slice(recs, func(a, b int) bool { return cidText(recs[a].CID) < cidText(recs[b].CID) })
		if len(recs) != len(c.Records) {
			t.Errorf("%s: %d records, want %d", c.Name, len(recs), len(c.Records))
		} else {
			for j, r := range recs {
				if cidText(r.CID) != c.Records[j] || !reflect.DeepEqual(r.Bytes, block(c.Records[j])) {
					t.Errorf("%s: record %d %s, want %s", c.Name, j, cidText(r.CID), c.Records[j])
				}
			}
		}
		if !reflect.DeepEqual(tree.Records[len(tree.Records)-1].CID, tree.Root) {
			t.Errorf("%s: the root is not the last record", c.Name)
		}
		if s := stringify(tree.Checked.Manifest, ""); s != c.Manifest {
			t.Errorf("%s: manifest\n got %s\nwant %s", c.Name, s, c.Manifest)
		}
		var srcs []struct{ Role, Kind, Path, Name string }
		for _, s := range tree.Checked.Sources {
			srcs = append(srcs, struct{ Role, Kind, Path, Name string }{s.Role, s.Kind, s.Path, s.Name})
		}
		if !reflect.DeepEqual(srcs, c.Sources) {
			t.Errorf("%s: sources %v, want %v", c.Name, srcs, c.Sources)
		}
		for p, want := range c.Read {
			b, ok := tree.Read(p)
			switch {
			case want == nil && ok:
				t.Errorf("%s: read %s: %d bytes, want none", c.Name, p, len(b))
			case want != nil && (!ok || !reflect.DeepEqual(b, block(*want))):
				t.Errorf("%s: read %s: %v %d bytes, want %s", c.Name, p, ok, len(b), *want)
			}
		}
		// The install plan from this tree, over the view the vector gives (records in the vector's order).
		var step planVec
		if err := json.Unmarshal(c.Step, &step); err != nil {
			t.Fatal(err)
		}
		v := &View{Store: memView{map[string][]byte{}}}
		for _, cid := range step.View.Blocks {
			v.Store.(memView).m[string(mustCID(t, cid))] = block(cid)
		}
		for _, h := range step.View.Heads {
			v.Heads = append(v.Heads, Head{Name: h.Name, Root: mustCID(t, h.Root)})
		}
		for _, d := range step.View.Dispatch {
			r, err := cbor.Decode(mustHex(t, d))
			if err != nil {
				t.Fatal(err)
			}
			v.Dispatch = append(v.Dispatch, r.(map[string]any))
		}
		planned := *tree
		planned.Records = recs
		p, err := PlanInstall(&planned, v, memObjects{})
		switch {
		case step.Error != "":
			if err == nil || err.Error() != step.Error {
				t.Errorf("%s: plan error %v, want %q", c.Name, err, step.Error)
			}
		case err != nil:
			t.Errorf("%s: plan: %v", c.Name, err)
		default:
			checkPlan(t, step.Name, p, step.Plan)
			plans++
		}
	}
	t.Logf("%s: %d folders read, %d refusals equal, %d JSON syntax errors (prefix), %d plans equal", file, reads, refusals, syntax, plans)
	return true
}
