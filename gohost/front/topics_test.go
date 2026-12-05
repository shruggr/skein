package front

import (
	"reflect"
	"testing"
)

// H2: the names a bare-host request carries — a submit's X-Topics, a comma list or a JSON array
// (the released overlayTarget's reading); a lookup's JSON body's `service`.
func TestTopicNames(t *testing.T) {
	for _, c := range []struct {
		path, topics, body string
		want               []string
	}{
		{"/submit", "tm_a", "", []string{"tm_a"}},
		{"/submit", " tm_a , tm_b ,", "", []string{"tm_a", "tm_b"}},
		{"/submit", `["tm_a", 1, "tm_b"]`, "", []string{"tm_a", "tm_b"}},
		{"/submit", `[not json`, "", nil},
		{"/submit", "", "", nil},
		{"/lookup", "tm_a", `{"service": "ls_a", "query": {}}`, []string{"ls_a"}},
		{"/lookup", "", `{"query": {}}`, nil},
		{"/lookup", "", `not json`, nil},
	} {
		got := topicNames(c.path, map[string]string{"x-topics": c.topics}, []byte(c.body))
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %q %q: %v, want %v", c.path, c.topics, c.body, got, c.want)
		}
	}
}
