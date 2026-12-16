package vision

import (
	"context"
	"strings"
	"testing"
)

// The capability lookup must see the route model (provider-scoped), not only
// the bare id: the same bare name can be vision-capable on one provider and
// text-only on another.
func TestRouteCapabilityDecidesPassthrough(t *testing.T) {
	var seen []string
	b := &Bridge{
		Enabled: true,
		CapabilityRoute: func(route string) bool {
			seen = append(seen, route)
			return route == "opencode-go/kimi-k3"
		},
		Capability: func(string) bool { return false },
	}
	body := evidenceBody("data:image/png;base64,1")

	out, stats := b.MaybeBridge(context.Background(), "opencode-go/kimi-k3", body)
	if stats.Bridged || stats.Stripped || !strings.Contains(string(out), "data:image/png") {
		t.Fatalf("vision-capable route must pass images through: stats=%+v", stats)
	}
	out, _ = b.MaybeBridge(context.Background(), "opencode-go/glm-5.3", body)
	if strings.Contains(string(out), "data:image/png") {
		t.Fatalf("text-only route must not receive raw image bytes")
	}
	if len(seen) != 2 || seen[0] != "opencode-go/kimi-k3" {
		t.Fatalf("CapabilityRoute saw %v", seen)
	}
}
