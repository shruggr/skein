package images

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/store"
)

// Boot through the machine (the kernel's own put, append, putblock, has, tip) over a mem: set: the set
// written by store.WriteBundle is Node's bundle byte for byte (kernel.js over a MemoryStore), every
// Booted report and warn line equal, every refusal its text.
func TestBootMachine(t *testing.T) {
	e, err := kernel.NewEngine(kernelwasm.Bytes(), kernel.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, dir := range []string{vecDir, genDir} {
		cases, host := loadBootVecs(t, dir)
		if cases == nil {
			t.Logf("%s: absent (sibling worktrees: run boot-vectors.ts with them present)", dir)
			continue
		}
		if host != "" {
			serveTarballs(t, host)
		}
		equal := 0
		for _, c := range cases {
			eng, err := store.Open("mem:")
			if err != nil {
				t.Fatal(err)
			}
			set, err := eng.Set("a", false)
			if err != nil {
				t.Fatal(err)
			}
			m, err := machine.Open(e, set, kernel.Hooks{})
			if err != nil {
				t.Fatal(err)
			}
			var warn []string
			img, err := imageOf(t, c)
			var b Booted
			if err == nil {
				b, err = Boot(m, img, configOf(c, &warn), machine.Stamp(c.Time))
			}
			if err == nil && c.Name == "r-haslog" {
				_, err = Boot(m, img, configOf(c, &warn), machine.Stamp(c.Time))
			}
			if err := m.Stop(); err != nil {
				t.Fatal(err)
			}
			if c.Error != "" {
				if err == nil || err.Error() != c.Error {
					t.Errorf("%s: error %v\n want %q", c.Name, err, c.Error)
				}
				eng.Close()
				continue
			}
			if err != nil {
				t.Errorf("%s: %v", c.Name, err)
				eng.Close()
				continue
			}
			checkBooted(t, c, b, warn)
			got, err := store.WriteBundle(eng, "a")
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(dir, "bundles", c.Bundle))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				gb, gp := readBundleBlocks(t, got)
				wb, wp := readBundleBlocks(t, want)
				for k, v := range wb {
					if x, ok := gb[k]; !ok || !bytes.Equal(x, v) {
						t.Errorf("%s: Node's block %s missing or different", c.Name, cidText([]byte(k)))
					}
				}
				for k := range gb {
					if _, ok := wb[k]; !ok {
						t.Errorf("%s: block %s not in Node's set", c.Name, cidText([]byte(k)))
					}
				}
				t.Errorf("%s: bundle %d bytes, Node's %d; pointers %v / %v", c.Name, len(got), len(want), gp, wp)
			} else {
				equal++
			}
			eng.Close()
		}
		t.Logf("%s: %d boot cases, %d bundles byte-equal", dir, len(cases), equal)
	}
}
