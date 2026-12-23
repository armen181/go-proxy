package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// The backup routes make and take a file that holds every key and the login,
// so all but the status want a web login with a recent password.

// backupRoute checks the method, that backups are wired and the password.
func (s *Server) backupRoute(method string, next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return s.authWeb(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s.opts.Backup == nil || s.opts.Nightly == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "backups are not available"})
			return
		}
		if method != http.MethodGet {
			if info, ok := s.sessions.lookup(bearer(r.Header.Get("Authorization"))); ok && !s.passwordFresh(info) {
				readRest(r) // it is refused below
			}
			if !s.requireRecentPassword(w, r, "") {
				return
			}
		}
		next(w, r)
	})
}

// readRest reads an upload to its end. A browser that is still sending does
// not see an answer, only a broken connection.
func readRest(r *http.Request) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, backup.MaxUpload))
}

// backupError answers with what went wrong: the owner's file, or this GoProxy.
func (s *Server) backupError(w http.ResponseWriter, what string, err error) {
	var fe *backup.FileError
	switch {
	case errors.As(err, &fe):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fe.Text})
	case errors.Is(err, backup.ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
	default:
		s.log.Printf("WARN admin: %s: %v", what, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("The %s did not work: %v", what, err)})
	}
}

// download sends a file whose making can still fail at its first byte.
type download struct {
	w       http.ResponseWriter
	name    string
	started bool
}

func (d *download) Write(p []byte) (int, error) {
	if !d.started {
		d.started = true
		h := d.w.Header()
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", `attachment; filename="`+d.name+`"`)
		h.Set("Cache-Control", "no-store")
	}
	return d.w.Write(p)
}

// fail answers with an error, or cuts the connection when a part is sent
// already: the browser then says that the download failed.
func (d *download) fail(answer func()) {
	if d.started {
		panic(http.ErrAbortHandler)
	}
	answer()
}

// handleBackupCreate implements POST /api/backup/create {passphrase}: the
// answer is the backup file.
func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Passphrase string `json:"passphrase"`
	}
	if !readSmallJSON(w, r, &body) {
		return
	}
	if err := backup.CheckPassphrase(body.Passphrase); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": upperFirst(err.Error()) + "."})
		return
	}
	d := &download{w: w, name: backup.FileName(time.Now())}
	if err := s.opts.Backup.Write(d, body.Passphrase); err != nil {
		if d.started {
			s.log.Printf("WARN admin: backup: %v", err)
		}
		d.fail(func() { s.backupError(w, "backup", err) })
	}
}

func readSmallJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(into); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: " + err.Error()})
		return false
	}
	return true
}

// backupUpload gives the file of a multipart form to use. The form has the
// passphrase first, so the file is read once and never stored as it is.
func backupUpload(w http.ResponseWriter, r *http.Request, use func(file io.Reader, passphrase string) error) error {
	const noForm = "Send a form with a passphrase and then a file."
	r.Body = http.MaxBytesReader(w, r.Body, backup.MaxUpload)
	form, err := r.MultipartReader()
	if err != nil {
		return &backup.FileError{Text: noForm}
	}
	part := func(name string) (*multipart.Part, error) {
		p, err := form.NextPart()
		if err != nil || p.FormName() != name {
			return nil, &backup.FileError{Text: noForm}
		}
		return p, nil
	}
	p, err := part("passphrase")
	if err != nil {
		return err
	}
	passphrase, err := io.ReadAll(io.LimitReader(p, 4<<10))
	if err != nil {
		return err
	}
	if p, err = part("file"); err != nil {
		return err
	}
	return use(p, string(passphrase))
}

