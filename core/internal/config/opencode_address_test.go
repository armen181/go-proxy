package config

import "testing"

// opencode sends its key and prompts to publicURL: only local-network
// addresses make sense there.
func TestOpencodePublicURLMustBeLocal(t *testing.T) {
	for _, u := range []string{"http://192.168.1.144:4880", "http://10.0.0.2:4880", "http://[fd00::1]:4880", "http://127.0.0.1:4880", "http://gp:4880", "http://gp.lan:4880", "http://GP.Local:4880", "http://gp.home.arpa:4880"} {
		if err := (OpencodeSettings{PublicURL: u}).validate(); err != nil {
			t.Errorf("%s rejected: %v", u, err)
		}
	}
	for _, u := range []string{"http://evil.example:4880", "https://8.8.8.8:4880", "http://1.1.1.1", "http://gp.lan.evil.com:4880", "http://100.64.0.1:4880"} {
		if err := (OpencodeSettings{PublicURL: u}).validate(); err == nil {
			t.Errorf("%s accepted, want rejected", u)
		}
	}
}
