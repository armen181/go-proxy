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

func TestContainerBindWarningOnlyForLoopback(t *testing.T) {
	if w := ContainerBindWarning("0.0.0.0", "0.0.0.0"); w != "" {
		t.Fatalf("no warning expected for LAN binds, got %q", w)
	}
	w := ContainerBindWarning("127.0.0.1", "0.0.0.0")
	if w == "" {
		t.Fatalf("loopback proxyBind in a container must warn")
	}
	if strings.Contains(w, "\n") {
		t.Fatalf("warning must be one line: %q", w)
	}
	for _, want := range []string{"settings.proxyBind", "0.0.0.0", "not reachable"} {
		if !strings.Contains(w, want) {
			t.Fatalf("warning %q lacks %q", w, want)
		}
	}
	if w := ContainerBindWarning("0.0.0.0", "localhost"); !strings.Contains(w, "settings.adminBind") {
		t.Fatalf("loopback adminBind must be named, got %q", w)
	}
}

func TestApplyContainerDefaultsSetsLANBindsAndToken(t *testing.T) {
	cfg := New()
	if err := cfg.ApplyContainerDefaults(); err != nil {
		t.Fatalf("ApplyContainerDefaults: %v", err)
	}
	if cfg.Settings.ProxyBind != "0.0.0.0" || cfg.Settings.AdminBind != "0.0.0.0" {
		t.Fatalf("binds = %q %q, want 0.0.0.0", cfg.Settings.ProxyBind, cfg.Settings.AdminBind)
	}
	tok := cfg.Settings.ProxyToken
	if len(tok) != 48 {
		t.Fatalf("proxyToken length = %d, want 48 hex chars", len(tok))
	}
	if err := cfg.ApplyContainerDefaults(); err != nil {
		t.Fatalf("second call: %v", err)
	}
	if cfg.Settings.ProxyToken != tok {
		t.Fatalf("an existing proxyToken must not be replaced")
	}
}
