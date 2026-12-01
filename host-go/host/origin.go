package host

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/hostdb"
)

// reservedHandles: handles no instance may take (router.ts RESERVED_HANDLES): `id`, `host`.
var reservedHandles = map[string]bool{"id": true, "host": true}

var reDigitsDots = regexp.MustCompile(`^[0-9.]+$`)

func (h *Host) port() string { return strconv.Itoa(h.o.Port) }

// Origin is this host's own origin (router.ts:441): Options.Origin (default http://127.0.0.1:{port}),
// {port} filled in.
func (h *Host) Origin() string {
	o := h.o.Origin
	if o == "" {
		o = "http://127.0.0.1:{port}"
	}
	return strings.Replace(o, "{port}", h.port(), 1)
}

// OwnLabel is the first label of the host's own origin when its host name is a name (router.ts:447-452).
func (h *Host) OwnLabel() string {
	u, err := url.Parse(h.Origin())
	if err != nil || u.Host == "" {
		return ""
	}
	name := strings.ToLower(u.Hostname())
	if strings.Contains(u.Host, "[") || !strings.Contains(name, ".") || reDigitsDots.MatchString(name) {
		return ""
	}
	return strings.Split(name, ".")[0]
}

// Reserved: `id`, `host`, or the host origin's own first label unless it is the root instance's
// (router.ts:455-457).
func (h *Host) Reserved(handle string) bool {
	return reservedHandles[handle] || (handle == h.OwnLabel() && !h.OwnLabelInstance(handle))
}

// OwnLabelInstance: only the root instance may take the host origin's own first label (router.ts:466-468).
func (h *Host) OwnLabelInstance(handle string) bool {
	return handle != "" && handle == h.OwnLabel() && handle == h.o.RootInstance
}

// Domain is this host's BRC-169 domain: its origin's host name (router.ts hostDomain/domainOf).
func (h *Host) Domain() string {
	u, err := url.Parse(h.Origin())
	if err != nil || u.Host == "" {
		return "localhost"
	}
	name := strings.ToLower(u.Hostname())
	if strings.Contains(name, ":") {
		name = "[" + name + "]" // WHATWG URL keeps an IPv6 host's brackets
	}
	switch name {
	case "127.0.0.1", "::1", "[::1]", "":
		return "localhost"
	}
	return name
}

// OriginOf is an instance's origin (router.ts:474-478): a path-only handle's is /@<handle> on the host's
// own; any other the instance-origin template (default http://{handle}.localhost:{port}).
func (h *Host) OriginOf(handle string) string {
	if hostdb.PathOnly(handle) {
		return strings.TrimRight(h.Origin(), "/") + "/@" + handle
	}
	t := h.o.InstanceOrigin
	if t == "" {
		t = "http://{handle}.localhost:{port}"
	}
	return strings.Replace(strings.Replace(t, "{handle}", handle, 1), "{port}", h.port(), 1)
}

// RootInstance: SKEIN_ROOT_INSTANCE, the instance a hostname that is no instance's serves.
func (h *Host) RootInstance() string { return h.o.RootInstance }

// TopicName: the instance an overlay name not held by any instance routes to (misfit 1: Options.
// TopicResolver; nil: none — only the topics host.db holds route).
func (h *Host) TopicName(name string) (string, bool) {
	if h.o.TopicResolver == nil {
		return "", false
	}
	return h.o.TopicResolver(name, func(handle string) bool {
		r, ok := h.Row(handle)
		return ok && r.Status == "enabled"
	})
}
