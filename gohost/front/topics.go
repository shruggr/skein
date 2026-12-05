package front

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// A bare-host BRC-22 submit or BRC-24 lookup routed by topic (BUILD-host H2; the released host's
// overlayTarget, router.ts:2076-2124, without its product names). A `POST /submit` or `POST /lookup`
// whose path and host name name no instance here (no `/@<handle>`, and the host name names none, or
// one that is no running instance) goes to the instance whose app serves the names it carries: a
// submit's X-Topics (a comma list or a JSON array of names), a lookup's JSON body's `service`. Which
// instance serves a name is Options.Route's (the host reads it from the instances' registration
// facts). The request is then that instance's `/<app>/submit` or `/<app>/lookup`, as if it were sent
// there: the same record otherwise, the same flow, the same answer.
//
// Nothing maps: 404 ERR_NO_INSTANCE, or (BUILD-host-2 K3) the default instance when the host has one and
// the request names no instance otherwise — the released router's order (router.ts:2032-2061: the
// names first, then the default instance), the path as sent. A name two instances serve, names mapping to two instances, or a
// name no instance serves beside one that maps: 400 ERR_BAD_REQUEST (the released texts).

// Route: the running instances (handles, and beside each the app) that serve name, a topic (lookup
// false) or a lookup service (true). More than one: none is chosen (400).
type Route func(lookup bool, name string) (handles, apps []string)

// topicPath: whether path is one of the two bare-host routes.
func topicPath(path string) bool { return path == "/submit" || path == "/lookup" }

// topicNames: the names a bare-host request carries (none: it names none).
func topicNames(path string, headers map[string]string, body []byte) []string {
	var names []string
	if path == "/submit" {
		h := strings.TrimSpace(headers["x-topics"])
		if h == "" {
			return nil
		}
		if strings.HasPrefix(h, "[") {
			var j []any
			if json.Unmarshal([]byte(h), &j) != nil {
				return nil
			}
			for _, t := range j {
				if s, ok := t.(string); ok {
					names = append(names, s)
				}
			}
			return names
		}
		for _, x := range strings.Split(h, ",") {
			if x = strings.TrimSpace(x); x != "" {
				names = append(names, x)
			}
		}
		return names
	}
	var j map[string]any
	if json.Unmarshal(body, &j) != nil {
		return nil
	}
	if s, ok := j["service"].(string); ok && s != "" {
		names = append(names, s)
	}
	return names
}

// routeByTopic: the instance and app a bare-host request goes to; false: answered (404 or 400). With
// dflt (K3: the default instance takes the request), no name mapping is not answered: handle "", true.
func (f *Front) routeByTopic(w http.ResponseWriter, path string, headers map[string]string, body []byte, dflt bool) (handle, app string, ok bool) {
	names := topicNames(path, headers, body)
	lookup := path == "/lookup"
	type target struct{ handle, app string }
	var hits []target
	var stray []string
	for _, name := range names {
		hs, as := f.o.Route(lookup, name)
		switch {
		case len(hs) > 1:
			writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", fmt.Sprintf("%d instances here take %s (%s): send it to one of them (/@<handle>%s)", len(hs), name, strings.Join(hs, ", "), path))
			return "", "", false
		case len(hs) == 0:
			stray = append(stray, name)
		default:
			t := target{hs[0], as[0]}
			seen := false
			for _, x := range hits {
				seen = seen || x == t
			}
			if !seen {
				hits = append(hits, t)
			}
		}
	}
	switch {
	case len(hits) == 0 && dflt:
		return "", "", true
	case len(hits) == 0:
		what := "names no topic"
		if lookup {
			what = "names no lookup service"
		}
		if len(names) > 0 {
			what = "names " + strings.Join(names, ", ") + ": no instance here serves it"
		}
		writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "the request "+what+" (an instance is at /@<handle>/…, or the host name <handle>.<…>)")
		return "", "", false
	case len(hits) > 1:
		hs := make([]string, len(hits))
		for i, x := range hits {
			hs[i] = x.handle
		}
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", fmt.Sprintf("the names map to %d instances here (%s): one request goes to one; send one per instance", len(hits), strings.Join(hs, ", ")))
		return "", "", false
	case len(stray) > 0:
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", fmt.Sprintf("%s: no instance here takes it beside %s: send one request per instance", strings.Join(stray, ", "), hits[0].handle))
		return "", "", false
	}
	return hits[0].handle, hits[0].app, true
}
