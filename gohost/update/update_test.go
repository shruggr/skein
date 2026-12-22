package update

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// image: an image folder of images/default's rows installing the app folders, with more files.
func image(t *testing.T, files map[string][]byte, apps ...string) string {
	t.Helper()
	dir := t.TempDir()
	routes, err := os.ReadFile(filepath.Join(fixture.Root(), "images", "default", "etc", "routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	install, _ := json.Marshal(map[string]any{"install": append([]string{}, apps...)})
	all := map[string][]byte{"etc/routes.json": routes, "etc/apps.json": install}
	for p, b := range files {
		all[p] = b
	}
	for p, b := range all {
		p = filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func of(t *testing.T, is, was string) *Update {
	t.Helper()
	u, err := Of(context.Background(), is, was)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func body(t *testing.T, r Request) map[string]any {
	t.Helper()
	m, err := dagcbor.Map(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// said: each request in a line, the objects' as their path alone.
func said(t *testing.T, u *Update) []string {
	t.Helper()
	var out []string
	for _, r := range u.Requests {
		m := body(t, r)
		op, _ := m["op"].(string)
		switch r.Path {
		case "/kernel/objects":
			out = append(out, "objects")
		case "/kernel/head":
			out = append(out, "head "+m["name"].(string))
		case "/kernel/route":
			out = append(out, op+" row "+m["row"].(map[string]any)["path"].(string))
		case "/kernel/grant":
			c := m["calls"].(map[string]any)
			out = append(out, op+" call "+c["caller"].(string)+" "+c["callee"].(string)+" "+c["name"].(string))
		default:
			t.Fatalf("a request to %s", r.Path)
		}
	}
	return out
}

// blocksOf: every block the objects requests carry, by CID, each its CID's.
func blocksOf(t *testing.T, u *Update) map[cid.Cid][]byte {
	t.Helper()
	out := map[cid.Cid][]byte{}
	for _, r := range u.Requests {
		if r.Path != "/kernel/objects" {
			continue
		}
		for _, x := range body(t, r)["records"].([]any) {
			m := x.(map[string]any)
			c, b := m["cid"].(cid.Cid), m["bytes"].([]byte)
			if got, err := c.Prefix().Sum(b); err != nil || !got.Equals(c) {
				t.Fatalf("a block's bytes are not %s", c)
			}
			out[c] = b
		}
	}
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

var defaultRows = []string{"add row /kernel/objects", "add row /kernel/head", "add row /kernel/route", "add row /kernel/grant", "add row /.well-known/auth"}

// The image alone: everything it installs, in order — the blocks, the grants, the heads, the rows —
// and nothing removed. Left out: the claim's row, the shipped kernel's app, and every block naming the
// throwaway instance.
func TestImageAlone(t *testing.T) {
	u := of(t, image(t, nil, fixture.Updated("new")), "")
	want := []string{"objects", "add call updated updated new", "head updated/app", "head main"}
	want = append(append(want, defaultRows...),
		"add row /updated/rest", "add row /updated/open", "add row /updated/listen", "add row /updated/version", "add row /updated/named", "add row /updated/added")
	equal(t, said(t, u), want)
	if len(u.Notes) != 0 {
		t.Fatalf("notes: %q", u.Notes)
	}
	blocks := blocksOf(t, u)
	// The app's record, its program's record, its module, its tree: all there.
	app := map[string]any{}
	for _, r := range u.Requests {
		if m := body(t, r); m["name"] == "updated/app" {
			app, _ = dagcbor.Map(blocks[m["tree"].(cid.Cid)])
		} else if m["name"] == "main" && blocks[m["tree"].(cid.Cid)] == nil {
			t.Fatal("the image's tree is not sent")
		}
	}
	prog, _ := dagcbor.Map(blocks[app["programs"].(map[string]any)["updated"].(cid.Cid)])
	wasm, _ := os.ReadFile(filepath.Join(fixture.Updated("new"), "bin", "updated.wasm"))
	if !bytes.Equal(blocks[prog["code"].(map[string]any)["wasm"].(cid.Cid)], wasm) || blocks[app["tree"].(cid.Cid)] == nil {
		t.Fatalf("the app's blocks are not all sent: %v %v", app, prog)
	}
	for c, b := range blocks {
		if bytes.Equal(b, kernelwasm.Bytes()) {
			t.Fatal("the shipped kernel's module is sent")
		}
		if m, err := dagcbor.Map(b); err == nil && m["kind"] != "app" && m["kind"] != "program" {
			t.Fatalf("a block that is no app's: %s %v", c, m)
		}
	}
}

// With the image the instance runs: the same, and what that image had and the new one does not
// removed — its rows before the heads, its grants last. The same image as both: nothing removed.
func TestRemovals(t *testing.T) {
	is, was := image(t, nil, fixture.Updated("new")), image(t, nil, fixture.Updated("old"))
	alone := said(t, of(t, is, ""))
	want := slices.Insert(slices.Clone(alone), 2, "remove row /updated/gone")
	equal(t, said(t, of(t, is, was)), append(want, "remove call updated updated old"))
	equal(t, said(t, of(t, is, is)), alone)
	u := of(t, image(t, nil), was)
	if len(u.Notes) != 1 || !strings.Contains(u.Notes[0], "updated/app") {
		t.Fatalf("an app gone: %q", u.Notes)
	}
}

// The defaults: no route changes them; said when the images' differ, or when only the new one is
// known and has some. The rest is sent as ever.
func TestDefaults(t *testing.T) {
	conf := func(v string) map[string][]byte {
		return map[string][]byte{"etc/config.json": []byte(`{"defaults": {"fuelPerStep": "` + v + `"}}`)}
	}
	a, b := image(t, conf("1000000000000")), image(t, conf("2000000000000"))
	for _, c := range []struct {
		is, was string
		notes   int
	}{{a, "", 1}, {a, b, 1}, {a, a, 0}, {image(t, nil), a, 1}, {image(t, nil), "", 0}} {
		u := of(t, c.is, c.was)
		if len(u.Notes) != c.notes || c.notes == 1 && !strings.Contains(u.Notes[0], "defaults") {
			t.Fatalf("notes: %q, want %d", u.Notes, c.notes)
		}
		equal(t, said(t, u), append([]string{"objects", "head main"}, defaultRows...))
	}
}

// An image that carries its own kernel installs it as any app.
func TestOwnKernel(t *testing.T) {
	u := of(t, image(t, map[string][]byte{"etc/kernel.wasm": kernelwasm.Bytes()}), "")
	equal(t, said(t, u), append([]string{"objects", "head kernel/app", "head main"}, defaultRows...))
	sent := false
	for _, b := range blocksOf(t, u) {
		sent = sent || bytes.Equal(b, kernelwasm.Bytes())
	}
	if !sent {
		t.Fatal("the image's kernel module is not sent")
	}
}

// An image the kernel refuses is refused in its words.
func TestRefused(t *testing.T) {
	_, err := Of(context.Background(), image(t, map[string][]byte{"etc/routes.json": []byte(`[{"kind": "event"}]`)}), "")
	if err == nil || !strings.Contains(err.Error(), "etc/routes.json") || !strings.Contains(err.Error(), "event") {
		t.Fatalf("%v", err)
	}
}

// The blocks split over requests a host takes; a block past the limit alone in its own, and noted.
func TestSplit(t *testing.T) {
	big := func(n int) []byte { b := make([]byte, n); rand.Read(b); return b }
	u := of(t, image(t, map[string][]byte{"www/a": big(1900 << 10), "www/b": big(1900 << 10), "www/c": big(1900 << 10), "www/d": big(5 << 20)}), "")
	over, objects := 0, 0
	for _, r := range u.Requests {
		if r.Path == "/kernel/objects" {
			objects++
		}
		if len(r.Body) > front.DefaultMaxBody {
			over++
			if n := len(body(t, r)["records"].([]any)); n != 1 {
				t.Fatalf("a request past the limit with %d blocks", n)
			}
		}
	}
	if over != 1 || objects < 3 || len(u.Notes) != 1 || !strings.Contains(u.Notes[0], "-max-body") {
		t.Fatalf("%d objects requests, %d past the limit, notes %q", objects, over, u.Notes)
	}
	blocksOf(t, u)
}

// Write: a numbered file for each body and the command that sends it.
func TestWrite(t *testing.T) {
	u := of(t, image(t, nil), "")
	u.note("a note")
	dir := filepath.Join(t.TempDir(), "out")
	var out bytes.Buffer
	if err := u.Write(dir, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1+len(u.Requests) || lines[0] != "# a note" || lines[2] != "1sat authfetch POST <origin>/kernel/head --body-file "+filepath.Join(dir, "02-head.cbor") {
		t.Fatalf("%s", out.String())
	}
	for i, l := range lines[1:] {
		if b, err := os.ReadFile(l[strings.LastIndex(l, " ")+1:]); err != nil || !bytes.Equal(b, u.Requests[i].Body) {
			t.Fatalf("%s: %v", l, err)
		}
	}
}
