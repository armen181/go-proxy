package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

const testPhrase = "correct horse battery"

// TestMain makes the key derivation cheap: the tests do it a few hundred times.
func TestMain(m *testing.M) {
	newKDF = func() (config.KDF, error) {
		k, err := config.NewKDF()
		k.T, k.M = 1, 8<<10
		return k, err
	}
	os.Exit(m.Run())
}

// place is a GoProxy installation in a folder of its own.
type place struct {
	*Service
	st   *store.Store
	live *config.LiveConfig
	pw   string // of config.json
}

// newPlace makes an installation whose data all carry its name.
func newPlace(t *testing.T, name, configPassword string) *place {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a-" + name, Name: name, Key: "sk-test-" + name, Enabled: true}}
	cfg.Users = []config.User{{ID: "u-" + name, Name: name, TokenHash: "h-" + name, Enabled: true}}
	cfg.Machines = []config.Machine{{ID: "m1-" + name, Name: name, Host: "192.168.1.2", Port: 22, User: "me"}, {ID: "m2-" + name, Name: name, Host: "192.168.1.3", Port: 22, User: "me"}}
	cfg.SSHIdentity = &config.SSHIdentity{PrivateKeyPEM: "pem-" + name, PublicKey: "ssh-ed25519 AAAA goproxy@" + name}
	p := &place{st: st, live: config.NewLiveConfig(cfg), pw: configPassword}
	sess := sessions.New(filepath.Join(dir, "sessions.json"))
	sess.Observe(sessions.Request{ID: "ses-" + name, Time: time.Now()})
	p.Service = &Service{
		DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"),
		Config: p.live.Get, Store: st, Sessions: sess,
		SaveState:      func() { _ = st.SaveState(store.StateSnapshot{Preferred: "a-" + name}) },
		ConfigPassword: func() string { return p.pw },
	}
	if err := cfg.Save(p.ConfigPath, configPassword); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := st.RecordRequest(store.RequestRecord{ID: "r-" + name, Time: time.Now(), Model: "glm-5.2", AccountID: "a-" + name, Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	st.Flush()
	for file, content := range map[string]string{
		"admin-credentials.json": `{"username":"` + name + `"}`, "audit.log": `{"action":"` + name + `"}` + "\n",
		"mcp-history.log": `{"tool":"` + name + `"}` + "\n",
		"admin-token":     "token-" + name, "config-password": "pw-" + name, "goproxyd.log": "log-" + name,
		"backup-passphrase": "phrase of " + name, "admin-initial-password.txt": "first-" + name,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AppendBody(store.BodyRecord{ID: "r", Time: time.Now(), RequestJSON: []byte("prompt-" + name)}); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *place) backup(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := p.Write(&b, testPhrase); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// tree is every file under dir with its content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		rel, _ := filepath.Rel(dir, path)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(a, b map[string]string) (diff []string) {
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			diff = append(diff, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			diff = append(diff, k)
		}
	}
	slices.Sort(diff)
	return diff
}

// The way of a backup to another computer: everything of the old GoProxy is
// there after the start, encrypted with the new one's own config password, on
// the new one's own addresses. The new one's old files are in one folder.
func TestMoveToAnotherComputer(t *testing.T) {
	from, to := newPlace(t, "old", "pw-of-old"), newPlace(t, "new", "pw-of-new")
	if _, err := from.live.Update(func(c *config.Config) error {
		c.Settings.ProxyPort, c.Settings.AdminPort, c.Settings.AdminBind = 5880, 5881, "0.0.0.0"
		c.Settings.SwitchThreshold = 0.77
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	file := from.backup(t)
	if bytes.Contains(file, []byte("old")) || bytes.Contains(file, []byte("config.json")) {
		t.Error("the file shows names or content")
	}

	before := tree(t, to.DataDir)
	p, err := to.Check(bytes.NewReader(file), testPhrase)
	if err != nil {
		t.Fatal(err)
	}
	if p.Accounts != 1 || p.Users != 1 || p.PCs != 2 || p.Requests != 3 || p.Computer != "old" || time.Since(p.Created) > time.Minute {
		t.Errorf("check = %+v", p)
	}
	if len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "0.0.0.0:5881") || !strings.Contains(p.Notes[0], "127.0.0.1:4881") {
		t.Errorf("notes = %q, want both web UI addresses", p.Notes)
	}
	if d := sameTree(before, tree(t, to.DataDir)); len(d) > 0 {
		t.Errorf("the check changed %v", d)
	}

	if _, err := to.Stage(bytes.NewReader(file), testPhrase); err != nil {
		t.Fatal(err)
	}
	for name, content := range tree(t, to.DataDir) {
		if strings.Contains(content, "sk-test-old") {
			t.Errorf("%s holds a key in plain text", name)
		}
		if old, ok := before[name]; ok && old != content {
			t.Errorf("%s changed before the restart", name)
		}
	}

	r, err := ApplyPending(to.DataDir, to.ConfigPath, "pw-of-new")
	if err != nil || r == nil {
		t.Fatalf("apply = %v, %v", r, err)
	}
	cfg, err := config.Load(to.ConfigPath, "pw-of-new")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Accounts[0].Key != "sk-test-old" || cfg.Users[0].TokenHash != "h-old" || cfg.Machines[1].ID != "m2-old" || cfg.SSHIdentity.PrivateKeyPEM != "pem-old" || cfg.Settings.SwitchThreshold != 0.77 {
		t.Errorf("config = %+v", cfg.Accounts)
	}
	if s := cfg.Settings; s.ProxyPort != 4880 || s.AdminPort != 4881 || s.AdminBind != "127.0.0.1" {
		t.Errorf("addresses = %s:%d, %d", s.AdminBind, s.AdminPort, s.ProxyPort)
	}
	after, source := tree(t, to.DataDir), tree(t, from.DataDir)
	for _, name := range []string{"state.json", "requests.log", "usage-ledger.json", "usage-hours.jsonl", "audit.log", "mcp-history.log", "admin-credentials.json", "backup-passphrase"} {
		if after[name] == "" || after[name] != source[name] {
			t.Errorf("%s = %q, want the old computer's %q", name, after[name], source[name])
		}
	}
	if !strings.Contains(after["sessions.json"], "ses-old") {
		t.Errorf("sessions = %s", after["sessions.json"])
	}
	// What belongs to this computer stays, what must not travel did not.
	if after["admin-token"] != "token-new" || after["config-password"] != "pw-new" || after["goproxyd.log"] != "log-new" || after["request_bodies.log"] != before["request_bodies.log"] {
		t.Error("a file of this computer was replaced")
	}
	// The way back: every replaced file, and the first password, which is no
	// longer the login.
	kept := map[string]string{}
	for name, content := range after {
		if rest, ok := strings.CutPrefix(name, r.Before+"/"); ok {
			kept[rest] = content
		}
	}
	for _, name := range []string{"config.json", "admin-credentials.json", "requests.log", "usage-ledger.json", "usage-hours.jsonl", "audit.log", "mcp-history.log", "backup-passphrase", "admin-initial-password.txt"} {
		if kept[name] == "" || kept[name] != before[name] {
			t.Errorf("%s is not in %s", name, r.Before)
		}
	}
	if _, ok := after["admin-initial-password.txt"]; ok {
		t.Error("the first password of the replaced login is still there")
	}
	for name := range after {
		if strings.HasPrefix(name, "restore-") {
			t.Errorf("%s is left over", name)
		}
	}
	if r, err := ApplyPending(to.DataDir, to.ConfigPath, "pw-of-new"); r != nil || err != nil {
		t.Errorf("the next start restores again: %v, %v", r, err)
	}
	for _, name := range []string{"config.json", "state.json", r.Before + "/config.json"} {
		fi, err := os.Stat(filepath.Join(to.DataDir, name))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", name, fi.Mode(), err)
		}
	}
}

// Statistics of the new computer must not stay next to the old one's accounts
// when the backup has no such file. A key file that the daemon's start command
// names does stay: without it the daemon would not start.
func TestRestoreIsAWholeSet(t *testing.T) {
	from, to := newPlace(t, "old", ""), newPlace(t, "new", "")
	for _, name := range []string{"audit.log", "backup-passphrase"} {
		if err := os.Remove(filepath.Join(from.DataDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"open-design-control-key", "config.json.bak", "state.json.bak", "sessions.json.bak"} {
		if err := os.WriteFile(filepath.Join(to.DataDir, name), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := to.Stage(bytes.NewReader(from.backup(t)), testPhrase); err != nil {
		t.Fatal(err)
	}
	r, err := ApplyPending(to.DataDir, to.ConfigPath, "")
	if err != nil {
		t.Fatal(err)
	}
	after := tree(t, to.DataDir)
	for _, name := range []string{"audit.log", "backup-passphrase", "config.json.bak", "state.json.bak", "sessions.json.bak"} {
		if _, ok := after[name]; ok || after[r.Before+"/"+name] == "" {
			t.Errorf("%s of the replaced GoProxy is still used, or lost", name)
		}
	}
	if after["open-design-control-key"] != "new" {
		t.Error("the key file of the start command is gone")
	}
}

// config.json can be in another folder than the data.
func TestRestoreWithTheConfigElsewhere(t *testing.T) {
	from, to := newPlace(t, "old", ""), newPlace(t, "new", "")
	other := filepath.Join(t.TempDir(), "my.json")
	if err := os.Rename(to.ConfigPath, other); err != nil {
		t.Fatal(err)
	}
	to.ConfigPath = other
	if _, err := to.Stage(bytes.NewReader(from.backup(t)), testPhrase); err != nil {
		t.Fatal(err)
	}
	r, err := ApplyPending(to.DataDir, other, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(other, ""); err != nil || cfg.Accounts[0].Name != "old" {
		t.Errorf("config = %v, %v", cfg, err)
	}
	if b, _ := os.ReadFile(filepath.Join(to.DataDir, r.Before, "config.json")); !strings.Contains(string(b), "sk-test-new") {
		t.Error("the replaced config is lost")
	}
	if _, err := os.Stat(filepath.Join(to.DataDir, "config.json")); err == nil {
		t.Error("a second config.json is in the data folder")
	}
}

// refused checks that a file is refused with the text, by the check and by the
// restore, and that nothing in the data folder changes.
func refused(t *testing.T, to *place, what string, file io.Reader, passphrase, want string) {
	t.Helper()
	raw, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	before := tree(t, to.DataDir)
	_, checkErr := to.Check(bytes.NewReader(raw), passphrase)
	_, stageErr := to.Stage(bytes.NewReader(raw), passphrase)
	for name, err := range map[string]error{"check": checkErr, "restore": stageErr} {
		var fe *FileError
		if !errors.As(err, &fe) || !strings.Contains(fe.Text, want) {
			t.Errorf("%s, %s: %v, want %q", what, name, err, want)
		}
	}
	if d := sameTree(before, tree(t, to.DataDir)); len(d) > 0 {
		t.Errorf("%s changed %v", what, d)
	}
	if r, err := ApplyPending(to.DataDir, to.ConfigPath, to.pw); r != nil || err != nil {
		t.Errorf("%s: the next start restores something: %v, %v", what, r, err)
	}
}

func TestBadFilesChangeNothing(t *testing.T) {
	from, to := newPlace(t, "old", ""), newPlace(t, "new", "")
	good := from.backup(t)
	line := bytes.IndexByte(good, '\n') + 1
	change := func(at int) io.Reader {
		b := bytes.Clone(good)
		b[at] ^= 1
		return bytes.NewReader(b)
	}
	head := func(old, new string) io.Reader {
		return bytes.NewReader(bytes.Replace(good, []byte(old), []byte(new), 1))
	}
	const damaged, foreign, phrase = "damaged or not complete", "not a GoProxy backup", "passphrase does not open"
	refused(t, to, "a wrong passphrase", bytes.NewReader(good), testPhrase+"!", phrase)
	refused(t, to, "a changed byte", change(len(good)/2), testPhrase, damaged)
	refused(t, to, "a changed last byte", change(len(good)-1), testPhrase, damaged)
	refused(t, to, "a file cut in the middle", bytes.NewReader(good[:len(good)/2]), testPhrase, damaged)
	refused(t, to, "a file cut by a byte", bytes.NewReader(good[:len(good)-1]), testPhrase, damaged)
	refused(t, to, "a file cut after its start", bytes.NewReader(good[:line+16]), testPhrase, damaged)
	refused(t, to, "a file cut in its start", bytes.NewReader(good[:line+5]), testPhrase, damaged)
	refused(t, to, "a file with something behind it", io.MultiReader(bytes.NewReader(good), strings.NewReader("x")), testPhrase, damaged)
	refused(t, to, "a newer format", head(`"goproxyBackup":1`, `"goproxyBackup":2`), testPhrase, "newer GoProxy")
	refused(t, to, "a changed cost", head(`"t":1`, `"t":2`), testPhrase, phrase)
	refused(t, to, "a cost that eats the memory", head(`"m":8192`, `"m":4000000000`), testPhrase, foreign)
	refused(t, to, "an empty file", strings.NewReader(""), testPhrase, foreign)
	refused(t, to, "a config export", strings.NewReader(`{"version":1,"accounts":[]}`+"\n"), testPhrase, foreign)
	refused(t, to, "a picture", bytes.NewReader(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1000)), testPhrase, foreign)
}

// A backup of several chunks, so that whole chunks can be moved and left out.
func TestChunksCannotBeMovedOrLeftOut(t *testing.T) {
	to := newPlace(t, "new", "")
	var b bytes.Buffer
	s, err := newSealer(&b, testPhrase)
	if err != nil {
		t.Fatal(err)
	}
	head := b.Len()
	plain := bytes.Repeat([]byte("0123456789abcde\n"), 4*chunkSize/16)
	if _, err := io.Copy(s, iotest.OneByteReader(bytes.NewReader(plain[:chunkSize+7]))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(plain[chunkSize+7:]); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	file := b.Bytes()
	const sealed = chunkSize + 16
	if len(file) != head+4*sealed {
		t.Fatalf("%d bytes after the header, want 4 full chunks", len(file)-head)
	}
	open := func(file []byte) ([]byte, error) {
		o, err := newOpener(iotest.HalfReader(bytes.NewReader(file)), testPhrase)
		if err != nil {
			return nil, err
		}
		return io.ReadAll(o)
	}
	if got, err := open(file); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("%d bytes, %v; want %d", len(got), err, len(plain))
	}
	chunk := func(i int) []byte { return file[head+i*sealed : head+(i+1)*sealed] }
	for what, parts := range map[string][][]byte{
		"the last chunk left out": {chunk(0), chunk(1), chunk(2)},
		"a chunk left out":        {chunk(0), chunk(2), chunk(3)},
		"two chunks changed over": {chunk(1), chunk(0), chunk(2), chunk(3)},
		"a chunk twice":           {chunk(0), chunk(0), chunk(1), chunk(2), chunk(3)},
	} {
		if got, err := open(slices.Concat(append([][]byte{file[:head]}, parts...)...)); !errors.Is(err, errDamaged) {
			t.Errorf("%s: %d bytes, %v", what, len(got), err)
		}
	}
	refused(t, to, "a file that is no archive", bytes.NewReader(file), testPhrase, "damaged")
}

// forge seals an archive with the entries as they are, as someone who knows
// the passphrase could.
func forge(t *testing.T, list []File, entries ...tar.Header) io.Reader {
	t.Helper()
	return forgeWith(t, nil, list, entries...)
}

// forgeWith adds behind to the archive after its end.
func forgeWith(t *testing.T, behind []byte, list []File, entries ...tar.Header) io.Reader {
	t.Helper()
	var b bytes.Buffer
	s, err := newSealer(&b, testPhrase)
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(s)
	w := tar.NewWriter(z)
	m, err := json.Marshal(Manifest{Files: list})
	if err != nil {
		t.Fatal(err)
	}
	put := func(h tar.Header, body []byte) {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	put(tar.Header{Name: manifestFile, Typeflag: tar.TypeReg, Size: int64(len(m))}, m)
	for _, h := range entries {
		var body []byte
		if h.Typeflag == tar.TypeReg {
			body = []byte(`{}`)
			h.Size = 2
		}
		put(h, body)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := z.Write(behind); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(z.Close(), s.Close()); err != nil {
		t.Fatal(err)
	}
	return &b
}

func TestForgedArchives(t *testing.T) {
	to := newPlace(t, "new", "")
	outside := filepath.Join(filepath.Dir(to.DataDir), "outside")
	reg := func(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg} }
	base := []File{{Name: "config.json", Size: 2}, {Name: "admin-credentials.json", Size: 2}}
	with := func(names ...string) []File {
		l := slices.Clone(base)
		for _, n := range names {
			l = append(l, File{Name: n, Size: 2})
		}
		return l
	}
	cfg, creds := reg("config.json"), reg("admin-credentials.json")
	if _, err := to.Check(forge(t, base, cfg, creds), testPhrase); err != nil {
		t.Fatalf("the forge itself does not work: %v", err)
	}
	const foreign, damaged = "does not belong", "damaged"
	for _, name := range []string{"../outside", outside, "a/../../outside", "sub/state.json", "./state.json", "config.json.bak", "admin-token", "config-password", "request_bodies.log", ""} {
		refused(t, to, "a file named "+name, forge(t, with(name), cfg, creds, reg(name)), testPhrase, foreign)
	}
	refused(t, to, "a file that is not in the list", forge(t, base, cfg, creds, reg("state.json")), testPhrase, foreign)
	for _, typ := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeDir, tar.TypeFifo} {
		refused(t, to, "no plain file ("+string(typ)+")",
			forge(t, append(slices.Clone(base), File{Name: "state.json"}), cfg, creds, tar.Header{Name: "state.json", Typeflag: typ, Linkname: outside}), testPhrase, foreign)
	}
	refused(t, to, "a file twice", forge(t, base, cfg, cfg, creds), testPhrase, foreign)
	refused(t, to, "a file twice in the list", forge(t, with("config.json"), cfg, creds), testPhrase, damaged)
	refused(t, to, "a missing file", forge(t, with("state.json"), cfg, creds), testPhrase, damaged)
	refused(t, to, "another size than listed", forge(t, []File{{Name: "config.json", Size: 3}, base[1]}, cfg, creds), testPhrase, damaged)
	refused(t, to, "something behind the last file", forgeWith(t, []byte("more"), base, cfg, creds), testPhrase, damaged)
	refused(t, to, "no config", forge(t, base[1:], creds), testPhrase, damaged)
	refused(t, to, "no login", forge(t, base[:1], cfg), testPhrase, damaged)
	refused(t, to, "a file too big", forge(t, []File{{Name: "config.json", Size: 2}, {Name: "admin-credentials.json", Size: 1 << 40}}, cfg, creds), testPhrase, "too big")
	refused(t, to, "a negative size", forge(t, []File{{Name: "config.json", Size: 2}, {Name: "admin-credentials.json", Size: -1}}, cfg, creds), testPhrase, "too big")
	if _, err := os.Lstat(outside); err == nil {
		t.Error("a file was written outside of the data folder")
	}
}

// An upload over the limit and a lost connection are told apart from a damaged
// file, and one backup at a time is enough for 64 MB of key derivation.
func TestReadErrorsAndOneAtATime(t *testing.T) {
	from, to := newPlace(t, "old", ""), newPlace(t, "new", "")
	good := from.backup(t)
	lost := errors.New("connection lost")
	_, err := to.Stage(io.MultiReader(bytes.NewReader(good[:len(good)/2]), iotest.ErrReader(lost)), testPhrase)
	if !errors.Is(err, lost) {
		t.Errorf("a lost connection = %v", err)
	}
	for name := range tree(t, to.DataDir) {
		if strings.HasPrefix(name, "restore-") {
			t.Errorf("%s is left over", name)
		}
	}
	to.mu.Lock()
	defer to.mu.Unlock()
	if _, err := to.Check(bytes.NewReader(good), testPhrase); !errors.Is(err, ErrBusy) {
		t.Errorf("a second check at the same time = %v", err)
	}
	if err := to.Write(io.Discard, testPhrase); !errors.Is(err, ErrBusy) {
		t.Errorf("a backup during a restore = %v", err)
	}
}

func TestCheckPassphrase(t *testing.T) {
	for p, ok := range map[string]bool{
		"123456789": false, "1234567890": true, "ключключкл": true, "ключк": false, "with spaces ": true,
		"line\nbreak and more": false, strings.Repeat("x", 1025): false,
	} {
		if err := CheckPassphrase(p); (err == nil) != ok {
			t.Errorf("%q: %v", p, err)
		}
	}
}