// handleBackupCheck implements POST /api/backup/check: what is in the file.
func (s *Server) handleBackupCheck(w http.ResponseWriter, r *http.Request) {
	var p backup.Preview
	err := backupUpload(w, r, func(file io.Reader, passphrase string) (err error) {
		p, err = s.opts.Backup.Check(file, passphrase)
		return err
	})
	readRest(r)
	if err != nil {
		s.backupError(w, "check of the backup", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleBackupRestore implements POST /api/backup/restore: the files are
// unpacked and GoProxy restarts, which puts them in place.
func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	if s.opts.Restart == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "this GoProxy cannot restart itself"})
		return
	}
	err := backupUpload(w, r, func(file io.Reader, passphrase string) error {
		_, err := s.opts.Backup.Stage(file, passphrase)
		return err
	})
	readRest(r)
	if err != nil {
		s.backupError(w, "restore", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restarting": true})
	s.opts.Restart() // it waits for this answer
}

// nightlyView is the nightly backup as the web UI shows it. The passphrase is
// never sent.
type nightlyView struct {
	config.NightlyBackup
	// DefaultFolder is where the files go when folder is empty.
	DefaultFolder string    `json:"defaultFolder"`
	PassphraseSet bool      `json:"passphraseSet"`
	Last          time.Time `json:"last,omitzero"`
	Error         string    `json:"error,omitempty"`
}

func (s *Server) writeNightly(w http.ResponseWriter) {
	st := s.opts.Nightly.Status()
	writeJSON(w, http.StatusOK, map[string]any{"nightly": nightlyView{
		NightlyBackup: s.opts.Live.Get().Settings.Nightly(), DefaultFolder: s.opts.Nightly.Folder(config.NightlyBackup{}),
		PassphraseSet: st.PassphraseSet, Last: st.Last, Error: st.Error,
	}})
}

// handleBackup implements GET /api/backup: the nightly backup and how it is
// doing. It shows no secret and does not ask for the password: the Settings
// page loads it.
func (s *Server) handleBackup(w http.ResponseWriter, _ *http.Request) { s.writeNightly(w) }

// handleBackupNightly implements PUT /api/backup/nightly
// {enabled, keep, folder, passphrase}. An empty passphrase keeps the saved one.
func (s *Server) handleBackupNightly(w http.ResponseWriter, r *http.Request) {
	var body struct {
		config.NightlyBackup
		Passphrase string `json:"passphrase"`
	}
	if !readSmallJSON(w, r, &body) {
		return
	}
	bad := func(text string) { writeJSON(w, http.StatusBadRequest, map[string]any{"error": text}) }
	next := body.NightlyBackup
	if next.Keep < 1 || next.Keep > config.MaxNightlyKeep {
		bad(fmt.Sprintf("Keep 1 to %d backups.", config.MaxNightlyKeep))
		return
	}
	if next.Folder != "" {
		if !filepath.IsAbs(next.Folder) {
			bad("Enter the full path of the folder. It starts with /.")
			return
		}
		next.Folder = filepath.Clean(next.Folder)
		if fi, err := os.Stat(next.Folder); next.Enabled && (err != nil || !fi.IsDir()) {
			bad("The folder " + next.Folder + " does not exist on the computer GoProxy runs on.")
			return
		}
	}
	switch {
	case body.Passphrase != "":
		if err := backup.CheckPassphrase(body.Passphrase); err != nil {
			bad(upperFirst(err.Error()) + ".")
			return
		}
		if err := s.opts.Nightly.SavePassphrase(body.Passphrase); err != nil {
			s.backupError(w, "saving of the passphrase", err)
			return
		}
	case next.Enabled && !s.opts.Nightly.Status().PassphraseSet:
		bad("Choose a passphrase for the backups.")
		return
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		c.Settings.NightlyBackup = &next
		return nil
	}); err != nil {
		bad(err.Error())
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "The change could not be saved: " + err.Error()})
		return
	}
	s.opts.Nightly.Changed()
	s.publish(proxy.EventConfigChanged, "", "nightly backup changed")
	s.writeNightly(w)
}

// noteRestore writes into the restored history that it was restored.
func (s *Server) noteRestore(r *backup.Restored) {
	text := "Restored the backup of " + r.Created.Local().Format(time.DateOnly)
	if r.Computer != "" {
		text += " from " + auditClean(r.Computer)
	}
	s.audit.add(AuditEntry{Time: time.Now().UTC(), Action: text + ". The replaced files are in " + r.Before, Status: http.StatusOK})
}
