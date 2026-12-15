// Package settings persists the tray's push-to-talk configuration in
// $XDG_CONFIG_HOME/goproxy/tray.json (next to the daemon's config.json).
package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Locale is one selectable STT language.
type Locale struct {
	Code string
	Name string
}

// Locales is the curated Google speech locale list offered by the tray menu.
// Armenian comes first because that is the reference default.
var Locales = []Locale{
	{"hy-AM", "Armenian"},
	{"en-US", "English (US)"},
	{"en-GB", "English (UK)"},
	{"en-AU", "English (Australia)"},
	{"en-CA", "English (Canada)"},
	{"en-IN", "English (India)"},
	{"ru-RU", "Russian"},
	{"de-DE", "German"},
	{"fr-FR", "French"},
	{"fr-CA", "French (Canada)"},
	{"es-ES", "Spanish (Spain)"},
	{"es-US", "Spanish (US)"},
	{"es-MX", "Spanish (Mexico)"},
	{"it-IT", "Italian"},
	{"pt-BR", "Portuguese (Brazil)"},
	{"pt-PT", "Portuguese (Portugal)"},
	{"nl-NL", "Dutch"},
	{"sv-SE", "Swedish"},
	{"nb-NO", "Norwegian"},
	{"da-DK", "Danish"},
	{"fi-FI", "Finnish"},
	{"is-IS", "Icelandic"},
	{"pl-PL", "Polish"},
	{"cs-CZ", "Czech"},
	{"sk-SK", "Slovak"},
	{"hu-HU", "Hungarian"},
	{"ro-RO", "Romanian"},
	{"bg-BG", "Bulgarian"},
	{"el-GR", "Greek"},
	{"tr-TR", "Turkish"},
	{"uk-UA", "Ukrainian"},
	{"sr-RS", "Serbian"},
	{"hr-HR", "Croatian"},
	{"sl-SI", "Slovenian"},
	{"lt-LT", "Lithuanian"},
	{"lv-LV", "Latvian"},
	{"et-EE", "Estonian"},
	{"ka-GE", "Georgian"},
	{"az-AZ", "Azerbaijani"},
	{"he-IL", "Hebrew"},
	{"ar-SA", "Arabic (Saudi Arabia)"},
	{"ar-EG", "Arabic (Egypt)"},
	{"fa-IR", "Persian"},
	{"hi-IN", "Hindi"},
	{"bn-IN", "Bengali"},
	{"ta-IN", "Tamil"},
	{"te-IN", "Telugu"},
	{"ur-PK", "Urdu"},
	{"id-ID", "Indonesian"},
	{"ms-MY", "Malay"},
	{"th-TH", "Thai"},
	{"vi-VN", "Vietnamese"},
	{"fil-PH", "Filipino"},
	{"ja-JP", "Japanese"},
	{"ko-KR", "Korean"},
	{"zh-CN", "Chinese (Simplified)"},
	{"zh-TW", "Chinese (Traditional)"},
	{"yue-Hant-HK", "Cantonese"},
	{"af-ZA", "Afrikaans"},
	{"sw-KE", "Swahili"},
}

// Settings is the tray's persisted push-to-talk configuration.
type Settings struct {
	Enabled          bool   `json:"enabled"`
	Language         string `json:"language"`
	TypeIntoWindow   bool   `json:"typeIntoWindow"`
	CopyToClipboard  bool   `json:"copyToClipboard"`
	PasteShortcut    string `json:"pasteShortcut"`
	MicDevice        string `json:"micDevice,omitempty"`
	PreferredTrigger string `json:"preferredTrigger"`
	FinalSource      string `json:"finalSource"`
	APIKey           string `json:"apiKey,omitempty"`
	MaxSeconds       int    `json:"maxSeconds"`
}

// Default returns the reference-aligned defaults: Armenian, type + clipboard,
// batch as the authoritative final transcript (streaming supplies interims).
func Default() Settings {
	return Settings{
		Enabled:          true,
		Language:         "hy-AM",
		TypeIntoWindow:   true,
		CopyToClipboard:  true,
		PasteShortcut:    "ctrl+v",
		PreferredTrigger: "ALT+Shift_L",
		FinalSource:      "batch",
		MaxSeconds:       120,
	}
}

// DefaultPath is the tray settings file location.
func DefaultPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return "tray.json"
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "goproxy", "tray.json")
}

// Load reads settings from path, falling back to defaults when the file is
// absent, and normalizes invalid values.
func Load(path string) Settings {
	s := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return Default()
	}
	return Normalize(s)
}

// saveMu serializes Save calls within the process, so concurrent menu
// actions cannot interleave their temp-file writes.
var saveMu sync.Mutex

// Save writes settings atomically: a uniquely named temp file in the same
// directory is fsynced and renamed over path, creating the directory when
// needed.
func Save(path string, s Settings) error {
	saveMu.Lock()
	defer saveMu.Unlock()

	s = Normalize(s)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tray-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// Normalize repairs out-of-range values.
func Normalize(s Settings) Settings {
	if !ValidLanguage(s.Language) {
		s.Language = Default().Language
	}
	if s.FinalSource != "stream" {
		s.FinalSource = "batch"
	}
	if s.PasteShortcut != "shift+insert" {
		s.PasteShortcut = "ctrl+v"
	}
	if s.MaxSeconds < 5 || s.MaxSeconds > 600 {
		s.MaxSeconds = Default().MaxSeconds
	}
	s.PreferredTrigger = NormalizeTrigger(s.PreferredTrigger)
	if s.PreferredTrigger == "" {
		s.PreferredTrigger = Default().PreferredTrigger
	}
	return s
}

// ValidLanguage reports whether code is one of the offered locales.
func ValidLanguage(code string) bool {
	for _, l := range Locales {
		if l.Code == code {
			return true
		}
	}
	return false
}

// LanguageName returns the display name for a locale code.
func LanguageName(code string) string {
	for _, l := range Locales {
		if l.Code == code {
			return l.Name
		}
	}
	return code
}

// NormalizeTrigger canonicalizes an XDG trigger like "ctrl+alt+space" to
// "CTRL+ALT+space". Empty means invalid.
func NormalizeTrigger(trigger string) string {
	parts := strings.Split(strings.TrimSpace(trigger), "+")
	if len(parts) == 0 {
		return ""
	}
	mods := make([]string, 0, len(parts)-1)
	for _, p := range parts[:len(parts)-1] {
		switch strings.ToUpper(strings.TrimSpace(p)) {
		case "CTRL", "CONTROL":
			mods = append(mods, "CTRL")
		case "ALT":
			mods = append(mods, "ALT")
		case "SHIFT":
			mods = append(mods, "SHIFT")
		case "LOGO", "SUPER", "META":
			mods = append(mods, "LOGO")
		case "NUM":
			mods = append(mods, "NUM")
		default:
			return ""
		}
	}
	key := strings.TrimSpace(parts[len(parts)-1])
	if key == "" || strings.ContainsAny(key, " \t") {
		return ""
	}
	return strings.Join(append(mods, key), "+")
}
