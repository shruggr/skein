package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"

	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

var authfetchLine = regexp.MustCompile(`^1sat authfetch POST <origin>(\S+) --body-file (\S+)$`)

// THE BINARY: an app updated in a running instance with what `skein update` writes. An instance of the
// fixture app `updated`'s old version, a thread of it resting (/updated/rest, on its gate); `skein
// update -new -old -out`, each printed request sent in its order, signed by root with go-sdk's client;
// then the new code answers, the added row answers, the dropped row is gone, the named call is granted
// under the new name and not the old, the unsigned request the old version answered runs again, and the
// resting thread, woken, goes on in the new version and states its fact. The whole list sent again
// changes nothing.
func TestBinaryUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	was, is := image(t, fixture.Updated("old")), image(t, fixture.Updated("new"))
	p := runHost(t, bin, "-home", filepath.Join(t.TempDir(), "home"), "-network", "regtest", "-image", "was="+was)
	defer func() {
		p.cmd.Process.Signal(os.Interrupt)
		p.wait(t)
	}()
	af := hostCreate(t, p.addr, "app", "was")
	do := func(method, path, body string) (int, string) {
		t.Helper()
		r, _ := http.NewRequest(method, "http://"+p.addr+"/@app"+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	expect := func(method, path, body string, status int, answer string) {
		t.Helper()
		if st, b := do(method, path, body); st != status || !strings.Contains(b, answer) {
			t.Fatalf("%s %s %q: %d %s, want %d %q", method, path, body, st, b, status, answer)
		}
	}
	expect("POST", "/updated/version", "same", 200, "old")
	expect("POST", "/updated/gone", "", 200, "old")
	expect("GET", "/updated/added", "", 404, "")
	expect("POST", "/updated/named", "old", 200, "old")
	expect("POST", "/updated/named", "new", 403, "not approved")

	// The resting thread: its answer comes when it ends.
	type answer struct {
		status int
		body   string
		err    error
	}
	rest := make(chan answer, 1)
	go func() {
		resp, err := http.Post("http://"+p.addr+"/@app/updated/rest", "text/plain", strings.NewReader("a note"))
		if err != nil {
			rest <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		rest <- answer{resp.StatusCode, string(b), err}
	}()
	time.Sleep(300 * time.Millisecond) // its first step, on the old version

	out := filepath.Join(t.TempDir(), "out")
	var errs bytes.Buffer
	c := exec.Command(bin, "update", "-new", is, "-old", was, "-out", out)
	c.Stderr = &errs
	printed, err := c.Output()
	if err != nil {
		t.Fatalf("skein update: %v\n%s", err, errs.String())
	}
	_, port, _ := net.SplitHostPort(p.addr)
	send := func() {
		t.Helper()
		for _, l := range strings.Split(strings.TrimSpace(string(printed)), "\n") {
			m := authfetchLine.FindStringSubmatch(l)
			if m == nil {
				t.Fatalf("printed: %s", l)
			}
			b, err := os.ReadFile(m[2])
			if err != nil {
				t.Fatal(err)
			}
			st, ans, err := goFetch(t, af, "POST", "http://app.localhost:"+port+m[1], &authhttp.SimplifiedFetchRequestOptions{
				Headers: map[string]string{"content-type": "application/octet-stream"}, Body: b})
			if err != nil || st != 200 {
				t.Fatalf("%s: %d %s %v", l, st, ans, err)
			}
		}
	}
	send()
	updated := func() {
		t.Helper()
		expect("POST", "/updated/version", "same", 200, "new")
		expect("GET", "/updated/added", "", 200, "new")
		expect("POST", "/updated/gone", "", 404, "")
		expect("POST", "/updated/named", "new", 200, "new")
	}
	updated()
	select {
	case a := <-rest:
		t.Fatalf("the resting thread ended before it was woken: %+v", a)
	default:
	}
	expect("POST", "/updated/named", "old", 403, "not approved")
	expect("POST", "/updated/open", "", 200, "open")
	select {
	case a := <-rest:
		if a.err != nil || a.status != 200 || a.body != "new" {
			t.Fatalf("the resting thread: %+v, want the new version's answer\n%s", a, p.log)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the resting thread did not end\n%s", p.log)
	}
	send()
	updated()
}

// The command's own refusals: no image or no folder → 2; an image that is not there → 1.
func TestUpdateUsage(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"update"}, 2},
		{[]string{"update", "-new", "x"}, 2},
		{[]string{"update", "-out", "x"}, 2},
		{[]string{"update", "-new", filepath.Join(t.TempDir(), "none"), "-out", t.TempDir()}, 1},
	} {
		var b bytes.Buffer
		if code := cli(c.args, io.Discard, &b); code != c.code || b.Len() == 0 {
			t.Fatalf("%v: %d %s", c.args, code, b.String())
		}
	}
}
