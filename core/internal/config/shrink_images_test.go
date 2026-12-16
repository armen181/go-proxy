package config

import "testing"

// TestShrinkImagesAcceptsOffMediumSmall: "" (off), "medium" and "small" are
// the only valid values of settings.shrinkImages.
func TestShrinkImagesAcceptsOffMediumSmall(t *testing.T) {
	for _, v := range []string{"", "medium", "small"} {
		c := New()
		c.Settings = DefaultSettings()
		c.Settings.ShrinkImages = v
		if err := c.Validate(); err != nil {
			t.Errorf("shrinkImages %q: %v", v, err)
		}
	}
}
