package host

import (
	"context"
	"encoding/hex"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The child: a whole host on SKEIN_H8_CHILD (its home), headers from <home>/../headers, the
// overlay `ov` made when absent, its address written to <home>/../addr; then it serves until killed.
func TestKillChild(t *testing.T) {
	home := os.Getenv("SKEIN_H8_CHILD")
	if home == "" {
		t.Skip("the child of TestKill")
	}
	dir := filepath.Dir(home)
	h, err := Start(context.Background(), Config{Home: home, Listen: "127.0.0.1:0", NodeImage: os.Getenv("SKEIN_H8_NODE_IMAGE"), Kernels: 4, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Maker().Get("ov"); !ok {
		if _, err := h.Maker().Create(context.Background(), "ov", os.Getenv("SKEIN_H8_OVERLAY_IMAGE")); err != nil {
			t.Fatal(err)
		}
		setUpDemo(t, h, "ov")
	}
	b, err := os.ReadFile(filepath.Join(dir, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	var raws [][]byte
	for _, l := range strings.Fields(string(b)) {
		r, _ := hex.DecodeString(l)
		raws = append(raws, r)
	}
	if _, _, err := h.Chain().TakeHeaders(context.Background(), 1, raws); err != nil { // from height 1: known after the first round
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "addr.tmp"), []byte(h.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, "addr.tmp"), filepath.Join(dir, "addr"))
	select {}
}

// Start after a kill at many points: a host process SIGKILLed at random moments while submissions
// run, started again on the same home each time (real disk under /var/tmp). Every start completes;
// at the end every node event of the overlay's watcher is logged exactly once, and every submission
// that was answered with a STEAK (and every other one, sent again) is answered from the overlay.
func TestKill(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	chainDir, overlayDir := apptest.Chain(t), apptest.Overlay(t)
	base := t.TempDir()
	if runtime.GOOS == "linux" {
		d, err := os.MkdirTemp("/var/tmp", "skein-h8-kill-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		base = d
	}
	home := filepath.Join(base, "home")
	c := chaintest.New(t)
	f := c.Fund(48)
	if err := os.WriteFile(filepath.Join(base, "headers"), []byte(hex.EncodeToString(c.Mine(f))), 0o600); err != nil {
		t.Fatal(err)
	}
	toks := make([][]byte, 48)
	for i := range toks {
		toks[i] = chaintest.BEEF(t, c.Spend(f, uint32(i), 1, c.DemoLock()))
	}
	nodeImg, ovImg := image(t, chainDir), image(t, overlayDir)
	answered := map[int]bool{}
	var mu sync.Mutex
	next := 0
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 10; round++ {
		os.Remove(filepath.Join(base, "addr"))
		cmd := exec.Command(os.Args[0], "-test.run", "^TestKillChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "SKEIN_H8_CHILD="+home, "SKEIN_H8_NODE_IMAGE="+nodeImg, "SKEIN_H8_OVERLAY_IMAGE="+ovImg)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var addr string
		deadline := time.Now().Add(60 * time.Second)
		for addr == "" {
			if b, err := os.ReadFile(filepath.Join(base, "addr")); err == nil {
				addr = string(b)
			} else if time.Now().After(deadline) {
				cmd.Process.Kill()
				t.Fatalf("round %d: the host did not start", round)
			} else {
				time.Sleep(20 * time.Millisecond)
			}
		}
		v := &env{t: t, base: "http://" + addr}
		var wg sync.WaitGroup
		for k := 0; k < 4 && next < len(toks); k++ {
			i := next
			next++
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := v.do(context.Background(), "POST", "/@ov/overlay/submit", toks[i], nil)
				if err == nil && r.status == 200 && has(r.body, `"outputsToAdmit":[0]`) {
					mu.Lock()
					answered[i] = true
					mu.Unlock()
				}
			}()
		}
		time.Sleep(time.Duration(200+rng.Intn(2500)) * time.Millisecond)
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()
		wg.Wait()
	}
	t.Logf("%d of %d submissions answered before a kill", len(answered), next)
	// The end: the home started in-process.
	v := newEnv(t, wazeroOnly(), opt{home: home})
	for i := 0; i < next; i++ {
		r := v.post("/@ov/overlay/submit", toks[i])
		if r.status != 200 || !has(r.body, "tm_demo", `"outputsToAdmit":[0]`) {
			t.Fatalf("token %d (answered before: %v): %s", i, answered[i], r)
		}
	}
	v.exactly("ov", "overlay/chain", 30*time.Second)
}
