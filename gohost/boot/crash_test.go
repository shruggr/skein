package boot

import (
	"errors"
	"os"
	"os/exec"
	"testing"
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

// A crash at each point of a creation (the boot is ONE write): a start finds either no instance (nothing
// a later Create trips on: it makes it) or a whole one (made: its due calls run it, a Create is refused).
func TestCrash(t *testing.T) {
	if os.Getenv("H5_CRASH") != "" {
		t.Skip("in the child")
	}
	l := newLayout(t, "")
	for _, c := range []struct {
		point string
		made  bool // the set has a settled step after the crash: a made instance
	}{
		{"put:ov1", false},     // the kernel writing the instance's blocks, before its one write
		{"commit:ov1:1", true}, // after the one write (entry 0 and its commit step)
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
			if made, err := m.Made("ov1"); err != nil || made != c.made {
				t.Fatalf("made %v %v", made, err)
			}
			if c.made {
				// the host program starts it: its due service told what it owes
				dueAll(t, p, "ov1")
				if n := rows(t, p, "ov1"); n != 20 { // the default image's 6, the chain app's 4, the overlay's 10
					t.Errorf("%d rows", n)
				}
				if _, err := m.Create(bg, "ov1", l.ov); !errors.Is(err, ErrExists) {
					t.Fatal(err)
				}
				return
			}
			if _, err := m.Create(bg, "ov1", l.ov); err != nil {
				t.Fatal(err)
			}
			if n := rows(t, p, "ov1"); n != 20 { // the default image's 6, the chain app's 4, the overlay's 10
				t.Errorf("%d rows", n)
			}
		})
	}
}
