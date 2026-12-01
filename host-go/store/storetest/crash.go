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

	"github.com/shruggr/skein/host-go/store"
)

// David's requirement (a), 2026-11-30: "if we lose any data, it is the last operation which updates
// our logs, so we are not pointing to data which didn't get saved." The crash test: a child process
// writes the kernel-shaped stream (steps.go) and is killed with SIGKILL at a random moment, many
// times; after each kill the set is reopened and verified — the pointer resolves, everything it
// reaches through the index is present and hashes to its CID, and the state is the one before the
// interrupted commit or the one after, never anything else. A process kill does not exercise a power
// loss (the OS keeps what was written); the power-loss argument is each engine's (its package
// comment).
//
// The child is this test binary run again: an engine's test package declares
//
//	func TestStoreCrashChild(t *testing.T) { storetest.CrashChild(t) }
//
// which does nothing unless STORETEST_CHILD names a spec.

const (
	envSpec = "STORETEST_CHILD"
	envMode = "STORETEST_CHILD_MODE" // "steps" (default) | "bulk"
	envSeed = "STORETEST_CHILD_SEED"
	envSet  = "STORETEST_CHILD_SET"
	line    = "STORETEST "
)

func say(f string, a ...any) { os.Stdout.Write([]byte(line + fmt.Sprintf(f, a...) + "\n")) }

// CrashChild: the child's side (run until killed).
func CrashChild(t *testing.T) {
	spec := os.Getenv(envSpec)
	if spec == "" {
		t.Skip("the crash test's child (run by storetest.Crash)")
	}
	seed, _ := strconv.ParseUint(os.Getenv(envSeed), 10, 64)
	name := os.Getenv(envSet)
	if name == "" {
		name = "crash"
	}
	e, err := store.Open(spec)
	if err != nil {
		say("error %v", err)
		os.Exit(2)
	}
	s, err := e.Set(name, false)
	if err != nil {
		say("error %v", err)
		os.Exit(2)
	}
	fail := func(err error) {
		say("error %v", err)
		os.Exit(2)
	}
	if os.Getenv(envMode) == "bulk" {
		say("ready")
		bulk(s, seed, fail)
		return
	}
	w, err := newWriter(s, seed)
	if err != nil {
		fail(err)
	}
	say("ready %d", w.n)
	for {
		nodes, sc, err := w.prepare()
		if err != nil {
			fail(err)
		}
		say("begin %d %x", w.n-1, sc)
		if err := w.commit(nodes, sc); err != nil {
			fail(err)
		}
		say("done %d %x", w.n-1, sc)
	}
}

// bulk: content as fast as it goes — 64 blocks of 1 KiB put straight, then a batch moving the
// pointer to the last — for the open-time test's kill mid-write.
func bulk(s store.Set, seed uint64, fail func(error)) {
	rng := rand.New(rand.NewPCG(seed, 7))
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
		if err := s.Begin(); err != nil {
			fail(err)
		}
		if err := s.SetPointer("bulk", last); err != nil {
			fail(err)
		}
		if err := s.Commit(); err != nil {
			fail(err)
		}
	}
}

// child: one run of the child, killed with SIGKILL `after` its ready line; its lines.
func child(t testing.TB, spec, mode, set string, seed uint64, after time.Duration) []string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoreCrashChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), envSpec+"="+spec, envMode+"="+mode, envSet+"="+set, envSeed+"="+strconv.FormatUint(seed, 10))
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

// Crash: requirement (a) on one engine — `iterations` kills of the writing child at random moments,
// each followed by a reopen and a full verification. Logs the reopen times.
func Crash(t *testing.T, eng Engine, iterations int) {
	if !eng.Persistent {
		t.Skip("not persistent: nothing survives a process")
	}
	spec := eng.Spec(t)
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
	var before []byte // the committed state before this run of the child
	var opens []time.Duration
	interrupted, after := 0, 0
	for it := 0; it < iterations; it++ {
		delay := time.Duration(rng.IntN(250)) * time.Millisecond
		lines := child(t, spec, "steps", "crash", rng.Uint64(), delay)
		lastDone, lastBegun := before, []byte(nil)
		for _, l := range lines {
			f := strings.Fields(l)
			if len(f) == 3 && (f[0] == "begin" || f[0] == "done") {
				c, _ := hex.DecodeString(f[2])
				if f[0] == "begin" {
					lastBegun = c
				} else {
					lastDone, lastBegun = c, nil
				}
			}
		}
		t0 := time.Now()
		e, err := store.Open(spec)
		if err != nil {
			t.Fatalf("iteration %d: reopen: %v", it, err)
		}
		s, err := e.Set("crash", true)
		if err != nil {
			t.Fatal(err)
		}
		p, n, err := verifyStream(s)
		opens = append(opens, time.Since(t0))
		e.Close()
		if err != nil {
			t.Fatalf("iteration %d (killed after %v): the reopened set is not consistent: %v", it, delay, err)
		}
		switch {
		case bytes.Equal(p, lastDone):
			if lastBegun != nil {
				interrupted++
			}
		case lastBegun != nil && bytes.Equal(p, lastBegun):
			after++
		default:
			t.Fatalf("iteration %d: the pointer %x is neither the last committed state %x nor the interrupted one %x", it, p, lastDone, lastBegun)
		}
		before = p
		_ = n
	}
	sort.Slice(opens, func(i, j int) bool { return opens[i] < opens[j] })
	t.Logf("%d kills: %d mid-commit kept the state before, %d mid-commit had the state after; reopen+verify median %v, max %v",
		iterations, interrupted, after, opens[len(opens)/2], opens[len(opens)-1])
}
