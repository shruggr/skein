package front

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/internal/js"
	"github.com/shruggr/skein/host-go/wallet"
)

// jsonParse is JSON.parse (the text already a string): the value, or false when it throws.
func jsonParse(text string) (any, bool) {
	d := json.NewDecoder(bytes.NewReader([]byte(text)))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// OverlayTarget is router.ts overlayTarget (:1784-1819) with the token naming rule moved to the host
// (Host.TopicName; misfit 1): an overlay request at the bare host — POST /submit and POST /<app>/syncFrame
// by the topics their X-Topics names (a comma list or a JSON array), POST /lookup by its JSON body's
// service and topic (beside it or in its query) — routed to the instance that takes the names: the
// TopicName rule first (an enabled instance on this interface), else the enabled instance whose host-held
// topics contain the name. Every name that maps must map to the one instance; a name mapping nowhere
// beside one that does is a problem; nothing maps: no handle. on: only the node's instances are candidates.
func (f *Front) OverlayTarget(path string, req Request, on Interface) (handle string, problem string) {
	var names []string
	if path != "/lookup" {
		h := js.Trim(req.Headers["x-topics"])
		if h == "" {
			return "", ""
		}
		if strings.HasPrefix(h, "[") {
			v, ok := jsonParse(h)
			if !ok {
				return "", "" // the overlay's own refusal, at no instance: the bare host's
			}
			arr, ok := v.([]any)
			if !ok {
				return "", ""
			}
			for _, t := range arr {
				if s, ok := t.(string); ok {
					names = append(names, s)
				}
			}
		} else {
			for _, x := range strings.Split(h, ",") {
				if x = js.Trim(x); x != "" {
					names = append(names, x)
				}
			}
		}
	} else {
		v, ok := jsonParse(wallet.DecodeLossy(req.Body))
		if !ok {
			return "", ""
		}
		var j map[string]any
		switch x := v.(type) {
		case map[string]any:
			j = x
		case []any:
			j = map[string]any{} // an array: an object with none of the names
		default:
			return "", ""
		}
		var qt any
		if q, ok := j["query"].(map[string]any); ok {
			qt = q["topic"]
		}
		for _, t := range []any{j["service"], j["topic"], qt} {
			if s, ok := t.(string); ok {
				names = append(names, s)
			}
		}
	}
	var here map[string]bool
	if on != nil {
		here = map[string]bool{}
		for _, h := range on.Handles() {
			here[h] = true
		}
	}
	enabled := func(h string) bool { return f.enabled(h) && (here == nil || here[h]) }
	var rows []hostdb.Row
	for _, r := range f.h.Rows("enabled") {
		if here == nil || here[r.Handle] {
			rows = append(rows, r)
		}
	}
	mapped := make([]string, 0, len(names))
	for _, name := range names {
		if id, ok := f.h.TopicName(name); ok && enabled(id) {
			mapped = append(mapped, id)
			continue
		}
		var by []string
		for _, r := range rows {
			for _, t := range hostdb.TopicsOf(r) {
				if t == name {
					by = append(by, r.Handle)
					break
				}
			}
		}
		if len(by) > 1 {
			return "", strconv.Itoa(len(by)) + " instances here take " + name + " (" + strings.Join(by, ", ") + "): send it to one of them (/@<handle>/" + path[1:] + ")"
		}
		if len(by) == 1 {
			mapped = append(mapped, by[0])
		} else {
			mapped = append(mapped, "")
		}
	}
	var hit []string
	seen := map[string]bool{}
	for _, m := range mapped {
		if m != "" && !seen[m] {
			seen[m] = true
			hit = append(hit, m)
		}
	}
	if len(hit) == 0 {
		return "", ""
	}
	if len(hit) > 1 {
		return "", "the names map to " + strconv.Itoa(len(hit)) + " instances here (" + strings.Join(hit, ", ") + "): one request goes to one; send one per instance"
	}
	var stray []string
	for i, n := range names {
		if mapped[i] == "" {
			stray = append(stray, n)
		}
	}
	if len(stray) > 0 {
		these := "it"
		if len(stray) > 1 {
			these = "these"
		}
		return "", strings.Join(stray, ", ") + ": no instance here takes " + these + " beside " + hit[0] + ": send one request per instance"
	}
	return hit[0], ""
}
