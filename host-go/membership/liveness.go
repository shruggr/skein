package membership

import "math"

// A window's bounds (ms): a second, a day (liveness.ts LIVENESS_MIN_MS / _MAX_MS).
const (
	LivenessMinMs = 1000
	LivenessMaxMs = 86_400_000
)

// Live is one app's liveness for a topic: how long a beat stays live (ms) (liveness.ts Live).
type Live struct {
	App, Topic string
	Window     int64
}

// LivenessOn and Unliveness are the two liveness events (liveness.ts LivenessEvent).
type LivenessOn struct{ Live Live }
type Unliveness struct{ App, Topic string }

// LivenessEvent is liveness.ts livenessEvent: a `liveness` / `unliveness` record, or why not.
func LivenessEvent(rec map[string]any) (ev any, refused string) {
	event, _ := rec["event"].(string)
	if rec["kind"] != "event" || (event != "liveness" && event != "unliveness") {
		return nil, "not a liveness or unliveness event"
	}
	app, ok := appOf(rec)
	if !ok {
		return nil, "it names no app (its program record is not installed): ignored"
	}
	t, present := rec["topic"]
	topic, isText := t.(string)
	if !isText || !IsTopic(topic) {
		return nil, jsonText(t, present) + " is not a topic"
	}
	if event == "unliveness" {
		return Unliveness{App: app, Topic: topic}, ""
	}
	w, ok := number(rec["window"])
	if !ok || w != math.Trunc(w) || math.IsInf(w, 0) || w < LivenessMinMs || w > LivenessMaxMs {
		return nil, "a liveness window is from a second to a day (`window`, ms)"
	}
	return LivenessOn{Live: Live{App: app, Topic: topic, Window: int64(w)}}, ""
}

// FoldLiveness is liveness.ts foldLiveness: a liveness replaces the app's own on the topic, an unliveness
// removes it.
func FoldLiveness(evs []any, into []Live) []Live {
	for _, e := range evs {
		switch x := e.(type) {
		case LivenessOn:
			if i := indexLive(into, x.Live.App, x.Live.Topic); i >= 0 {
				into[i] = x.Live
			} else {
				into = append(into, x.Live)
			}
		case Unliveness:
			if i := indexLive(into, x.App, x.Topic); i >= 0 {
				into = append(into[:i:i], into[i+1:]...)
			}
		}
	}
	return into
}

func indexLive(s []Live, app, topic string) int {
	for i, x := range s {
		if x.App == app && x.Topic == topic {
			return i
		}
	}
	return -1
}
