package machines

import (
	"testing"
)

func TestParseStatusUntestedVersion(t *testing.T) {
	out := []byte("os=Linux\narch=x86_64\nosversion=Ubuntu 24.04\nopencode=/usr/bin/opencode\nopencode_version=2.6.0\nsomething_new=ignored\n")
	st := ParseStatus(out)
	if st.OS != "Linux" || st.Arch != "x86_64" || st.OSVersion != "Ubuntu 24.04" {
		t.Errorf("OS fields = %+v", st)
	}
	if st.OpencodePath != "/usr/bin/opencode" || st.OpencodeVersion != "2.6.0" {
		t.Errorf("opencode fields = %+v", st)
	}
	if !st.OpencodeUntested {
		t.Error("2.6.0 not reported as untested")
	}

	tested := ParseStatus([]byte("opencode=/usr/bin/opencode\nopencode_version=2.5.1\n"))
	if tested.OpencodeUntested {
		t.Error("2.5.1 reported as untested")
	}
}

func TestParseStatusMissingOpencode(t *testing.T) {
	st := ParseStatus([]byte("os=Darwin\narch=arm64\nosversion=15.2\n"))
	if st.OpencodeUntested || st.OpencodePath != "" || st.OpencodeVersion != "" {
		t.Errorf("missing opencode = %+v, want empty and not untested", st)
	}
}

func TestParseStatusStripsVersionPrefix(t *testing.T) {
	st := ParseStatus([]byte("opencode_version=opencode 2.5.1\n"))
	if st.OpencodeVersion != "2.5.1" {
		t.Errorf("OpencodeVersion = %q, want 2.5.1", st.OpencodeVersion)
	}
	st = ParseStatus([]byte("opencode_version=v2.5.1\n"))
	if st.OpencodeVersion != "2.5.1" {
		t.Errorf("OpencodeVersion = %q, want 2.5.1", st.OpencodeVersion)
	}
}
