package images

// The loader (boot.ts:212-237): an empty store booted through its kernel — the tree's objects
// pre-filled, the apps its etc/apps.json names installed at birth, the genesis record and its entry
// written. The kernel processes the genesis when it starts (the rows; `main` → the tree).
// Checkpoint sources (packets) are not carried (plan-go-host C).

import (
	"errors"
	"fmt"

	"github.com/shruggr/skein/host-go/machine"
)

// Kernel is what the loader asks of an instance's machine (*machine.Machine satisfies it).
var _ Kernel = (*machine.Machine)(nil)

type Kernel interface {
	Tip() ([]byte, error)
	HasBlock([]byte) (bool, error)
	PutBlock(cid, b []byte) error
	Put(v any) ([]byte, error)
	Append(entry map[string]any) ([]byte, error)
}

// Booted is boot.ts Booted for a tree: the genesis entry, the tree, the objects put, the apps the
// image installed at birth (nil: the image has no etc/apps.json).
type Booted struct {
	Entry, Tree []byte
	Objects     int
	Apps        []struct {
		Name, Version string
		Notes         []string
	}
}

var errHasLog = errors.New("the store already has a log: boot only into an empty store")

// Boot is boot.ts boot for a tree (:212-237) through the machine of an empty store: the tree's objects
// pre-filled, the image's apps installed at birth (installAtBirth: ReadStoredApp, PlanInstall,
// PlanRootRoute, their call permissions), the claim-row rule, the genesis record and its entry stamped
// `time` (the host's). The kernel processes the genesis when the instance starts.
func Boot(m Kernel, img Image, c GenesisConfig, time machine.Stamp) (Booted, error) {
	return boot(m, img, c, [2]int64(time))
}

// boot is Boot with the stamp as [sec, nsec].
func boot(k Kernel, img Image, c GenesisConfig, time [2]int64) (Booted, error) {
	tip, err := k.Tip()
	if err != nil {
		return Booted{}, err
	}
	if tip != nil {
		return Booted{}, errHasLog
	}
	t, err := readSystemTree(img.Objects, img.Root)
	if err != nil {
		return Booted{}, err
	}
	n := 0
	for _, o := range t.objects {
		has, err := k.HasBlock(o.CID)
		if err != nil {
			return Booted{}, err
		}
		if !has {
			if err := k.PutBlock(o.CID, o.Bytes); err != nil {
				return Booted{}, err
			}
			n++
		}
	}
	s := ResolveSystem(c, t.config, t.routes, t.root)
	owned := len(s.Grants["root"]) > 0
	hasClaim := false
	for _, r := range s.Routes {
		hasClaim = hasClaim || isClaimRow(r)
	}
	// An image no one owns at birth must be claimable: its rows carry the claim row.
	if !owned && !hasClaim {
		return Booted{}, fmt.Errorf(`an image with no root at birth needs a claim row in %s: {"kind": "request", "path": "/kernel/claim", "role": "user", "handler": "kernel.claim"}`, RoutesPath)
	}
	// Born owned (root granted at birth): as a claim would leave it — no claim row.
	if owned {
		var rows []Row
		for _, r := range s.Routes {
			if !isClaimRow(r) {
				rows = append(rows, r)
			}
		}
		s.Routes = rows
	}
	var b Booted
	if t.apps != nil {
		born, err := installAtBirth(k, img.Objects, t, s, c, img.Apps)
		if err != nil {
			return Booted{}, err
		}
		s.Routes = append(append([]Row{}, s.Routes...), born.rows...)
		s.Heads = born.heads
		s.Calls, s.Services = withGrants(s, born.grants)
		n += born.put
		b.Apps = born.apps
	}
	g, err := GenesisRecord(c.Identity, c.Handle, c.Domain, s)
	if err != nil {
		return Booted{}, err
	}
	gc, err := k.Put(g)
	if err != nil {
		return Booted{}, err
	}
	entry, err := k.Append(genesisEntry(gc, time))
	if err != nil {
		return Booted{}, err
	}
	b.Entry, b.Tree, b.Objects = entry, t.root, n
	return b, nil
}
