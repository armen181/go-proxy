package web

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A browser only receives the server-sent event types it has a listener for.
// Every type state.js handles must be in the list api.js subscribes to, or
// the page silently never reacts to it.
func TestPageSubscribesToEveryEventItHandles(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	api := read("api.js")
	i := strings.Index(api, "var names = [")
	if i < 0 {
		t.Fatal("event list not found in api.js")
	}
	list := api[i : i+strings.Index(api[i:], "]")]
	cases := regexp.MustCompile(`case '([a-z]+(?:\.[a-z]+)+)':`).FindAllStringSubmatch(read("state.js"), -1)
	if len(cases) < 5 {
		t.Fatalf("only %d event types found in state.js", len(cases))
	}
	for _, c := range cases {
		if !strings.Contains(list, "'"+c[1]+"'") {
			t.Errorf("state.js handles %q but api.js does not subscribe to it", c[1])
		}
	}
}
