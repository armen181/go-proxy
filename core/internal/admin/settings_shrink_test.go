package admin

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestSettingsPatchShrinkImages: the key is set by a PATCH and null resets it
// to off, like the other optional settings.
func TestSettingsPatchShrinkImages(t *testing.T) {
	cur := config.DefaultSettings()
	if cur.ShrinkImages != "" {
		t.Fatalf("default shrinkImages = %q, want off", cur.ShrinkImages)
	}
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"shrinkImages":"small"}`))
	if err != nil || next.ShrinkImages != "small" {
		t.Fatalf("set small: got %q err=%v", next.ShrinkImages, err)
	}
	cleared, _, err := applySettingsPatch(next, parsePatch(t, `{"shrinkImages":null}`))
	if err != nil || cleared.ShrinkImages != "" {
		t.Fatalf("null: got %q err=%v", cleared.ShrinkImages, err)
	}
}
