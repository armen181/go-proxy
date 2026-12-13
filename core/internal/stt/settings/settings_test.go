package settings

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNormalizeTrigger: modifier spellings canonicalize; junk is rejected.
func TestNormalizeTrigger(t *testing.T) {
	cases := map[string]string{
		"ctrl+alt+space":  "CTRL+ALT+space",
		"Control+Shift+a": "CTRL+SHIFT+a",
		"super+p":         "LOGO+p",
		"meta+Return":     "LOGO+Return",
		"alt+f4":          "ALT+f4",
		"":                "",
		"ctrl+":           "",
		"ctrl+foo bar":    "",
		"bogus+a":         "",
	}
	for in, want := range cases {
		if got := NormalizeTrigger(in); got != want {
			t.Errorf("NormalizeTrigger(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestSaveLoadRoundTrip: settings survive a save/load cycle and invalid
// values are repaired on load.
func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "goproxy", "tray.json")
	in := Settings{
		Enabled:          true,
		Language:         "en-US",
		TypeIntoWindow:   false,
		CopyToClipboard:  true,
		PasteShortcut:    "shift+insert",
		PreferredTrigger: "LOGO+p",
		FinalSource:      "stream",
		MaxSeconds:       45,
	}
	if err := Save(path, in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got := Load(path)
	if got != in {
		t.Fatalf("Load = %+v, want %+v", got, in)
	}
}

// TestLoadMissingFile: a missing file yields the reference defaults.
func TestLoadMissingFile(t *testing.T) {
	got := Load(filepath.Join(t.TempDir(), "nope.json"))
	if got != Default() {
		t.Fatalf("Load(missing) = %+v, want defaults %+v", got, Default())
	}
}

// TestLoadRepairsInvalid: out-of-range values fall back to defaults.
func TestLoadRepairsInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tray.json")
	raw := `{"language":"xx-XX","finalSource":"weird","maxSeconds":0,"preferredTrigger":"ctrl+"}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got := Load(path)
	if got.Language != "hy-AM" || got.FinalSource != "batch" ||
		got.MaxSeconds != Default().MaxSeconds ||
		got.PreferredTrigger != Default().PreferredTrigger {
		t.Fatalf("Load(invalid) = %+v", got)
	}
}

// TestLocalesHaveArmenianFirst: the reference default language is offered.
func TestLocalesHaveArmenianFirst(t *testing.T) {
	if len(Locales) == 0 || Locales[0].Code != "hy-AM" {
		t.Fatalf("first locale = %+v, want hy-AM", Locales[0])
	}
	if !ValidLanguage("en-US") || ValidLanguage("xx-XX") {
		t.Fatal("ValidLanguage is wrong")
	}
}
