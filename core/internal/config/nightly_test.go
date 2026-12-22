package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// A file written with a KDF opens only with its password and its additional
// data, and another file with the same password has another key.
func TestKDFCipher(t *testing.T) {
	k, err := NewKDF()
	if err != nil {
		t.Fatal(err)
	}
	if k.Name != "argon2id" || k.T < 3 || k.M < 64<<10 {
		t.Errorf("a password is too cheap to try: %+v", k)
	}
	c, err := k.Cipher("right horse")
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, c.NonceSize())
	sealed := c.Seal(nil, nonce, []byte("hello"), []byte("aad"))

	open := func(k KDF, password, aad string) error {
		c, err := k.Cipher(password)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Open(nil, nonce, sealed, []byte(aad))
		return err
	}
	if err := open(k, "right horse", "aad"); err != nil {
		t.Errorf("the right password does not open it: %v", err)
	}
	if open(k, "wrong horse", "aad") == nil || open(k, "right horse", "other") == nil {
		t.Error("it opens with a wrong password or changed additional data")
	}
	other, err := NewKDF()
	if err != nil {
		t.Fatal(err)
	}
	if open(other, "right horse", "aad") == nil {
		t.Error("two files have the same key")
	}
}

func TestNightlyBackupSettings(t *testing.T) {
	// A config from before the setting: off, seven files, GoProxy's own folder.
	old := New()
	if n := old.Settings.Nightly(); n.Enabled || n.Keep != DefaultNightlyKeep || n.Folder != "" {
		t.Errorf("default = %+v", n)
	}
	if b, _ := json.Marshal(old); strings.Contains(string(b), "nightlyBackup") {
		t.Error("the setting is written although it was never set")
	}
	for _, c := range []struct {
		n    NightlyBackup
		want string
	}{
		{NightlyBackup{Enabled: true}, ""},
		{NightlyBackup{Enabled: true, Keep: MaxNightlyKeep, Folder: "/mnt/usb"}, ""},
		{NightlyBackup{Keep: -1}, "keep"},
		{NightlyBackup{Keep: MaxNightlyKeep + 1}, "keep"},
		{NightlyBackup{Folder: "backups"}, "folder"},
	} {
		cfg := New()
		cfg.Settings.NightlyBackup = &c.n
		err := cfg.Validate()
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v, want an error about %q", c.n, err, c.want)
		}
	}
}
