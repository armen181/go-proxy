package config

import "testing"

// The global VPN's country is a two-letter code, stored in capitals; ""
// means NordVPN's recommendation.
func TestGlobalVPNCountry(t *testing.T) {
	c := New()
	c.Settings.GlobalVPN = &GlobalVPNConfig{Enabled: true, AuthUser: "u", AuthPass: "p", Country: " de "}
	c.Normalize()
	if err := c.Validate(); err != nil || c.Settings.GlobalVPN.Country != "DE" {
		t.Fatalf("country = %q, %v", c.Settings.GlobalVPN.Country, err)
	}
	for _, bad := range []string{"Germany", "D", "D1"} {
		c.Settings.GlobalVPN.Country = bad
		c.Normalize()
		if err := c.Validate(); err == nil {
			t.Fatalf("country %q accepted", bad)
		}
	}
}
