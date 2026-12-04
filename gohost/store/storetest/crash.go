package storetest

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/store"
)

// David's requirement, 2026-11-30: "if we lose any data, it is the last operation which updates our
// logs, so we are not pointing to data which didn't get saved." The crash test: a child process
// runs the stream (stream.go: blocks put straight, then save 1, then save 2, per step) and is killed
// with SIGKILL at a random moment, many times; after each kill the database is reopened and checked
// — the durable pointer resolves, everything it reaches is present and hashes to its CID, and it is
// the state before the interrupted save or the one after, never anything else. A process kill loses
// whatever Pebble still held in its own WAL buffer (unsynced writes); the power-loss case is
// pebble's powerloss_test.go.
//
// The child is this test binary run again: an engine's test package declares
//
//	func TestStoreCrashChild(t *testing.T) { storetest.CrashChild(t, open) }
//
// which does nothing unless STORETEST_CHILD names a directory.

const (
	envDir  = "STORETEST_CHILD"
	envMode = "STORETEST_CHILD_MODE" // "steps" (default) | "bulk"
	envSeed = "STORETEST_CHILD_SEED"
	envSet  = "STORETEST_CHILD_SET"
	line    = "STORETEST "
)

func say(f string, a ...any) { os.Stdout.Write([]byte(line + fmt.Sprintf(f, a...) + "\n")) }

// CrashChild: the child's side (runs until killed).
func CrashChild(t *testing.T, open func(dir string) (store.Engine, error)) {
	dir := os.Getenv(envDir)
	if dir == "" {
		t.Skip("the crash test's child (run by storetest.Crash)")
	}
	fail := func(err error) {
		say("error %v", err)
		os.Exit(2)
	}
	seed, _ := strconv.ParseUint(os.Getenv(envSeed), 10, 64)
	name := os.Getenv(envSet)
	e, err := open(dir)
	if err != nil {
		fail(err)
	}
	w, err := e.Writer(name)
	if err != nil {
		fail(err)
	}
	if os.Getenv(envMode) == "bulk" {
		say("ready")
		bulk(w, seed, fail)
		return
	}
	v, err := e.View(name)
	if err != nil {
		fail(err)
	}
	s, err := NewStream(w, v, seed)
	if err != nil {
		fail(err)
	}
	say("ready %x", s.State)
	for {
		_, n, err := s.Prepare()
		if err != nil {
			fail(err)
		}
		rec := s.Save1Record()
		say("begin %x", RawCID(rec))
		if _, err := s.Commit(rec); err != nil {
			fail(err)
		}
		say("done %x", s.State)
		rec, err = s.Prepare2(n)
		if err != nil {
			fail(err)
		}
		say("begin %x", RawCID(rec))
		if _, err := s.Commit(rec); err != nil {
			fail(err)
		}
		say("done %x", s.State)
	}
}

// bulk: content as fast as it goes — 64 blocks of 1 KiB put straight, then a batch moving the
// pointer to the last — for the open-time test's kill mid-write.
func bulk(s store.Store, seed uint64, fail func(error)) {
	rng := rand.New(rand.NewPCG(seed, 7))
	var prev []byte
	if p, ok, err := s.Pointer("bulk"); err == nil && ok {
		prev = p
	}
	for {
		var last []byte
		for k := 0; k < 64; k++ {
			b := make([]byte, 1024)
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			last = RawCID(b)
			if err := s.Put(last, b); err != nil {
				fail(err)
			}
		}
		if err := move(s, "bulk", last, prev); err != nil {
			fail(err)
		}
		prev = last
	}
}

// child: one run of the child, killed with SIGKILL `after` its ready line; its lines.
func child(t testing.TB, dir, mode, set string, seed uint64, after time.Duration) []string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoreCrashChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), envDir+"="+dir, envMode+"="+mode, envSet+"="+set, envSeed+"="+strconv.FormatUint(seed, 10))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(out)
	ready := false
	for sc.Scan() {
		l := sc.Text()
		if !strings.HasPrefix(l, line) {
			continue
		}
		l = strings.TrimPrefix(l, line)
		lines = append(lines, l)
		if strings.HasPrefix(l, "error") {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("the child: %s", l)
		}
		if strings.HasPrefix(l, "ready") {
			ready = true
			break
		}
	}
	if !ready {
		cmd.Wait()
		t.Fatalf("the child never got ready: %v", lines)
	}
	time.Sleep(after)
	cmd.Process.Signal(syscall.SIGKILL)
	for sc.Scan() {
		if l := sc.Text(); strings.HasPrefix(l, line) {
			lines = append(lines, strings.TrimPrefix(l, line))
		}
	}
	cmd.Wait()
	return lines
}

// Crash: `iterations` kills of the writing child at random moments, each followed by a reopen and a
// full check. Logs what the kills hit and the reopen times.
func Crash(t *testing.T, eng Engine, iterations int) {
	if !eng.Persistent {
		t.Skip("not persistent: nothing survives a process")
	}
	dir := eng.Dir(t)
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
	var before []byte // the durable state before this run of the child
	var opens []time.Duration
	kept, advanced, between, steps := 0, 0, 0, 0
	for it := 0; it < iterations; it++ {
		delay := time.Duration(rng.IntN(250)) * time.Millisecond
		lines := child(t, dir, "steps", "crash", rng.Uint64(), delay)
		lastDone, lastBegun := before, []byte(nil)
		for _, l := range lines {
			f := strings.Fields(l)
			if len(f) != 2 {
				continue
			}
			c, _ := hex.DecodeString(f[1])
			switch f[0] {
			case "ready":
				lastDone = c
				if len(c) == 0 {
					lastDone = nil
				}
			case "begin":
				lastBegun = c
			case "done":
				lastDone, lastBegun = c, nil
				steps++
			}
		}
		t0 := time.Now()
		e, err := eng.OpenDir(dir)
		if err != nil {
			t.Fatalf("iteration %d: reopen: %v", it, err)
		}
		v, err := e.View("crash")
		if err != nil {
			t.Fatal(err)
		}
		opens = append(opens, time.Since(t0))
		p, err := At(v)
		if err == nil && p != nil {
			_, err = Verify(v, p)
		}
		v.Close()
		e.Close()
		if err != nil {
			t.Fatalf("iteration %d (killed after %v): the reopened set is not consistent: %v", it, delay, err)
		}
		switch {
		case bytes.Equal(p, lastDone):
			if lastBegun != nil {
				kept++
			} else {
				between++
			}
		case lastBegun != nil && bytes.Equal(p, lastBegun):
			advanced++
		default:
			t.Fatalf("iteration %d: the pointer %x is neither the last saved state %x nor the interrupted one %x", it, p, lastDone, lastBegun)
		}
		before = p
	}
	sort.Slice(opens, func(i, j int) bool { return opens[i] < opens[j] })
	t.Logf("%d kills over %d saves: %d inside a save kept the state before, %d inside a save had the state after, %d between saves; reopen (open + view) median %v, max %v",
		iterations, steps, kept, advanced, between, opens[len(opens)/2], opens[len(opens)-1])
}
