package config

import (
	"strings"
	"testing"
)

func TestEffectiveProxyBindFallsBackToLoopbackWithoutAuth(t *testing.T) {
	b, w := EffectiveBind("0.0.0.0", false)
	if b != "127.0.0.1" || !strings.Contains(w, "requires proxyToken") {
		t.Fatal(b, w)
	}
	if !strings.Contains(w, "proxyBind 0.0.0.0 ignored") || !strings.Contains(w, "listening on 127.0.0.1") {
		t.Fatalf("warning text = %q", w)
	}
	if b, w := EffectiveBind("0.0.0.0", true); b != "0.0.0.0" || w != "" {
		t.Fatal(b, w)
	}
	if b, w := EffectiveBind("127.0.0.1", false); b != "127.0.0.1" || w != "" {
		t.Fatal(b, w)
	}
	if b, w := EffectiveBind("::", false); b != "127.0.0.1" || w == "" {
		t.Fatal(b, w)
	}
	if b, w := EffectiveBind("::1", false); b != "::1" || w != "" {
		t.Fatal(b, w)
	}
}

func TestEffectiveAdminBindWarningNamesAdminBind(t *testing.T) {
	b, w := EffectiveAdminBind("0.0.0.0", false)
	if b != "127.0.0.1" || !strings.Contains(w, "adminBind 0.0.0.0 ignored") {
		t.Fatal(b, w)
	}
	if b, w := EffectiveAdminBind("0.0.0.0", true); b != "0.0.0.0" || w != "" {
		t.Fatal(b, w)
	}
}
