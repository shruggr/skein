package front

import (
	"regexp"
	"strings"

	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/internal/js"
)

var atRe = regexp.MustCompile(`^/@([^/]+)(/.*)?$`)
var digitsDots = regexp.MustCompile(`^[0-9.]+$`)

func (f *Front) enabled(h string) bool {
	r, ok := f.h.Row(h)
	return ok && r.Status == "enabled"
}

// ownLabel is router.ts ownLabel: the first label of the host's own origin when its host name is a name;
// "" otherwise (no label: no handle equals it).
func (f *Front) ownLabel() string {
	u, err := parseAbsolute(f.h.Origin())
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname)
	if !strings.Contains(h, ".") || digitsDots.MatchString(h) || strings.HasPrefix(h, "[") {
		return ""
	}
	return strings.Split(h, ".")[0]
}

// Target is router.ts target (:1669-1677): the instance a URL is for — `/@<handle>` (the segment
// URI-decoded; route what follows, base the bytes of the raw `/@<segment>`) or the Host's first label (a
// hostname-label handle, enabled, not the host's own label unless it is the root instance's; never a
// path-only token id); ok false: none. A segment that does not decode is an error (URI malformed).
func (f *Front) Target(u *URL) (handle, route string, base int, ok bool) {
	h, r, b, ok, _ := f.target(u)
	return h, r, b, ok
}

func (f *Front) target(u *URL) (string, string, int, bool, error) {
	if m := atRe.FindStringSubmatch(u.Pathname); m != nil {
		h, err := js.DecodeURIComponent(m[1])
		if err != nil {
			return "", "", 0, false, err
		}
		if !f.enabled(h) {
			return "", "", 0, false, nil
		}
		route := m[2]
		if route == "" {
			route = "/"
		}
		return h, route, len("/@" + m[1]), true, nil
	}
	name := strings.ToLower(u.Hostname)
	label := ""
	if strings.Contains(name, ".") {
		label = strings.Split(name, ".")[0]
	}
	if label != "" && hostdb.Handle.MatchString(label) && (label != f.ownLabel() || f.h.OwnLabelInstance(label)) && f.enabled(label) {
		return label, u.Pathname, 0, true, nil
	}
	return "", "", 0, false, nil
}

type named struct {
	handle, route string
	base          int
	notHere       bool
}

// targetOn (:1684-1688): on a libp2p node, only the instances it carries; one it does not carry is notHere.
func (f *Front) targetOn(u *URL, on Interface) (*named, error) {
	h, r, b, ok, err := f.target(u)
	if err != nil || !ok {
		return nil, err
	}
	if on != nil && !hasHandle(on, h) {
		return &named{handle: h, notHere: true}, nil
	}
	return &named{handle: h, route: r, base: b}, nil
}

// onlyOn (:1691-1694): the instance a node answers as by default — the one it carries, when exactly one,
// enabled.
func (f *Front) onlyOn(on Interface) string {
	if on == nil {
		return ""
	}
	here := on.Handles()
	if len(here) == 1 && f.enabled(here[0]) {
		return here[0]
	}
	return ""
}
