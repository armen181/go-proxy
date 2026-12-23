package backup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The power can go at any moment of the change of files. The next start must
// end up with the whole new set, and the whole old set in the folder; before
// the change begins, with the old one untouched and the restore still to do.
func TestPowerCutWhileRestoring(t *testing.T) {
	defer func() { beforeStep = func() error { return nil } }()
	cut := errors.New("power cut")
	for at := 0; ; at++ {
		from, to := newPlace(t, "old", ""), newPlace(t, "new", "")
		if _, err := to.Stage(bytes.NewReader(from.backup(t)), testPhrase); err != nil {
			t.Fatal(err)
		}
		old := tree(t, to.DataDir)
		n := 0
		beforeStep = func() error {
			if n++; n > at {
				return cut
			}
			return nil
		}
		_, err := ApplyPending(to.DataDir, to.ConfigPath, "")
		if err == nil {
			if at < 15 {
				t.Fatalf("only %d steps: the test cuts too few of them", at)
			}
			return
		}
		if !errors.Is(err, cut) {
			t.Fatal(err)
		}
		if again, err := ApplyPending(to.DataDir, to.ConfigPath, ""); again != nil || !errors.Is(err, cut) {
			t.Fatalf("cut at %d: a start that is cut again = %v, %v", at, again, err)
		}

		beforeStep = func() error { return nil }
		r, err := ApplyPending(to.DataDir, to.ConfigPath, "")
		if err != nil || r == nil {
			t.Fatalf("cut at %d: the next start = %v, %v", at, r, err)
		}
		got, source := tree(t, to.DataDir), tree(t, from.DataDir)
		cfg, err := config.Load(to.ConfigPath, "")
		if err != nil || cfg.Accounts[0].Name != "old" {
			t.Fatalf("cut at %d: config %v", at, err)
		}
		for _, name := range []string{"state.json", "requests.log", "usage-ledger.json", "usage-hours.jsonl", "audit.log", "mcp-history.log", "admin-credentials.json", "backup-passphrase"} {
			if got[name] != source[name] {
				t.Errorf("cut at %d: %s is not the new one", at, name)
			}
			if got[r.Before+"/"+name] != old[name] {
				t.Errorf("cut at %d: %s is not kept", at, name)
			}
		}
		if got[r.Before+"/config.json"] != old["config.json"] || got[r.Before+"/admin-initial-password.txt"] == "" {
			t.Errorf("cut at %d: the old config or password is not kept", at)
		}
	}
}

// A set that is not whole any more is dropped; GoProxy starts as it was and
// says why.
func TestDamagedStagedFilesAreDropped(t *testing.T) {
	for what, damage := range map[string]func(dir string) error{
		"a changed file": func(d string) error { return os.WriteFile(filepath.Join(d, "state.json"), []byte("{}"), 0o600) },
		"an empty file":  func(d string) error { return os.Truncate(filepath.Join(d, "requests.log"), 0) },
		"a missing file": func(d string) error { return os.Remove(filepath.Join(d, "audit.log")) },
		"a missing plan": func(d string) error { return os.Remove(filepath.Join(d, planFile)) },
		"a changed plan": func(d string) error { return os.WriteFile(filepath.Join(d, planFile), []byte("{"), 0o600) },
		"a path outside": func(d string) error {
			raw, err := os.ReadFile(filepath.Join(d, planFile))
			raw = bytes.Replace(raw, []byte(`"before":"before-restore-`), []byte(`"before":"before-restore-/../../`), 1)
			return errors.Join(err, os.WriteFile(filepath.Join(d, planFile), raw, 0o600))
		},
		"another password": nil,
	} {
		from, to := newPlace(t, "old", ""), newPlace(t, "new", "pw")
		if _, err := to.Stage(bytes.NewReader(from.backup(t)), testPhrase); err != nil {
			t.Fatal(err)
		}
		password := "pw"
		if damage == nil {
			password = "changed since"
		} else if err := damage(filepath.Join(to.DataDir, pendingDir)); err != nil {
			t.Fatal(err)
		}
		r, err := ApplyPending(to.DataDir, to.ConfigPath, password)
		var nd *NotDoneError
		if r != nil || !errors.As(err, &nd) {
			t.Errorf("%s: %v, %v", what, r, err)
		}
		if _, err := config.Load(to.ConfigPath, "pw"); err != nil {
			t.Errorf("%s: the old config is gone: %v", what, err)
		}
		for name := range tree(t, to.DataDir) {
			if strings.HasPrefix(name, "restore-") || strings.HasPrefix(name, "before-") {
				t.Errorf("%s: %s is left over", what, name)
			}
		}
	}
}

// A second restore before the restart wins, and a half written one from a
// crash is cleaned up.
func TestLastStagedRestoreCounts(t *testing.T) {
	a, b, to := newPlace(t, "a", ""), newPlace(t, "b", ""), newPlace(t, "new", "")
	for _, p := range []*place{a, b} {
		if _, err := to.Stage(bytes.NewReader(p.backup(t)), testPhrase); err != nil {
			t.Fatal(err)
		}
	}
	half := filepath.Join(to.DataDir, stagingPrefix+"123")
	if err := os.Mkdir(half, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyPending(to.DataDir, to.ConfigPath, ""); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(to.ConfigPath, ""); err != nil || cfg.Accounts[0].Name != "b" {
		t.Errorf("config = %v, %v; want b", cfg, err)
	}
	if _, err := os.Stat(half); err == nil {
		t.Error("the half written restore is still there")
	}
}
