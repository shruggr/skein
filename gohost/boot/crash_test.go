package boot

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// TestCrashChild is the child of TestCrash: it makes ov1 and exits the process (code 3) at the
// point H5_CRASH names, as a kill would stop it there.
func TestCrashChild(t *testing.T) {
	point := os.Getenv("H5_CRASH")
	if point == "" {
		t.Skip("run by TestCrash")
	}
	base, err := openPebble(os.Getenv("H5_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	s := newSpy(base)
	s.exitAt = point
	m, _, _ := newMaker(t, firstEngine(t), s)
	_, err = m.Create(bg, "ov1", os.Getenv("H5_IMAGE"))
	t.Fatalf("the child was not stopped at %s: %v", point, err)
}

// A crash at each point of a creation: a start finds either no instance or a whole one; a set left
// without a record is cleared by the next Create of its handle.
func TestCrash(t *testing.T) {
	if os.Getenv("H5_CRASH") != "" {
		t.Skip("in the child")
	}
	l := newLayout(t, "", "")
	for _, c := range []struct {
		point string
		whole bool // a record is written: the instance exists after the crash
		state bool // the set has a state pointer after the crash
	}{
		{"put:ov1", false, false},     // the kernel writing the instance's blocks, before entry 0's save
		{"commit:ov1:1", false, true}, // after entry 0's save, before the processed save
		{"commit:ov1:2", false, true}, // after the processed save, before the record
		{"records", true, true},       // after the record
	} {
		t.Run(c.point, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run", "^TestCrashChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), "H5_CRASH="+c.point, "H5_DIR="+dir, "H5_IMAGE="+l.ov)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 3 {
				t.Fatalf("the child: %v\n%s", err, out)
			}
			s, err := openPebble(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			m, p, _ := newMaker(t, firstEngine(t), s)
			list, err := m.List()
			if err != nil {
				t.Fatal(err)
			}
			if got := len(list) == 1; got != c.whole {
				t.Fatalf("listed %d", len(list))
			}
			if got := hasState(t, s, "ov1"); got != c.state {
				t.Fatalf("state pointer %v", got)
			}
			if c.whole {
				// the host's start: Recover each recorded instance
				if err := p.Recover(bg, "ov1"); err != nil {
					t.Fatal(err)
				}
				if n := rows(t, p, "ov1"); n != 23 {
					t.Errorf("%d rows", n)
				}
				if _, err := m.Create(bg, "ov1", l.ov); !errors.Is(err, ErrExists) {
					t.Fatal(err)
				}
				return
			}
			in, err := m.Create(bg, "ov1", l.ov)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, _ := s.Record(store.InstanceKey("ov1")); !ok || in.Handle != "ov1" {
				t.Fatal("not made")
			}
			if n := rows(t, p, "ov1"); n != 23 {
				t.Errorf("%d rows", n)
			}
		})
	}
}
